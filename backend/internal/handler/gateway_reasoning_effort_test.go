//go:build unit

package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestMessagesReasoningEffortUsageBeforePolicy(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{poolAnthropicAccount(44202, 41011, 0)})
	h.group.MaxReasoningEffort = "medium"
	h.gwUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response { return anthropicMessagesOKResponse() }
	c, rec := h.newRequest(t, "/v1/messages",
		`{"model":"my-model","max_tokens":64,"messages":[{"role":"user","content":"hello"}],"output_config":{"effort":"max"}}`,
		service.PlatformAnthropic, service.PlatformKimi)
	h.handler.Messages(c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	calls := h.gwUpstream.snapshot()
	require.Len(t, calls, 1)
	require.Equal(t, "medium", gjson.GetBytes(calls[0].Body, "output_config.effort").String())
	logs := h.usageRepo.snapshot()
	require.Len(t, logs, 1)
	require.NotNil(t, logs[0].RequestedReasoningEffort)
	require.Equal(t, "max", *logs[0].RequestedReasoningEffort)
	require.NotNil(t, logs[0].ReasoningEffort)
	require.Equal(t, "medium", *logs[0].ReasoningEffort)
}

func TestGatewayRequestedReasoningEffortBinding(t *testing.T) {
	for _, tc := range []struct{ body, model, want string }{
		{`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"MAX"}}}`, "gemini-4-neon", "max"},
		{`{"generation_config":{"thinking_config":{"thinking_level":"medium"}}}`, "gemini-4-neon", "medium"},
		{`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"minimal"}}}`, "gemini-4-helium", "minimal"},
		{`{"output_config":{"effort":"none"},"generationConfig":{"thinkingConfig":{"thinkingLevel":"high"}}}`, "claude-sonnet-5", "none"},
		{`{}`, "gpt-6-astra-none", "none"},
		{`{}`, "gpt-6-astra-max", "max"},
		{`{}`, "alias", "low"},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		bindRequestedReasoningEffort(c, []byte(tc.body), tc.model)
		actual := "low"
		result := &service.ForwardResult{ReasoningEffort: &actual}
		stampMessagesRequestedEffort(c, result, actual)
		require.NotNil(t, result.RequestedReasoningEffort)
		require.Equal(t, tc.want, *result.RequestedReasoningEffort)
		require.Equal(t, "low", *result.ReasoningEffort)
	}
}

func TestOpenAIResponsesMinimalUsage(t *testing.T) {
	for _, tc := range []struct{ model, want string }{{"gpt-5-mini", "minimal"}, {"o4-mini", "minimal"}, {"openrouter/auto", "minimal"}, {"gpt-5.4", "none"}} {
		t.Run(tc.model, func(t *testing.T) {
			wire, usage := captureResponsesEffortUsage(t, tc.model, `{"model":"`+tc.model+`","input":"hello","reasoning":{"effort":"minimal"}}`, "")
			require.Equal(t, tc.want, gjson.GetBytes(wire, "reasoning.effort").String())
			require.NotNil(t, usage.RequestedReasoningEffort)
			require.Equal(t, "minimal", *usage.RequestedReasoningEffort)
			require.NotNil(t, usage.ReasoningEffort)
			require.Equal(t, tc.want, *usage.ReasoningEffort)
		})
	}
}

func TestEffortWireGeminiNativeUsage(t *testing.T) {
	for _, field := range []string{
		`"generationConfig":{"thinkingConfig":{"thinkingLevel":"MEDIUM"}}`,
		`"generation_config":{"thinking_config":{"thinking_level":"medium"}}`,
	} {
		upstream := &boundRetryUpstream{}
		env := newBoundRetryEnv(t, upstream)
		body := `{"cachedContent":"cachedContents/abc","contents":[{"role":"user","parts":[{"text":"hi"}]}],` + field + `}`
		rec := env.serve(http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", body,
			gin.Params{{Key: "modelAction", Value: "/gemini-2.5-pro:generateContent"}}, func(c *gin.Context) {
				env.h.GeminiV1BetaModels(c)
				requested := service.RequestedReasoningEffortFromContext(c.Request.Context())
				require.NotNil(t, requested)
				require.Equal(t, "medium", *requested)
			})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Len(t, upstream.requestBodies(), 1)
		env.waitForUsage(t, 1)
		log := env.usage.first()
		require.NotNil(t, log.RequestedReasoningEffort)
		require.Equal(t, "medium", *log.RequestedReasoningEffort)
		require.NotNil(t, log.ReasoningEffort)
		require.Equal(t, "medium", *log.ReasoningEffort)
	}
}

func TestR1ResponsesUsageMatchesWire(t *testing.T) {
	for _, tc := range []struct{ model, want string }{{"gpt-5.4", "xhigh"}, {"gpt-6-astra", "max"}} {
		wire, usage := captureResponsesEffortUsage(t, tc.model, `{"model":"`+tc.model+`","input":"hello","reasoning":{"effort":"max"}}`, "")
		require.Equal(t, tc.want, gjson.GetBytes(wire, "reasoning.effort").String())
		require.Equal(t, &tc.want, usage.ReasoningEffort)
		require.NotNil(t, usage.RequestedReasoningEffort)
		require.Equal(t, "max", *usage.RequestedReasoningEffort)
	}
}

func TestR2ChatRequestedEffortPriority(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],"reasoning":{"effort":"high"},"reasoning_effort":"medium"}`, "medium"},
		{`{"model":"gpt-5.4","reasoning_effort":"medium","reasoning":{"effort":"high"},"input":"hi"}`, "high"},
		{`{"model":"gpt-5.4","messages":[],"reasoning_effort":"","reasoning":{"effort":"high"}}`, "high"},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		key := &service.APIKey{Group: &service.Group{Platform: service.PlatformOpenAI, MaxReasoningEffort: "low"}}
		_, _, err := applyOpenAIReasoningEffortPolicyForRequest(c, key, []byte(tc.body))
		require.NoError(t, err)
		require.Equal(t, &tc.want, service.RequestedReasoningEffortFromContext(c.Request.Context()))
	}
}
