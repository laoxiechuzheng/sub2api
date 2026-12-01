package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAntigravityCacheUsageNonStreamingProtocols(t *testing.T) {
	const model = "gemini-3.1-pro-high"
	const messagesBody = `{"model":"` + model + `","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`
	const responsesBody = `{"model":"` + model + `","input":"hello"}`
	const cached = `{"promptTokenCount":100000,"cachedContentTokenCount":90000,"candidatesTokenCount":5}`
	for _, tc := range []struct {
		name         string
		firstUsage   string
		tail         string
		outputTokens int
		stopReason   string
	}{
		{"usage and finish without parts", `{"promptTokenCount":100000,"candidatesTokenCount":5}`, `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100000,"cachedContentTokenCount":90000,"candidatesTokenCount":50,"thoughtsTokenCount":20}}`, 70, "end_turn"},
		{"tail missing cache and prompt", cached, `{"usageMetadata":{"candidatesTokenCount":50}}`, 50, "end_turn"},
		{"empty metadata and max tokens", cached, `{"candidates":[{"finishReason":"MAX_TOKENS"}],"usageMetadata":{}}`, 5, "max_tokens"},
	} {
		for _, protocol := range []struct {
			name, path, body, prompt, cache, output string
		}{
			{"chat", "/v1/chat/completions", messagesBody, "usage.prompt_tokens", "usage.prompt_tokens_details.cached_tokens", "usage.completion_tokens"},
			{"responses", "/v1/responses", responsesBody, "usage.input_tokens", "usage.input_tokens_details.cached_tokens", "usage.output_tokens"},
			{"messages", "/v1/messages", messagesBody, "usage.input_tokens", "usage.cache_read_input_tokens", "usage.output_tokens"},
		} {
			t.Run(tc.name+"/"+protocol.name, func(t *testing.T) {
				stream := "data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]}}],\"usageMetadata\":" + tc.firstUsage + "}}\n\n" +
					"data: {\"response\":" + tc.tail + "}\n\ndata: [DONE]\n\n"
				svc := newAntigravityCacheUsageTestService(stream)
				account := newAntigravityCompatAccount(AccountTypeOAuth)
				body := []byte(protocol.body)
				c, rec := newAntigravityCompatContext(http.MethodPost, protocol.path, body)
				ctx := context.Background()
				var result *ForwardResult
				var err error
				switch protocol.name {
				case "chat":
					result, err = svc.ForwardAsChatCompletions(ctx, c, account, body, nil)
				case "responses":
					result, err = svc.ForwardAsResponses(ctx, c, account, body, nil)
				case "messages":
					result, err = svc.Forward(ctx, c, account, body, false)
				}
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, ClaudeUsage{InputTokens: 10000, CacheReadInputTokens: 90000, OutputTokens: tc.outputTokens}, result.Usage)
				promptTokens := int64(100000)
				if protocol.name == "messages" {
					promptTokens = 10000
					require.Equal(t, tc.stopReason, gjson.GetBytes(rec.Body.Bytes(), "stop_reason").String())
				}
				require.Equal(t, promptTokens, gjson.GetBytes(rec.Body.Bytes(), protocol.prompt).Int())
				require.EqualValues(t, 90000, gjson.GetBytes(rec.Body.Bytes(), protocol.cache).Int())
				require.EqualValues(t, tc.outputTokens, gjson.GetBytes(rec.Body.Bytes(), protocol.output).Int())
			})
		}
	}
}

func TestAntigravityCacheUsageGeminiNativeNonStreaming(t *testing.T) {
	const model = "gemini-3.1-pro-high"
	const request = `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`
	const first = `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":5,"promptTokensDetails":[{"modality":"TEXT","tokenCount":1000}]}}`
	for _, tc := range []struct {
		name      string
		trailer   string
		lastUsage string
		wantUsage ClaudeUsage
		wantJSON  string
	}{
		{
			"usage-only trailer with separate image and text counts",
			`{"cachedContentTokenCount":800,"candidatesTokenCount":20,"thoughtsTokenCount":10,"totalTokenCount":1030,"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":12}]}`,
			`{"candidatesTokensDetails":[{"modality":"TEXT","tokenCount":8}]}`,
			ClaudeUsage{InputTokens: 200, CacheReadInputTokens: 800, OutputTokens: 30, ImageOutputTokens: 12},
			`{"promptTokenCount":1000,"cachedContentTokenCount":800,"candidatesTokenCount":20,"thoughtsTokenCount":10,"totalTokenCount":1030,"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":12},{"modality":"TEXT","tokenCount":8}],"promptTokensDetails":[{"modality":"TEXT","tokenCount":1000}]}`,
		},
		{
			"explicit zero with null and empty fields",
			`{"promptTokenCount":null,"cachedContentTokenCount":0,"candidatesTokenCount":20,"promptTokensDetails":[],"trafficType":"ON_DEMAND"}`,
			`{"trafficType":"ON_DEMAND"}`,
			ClaudeUsage{InputTokens: 1000, OutputTokens: 20},
			`{"promptTokenCount":1000,"cachedContentTokenCount":0,"candidatesTokenCount":20,"promptTokensDetails":[{"modality":"TEXT","tokenCount":1000}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := "data: {\"response\":" + first + "}\n\ndata: {\"response\":{\"usageMetadata\":" + tc.trailer + "}}\n\n" +
				"data: {\"response\":{\"candidates\":[{\"finishReason\":\" MAX_TOKENS \"}],\"usageMetadata\":" + tc.lastUsage + "}}\n\n" +
				"data: {\"response\":{\"usageMetadata\":{}}}\n\ndata: [DONE]\n\n"
			svc := newAntigravityCacheUsageTestService(stream)
			account := newAntigravityCompatAccount(AccountTypeOAuth)
			body := []byte(request)
			c, rec := newAntigravityCompatContext(http.MethodPost, "/v1beta/models/"+model+":generateContent", body)
			result, err := svc.ForwardGemini(context.Background(), c, account, model, "generateContent", false, body, false)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, tc.wantUsage, result.Usage)
			require.JSONEq(t, tc.wantJSON, gjson.GetBytes(rec.Body.Bytes(), "usageMetadata").Raw)
			require.Equal(t, "ok", gjson.GetBytes(rec.Body.Bytes(), "candidates.0.content.parts.0.text").String())
			require.Equal(t, "MAX_TOKENS", gjson.GetBytes(rec.Body.Bytes(), "candidates.0.finishReason").String())
		})
	}
}

func TestAntigravityCacheUsageMergesCandidateDetailsByModality(t *testing.T) {
	image := map[string]any{"modality": "IMAGE", "tokenCount": 12}
	text := map[string]any{"modality": "TEXT", "tokenCount": 3}
	newText := map[string]any{"modality": "TEXT", "tokenCount": 0}
	audio := map[string]any{"modality": "AUDIO", "tokenCount": 5}
	previous := []any{image, "earlier detail", text}
	current := []any{newText, "later detail", audio}
	dst := map[string]any{"candidatesTokensDetails": previous}

	got := mergeGeminiUsageMetadataMap(dst, map[string]any{"candidatesTokensDetails": current})

	require.Equal(t, []any{image, "earlier detail", newText, "later detail", audio}, got["candidatesTokensDetails"])
	require.Equal(t, []any{image, "earlier detail", text}, previous)
	require.Equal(t, []any{newText, "later detail", audio}, current)
}

func newAntigravityCacheUsageTestService(stream string) *AntigravityGatewayService {
	upstream := &geminiCompatHTTPUpstreamStub{
		response: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(stream)),
		},
	}
	return newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
}
