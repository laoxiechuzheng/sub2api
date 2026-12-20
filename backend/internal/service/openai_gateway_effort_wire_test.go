//go:build unit

package service

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestEffortWireResponsesMinimal(t *testing.T) {
	for _, model := range []string{"gpt-5", "gpt-5-mini", "gpt-5-nano", "gpt-5-codex", "codex-mini-latest", "o1", "o3", "o4-mini", "openrouter/auto", "gpt-5.10", "gpt-60", "gpt-6-astra"} {
		require.False(t, openAIResponsesReplacesMinimalWithNone(nil, model), model)
	}
	for _, model := range []string{"gpt-5.1-codex", "gpt-5.2", "gpt-5.3-codex-spark", "GPT-5.4-2026-01-01", "gpt-5.5-pro-high", "gpt-5.6-sol"} {
		require.True(t, openAIResponsesReplacesMinimalWithNone(nil, model), model)
	}
	const model = "gpt-5.4"
	body := []byte(`{"model":"gpt-5.4","reasoning":{"effort":"minimal"},"reasoning_effort":"minimal","input":[{"type":"configuration_update","reasoning":{"effort":"minimal"}},{"type":"configuration_update","reasoning":{"effort":"MINIMAL"}},{"type":"configuration_update","reasoning":{"effort":"unknown"}}]}`)
	thirdParty := rawGPT56ResponsesAPIKeyAccount(model, model)
	out, err := normalizeOpenAIWireEffort(body, thirdParty, model)
	require.NoError(t, err)
	require.Equal(t, body, out)
	delete(thirdParty.Credentials, "base_url")
	out, err = normalizeOpenAIWireEffort(body, thirdParty, model)
	require.NoError(t, err)
	for _, path := range []string{"reasoning.effort", "reasoning_effort", "input.1.reasoning.effort"} {
		require.Equal(t, "none", gjson.GetBytes(out, path).String(), path)
	}
	require.Equal(t, "minimal", gjson.GetBytes(out, "input.0.reasoning.effort").String())
	require.Equal(t, "unknown", gjson.GetBytes(out, "input.2.reasoning.effort").String())
}

func TestEffortWireCodexMinimal(t *testing.T) {
	const model = "gpt-5.4"
	body := []byte(`{"model":"gpt-5.4","instructions":"test","stream":true,"input":[{"role":"user","content":"hello"}],"reasoning":{"effort":"minimal"}}`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	account := rawGPT56ResponsesOAuthAccount(model, model)
	upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_minimal", model)}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	result, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err)
	require.Equal(t, "none", gjson.GetBytes(upstream.lastBody, "reasoning.effort").String())
	require.NotNil(t, result.ReasoningEffort)
	require.Equal(t, "none", *result.ReasoningEffort)
	wire, _, _, effort, err := svc.prepareOpenAIVideoTurnPayload(context.Background(), c, account, body, model, model, model, false)
	require.NoError(t, err)
	require.Equal(t, "none", gjson.GetBytes(wire, "reasoning.effort").String())
	require.NotNil(t, effort)
	require.Equal(t, "none", *effort)
}

func TestEffortWireGPT61PlusRejectsMinimal(t *testing.T) {
	for _, model := range []string{"gpt-6.1-sol", "gpt-6.1-terra", "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.3-astra"} {
		for _, fields := range []string{`"reasoning":{"effort":"minimal"}`, `"reasoning_effort":"minimal"`, `"input":[{"type":"configuration_update","reasoning":{"effort":"minimal"}}]`} {
			body := []byte(fmt.Sprintf(`{"model":%q,%s}`, model, fields))
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			upstream := &httpUpstreamRecorder{}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			_, err := svc.Forward(context.Background(), c, rawGPT56ResponsesAPIKeyAccount(model, model), body)
			require.ErrorContains(t, err, "does not support reasoning effort")
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Nil(t, upstream.lastReq)
		}
	}
}

func TestEffortWireChatFallback(t *testing.T) {
	for _, tc := range []struct{ model, update, want string }{
		{"glm-5.2", "low", "high"}, {"glm-5.3", "low", "low"}, {"glm-5.4", "medium", "high"}, {"glm-5.4", "xhigh", "max"},
		{"gpt-5.4", "max", "xhigh"}, {"gpt-6-astra", "max", "max"},
	} {
		t.Run(tc.model+"/"+tc.update, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":%q,"reasoning":{"effort":"high"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":%q}},{"type":"configuration_update","reasoning":{"effort":"unknown"}}]}`, tc.model, tc.update))
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			upstream := &httpUpstreamRecorder{resp: chatObservationResponse(t, false, tc.model, false, false, false)}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			result, err := svc.forwardResponsesViaRawChatCompletions(context.Background(), c, forceChatResponsesFallbackAccount(), body, time.Now())
			require.NoError(t, err)
			require.Equal(t, tc.want, gjson.GetBytes(upstream.lastBody, "reasoning_effort").String())
			require.NotNil(t, result.ReasoningEffort)
			require.Equal(t, tc.want, *result.ReasoningEffort)
		})
	}
}

func TestEffortWireGrokFallback(t *testing.T) {
	account := &Account{Platform: PlatformGrok}
	for _, tc := range []struct{ model, effort, want string }{{"grok-4.6", "max", "xhigh"}, {"grok-4.7", "max", "xhigh"}, {"grok-4.5", "max", "high"}, {"grok-4.7", "minimal", "low"}} {
		update := []byte(`{"input":[{"type":"configuration_update","reasoning":{"effort":"` + tc.effort + `"}}]}`)
		for _, history := range [][]byte{nil, update} {
			chat := &apicompat.ChatCompletionsRequest{Model: tc.model, ReasoningEffort: tc.effort}
			if history != nil {
				chat.ReasoningEffort = "medium"
			}
			wire, err := marshalChatFallbackRequest(chat, account, history)
			require.NoError(t, err)
			require.Equal(t, tc.want, gjson.GetBytes(wire, "reasoning_effort").String())
			got := extractOpenAIReasoningEffortFromBody(wire, tc.model)
			require.NotNil(t, got)
			require.Equal(t, tc.want, *got)
		}
	}
}

func TestEffortWireGrokBridges(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		t.Run(path, func(t *testing.T) {
			account := grokChatBridgeTestAccount(71)
			repo := &grokQuotaAccountRepo{mockAccountRepoForPlatform: &mockAccountRepoForPlatform{accountsByID: map[int64]*Account{account.ID: account}}}
			upstream := &httpUpstreamRecorder{resp: grokChatBridgeCompletedResponse("resp_grok_effort", 2)}
			svc := &OpenAIGatewayService{httpUpstream: upstream, grokTokenProvider: NewGrokTokenProvider(repo, nil), accountRepo: repo}
			body := []byte(`{"model":"grok-4.6","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"max"}`)
			if path == "/v1/messages" {
				body = []byte(`{"model":"grok-4.6","max_tokens":32,"messages":[{"role":"user","content":"hi"}],"output_config":{"effort":"max"}}`)
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			c.Set("api_key", &APIKey{ID: 7101})
			var result *OpenAIForwardResult
			var err error
			if path == "/v1/messages" {
				result, err = svc.ForwardAsAnthropic(context.Background(), c, account, body, "stable-session", "")
			} else {
				// Explicit reasoning_effort normally chooses raw Chat. Exercise
				// the bridge directly without changing that routing contract.
				result, err = svc.forwardGrokChatCompletionsViaResponses(context.Background(), c, account, body, "stable-session", "")
			}
			require.NoError(t, err)
			require.Equal(t, "xhigh", gjson.GetBytes(upstream.lastBody, "reasoning.effort").String())
			require.NotNil(t, result.ReasoningEffort)
			require.Equal(t, "xhigh", *result.ReasoningEffort)
		})
	}
}

