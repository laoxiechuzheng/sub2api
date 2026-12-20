//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGatewayForwardNativeClaudeEffort(t *testing.T) {
	for _, tc := range []struct{ route, model, raw, want, thinking string }{
		{"direct", "claude-opus-4-5", "max", "high", ""},
		{"direct", "claude-opus-4-6", "minimal", "low", ""},
		{"direct", "claude-opus-4-6", "none", "none", "disabled"},
		{"passthrough", "claude-sonnet-4-6", "xhigh", "max", ""},
		{"passthrough", "claude-opus-4-7", "xhigh", "xhigh", ""},
		{"passthrough", "claude-haiku-5-5", "none", "low", "disabled"},
		{"passthrough", "claude-sonnet-5-5", "none", "low", "between_tools"},
		{"bedrock", "us.anthropic.claude-opus-4-6-v1", "xhigh", "max", ""},
		{"bedrock", "us.anthropic.claude-opus-4-5-20251101-v1:0", "max", "", ""},
		{"bedrock", "us.anthropic.claude-opus-4-6-v1", "none", "none", "disabled"},
	} {
		t.Run(tc.route+"/"+tc.model+"/"+tc.raw, func(t *testing.T) {
			account := newAnthropicAPIKeyAccountForTest()
			account.Credentials["model_mapping"] = map[string]any{"alias": tc.model}
			if tc.route != "passthrough" {
				account.Extra = nil
			}
			if tc.route == "bedrock" {
				account.Type = AccountTypeBedrock
				account.Credentials["auth_mode"] = "apikey"
			}
			body := []byte(`{"model":"alias","max_tokens":1024,"messages":[{"role":"user","content":"hello"}],"output_config":{"effort":"` + tc.raw + `"}}`)
			parsed := &ParsedRequest{Body: NewRequestBodyRef(body), Model: "alias", OutputEffort: tc.raw}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","usage":{"input_tokens":12,"output_tokens":7}}`)),
			}}
			svc := newForwardPartialUsageServiceForTest(upstream)
			result, err := svc.Forward(context.Background(), c, account, parsed)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, tc.want, optionalStringValue(result.ReasoningEffort))
			require.Equal(t, tc.thinking, gjson.GetBytes(upstream.lastBody, "thinking.type").String())
			if tc.want == "" || tc.want == "none" {
				require.False(t, gjson.GetBytes(upstream.lastBody, "output_config").Exists())
				require.Nil(t, NormalizeClaudeOutputEffort(parsed.OutputEffort))
			} else {
				require.Equal(t, tc.want, gjson.GetBytes(upstream.lastBody, "output_config.effort").String())
			}
		})
	}
}

func TestGatewayForwardNativeClaudeEffortValidation(t *testing.T) {
	for _, tc := range []struct{ model, effort, thinking string }{
		{"claude-opus-5-5", "none", "adaptive"},
		{"claude-fable-5-2", "none", "adaptive"},
		{"claude-mythos-5-2", "minimal", "adaptive"},
		{"claude-haiku-5-5", "max", "disabled"},
		{"claude-sonnet-5-5", "xhigh", "between_tools"},
		{"claude-sonnet-5-5", "ultra", "between_tools"},
	} {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			body := []byte(`{"thinking":{"type":"` + tc.thinking + `"},"output_config":{"effort":"` + tc.effort + `"}}`)
			parsed := &ParsedRequest{Body: NewRequestBodyRef(body), Model: tc.model}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			upstream := &anthropicHTTPUpstreamRecorder{}
			svc := newForwardPartialUsageServiceForTest(upstream)
			_, err := svc.Forward(context.Background(), c, newAnthropicAPIKeyAccountForTest(), parsed)
			require.Error(t, err)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Nil(t, upstream.lastReq)
		})
	}
}

func TestNativeClaudeEffortPreservesFormat(t *testing.T) {
	body := []byte(`{"thinking":{"type":"enabled","budget_tokens":10240},"output_config":{"effort":"none","format":{"type":"json_schema"}}}`)
	result, err := normalizeNativeClaudeEffort(body, "claude-opus-4-6")
	require.NoError(t, err)
	require.JSONEq(t, `{"thinking":{"type":"disabled"},"output_config":{"format":{"type":"json_schema"}}}`, string(result))
	result, err = normalizeNativeClaudeEffort(body, "glm-5.4")
	require.NoError(t, err)
	require.Equal(t, body, result)
}
