//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type messagesCountedOutputBody struct{ io.Reader }

func (b messagesCountedOutputBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func (messagesCountedOutputBody) Close() error { return nil }

type messagesCountedOutputBalance struct{ service.BillingCache }

func (messagesCountedOutputBalance) GetUserBalance(context.Context, int64) (float64, error) {
	return 100, nil
}

func (messagesCountedOutputBalance) DeductUserBalance(context.Context, int64, float64) error {
	return nil
}

func TestGatewayMessagesPartialUsageAfterPositiveMessageStart(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, heartbeat := range []bool{false, true} {
		name := "uncommitted"
		if heartbeat {
			name = "transport already started"
		}
		t.Run(name, func(t *testing.T) {
			const model = "claude-sonnet-4-5"
			group := &service.Group{ID: 9400, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive, RateMultiplier: 1}
			account := &service.Account{ID: 9401, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey, Status: service.StatusActive,
				Schedulable: true, Concurrency: 1, Credentials: map[string]any{"api_key": "fixture-only"},
				AccountGroups: []service.AccountGroup{{AccountID: 9401, GroupID: group.ID}}}
			backup := *account
			backup.ID, backup.Priority = 9402, 1
			upstream := &stickyWritebackUpstream{responses: map[int64]func() *http.Response{
				account.ID: func() *http.Response {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Request-Id": {"private-upstream"}},
						Body: messagesCountedOutputBody{strings.NewReader("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":2,\"output_tokens\":8}}}\n\n")}}
				},
			}}
			cfg := &config.Config{RunMode: config.RunModeStandard}
			cfg.Default.RateMultiplier = 1
			ledger := &usageAttributionBillingRepo{balance: 100}
			usage := &usageAttributionRepo{created: make(chan usageAttributionReceipt, 4)}
			billingCache := service.NewBillingCacheService(messagesCountedOutputBalance{}, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billingCache.Stop)
			snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: []*service.Account{account, &backup}}, nil, nil, nil, nil)
			gw := service.NewGatewayService(nil, &fakeGroupRepo{group: group}, usage, ledger, nil, nil, nil, nil, cfg,
				snapshot, nil, service.NewBillingService(cfg, nil), service.NewRateLimitService(nil, nil, cfg, nil, nil), billingCache, nil, upstream,
				&service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
			h := &GatewayHandler{gatewayService: gw, billingCacheService: billingCache, cfg: cfg, maxAccountSwitches: 2,
				concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0)}
			trace := &service.CompositeRouteTrace{RouteID: 41}
			ctx := service.WithCompositeRouteTrace(context.Background(), trace)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+model+`","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`)).WithContext(ctx)
			c.Request.Header.Set("Content-Type", "application/json")
			key := &service.APIKey{ID: 9403, GroupID: &group.ID, Group: group, User: &service.User{ID: 9404, Balance: 100}}
			c.Set(string(middleware.ContextKeyAPIKey), key)
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: key.User.ID})
			if heartbeat {
				c.Header("Content-Type", "text/event-stream")
				_, err := c.Writer.WriteString(": ping\n\n")
				require.NoError(t, err)
				c.Writer.Flush()
			}

			h.Messages(c)

			require.Equal(t, []int64{account.ID}, upstream.seen, "已计量的截断响应不得再尝试其他账号")
			require.True(t, trace.UsageCommitted(), "Composite 回退不得重放已经提交计费的尝试")
			require.EqualValues(t, 1, usage.calls.Load())
			receipt := <-usage.created
			require.Equal(t, account.ID, receipt.log.AccountID)
			require.Equal(t, 2, receipt.log.InputTokens)
			require.Equal(t, 8, receipt.log.OutputTokens)
			require.Len(t, ledger.commands, 1)
			require.Positive(t, ledger.commands[0].BalanceCost)
			require.Empty(t, rec.Header().Get("X-Request-Id"))
			require.NotContains(t, rec.Body.String(), "message_start")
			if heartbeat {
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, 1, strings.Count(rec.Body.String(), `"type":"error"`))
				require.Equal(t, 1, strings.Count(rec.Body.String(), "event: error\n"))
			} else {
				require.Equal(t, http.StatusBadGateway, rec.Code)
			}
		})
	}
}