func TestEffortWireResponsesShapedChat(t *testing.T) {
	const model = "gpt-5.4"
	body := []byte(`{"model":"gpt-5.4","reasoning":{"effort":"low"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"high"}}]}`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_effort", model)}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	result, err := svc.ForwardAsChatCompletions(context.Background(), c, rawGPT56ResponsesAPIKeyAccount(model, model), body, "", "")
	require.NoError(t, err)
	require.Equal(t, "high", gjson.GetBytes(upstream.lastBody, "input.1.reasoning.effort").String())
	require.NotNil(t, result.ReasoningEffort)
	require.Equal(t, "high", *result.ReasoningEffort)
}

func TestR1EffortSource(t *testing.T) {
	t.Run("alias", func(t *testing.T) {
		body := []byte(`{"model":"claude-opus-4-7","output_config":{"effort":"ultra"}}`)
		_, _, err := ApplyReasoningEffortPolicy(body, "medium", nil, "deny")
		require.True(t, IsReasoningEffortPolicyDenied(err))
		require.Equal(t, "max", optionalStringValue(CanonicalRequestedReasoningEffort(body)))
	})
	t.Run("mixed", func(t *testing.T) {
		require.Equal(t, "medium", optionalStringValue(CanonicalRequestedReasoningEffort([]byte(`{"generationConfig":{"thinking_config":{"thinkingLevel":"medium"}}}`))))
	})
	t.Run("real-name", func(t *testing.T) {
		const model = "gpt-5.1-codex-max"
		require.Nil(t, CanonicalRequestedReasoningEffort(nil, model))
		require.Nil(t, extractOpenAIReasoningEffortFromBody([]byte("{}"), model))
		require.Equal(t, "gpt-5.3-codex", normalizeCodexModel(model))
	})
	t.Run("minimal", func(t *testing.T) { require.False(t, openAIResponsesReplacesMinimalWithNone(nil, "gpt-6-astra")) })
}

func TestR1OpenAIWire(t *testing.T) {
	for _, route := range []string{"responses", "chat", "api", "raw", "fallback", "messages"} {
		for _, tc := range []struct{ model, raw, want string }{
			{"gpt-5.4", "max", "xhigh"}, {"gpt-6-astra", "max", "max"}, {"gpt-5.4-max", "", "xhigh"}, {"gpt-6-astra-max", "", "max"}, {"gpt-6-astra-xhigh", "", "xhigh"}, {"gpt-6-astra-max", "medium", "medium"}, {"gpt-5.4", "minimal", "none"},
		} {
			oauth := route == "responses" || route == "chat"
			if !oauth && tc.model != NormalizeOpenAICompatRequestedModel(tc.model) {
				continue
			}
			t.Run(route+"/"+tc.model+"/"+tc.raw, func(t *testing.T) {
				base := NormalizeOpenAICompatRequestedModel(tc.model)
				account := rawGPT56ResponsesAPIKeyAccount(tc.model, tc.model)
				if oauth {
					account = rawGPT56ResponsesOAuthAccount(tc.model, tc.model)
				}
				fields := ""
				if tc.raw != "" {
					fields = fmt.Sprintf(`,"reasoning":{"effort":%q}`, tc.raw)
				}
				body := []byte(fmt.Sprintf(`{"model":%q,"instructions":"hello","input":[{"role":"user","content":"hi"}]%s}`, tc.model, fields))
				if route == "chat" || route == "raw" || route == "messages" {
					if tc.raw != "" {
						fields = fmt.Sprintf(`,"reasoning_effort":%q`, tc.raw)
					}
					if route == "messages" {
						fields = fmt.Sprintf(`,"output_config":{"effort":%q}`, tc.raw)
					}
					body = []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}]%s}`, tc.model, fields))
				}
				upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_wire", base)}
				svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
				path := "reasoning.effort"
				if route == "raw" || route == "fallback" || route == "messages" {
					path = "reasoning_effort"
					upstream.resp = chatObservationResponse(t, false, base, false, false, false)
					account = forceChatMessagesFallbackAccount()
				}
				if !oauth {
					delete(account.Credentials, "base_url")
				}
				c := adaptiveProtocolTestContext("/v1/"+route, body)
				ctx := context.Background()
				requested := CanonicalRequestedReasoningEffort(body, tc.model)
				require.NotNil(t, requested)
				if tc.raw != "" {
					require.Equal(t, tc.raw, *requested)
				} else {
					require.Equal(t, canonicalReasoningEffortFromModelSuffix(tc.model), *requested)
				}
				var result *OpenAIForwardResult
				var err error
				switch route {
				case "chat":
					result, err = svc.ForwardAsChatCompletions(ctx, c, account, body, "", "")
				case "raw":
					result, err = svc.forwardAsRawChatCompletions(ctx, c, account, body, "")
				case "fallback":
					result, err = svc.forwardResponsesViaRawChatCompletions(ctx, c, account, body, time.Now())
				case "messages":
					result, err = svc.ForwardAsAnthropic(ctx, c, account, body, "", "")
				default:
					result, err = svc.Forward(ctx, c, account, body)
				}
				require.NoError(t, err)
				require.Equal(t, tc.want, gjson.GetBytes(upstream.lastBody, path).String())
				require.Equal(t, tc.want, optionalStringValue(result.ReasoningEffort))
				if oauth {
					require.Equal(t, base, gjson.GetBytes(upstream.lastBody, "model").String())
					result.RequestedReasoningEffort = requested
					repo := &openAIRecordUsageLogRepoStub{inserted: true}
					billing := newOpenAIRecordUsageServiceForTest(repo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
					billing.resolver = NewModelPricingResolver(nil, billing.billingService)
					group := &Group{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true, RateMultiplier: 1, ModelPricing: []ChannelModelPricing{{Models: []string{base, tc.model}, BillingMode: BillingModeToken, InputPrice: testPtrFloat64(1e-6), OutputPrice: testPtrFloat64(1e-6)}}}
					require.NoError(t, billing.RecordUsage(ctx, &OpenAIRecordUsageInput{Result: result, APIKey: &APIKey{ID: 10, GroupID: &group.ID, Group: group}, User: &User{ID: 20}, Account: account}))
					require.NotNil(t, repo.lastLog)
					require.Equal(t, tc.want, optionalStringValue(repo.lastLog.ReasoningEffort))
					require.Equal(t, requested, repo.lastLog.RequestedReasoningEffort)
				}
			})
		}
	}
}

func TestR1WSHTTP(t *testing.T) {
	for _, tc := range []struct{ model, raw, want string }{{"gpt-5.4", "max", "xhigh"}, {"gpt-5.4", "minimal", "none"}, {"gpt-6.1-sol", "minimal", ""}, {"gpt-6.3-astra", "none", ""}} {
		t.Run(tc.model+tc.raw, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"type":"response.create","model":%q,"reasoning":{"effort":%q}}`, tc.model, tc.raw))
			out, err := prepareOpenAIWSHTTPBridgeBody(rawGPT56ResponsesOAuthAccount(tc.model, tc.model), body)
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, gjson.GetBytes(out, "reasoning.effort").String())
		})
	}
}

