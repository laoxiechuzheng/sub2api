//go:build unit

package handler

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func poolOpenAIAccount(id int64, groupID int64, priority int) *service.Account {
	return &service.Account{
		ID: id, Name: fmt.Sprintf("openai-%d", id), Platform: service.PlatformOpenAI,
		Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true,
		Concurrency: 1, Priority: priority,
		AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: groupID}},
		Credentials: map[string]any{
			"api_key":       "openai-key",
			"base_url":      "https://openai.example",
			"model_mapping": map[string]any{"my-model": "gpt-5.4"},
		},
	}
}

// openAIResponsesSSEOKResponse 是最小的 Responses 流式成功响应（openai 平台委派链以流式访问上游）。
func openAIResponsesSSEOKResponse(model string) *http.Response {
	body := "data: " + fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_pool_sse","object":"response","status":"completed","model":%q,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":5,"output_tokens":3}}}`, model) + "\n\n"
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// 跨族账号池（generic handler）选中 openai 账号时同样受分组推理强度上限约束，
// 与纯 OpenAI 族池 / 单目标 openai 同语义。
func TestCompositeCrossFamilyPoolAppliesReasoningEffortCap(t *testing.T) {
	cases := []struct {
		name, path, body, effortPath string
		respond                      func() *http.Response
	}{
		{
			name:       "responses",
			path:       "/v1/responses",
			body:       `{"model":"my-model","stream":false,"input":"hello","reasoning":{"effort":"xhigh"}}`,
			effortPath: "reasoning.effort",
			respond:    func() *http.Response { return openAIResponsesOKResponse("gpt-5.4", 5, 3) },
		},
		{
			name:       "chat_completions",
			path:       "/v1/chat/completions",
			body:       `{"model":"my-model","stream":false,"messages":[{"role":"user","content":"hello"}],"reasoning_effort":"xhigh"}`,
			effortPath: "reasoning_effort",
			respond:    func() *http.Response { return openAIResponsesSSEOKResponse("gpt-5.4") },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newCompositePoolMessagesHarness(t, []*service.Account{poolOpenAIAccount(44101, 41011, 0)})
			h.group.MaxReasoningEffort = "medium"
			h.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response { return tc.respond() }

			c, rec := h.newRequest(t, tc.path, tc.body, service.PlatformAnthropic, service.PlatformOpenAI)
			if tc.path == "/v1/responses" {
				h.handler.Responses(c)
			} else {
				h.handler.ChatCompletions(c)
			}

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			calls := h.openAIUpstream.snapshot()
			require.Len(t, calls, 1)
			effort := gjson.GetBytes(calls[0].Body, "reasoning.effort").String()
			if effort == "" {
				effort = gjson.GetBytes(calls[0].Body, "reasoning_effort").String()
			}
			require.Equal(t, "medium", effort, "upstream body=%s", calls[0].Body)
		})
	}
}

// Messages 入口：委派 OpenAI 网关链时按分组上限压低 output_config.effort。
func TestCompositeCrossFamilyPoolMessagesAppliesReasoningEffortCap(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{poolOpenAIAccount(44201, 41011, 0)})
	h.group.MaxReasoningEffort = "medium"
	h.group.AllowMessagesDispatch = true
	h.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return openAIResponsesSSEOKResponse("gpt-5.4")
	}

	c, rec := h.newRequest(t, "/v1/messages",
		`{"model":"my-model","max_tokens":64,"stream":false,"messages":[{"role":"user","content":"hello"}],"output_config":{"effort":"max"}}`,
		service.PlatformAnthropic, service.PlatformOpenAI)
	h.handler.Messages(c)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	calls := h.openAIUpstream.snapshot()
	require.Len(t, calls, 1)
	require.Equal(t, "medium", gjson.GetBytes(calls[0].Body, "reasoning.effort").String(), "upstream body=%s", calls[0].Body)
}

// 跨族 Messages 池选中 anthropic 账号：准入期有效平台为 composite，组推理强度上限须在
// attempt 级补齐，与单目标 anthropic 同语义。
func TestCompositeCrossFamilyPoolMessagesAppliesReasoningEffortCapToAnthropic(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{poolAnthropicAccount(44202, 41011, 0)})
	h.group.MaxReasoningEffort = "medium"
	h.gwUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return anthropicMessagesOKResponse()
	}

	c, rec := h.newRequest(t, "/v1/messages",
		`{"model":"my-model","max_tokens":64,"stream":false,"messages":[{"role":"user","content":"hello"}],"output_config":{"effort":"max"}}`,
		service.PlatformAnthropic, service.PlatformKimi)
	h.handler.Messages(c)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	calls := h.gwUpstream.snapshot()
	require.Len(t, calls, 1)
	require.Equal(t, "medium", gjson.GetBytes(calls[0].Body, "output_config.effort").String(), "upstream body=%s", calls[0].Body)
}

// 跨族池在 /v1/responses 与 /v1/chat/completions 选中 anthropic 账号时，同样须补齐
// 分组推理强度策略（含 deny 拦截）。
func TestCompositeCrossFamilyPoolTextEndpointsApplyReasoningEffortPolicyToAnthropic(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
	}{
		{
			name: "responses",
			path: "/v1/responses",
			body: `{"model":"my-model","stream":false,"input":"hello","reasoning":{"effort":"high"}}`,
		},
		{
			name: "chat_completions",
			path: "/v1/chat/completions",
			body: `{"model":"my-model","stream":false,"messages":[{"role":"user","content":"hello"}],"reasoning_effort":"high"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCompositePoolMessagesHarness(t, []*service.Account{poolAnthropicAccount(44203, 41011, 0)})
			h.group.MaxReasoningEffort = "low"
			h.group.MaxReasoningEffortOverLimit = "deny"

			c, rec := h.newRequest(t, tc.path, tc.body, service.PlatformAnthropic, service.PlatformOpenAI)
			if tc.path == "/v1/responses" {
				h.handler.Responses(c)
			} else {
				h.handler.ChatCompletions(c)
			}
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			require.Empty(t, h.gwUpstream.snapshot())
		})
	}
}

