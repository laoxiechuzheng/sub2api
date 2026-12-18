//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	pluginv1 "github.com/Wei-Shaw/sub2api/pkg/pluginapi/v1"
	hcplugin "github.com/hashicorp/go-plugin"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type drainPluginClient struct {
	pluginv1.TransportPluginClient
	stream *drainPluginStream
}

func (p *drainPluginClient) Forward(ctx context.Context, _ ...grpc.CallOption) (pluginv1.TransportPlugin_ForwardClient, error) {
	p.stream.ctx = ctx
	return p.stream, nil
}

type drainPluginStream struct {
	pluginv1.TransportPlugin_ForwardClient
	ctx          context.Context
	cancelClient context.CancelFunc
	started      time.Time
	withHeaders  bool
	headersSent  bool
	frames       atomic.Int32
}

func (s *drainPluginStream) Context() context.Context            { return s.ctx }
func (s *drainPluginStream) Send(*pluginv1.ForwardRequest) error { return nil }
func (s *drainPluginStream) CloseSend() error                    { return nil }
func (s *drainPluginStream) Recv() (*pluginv1.ForwardResponse, error) {
	if s.withHeaders && !s.headersSent {
		s.headersSent = true
		return &pluginv1.ForwardResponse{Frame: &pluginv1.ForwardResponse_Start{Start: &pluginv1.ForwardResponseStart{StatusCode: 200, Headers: map[string]*pluginv1.HeaderValues{"Content-Type": {Values: []string{"text/event-stream"}}}}}}, nil
	}
	if s.started.IsZero() {
		s.started = time.Now()
		s.cancelClient()
	}
	// Bound the failing case even if the transport never cancels.
	for time.Since(s.started) < time.Second {
		select {
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		case <-time.After(5 * time.Millisecond):
			if s.withHeaders {
				s.frames.Add(1)
				return &pluginv1.ForwardResponse{Frame: &pluginv1.ForwardResponse_BodyChunk{BodyChunk: []byte(": heartbeat\n\n")}}, nil
			}
		}
	}
	return nil, io.ErrUnexpectedEOF
}

type pluginDrainSlots struct {
	stubConcurrencyCacheForTest
	usersReleased int
}

func (s *pluginDrainSlots) ReleaseUserSlot(context.Context, int64, string) error {
	s.usersReleased++
	return nil
}

func TestPluginOAuthNonStreamDrainBudget(t *testing.T) {
	for _, stage := range []string{"waiting headers", "continuous frames"} {
		t.Run(stage, func(t *testing.T) {
			client, cancel := context.WithCancel(context.Background())
			defer cancel()
			const budget = 80 * time.Millisecond
			ctx, drain := WithNonStreamDisconnectDrain(client, budget)
			defer drain.Stop()
			stream := &drainPluginStream{cancelClient: cancel, withHeaders: stage == "continuous frames"}
			runtime := &pluginRuntime{api: &drainPluginClient{stream: stream}, client: &hcplugin.Client{}, done: make(chan struct{})}
			manager := &PluginManager{}
			manager.route.Store(&pluginRoute{runtime: runtime, rolloutPercent: 100})
			gw := &OpenAIGatewayService{cfg: &config.Config{}, pluginManager: manager}
			account, _ := compactFallbackManagedProxyAccount()
			require.True(t, manager.ShouldRouteOpenAIOAuth(account))
			c := v0222FastPathContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
			cache := &pluginDrainSlots{stubConcurrencyCacheForTest: stubConcurrencyCacheForTest{acquireResult: true}}
			slots := NewConcurrencyService(cache)
			err := func() error {
				user, e := slots.AcquireUserSlot(ctx, 7, 1)
				require.NoError(t, e)
				require.True(t, user.Acquired)
				defer user.ReleaseFunc()
				acct, e := slots.AcquireAccountSlot(ctx, account.ID, 1)
				require.NoError(t, e)
				require.True(t, acct.Acquired)
				defer acct.ReleaseFunc()
				_, e = gw.ForwardAsAnthropic(ctx, c, account, []byte(`{"model":"gpt-5.4","max_tokens":16,"stream":false,"messages":[{"role":"user","content":"hello"}]}`), "", "")
				return e
			}()
			require.Error(t, err)
			require.NotNil(t, stream.ctx)
			require.False(t, stream.started.IsZero())
			elapsed := time.Since(stream.started)
			require.GreaterOrEqual(t, elapsed, budget/2)
			require.Less(t, elapsed, 900*time.Millisecond, "drain did not stop the plugin RPC")
			require.ErrorIs(t, stream.ctx.Err(), context.Canceled)
			require.Zero(t, runtime.inFlight.Load())
			require.Equal(t, 1, cache.usersReleased)
			require.Equal(t, []int64{account.ID}, cache.releasedAccountIDs)
			if stream.withHeaders {
				require.Positive(t, stream.frames.Load())
			}
		})
	}
}