func TestR1NativeAnthropicWire(t *testing.T) {
	for _, route := range []string{"responses", "chat/completions", "messages"} {
		t.Run(route, func(t *testing.T) {
			account := nativeAnthropicTestAccount()
			account.Credentials["base_url"] = "http://anthropic.example"
			body := []byte(`{"model":"k3","input":"hi","reasoning":{"effort":"none"}}`)
			if route == "chat/completions" {
				body = []byte(`{"model":"k3","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"none"}`)
			}
			if route == "messages" {
				body = []byte(`{"model":"k3","messages":[{"role":"user","content":"hi"}],"thinking":{"type":"disabled"}}`)
			}
			upstream := &httpUpstreamRecorder{resp: nativeAnthropicStreamResponse()}
			if route == "messages" {
				upstream.resp = nativeAnthropicBufferedResponse()
			}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			c := adaptiveProtocolTestContext("/v1/"+route, body)
			var result *OpenAIForwardResult
			var err error
			switch route {
			case "responses":
				result, err = svc.Forward(context.Background(), c, account, body)
			case "chat/completions":
				result, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
			default:
				result, err = svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
			}
			require.NoError(t, err)
			require.Equal(t, "disabled", gjson.GetBytes(upstream.lastBody, "thinking.type").String())
			require.Equal(t, "none", optionalStringValue(result.ReasoningEffort))
		})
	}
}

func TestR1WSMultiTurn(t *testing.T) {
	checkWSInheritedEffort(t, nil, "xhigh")
}

func TestR2WSInheritedEffort(t *testing.T) {
	for _, tc := range []struct{ kind, model string }{{"exact", "gpt-5.4-max"}, {"prefix", "gpt-5.4-"}, {"suffix", "-max"}} {
		t.Run(tc.kind, func(t *testing.T) {
			checkWSInheritedEffort(t, []ReasoningEffortMapping{{Model: tc.model, MatchType: tc.kind, From: "max", To: "medium"}, {From: "medium", To: "low"}}, "medium")
		})
	}
}

