//go:build unit

package routes

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	servermiddleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type compositeResponsesToolsUpstream struct {
	service.HTTPUpstream
	ids   []int64
	paths []string
	body  string
}

func (u *compositeResponsesToolsUpstream) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	u.ids = append(u.ids, id)
	u.paths = append(u.paths, req.URL.Path)
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	u.body = string(body)
	const answer = `{"id":"resp_tools","object":"response","model":"gpt-5.4","status":"completed","output":[{"id":"fc_lookup","type":"function_call","call_id":"call_lookup","name":"lookup","arguments":"{}","status":"completed"}],"usage":{"input_tokens":1,"output_tokens":1}}`
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(answer))}, nil
}

type compositeResponsesToolsBalance struct{ service.BillingCache }

func (compositeResponsesToolsBalance) GetUserBalance(context.Context, int64) (float64, error) {
	return 100, nil
}

func (compositeResponsesToolsBalance) DeductUserBalance(context.Context, int64, float64) error {
	return nil
}

type compositeResponsesToolsLedger struct {
	service.UsageBillingRepository
	commands []service.UsageBillingCommand
}

func (l *compositeResponsesToolsLedger) Apply(_ context.Context, cmd *service.UsageBillingCommand) (*service.UsageBillingApplyResult, error) {
	l.commands = append(l.commands, *cmd)
	return &service.UsageBillingApplyResult{Applied: true}, nil
}

type compositeResponsesToolsRPM struct {
	service.UserRPMCache
	groups []int64
}

func (r *compositeResponsesToolsRPM) IncrementUserGroupRPM(_ context.Context, _, groupID int64) (int, error) {
	r.groups = append(r.groups, groupID)
	return len(r.groups), nil
}

func TestCompositeFallbackResponsesToolsLocalCapability(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name             string
		composite, route bool
		invalidEffort    bool
	}{
		{name: "explicit Responses fallback", composite: true, route: true},
		{name: "standalone"},
		{name: "composite without fallback", composite: true},
		{name: "invalid effort is final", composite: true, route: true, invalidEffort: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const publicModel, backupModel = "gpt-6.1-sol", "gpt-5.4"
			primaryModel := publicModel
			if tc.invalidEffort {
				primaryModel = "gpt-6.1-terra" // Terra 的不支持项是 minimal；Sol 的不支持项是 none。
			}
			group := &service.Group{ID: 607, Platform: service.PlatformOpenAI, RPMLimit: 1, RateMultiplier: 1}
			if tc.composite {
				group.Platform = service.PlatformComposite
			}
			newAccount := func(id int64, model string, responses bool) service.Account {
				return service.Account{ID: id, GroupIDs: []int64{group.ID}, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
					Status: service.StatusActive, Schedulable: true, Concurrency: 1, Priority: int(id),
					Credentials: map[string]any{"api_key": "fixture-key", "base_url": "https://fixture.example.invalid", "model_mapping": map[string]any{model: model}},
					Extra:       map[string]any{"openai_responses_supported": responses}}
			}
			repo := compatibleImagesAccounts{accounts: []service.Account{newAccount(11, primaryModel, false), newAccount(12, backupModel, true)}}
			cfg := &config.Config{RunMode: config.RunModeStandard}
			cfg.Default.RateMultiplier = 1
			rpm := &compositeResponsesToolsRPM{}
			billingCache := service.NewBillingCacheService(compositeResponsesToolsBalance{}, nil, nil, nil, rpm, nil, cfg, nil)
			t.Cleanup(billingCache.Stop)
			usage := &compatibleImagesUsage{}
			ledger := &compositeResponsesToolsLedger{}
			upstream := &compositeResponsesToolsUpstream{}
			gateway := service.NewOpenAIGatewayService(repo, usage, ledger, nil, nil, nil, nil, cfg, nil, nil,
				service.NewBillingService(cfg, nil), nil, billingCache, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			h := handler.NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billingCache,
				service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			route := service.CompositeModelRoute{ID: 51, GroupID: group.ID, PublicModel: publicModel, MatchType: service.CompositeRouteMatchExact,
				TargetPlatform: service.PlatformOpenAI, UpstreamModel: primaryModel, Endpoint: service.CompositeRouteEndpointAny,
				RequestKind: service.CompositeRouteRequestKindAny, Enabled: true}
			if tc.route {
				route.FallbackModels = []service.CompositeRouteFallback{{UpstreamModel: backupModel}}
			}
			resolver := service.NewCompositeRouteResolver(compositeRouteRepoStub{routes: []service.CompositeModelRoute{route}})
			key := &service.APIKey{ID: 610, GroupID: &group.ID, Group: group, User: &service.User{ID: 611, Balance: 100}}
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set(string(servermiddleware.ContextKeyAPIKey), key)
				c.Set(string(servermiddleware.ContextKeyUser), servermiddleware.AuthSubject{UserID: key.User.ID})
				c.Next()
			}, compositeTargetPlatformMiddleware(resolver))
			var attempts []string
			router.POST("/v1/responses", func(c *gin.Context) {
				model, _ := service.ResolvedUpstreamModelFromContext(c.Request.Context())
				attempts = append(attempts, model)
				h.Responses(c)
				require.False(t, service.HasOpsUpstreamFailure(c))
				gotKey, ok := servermiddleware.GetAPIKeyFromContext(c)
				require.True(t, ok)
				require.Same(t, key, gotKey)
			})

			const tools = `[{"type":"function","name":"lookup","parameters":{"type":"object"}}]`
			body := `{"model":"` + publicModel + `","input":"hello","tools":` + tools
			if tc.invalidEffort {
				body += `,"reasoning":{"effort":"minimal"}`
			}
			rec := serveCompositeFallback(router, "/v1/responses", body+`}`)
			require.Equal(t, []int64{group.ID}, rpm.groups, "每个原始请求仅计一次原组 RPM")
			if tc.route && !tc.invalidEffort {
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.Equal(t, []string{primaryModel, backupModel}, attempts)
				require.Equal(t, []int64{12}, upstream.ids, "Chat-only 目标不得发上游请求")
				require.Equal(t, []string{"/v1/responses"}, upstream.paths)
				require.Equal(t, backupModel, gjson.Get(upstream.body, "model").String())
				require.JSONEq(t, tools, gjson.Get(upstream.body, "tools").Raw)
				require.Equal(t, "function_call", gjson.Get(rec.Body.String(), "output.0.type").String())
				require.Len(t, usage.logs, 1)
				require.Len(t, ledger.commands, 1)
				return
			}
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.True(t, gjson.Valid(rec.Body.String()), "单个 JSON 400 后面不得追加 SSE 错误")
			require.Len(t, attempts, 1)
			require.Empty(t, upstream.ids)
			require.Empty(t, usage.logs)
			require.Empty(t, ledger.commands)
			require.Equal(t, "invalid_request_error", gjson.Get(rec.Body.String(), "error.type").String())
			if tc.invalidEffort {
				require.Contains(t, rec.Body.String(), "does not support reasoning effort")
			} else {
				require.Contains(t, rec.Body.String(), "only supports Chat Completions")
			}
		})
	}
}