// 跨族池 /v1/responses 在分组禁用生图时，须拦截显式生图工具请求，不得经委派绕过。
func TestCompositeCrossFamilyPoolResponsesEnforcesGroupImageGenerationGate(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{poolOpenAIAccount(44204, 41011, 0)})
	h.group.AllowImageGeneration = false

	c, rec := h.newRequest(t, "/v1/responses",
		`{"model":"my-model","stream":false,"input":"draw a cat","tools":[{"type":"image_generation"}]}`,
		service.PlatformAnthropic, service.PlatformOpenAI)
	h.handler.Responses(c)

	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), service.ImageGenerationPermissionMessage())
	require.Empty(t, h.openAIUpstream.snapshot())
}

func TestR1ClaudePolicyIntersection(t *testing.T) {
	for _, platform := range []string{service.PlatformComposite, service.PlatformAnthropic} {
		for _, tc := range []struct{ raw, cap, mode, want string }{{"max", "xhigh", "downgrade", "high"}, {"x-high", "xhigh", "downgrade", "high"}, {"ultra", "medium", "deny", ""}, {"ultra", "medium", "downgrade", "medium"}} {
			t.Run(platform+tc.raw+tc.mode, func(t *testing.T) {
				a := poolAnthropicAccount(44202, 41011, 0)
				a.Credentials["model_mapping"] = map[string]any{"my-model": "claude-opus-4-6"}
				h := newCompositePoolMessagesHarness(t, []*service.Account{a})
				h.group.Platform = platform
				h.group.MaxReasoningEffort = tc.cap
				h.group.MaxReasoningEffortOverLimit = tc.mode
				h.gwUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response { return anthropicMessagesOKResponse() }
				var candidates []string
				if platform == service.PlatformComposite {
					candidates = []string{service.PlatformAnthropic, service.PlatformKimi}
				}
				c, rec := h.newRequest(t, "/v1/messages", fmt.Sprintf(`{"model":"my-model","max_tokens":64,"messages":[{"role":"user","content":"hello"}],"output_config":{"effort":%q}}`, tc.raw), candidates...)
				h.handler.Messages(c)
				calls := h.gwUpstream.snapshot()
				if tc.want == "" {
					require.Equal(t, 403, rec.Code)
					require.Empty(t, calls)
					return
				}
				require.Equal(t, 200, rec.Code, rec.Body.String())
				require.Len(t, calls, 1)
				require.Equal(t, tc.want, gjson.GetBytes(calls[0].Body, "output_config.effort").String())
				logs := h.usageRepo.snapshot()
				require.Len(t, logs, 1)
				req := "max"
				if tc.raw == "x-high" {
					req = "xhigh"
				}
				require.Equal(t, &req, logs[0].RequestedReasoningEffort)
				require.Equal(t, &tc.want, logs[0].ReasoningEffort)
			})
		}
	}
}