func checkWSInheritedEffort(t *testing.T, mappings []ReasoningEffortMapping, want string) {
	t.Helper()
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			cfg := passthroughLifecycleConfig()
			cfg.Gateway.OpenAIWS.OAuthEnabled = true
			cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 4
			cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
			cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
			cfg.Gateway.OpenAIWS.QueueLimitPerConn = 8
			account := passthroughLifecycleAccount()
			account.Type = AccountTypeOAuth
			account.Credentials = map[string]any{"access_token": "test"}
			account.Extra = map[string]any{"openai_oauth_responses_websockets_v2_mode": mode}
			u := newStagedPassthroughConn()
			svc := newPassthroughLifecycleService(cfg, u)
			capConn := &openAIWSCaptureConn{}
			completed := func(i int) string {
				return fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_r1_%d","model":"gpt-5.4","usage":{"input_tokens":1,"output_tokens":1}}}`, i)
			}
			if mode == OpenAIWSIngressModeCtxPool {
				capConn.events = [][]byte{[]byte(completed(1)), []byte(completed(2))}
				svc.openaiWSPool = newOpenAIWSConnPool(cfg)
				svc.openaiWSPool.setClientDialerForTest(&openAIWSCaptureDialer{conn: capConn})
			}
			results := make(chan *OpenAIForwardResult, 4)
			server, errs := startPassthroughHookRecordingServer(t, ctx, svc, account, &OpenAIWSIngressHooks{ReasoningEffortMappings: mappings, AfterTurn: func(_ int, r *OpenAIForwardResult, _ error) { results <- r }})
			defer server.Close()
			conn := dialPassthroughLifecycleClientWithPayload(t, server, `{"type":"response.create","model":"gpt-5.4-max","input":"hi"}`)
			defer func() { _ = conn.CloseNow() }()
			for i := 1; i <= 2; i++ {
				if i == 2 {
					require.NoError(t, conn.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","previous_response_id":"resp_r1_1","input":"hi again"}`)))
				}
				var wire string
				if mode == OpenAIWSIngressModePassthrough {
					wire = string(requirePassthroughUpstreamWrite(t, u, 3*time.Second))
					u.Send(completed(i))
				}
				_, err := readPassthroughLifecycleFrame(t, conn, 3*time.Second)
				require.NoError(t, err)
				select {
				case res := <-results:
					require.NotNil(t, res)
					require.Equal(t, "max", optionalStringValue(res.RequestedReasoningEffort))
					require.Equal(t, want, optionalStringValue(res.ReasoningEffort))
				case err := <-errs:
					t.Fatalf("server ended: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if mode == OpenAIWSIngressModeCtxPool {
					capConn.mu.Lock()
					wire = requestToJSONString(capConn.writes[i-1])
					capConn.mu.Unlock()
				}
				if i == 1 || mode == OpenAIWSIngressModeCtxPool {
					require.Equal(t, "gpt-5.4", gjson.Get(wire, "model").String())
				}
				require.Equal(t, want, gjson.Get(wire, "reasoning.effort").String())
			}
		})
	}
}

func TestR1NativeClaudeGroup(t *testing.T) {
	for _, tc := range []struct{ raw, cap, mode, want string }{{"max", "xhigh", "downgrade", "high"}, {"ultra", "medium", "deny", ""}, {"xhigh", "", "", "max"}, {"none", "", "", "none"}} {
		t.Run(tc.raw+tc.mode, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":"claude-opus-4-6","max_tokens":128,"messages":[{"role":"user","content":"hi"}],"output_config":{"effort":%q}}`, tc.raw))
			ctx := WithOpenAIReasoningEffortPolicyForMessages(context.Background(), body, tc.cap, nil, tc.mode)
			c := adaptiveProtocolTestContext("/v1/messages", body)
			u := &httpUpstreamRecorder{resp: nativeAnthropicBufferedResponse()}
			s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: u}
			a := nativeAnthropicTestAccount()
			a.Credentials["base_url"] = "http://anthropic.example"
			r, err := s.ForwardAsAnthropic(ctx, c, a, body, "", "")
			if tc.want == "" {
				require.True(t, IsReasoningEffortPolicyDenied(err))
				require.Equal(t, 403, c.Writer.Status())
				require.Empty(t, u.requests)
				return
			}
			require.NoError(t, err)
			require.Equal(t, &tc.want, r.ReasoningEffort)
			if tc.want == "none" {
				require.Equal(t, "disabled", gjson.GetBytes(u.lastBody, "thinking.type").String())
			} else {
				require.Equal(t, tc.want, gjson.GetBytes(u.lastBody, "output_config.effort").String())
			}
		})
	}
}

func TestR1SuffixPolicyAndUpdate(t *testing.T) {
	const model = "gpt-6-astra-max"
	account := rawGPT56ResponsesOAuthAccount(model, model)
	body := []byte(`{"model":"gpt-6-astra-max","input":"hi"}`)
	_, _, err := ApplyOpenAIReasoningEffortPolicy(body, "medium", nil, "deny")
	require.True(t, IsReasoningEffortPolicyDenied(err))
	capped, changed, err := ApplyOpenAIReasoningEffortPolicy(body, "medium", nil, "downgrade")
	require.NoError(t, err)
	require.True(t, changed)
	out, err := injectCodexSuffixEffort(capped, account, model)
	require.NoError(t, err)
	require.Equal(t, "medium", gjson.GetBytes(out, "reasoning.effort").String())
	body = []byte(`{"model":"gpt-6-astra-max","input":[{"type":"configuration_update","reasoning":{"effort":"low"}},{"type":"configuration_update","reasoning":{"effort":"unknown"}}]}`)
	out, err = injectCodexSuffixEffort(body, account, model)
	require.NoError(t, err)
	require.Equal(t, body, out)
	require.Equal(t, "low", optionalStringValue(CanonicalRequestedReasoningEffort(body)))
	legacy := []byte(`{"reasoning":{"effort":"max"},"reasoning_effort":"max","input":[{"type":"configuration_update","reasoning":{"effort":"max"}},{"type":"configuration_update","reasoning":{"effort":"max"}}]}`)
	out, err = normalizeOpenAIWireEffort(legacy, account, "gpt-5.4")
	require.NoError(t, err)
	for _, path := range []string{"reasoning.effort", "reasoning_effort", "input.1.reasoning.effort"} {
		require.Equal(t, "xhigh", gjson.GetBytes(out, path).String())
	}
	require.Equal(t, "max", gjson.GetBytes(out, "input.0.reasoning.effort").String())
}

func TestR1WSInvalidTurn(t *testing.T) {
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			account := passthroughLifecycleAccount()
			account.Extra["openai_apikey_responses_websockets_v2_mode"] = mode
			u := newStagedPassthroughConn()
			svc := newPassthroughLifecycleService(passthroughLifecycleConfig(), u)
			server, errs := startPassthroughHookRecordingServer(t, ctx, svc, account, nil)
			defer server.Close()
			conn := dialPassthroughLifecycleClientWithPayload(t, server, `{"type":"response.create","model":"gpt-6.2-astra","input":[{"type":"configuration_update","reasoning":{"effort":"minimal"}}]}`)
			defer func() { _ = conn.CloseNow() }()
			select {
			case err := <-errs:
				var ce *OpenAIWSClientCloseError
				require.ErrorAs(t, err, &ce)
				require.Equal(t, coderws.StatusPolicyViolation, ce.StatusCode())
				require.Contains(t, ce.Reason(), "does not support reasoning effort")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestR2MessagesSuffixPolicy(t *testing.T) {
	const suffix = "gpt-6-astra-max"
	for _, tc := range []struct{ mode, cap, mapped, want string }{
		{"downgrade", "medium", "", "medium"}, {"deny", "medium", "", ""}, {"downgrade", "", "low", "low"}, {"deny", "", "deny", ""},
	} {
		t.Run(tc.mode+"/"+tc.mapped, func(t *testing.T) {
			body := []byte(`{"model":"gpt-6-astra-max","max_tokens":256,"messages":[{"role":"user","content":"hi"}]}`)
			c := adaptiveProtocolTestContext("/v1/messages", body)
			u := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_r2", "gpt-6-astra")}
			s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: u}
			var mappings []ReasoningEffortMapping
			if tc.mapped != "" {
				mappings = []ReasoningEffortMapping{{From: "max", To: tc.mapped}}
			}
			ctx := WithOpenAIReasoningEffortPolicyForMessages(context.Background(), body, tc.cap, mappings, tc.mode)
			r, err := s.ForwardAsAnthropic(ctx, c, rawGPT56ResponsesOAuthAccount(suffix, suffix), body, "", "")
			if tc.want == "" {
				require.True(t, IsReasoningEffortPolicyDenied(err))
				require.Equal(t, http.StatusForbidden, c.Writer.Status())
				require.Empty(t, u.requests)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, gjson.GetBytes(u.lastBody, "reasoning.effort").String())
			require.Equal(t, tc.want, optionalStringValue(r.ReasoningEffort))
		})
	}
	for _, model := range []string{"gpt-5.1-codex-max", "gpt-6-astra"} {
		ctx := WithOpenAIReasoningEffortPolicyForMessages(context.Background(), []byte(fmt.Sprintf(`{"model":%q}`, model)), "low", nil, "deny")
		_, changed, err := ApplyOpenAIReasoningEffortPolicyFromContext(ctx, []byte(`{"reasoning":{"effort":"medium"}}`))
		require.NoError(t, err)
		require.False(t, changed)
	}
}

func TestR2VideoSuffix(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	for _, tc := range []struct{ model, base, extra, update, want string }{
		{"gpt-5.4-max", "gpt-5.4", "", "", "xhigh"},
		{"gpt-5.4-max", "gpt-5.4", `,"reasoning":{"effort":"medium"}`, "", "medium"},
		{"gpt-5.4-max", "gpt-5.4", "", `,{"type":"configuration_update","reasoning":{"effort":"low"}}`, "low"},
		{"gpt-6.1-sol-minimal", "gpt-6.1-sol", "", "", ""},
		{"gpt-6.2-astra-none", "gpt-6.2-astra", "", "", ""},
	} {
		t.Run(tc.model+"/"+tc.want, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":%q,"instructions":"test","input":[{"role":"user","content":"hi"}%s]%s}`, tc.model, tc.update, tc.extra))
			wire, _, _, actual, err := svc.prepareOpenAIVideoTurnPayload(context.Background(), adaptiveProtocolTestContext("/v1/responses", body), rawGPT56ResponsesOAuthAccount(tc.model, tc.model), body, tc.model, tc.model, tc.base, false)
			if tc.want == "" {
				require.ErrorContains(t, err, "does not support reasoning effort")
				require.Nil(t, wire)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.base, gjson.GetBytes(wire, "model").String())
			if tc.update == "" {
				require.Equal(t, tc.want, gjson.GetBytes(wire, "reasoning.effort").String())
			} else {
				require.False(t, gjson.GetBytes(wire, "reasoning.effort").Exists())
				require.Equal(t, tc.want, gjson.GetBytes(wire, "input.1.reasoning.effort").String())
			}
			require.Equal(t, tc.want, optionalStringValue(actual))
		})
	}
}