func TestR1MessagesMixedAndCollectedEffort(t *testing.T) {
	const neon = "gemini-4-neon"
	const sonnet = "claude-sonnet-4-6"
	const hello = `{"role":"user","content":"hello"}`
	for _, tc := range []struct{ name, group, model, wire, raw, actual, retry string }{
		{"mixed", service.PlatformGemini, neon, neon + "-medium", "medium", "medium", ""},
		{"tiered", service.PlatformGemini, neon, neon + "-tiered", "max", "", ""},
		{"budget_only", service.PlatformGemini, "gemini-2.5-pro", "gemini-2.5-pro", "max", "", ""},
		{"missing_signature", service.PlatformAnthropic, sonnet, sonnet, "max", "", ""},
		{"signature_retry", service.PlatformAnthropic, sonnet, sonnet, "max", "", "Corrupted thought signature."},
		{"budget_retry", service.PlatformAnthropic, sonnet, sonnet, "max", "", "thinking.budget_tokens must be >= 1024"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapping := map[string]any{tc.model: tc.wire}
			if tc.name == "mixed" {
				mapping = map[string]any{neon: neon, neon + "-medium": neon + "-medium", neon + "-high": neon + "-high"}
			}
			a := poolAnthropicAccount(44119, 41011, 0)
			a.Platform = service.PlatformAntigravity
			a.Type = service.AccountTypeOAuth
			a.Extra = map[string]any{"mixed_scheduling": true}
			a.Credentials = map[string]any{"project_id": "project-test", "access_token": "test", "model_mapping": mapping}
			if tc.name == "budget_only" {
				a.Platform = service.PlatformGemini
				a.Type = service.AccountTypeAPIKey
				a.Credentials = map[string]any{"api_key": "test", "model_mapping": mapping}
			}
			h := newCompositePoolMessagesHarness(t, []*service.Account{a})
			h.group.Platform = tc.group
			h.handler.antigravityGatewayService = service.NewAntigravityGatewayService(nil, nil, nil, service.NewAntigravityTokenProvider(nil, nil, nil), nil, h.gwUpstream, service.NewSettingService(&ingressRejectSettingRepo{}, h.handler.cfg), nil)
			h.handler.geminiCompatService = service.NewGeminiMessagesCompatService(nil, nil, nil, nil, nil, nil, h.gwUpstream, h.handler.antigravityGatewayService, h.handler.cfg)
			h.gwUpstream.respond = func(_ compositePoolUpstreamCall, i int) *http.Response {
				code, ct, data := 200, "application/json", `{"responseId":"resp_test","candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":3}}`
				if i == 0 && tc.retry != "" {
					code = 400
					data = fmt.Sprintf(`{"error":{"message":%q}}`, tc.retry)
				} else if a.Platform == service.PlatformAntigravity {
					ct = "text/event-stream"
					data = `data: {"response":` + data + "}\n\n"
				}
				return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{ct}}, Body: io.NopCloser(strings.NewReader(data))}
			}
			msgs := hello
			if tc.name == "missing_signature" {
				msgs = hello + `,{"role":"assistant","content":[{"type":"thinking","thinking":"old"},{"type":"text","text":"old reply"}]},` + hello
			}
			body := fmt.Sprintf(`{"model":%q,"max_tokens":64000,"messages":[%s],"thinking":{"type":"enabled","budget_tokens":4096},"output_config":{"effort":%q}}`, tc.model, msgs, tc.raw)
			c, rec := h.newRequest(t, "/v1/messages", body)
			h.handler.Messages(c)
			require.Equal(t, 200, rec.Code, rec.Body.String())
			require.Equal(t, "message", gjson.Get(rec.Body.String(), "type").String())
			calls := h.gwUpstream.snapshot()
			n := 1
			if tc.retry != "" {
				n = 2
			}
			require.Len(t, calls, n)
			wire := gjson.ParseBytes(calls[n-1].Body)
			if a.Platform == service.PlatformAntigravity {
				require.Equal(t, tc.wire, wire.Get("model").String())
				require.True(t, wire.Get("request.contents").IsArray())
				require.False(t, wire.Get("request.messages").Exists())
				if tc.name == "missing_signature" || tc.name == "signature_retry" {
					require.False(t, wire.Get("request.generationConfig.thinkingConfig").Exists())
				}
				if tc.name == "budget_retry" {
					require.EqualValues(t, service.BudgetRectifyBudgetTokens, wire.Get("request.generationConfig.thinkingConfig.thinkingBudget").Int())
				}
			} else {
				require.Positive(t, wire.Get("generationConfig.thinkingConfig.thinkingBudget").Int())
			}
			logs := h.usageRepo.snapshot()
			require.Len(t, logs, 1)
			require.Equal(t, &tc.raw, logs[0].RequestedReasoningEffort)
			if tc.actual == "" {
				require.Nil(t, logs[0].ReasoningEffort)
			} else {
				require.Equal(t, &tc.actual, logs[0].ReasoningEffort)
			}
		})
	}
}