func TestR2AdaptiveChatActiveUpdate(t *testing.T) {
	body := []byte(`{"model":"glm-5.4","reasoning":{"effort":"high"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"low"}}]}`)
	u := &httpUpstreamRecorder{resp: chatObservationResponse(t, false, "glm-5.4", false, false, false)}
	s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: u}
	account := adaptiveProtocolTestAccount(PlatformZhipu, map[string]any{APIProtocolChatCompletions: "http://chat.example", APIProtocolAnthropic: "http://anthropic.example"})
	t.Run("conversion", func(t *testing.T) {
		wire, err := s.convertResponsesShapedChatBody(body)
		require.NoError(t, err)
		require.Equal(t, "low", gjson.GetBytes(wire, "reasoning_effort").String())
	})
	t.Run("forward", func(t *testing.T) {
		r, err := s.ForwardAsChatCompletions(context.Background(), adaptiveProtocolTestContext("/v1/chat/completions", body), account, body, "", "")
		require.NoError(t, err)
		require.Equal(t, "low", optionalStringValue(CanonicalRequestedReasoningEffort(body)))
		require.Equal(t, "low", gjson.GetBytes(u.lastBody, "reasoning_effort").String())
		require.Equal(t, "low", optionalStringValue(r.ReasoningEffort))
	})
}

func TestR2GrokTurnEffort(t *testing.T) {
	for _, tc := range []struct{ model, raw, want string }{
		{"grok-4.6", "max", "xhigh"}, {"grok-4.6", "ultra", "xhigh"}, {"grok-4.7", "x_high", "xhigh"}, {"grok-4.5", "max", "high"}, {"grok-4.6", "minimal", "low"}, {"grok-composer-2.5-fast", "max", ""},
	} {
		body := []byte(fmt.Sprintf(`{"model":%q,"reasoning":{"effort":"high"},"input":[{"role":"user","content":"hi"},{"type":"configuration_update","reasoning":{"effort":"ultra","summary":"auto"}},{"type":"configuration_update","reasoning":{"effort":%q}}]}`, tc.model, tc.raw))
		t.Run(tc.model+"/"+tc.raw+"/native", func(t *testing.T) {
			wire, _, err := patchGrokResponsesBodyWithClientTools(body, tc.model)
			require.NoError(t, err)
			require.Equal(t, tc.want, gjson.GetBytes(wire, "input.2.reasoning.effort").String())
			require.Equal(t, tc.want, gjson.GetBytes(wire, "reasoning.effort").String())
			require.Equal(t, tc.want, optionalStringValue(extractOpenAIReasoningEffortFromBody(wire, tc.model)))
			earlier := "xhigh"
			if tc.model == "grok-4.5" {
				earlier = "high"
			} else if tc.want == "" {
				earlier = ""
			}
			require.Equal(t, earlier, gjson.GetBytes(wire, "input.1.reasoning.effort").String())
			require.Equal(t, "auto", gjson.GetBytes(wire, "input.1.reasoning.summary").String())
			require.Equal(t, "ultra", gjson.GetBytes(body, "input.1.reasoning.effort").String())
		})
		t.Run(tc.model+"/"+tc.raw+"/fallback", func(t *testing.T) {
			wire, err := marshalChatFallbackRequest(&apicompat.ChatCompletionsRequest{Model: tc.model, ReasoningEffort: "medium"}, &Account{Platform: PlatformGrok}, body)
			require.NoError(t, err)
			require.Equal(t, tc.want, gjson.GetBytes(wire, "reasoning_effort").String())
			require.Equal(t, tc.want, optionalStringValue(extractOpenAIReasoningEffortFromBody(wire, tc.model)))
		})
	}
}

func TestR2DualChatRequestedEffort(t *testing.T) {
	for _, raw := range []string{`{"reasoning_effort":"medium","reasoning":{"effort":"high"}}`, `{"model":"gpt-5.4","reasoning":{"effort":"high"},"messages":[],"reasoning_effort":"medium"}`, `{"reasoning_effort":"","reasoning":{"effort":"medium"}}`} {
		require.Equal(t, "medium", optionalStringValue(CanonicalRequestedReasoningEffort([]byte(raw))))
		require.Equal(t, "medium", optionalStringValue(extractOpenAIReasoningEffortFromBody([]byte(raw), "gpt-5.4")))
	}
}

func TestR2CodexMaxName(t *testing.T) {
	const model = "gpt-5.1-codex-max"
	require.Nil(t, CanonicalRequestedReasoningEffort(nil, model))
	require.Nil(t, extractOpenAIReasoningEffortFromBody([]byte("{}"), model))
	req, err := apicompat.AnthropicToResponses(&apicompat.AnthropicRequest{Model: model, OutputConfig: &apicompat.AnthropicOutputConfig{Effort: "max"}})
	require.NoError(t, err)
	require.Equal(t, "xhigh", req.Reasoning.Effort)
	wire, err := normalizeOpenAIWireEffort([]byte(`{"model":"gpt-5.1-codex-max","reasoning":{"effort":"max"}}`), nil, model)
	require.NoError(t, err)
	require.Equal(t, req.Reasoning.Effort, gjson.GetBytes(wire, "reasoning.effort").String())
	require.Equal(t, "xhigh", optionalStringValue(extractOpenAIReasoningEffortFromBody(wire, model)))
}

func TestR2MessagesSuffixScopedDeny(t *testing.T) {
	for _, model := range []string{"gpt-6-astra-max", "gpt-5.4-max"} {
		t.Run(model, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, model))
			ctx := WithOpenAIReasoningEffortPolicyForMessages(context.Background(), body, "", []ReasoningEffortMapping{{From: "max", To: "deny", Model: model, MatchType: "exact"}}, "")
			c := adaptiveProtocolTestContext("/v1/messages", body)
			u := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_r2", NormalizeOpenAICompatRequestedModel(model))}
			s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: u}
			_, err := s.ForwardAsAnthropic(ctx, c, rawGPT56ResponsesOAuthAccount(model, model), body, "", "")
			require.True(t, IsReasoningEffortPolicyDenied(err))
			require.Equal(t, http.StatusForbidden, c.Writer.Status())
			require.Empty(t, u.requests)
		})
	}
}

func TestR3MessagesOriginalEffortPolicy(t *testing.T) {
	for _, route := range []string{"responses", "chat"} {
		for _, model := range []string{"gpt-6-astra-max", "gpt-5.4-max", "gpt-5.4"} {
			for _, explicit := range []string{"", "max", "medium"} {
				for _, policy := range []string{"exact-deny", "exact-downgrade", "ceiling-deny", "ceiling-downgrade", "unrestricted"} {
					t.Run(fmt.Sprintf("%s/%s/explicit=%s/%s", route, model, explicit, policy), func(t *testing.T) {
						fields := ""
						if explicit != "" {
							fields = fmt.Sprintf(`,"output_config":{"effort":%q}`, explicit)
						}
						body := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":256,"messages":[{"role":"user","content":"hi"}]%s}`, model, fields))
						source := explicit
						if source == "" && model != "gpt-5.4" {
							source = "max"
						}
						require.Equal(t, source, optionalStringValue(CanonicalRequestedReasoningEffort(body)))
						base := NormalizeOpenAICompatRequestedModel(model)
						account := rawGPT56ResponsesOAuthAccount(model, model)
						u := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_r3", base)}
						path := "reasoning.effort"
						endpoint := "/responses"
						if route == "chat" {
							account = forceChatMessagesFallbackAccount()
							u.resp = chatObservationResponse(t, false, base, false, false, false)
							path = "reasoning_effort"
							endpoint = "/chat/completions"
						}
						mappings := []ReasoningEffortMapping{}
						cap, mode := "", ""
						switch policy {
						case "exact-deny":
							mappings = []ReasoningEffortMapping{{Model: model, MatchType: "exact", From: "max", To: "deny"}}
						case "exact-downgrade":
							mappings = []ReasoningEffortMapping{{Model: model, MatchType: "exact", From: "max", To: "low"}, {From: "low", To: "deny"}}
						case "ceiling-deny":
							cap, mode = "xhigh", "deny"
						case "ceiling-downgrade":
							cap, mode = "medium", "downgrade"
						}
						svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: u}
						c := adaptiveProtocolTestContext("/v1/messages", body)
						ctx := WithOpenAIReasoningEffortPolicyForMessages(context.Background(), body, cap, mappings, mode)
						r, err := svc.ForwardAsAnthropic(ctx, c, account, body, "", "")
						if source == "max" && (policy == "exact-deny" || policy == "ceiling-deny") {
							require.True(t, IsReasoningEffortPolicyDenied(err), "err=%v calls=%d", err, len(u.requests))
							require.Equal(t, http.StatusForbidden, c.Writer.Status())
							require.Empty(t, u.requests)
							require.Nil(t, r)
							return
						}
						want := "medium"
						if source == "max" {
							switch policy {
							case "exact-downgrade":
								want = "low"
							case "unrestricted":
								want = "max"
								if base == "gpt-5.4" {
									want = "xhigh"
								}
							}
						}
						require.NoError(t, err)
						require.Len(t, u.requests, 1)
						require.True(t, strings.HasSuffix(u.lastReq.URL.Path, endpoint), u.lastReq.URL.Path)
						require.Equal(t, base, gjson.GetBytes(u.lastBody, "model").String())
						require.Equal(t, want, gjson.GetBytes(u.lastBody, path).String())
						require.Equal(t, want, optionalStringValue(r.ReasoningEffort))
					})
				}
			}
		}
	}
}

func TestR3GLMChatSingleEffort(t *testing.T) {
	for _, tc := range []struct{ name, fields, requested, want string }{
		{"flat", `"reasoning_effort":"medium"`, "medium", "high"},
		{"medium-high", `"reasoning_effort":"medium","reasoning":{"effort":"high","summary":"auto"}`, "medium", "high"},
		{"xhigh-low", `"reasoning_effort":"xhigh","reasoning":{"effort":"low","summary":"auto"}`, "xhigh", "max"},
		{"low-xhigh", `"reasoning":{"effort":"xhigh","summary":"auto"},"reasoning_effort":"low"`, "low", "low"},
		{"minimal-high", `"reasoning_effort":"minimal","reasoning":{"effort":"high","summary":"auto"}`, "minimal", "low"},
		{"none-max", `"reasoning_effort":"none","reasoning":{"effort":"max","summary":"auto"}`, "none", "low"},
		{"ultra-low", `"reasoning_effort":"ultra","reasoning":{"effort":"low","summary":"auto"}`, "max", "max"},
		{"empty-flat", `"reasoning_effort":"","reasoning":{"effort":"medium","summary":"auto"}`, "medium", "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"glm-5.4","messages":[{"role":"user","content":"hi"}],` + tc.fields + "}")
			u := &httpUpstreamRecorder{resp: chatObservationResponse(t, false, "glm-5.4", false, false, false)}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: u}
			a := adaptiveProtocolTestAccount(PlatformZhipu, map[string]any{APIProtocolChatCompletions: "http://chat.example", APIProtocolAnthropic: "http://anthropic.example"})
			r, err := svc.ForwardAsChatCompletions(context.Background(), adaptiveProtocolTestContext("/v1/chat/completions", body), a, body, "", "")
			require.NoError(t, err)
			require.Len(t, u.requests, 1)
			require.Equal(t, tc.requested, optionalStringValue(CanonicalRequestedReasoningEffort(body)))
			require.Equal(t, tc.want, gjson.GetBytes(u.lastBody, "reasoning_effort").String())
			if nested := gjson.GetBytes(u.lastBody, "reasoning.effort"); nested.Exists() {
				require.Equal(t, tc.want, nested.String())
			}
			if tc.name != "flat" {
				require.Equal(t, "auto", gjson.GetBytes(u.lastBody, "reasoning.summary").String())
			}
			require.Equal(t, tc.want, optionalStringValue(r.ReasoningEffort))
		})
	}
	t.Run("responses-nested-first", func(t *testing.T) {
		body := []byte(`{"model":"glm-5.4","input":"hi","reasoning_effort":"medium","reasoning":{"effort":"xhigh"}}`)
		out, _ := NormalizeGLMOpenAIReasoningEffort(body, "glm-5.4")
		require.Equal(t, "xhigh", optionalStringValue(CanonicalRequestedReasoningEffort(body)))
		require.Equal(t, "max", gjson.GetBytes(out, "reasoning.effort").String())
	})
}

func TestR3OpenAIWireAliases(t *testing.T) {
	for _, model := range []string{"gpt-6-astra", "gpt-5.4"} {
		for _, raw := range []string{"x_high", "x-high", "extrahigh", "ultra"} {
			for _, auth := range []string{"oauth", "api-key"} {
				t.Run(model+"/"+auth+"/"+raw, func(t *testing.T) {
					account := rawGPT56ResponsesOAuthAccount(model, model)
					if auth == "api-key" {
						account = rawGPT56ResponsesAPIKeyAccount(model, model)
						account.Credentials["base_url"] = "https://api.openai.com/v1"
					}
					requested, want := "xhigh", "xhigh"
					if raw == "ultra" {
						requested = "max"
						if model == "gpt-6-astra" {
							want = "max"
						}
					}
					body := []byte(fmt.Sprintf(`{"model":%q,"input":"hi","instructions":"test","reasoning":{"effort":%q}}`, model, raw))
					require.Equal(t, requested, optionalStringValue(CanonicalRequestedReasoningEffort(body)))
					wire, err := normalizeOpenAIWireEffort(body, account, model)
					require.NoError(t, err)
					require.Equal(t, want, gjson.GetBytes(wire, "reasoning.effort").String())
					require.Equal(t, want, optionalStringValue(extractOpenAIReasoningEffortFromBody(wire, model)))
					u := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_r3", model)}
					svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: u}
					r, err := svc.Forward(context.Background(), adaptiveProtocolTestContext("/v1/responses", body), account, body)
					require.NoError(t, err)
					require.Len(t, u.requests, 1)
					require.Equal(t, want, gjson.GetBytes(u.lastBody, "reasoning.effort").String())
					require.Equal(t, want, optionalStringValue(r.ReasoningEffort))
					updates := []byte(fmt.Sprintf(`{"reasoning_effort":%q,"input":[{"type":"configuration_update","reasoning":{"effort":"x_high"}},{"type":"configuration_update","reasoning":{"effort":%q}}]}`, raw, raw))
					wire, err = normalizeOpenAIWireEffort(updates, account, model)
					require.NoError(t, err)
					require.Equal(t, want, gjson.GetBytes(wire, "reasoning_effort").String())
					require.Equal(t, want, gjson.GetBytes(wire, "input.1.reasoning.effort").String())
					require.Equal(t, "x_high", gjson.GetBytes(wire, "input.0.reasoning.effort").String())
				})
			}
		}
	}
	t.Run("custom-spelling", func(t *testing.T) {
		for _, model := range []string{"gpt-6-astra", "gpt-5.4", "vendor-model"} {
			account := rawGPT56ResponsesAPIKeyAccount(model, model)
			body := []byte(`{"reasoning":{"effort":"Provider_Custom"},"reasoning_effort":"x_high"}`)
			wire, err := normalizeOpenAIWireEffort(body, account, model)
			require.NoError(t, err)
			require.Equal(t, body, wire)
		}
	})
}

func TestR3MessagesDisabledOverridesExplicitMax(t *testing.T) {
	const model = "gpt-6-astra-max"
	body := []byte(`{"model":"gpt-6-astra-max","max_tokens":256,"thinking":{"type":"disabled"},"output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`)
	for _, chat := range []bool{false, true} {
		t.Run(fmt.Sprintf("chat=%t", chat), func(t *testing.T) {
			c := adaptiveProtocolTestContext("/v1/messages", body)
			account := rawGPT56ResponsesOAuthAccount(model, model)
			u := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_r3_disabled", "gpt-6-astra")}
			path := "reasoning.effort"
			if chat {
				account = forceChatMessagesFallbackAccount()
				u.resp = chatObservationResponse(t, false, "gpt-6-astra", false, false, false)
				path = "reasoning_effort"
			}
			svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: u}
			ctx := WithOpenAIReasoningEffortPolicyForMessages(context.Background(), body, "", []ReasoningEffortMapping{
				{Model: model, MatchType: "exact", From: "max", To: "deny"},
				{Model: model, MatchType: "exact", From: "none", To: "low"},
				{From: "low", To: "deny"},
			}, "")
			r, err := svc.ForwardAsAnthropic(ctx, c, account, body, "", "")
			require.NoError(t, err)
			require.Len(t, u.requests, 1)
			require.Equal(t, "low", gjson.GetBytes(u.lastBody, path).Str)
			require.Equal(t, "low", optionalStringValue(r.ReasoningEffort))
		})
	}
}
