//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/kirocooldown"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAnthropicBridgesSampleSubscriptionWindows(t *testing.T) {
	for _, endpoint := range []string{"chat/completions", "responses"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", endpoint, stream), func(t *testing.T) {
				fiveReset := time.Now().Add(time.Hour).Truncate(time.Second)
				weekReset := fiveReset.Add(24 * time.Hour).Unix()
				headers := make(http.Header)
				headers.Set("anthropic-ratelimit-unified-5h-status", "allowed")
				headers.Set("anthropic-ratelimit-unified-5h-reset", strconv.FormatInt(fiveReset.Unix(), 10))
				headers.Set("anthropic-ratelimit-unified-5h-utilization", "0.23")
				headers.Set("anthropic-ratelimit-unified-7d-reset", strconv.FormatInt(weekReset, 10))
				headers.Set("anthropic-ratelimit-unified-7d-utilization", "0.41")
				upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK, Header: headers,
					Body: io.NopCloser(strings.NewReader(namespaceToolAnthropicStream())),
				}}
				repo := &sessionWindowMockRepo{}
				svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream, rateLimitService: newRateLimitServiceForTest(repo)}
				account := &Account{ID: 42, Platform: PlatformAnthropic, Type: AccountTypeSetupToken, Credentials: map[string]any{"access_token": "test-token"}}
				body := fmt.Sprintf(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}],"stream":%t}`, stream)
				if endpoint == "responses" {
					body = fmt.Sprintf(`{"model":"claude-sonnet-4-5","input":"hello","stream":%t}`, stream)
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+endpoint, strings.NewReader(body))
				var err error
				if endpoint == "responses" {
					_, err = svc.ForwardAsResponses(c.Request.Context(), c, account, []byte(body), nil)
				} else {
					_, err = svc.ForwardAsChatCompletions(c.Request.Context(), c, account, []byte(body), nil)
				}
				require.NoError(t, err)
				require.Len(t, repo.sessionWindowCalls, 1)
				require.Equal(t, fiveReset.Unix(), repo.sessionWindowCalls[0].End.Unix())
				require.NotEmpty(t, repo.updateExtraCalls)
				sample := repo.updateExtraCalls[len(repo.updateExtraCalls)-1]
				require.Equal(t, account.ID, sample.ID)
				require.Equal(t, 0.23, sample.Updates["session_window_utilization"])
				require.Equal(t, 0.41, sample.Updates["passive_usage_7d_utilization"])
				require.Equal(t, weekReset, sample.Updates["passive_usage_7d_reset"])
				require.NotEmpty(t, sample.Updates["passive_usage_sampled_at"])
			})
		}
	}
}

func TestHandleCCBufferedFromAnthropic_ToolArgumentsAreValidJSON(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	resp := &http.Response{Body: io.NopCloser(strings.NewReader(strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_tool","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4.5","usage":{"input_tokens":10}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"Paris\"}"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`,
		``,
	}, "\n")))}

	_, err := (&GatewayService{}).handleCCBufferedFromAnthropic(resp, c, "gpt-5", "claude-sonnet-4.5", nil, time.Now())
	require.NoError(t, err)

	var body struct {
		Choices []struct {
			Message struct {
				ToolCalls []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Choices, 1)
	require.Len(t, body.Choices[0].Message.ToolCalls, 1)
	args := body.Choices[0].Message.ToolCalls[0].Function.Arguments
	require.JSONEq(t, `{"city":"Paris"}`, args)
}

func TestExtractCCReasoningEffortFromBody(t *testing.T) {
	t.Parallel()

	t.Run("nested reasoning.effort", func(t *testing.T) {
		got := extractCCReasoningEffortFromBody([]byte(`{"reasoning":{"effort":"HIGH"}}`))
		require.NotNil(t, got)
		require.Equal(t, "high", *got)
	})

	t.Run("flat reasoning_effort", func(t *testing.T) {
		got := extractCCReasoningEffortFromBody([]byte(`{"reasoning_effort":"x-high"}`))
		require.NotNil(t, got)
		require.Equal(t, "xhigh", *got)
	})

	t.Run("DeepSeek max", func(t *testing.T) {
		got := extractCCReasoningEffortFromBody([]byte(`{"model":"deepseek-v4-flash","reasoning_effort":"Max"}`))
		require.NotNil(t, got)
		require.Equal(t, "max", *got)
	})

	t.Run("mapped Kimi alias max", func(t *testing.T) {
		got := extractCCReasoningEffortFromBody(
			[]byte(`{"model":"public-alias","reasoning_effort":"max"}`),
			"kimi-k3",
			"public-alias",
		)
		require.NotNil(t, got)
		require.Equal(t, "max", *got)
	})

	t.Run("legacy model max", func(t *testing.T) {
		got := extractCCReasoningEffortFromBody([]byte(`{"model":"gpt-5.5","reasoning_effort":"max"}`))
		require.NotNil(t, got)
		require.Equal(t, "xhigh", *got)
	})

	t.Run("missing effort", func(t *testing.T) {
		require.Nil(t, extractCCReasoningEffortFromBody([]byte(`{"model":"gpt-5"}`)))
	})
}

func TestHandleCCBufferedFromAnthropic_PreservesMessageStartCacheUsageAndReasoning(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	reasoningEffort := "high"
	resp := &http.Response{
		Header: http.Header{"x-request-id": []string{"rid_cc_buffered"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4.5","stop_reason":"","usage":{"input_tokens":12,"cache_read_input_tokens":9,"cache_creation_input_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":3}}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hello"}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7,"_sub2api_kiro_credits":0.17}}`,
			``,
		}, "\n"))),
	}

	svc := &GatewayService{}
	result, err := svc.handleCCBufferedFromAnthropic(resp, c, "gpt-5", "claude-sonnet-4.5", &reasoningEffort, time.Now())
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 12, result.Usage.InputTokens)
	require.Equal(t, 7, result.Usage.OutputTokens)
	require.Equal(t, 9, result.Usage.CacheReadInputTokens)
	require.Equal(t, 5, result.Usage.CacheCreationInputTokens)
	require.Equal(t, 2, result.Usage.CacheCreation5mTokens)
	require.Equal(t, 3, result.Usage.CacheCreation1hTokens)
	require.InDelta(t, 0.17, result.Usage.KiroCredits, 0.000001)
	require.NotNil(t, result.ReasoningEffort)
	require.Equal(t, "high", *result.ReasoningEffort)
	require.NotContains(t, rec.Body.String(), "_sub2api_kiro_credits")
}

// Kimi 等 Anthropic 兼容上游返回 SSE 紧凑格式（冒号后无空格），CC 桥此前按
// "event: " / "data: " 严格匹配会丢弃全部事件，最终报 "Upstream stream ended
// without a response"（#4653 同根因；#4657 只修了 /v1/responses 桥）。
func TestHandleCCBufferedFromAnthropic_CompactSSEFormat(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	resp := &http.Response{
		Header: http.Header{"x-request-id": []string{"rid_cc_buffered_compact"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`event:message_start`,
			`data:{"type":"message_start","message":{"id":"msg_c1","type":"message","role":"assistant","content":[],"model":"k3","stop_reason":"","usage":{"input_tokens":15,"cache_read_input_tokens":5,"cache_creation_input_tokens":2}}}`,
			``,
			`event:content_block_start`,
			`data:{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"OK"}}`,
			``,
			`event:message_delta`,
			`data:{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`,
			``,
		}, "\n"))),
	}

	svc := &GatewayService{}
	result, err := svc.handleCCBufferedFromAnthropic(resp, c, "k3", "k3", nil, time.Now())
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 15, result.Usage.InputTokens)
	require.Equal(t, 3, result.Usage.OutputTokens)
	require.Equal(t, 5, result.Usage.CacheReadInputTokens)
	require.Equal(t, 2, result.Usage.CacheCreationInputTokens)
	require.Contains(t, rec.Body.String(), `"OK"`, "紧凑格式事件必须被解析并产出响应内容")
}

func TestHandleCCStreamingFromAnthropic_CompactSSEFormat(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	resp := &http.Response{
		Header: http.Header{"x-request-id": []string{"rid_cc_stream_compact"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`event:message_start`,
			`data:{"type":"message_start","message":{"id":"msg_c2","type":"message","role":"assistant","content":[],"model":"k3","stop_reason":"","usage":{"input_tokens":21,"cache_read_input_tokens":6,"cache_creation_input_tokens":1}}}`,
			``,
			`event:content_block_start`,
			`data:{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"OK"}}`,
			``,
			`event:message_delta`,
			`data:{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
			``,
			`event:message_stop`,
			`data:{"type":"message_stop"}`,
			``,
		}, "\n"))),
	}

	svc := &GatewayService{}
	result, err := svc.handleCCStreamingFromAnthropic(resp, c, "k3", "k3", nil, time.Now())
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 21, result.Usage.InputTokens)
	require.Equal(t, 4, result.Usage.OutputTokens)
	require.Equal(t, 6, result.Usage.CacheReadInputTokens)
	require.Equal(t, 1, result.Usage.CacheCreationInputTokens)
	require.Contains(t, rec.Body.String(), `[DONE]`)
}

func TestHandleCCStreamingFromAnthropic_PreservesMessageStartCacheUsageAndReasoning(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)

	reasoningEffort := "medium"
	resp := &http.Response{
		Header: http.Header{"x-request-id": []string{"rid_cc_stream"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4.5","stop_reason":"","usage":{"input_tokens":20,"cache_read_input_tokens":11,"cache_creation_input_tokens":4}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hello"}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8,"_sub2api_kiro_credits":0.23}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
		}, "\n"))),
	}

	svc := &GatewayService{}
	result, err := svc.handleCCStreamingFromAnthropic(resp, c, "gpt-5", "claude-sonnet-4.5", &reasoningEffort, time.Now())
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 20, result.Usage.InputTokens)
	require.Equal(t, 8, result.Usage.OutputTokens)
	require.Equal(t, 11, result.Usage.CacheReadInputTokens)
	require.Equal(t, 4, result.Usage.CacheCreationInputTokens)
	require.InDelta(t, 0.23, result.Usage.KiroCredits, 0.000001)
	require.NotNil(t, result.ReasoningEffort)
	require.Equal(t, "medium", *result.ReasoningEffort)
	require.Contains(t, rec.Body.String(), `[DONE]`)
	require.NotContains(t, rec.Body.String(), "_sub2api_kiro_credits")
}

func TestForwardAsChatCompletions_KiroCacheEmulation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetKiroCacheTracker()

	stable := strings.Repeat("stable chat history chunk ", 700)
	latestA := strings.Repeat("latest chat turn chunk A ", 180)
	latestB := strings.Repeat("latest chat turn chunk B ", 180)
	firstBody := kiroChatCompletionsConversationBody([]string{stable, latestA})
	secondBody := kiroChatCompletionsConversationBody([]string{stable, latestB})

	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/vnd.amazon.eventstream"}},
			Body:       io.NopCloser(bytes.NewReader(kiroChatTestEventStream(t, "first ok", 1200, 9))),
		},
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/vnd.amazon.eventstream"}},
			Body:       io.NopCloser(bytes.NewReader(kiroChatTestEventStream(t, "second ok", 1200, 9))),
		},
	}}
	service := &GatewayService{
		httpUpstream:        upstream,
		kiroCooldownStore:   noopKiroChatCooldownStore{},
		tlsFPProfileService: &TLSFingerprintProfileService{},
	}
	account := &Account{
		ID:          801,
		Name:        "kiro-apikey",
		Platform:    PlatformKiro,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":       "ksk_test",
			"model_mapping": map[string]any{"gpt-5": "claude-sonnet-4-6"},
		},
	}
	parsed := &ParsedRequest{Group: kiroCacheGroup(1)}

	firstRecorder := httptest.NewRecorder()
	firstCtx, _ := gin.CreateTestContext(firstRecorder)
	firstCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(firstBody))
	firstCtx.Request.Header.Set("Content-Type", "application/json")
	firstResult, err := service.ForwardAsChatCompletions(context.Background(), firstCtx, account, firstBody, parsed)
	require.NoError(t, err)
	require.NotNil(t, firstResult)
	require.Equal(t, 0, firstResult.Usage.CacheReadInputTokens)
	require.Greater(t, firstResult.Usage.CacheCreationInputTokens, 0)

	secondRecorder := httptest.NewRecorder()
	secondCtx, _ := gin.CreateTestContext(secondRecorder)
	secondCtx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(secondBody))
	secondCtx.Request.Header.Set("Content-Type", "application/json")
	secondResult, err := service.ForwardAsChatCompletions(context.Background(), secondCtx, account, secondBody, parsed)
	require.NoError(t, err)
	require.NotNil(t, secondResult)
	require.Greater(t, secondResult.Usage.CacheReadInputTokens, 0)
	require.Greater(t, secondResult.Usage.CacheCreationInputTokens, 0)

	responseBody := secondRecorder.Body.String()
	require.Contains(t, responseBody, `"prompt_tokens_details"`)
	require.Contains(t, responseBody, `"cached_tokens"`)
	require.Contains(t, responseBody, `"cache_creation_tokens"`)
}

type noopKiroChatCooldownStore struct{}

func (noopKiroChatCooldownStore) CheckCooldown(context.Context, string) error {
	return nil
}

func (noopKiroChatCooldownStore) MarkSuccess(context.Context, string) error {
	return nil
}

func (noopKiroChatCooldownStore) Mark429(context.Context, string) (time.Duration, error) {
	return 0, nil
}

func (noopKiroChatCooldownStore) MarkSuspended(context.Context, string) (time.Duration, error) {
	return 0, nil
}

func (noopKiroChatCooldownStore) GetState(context.Context, string) (*kirocooldown.State, error) {
	return nil, nil
}

func (noopKiroChatCooldownStore) ClearEarliestTransientCooldown(context.Context, []string) (bool, error) {
	return false, nil
}

func kiroChatTestEventStream(t *testing.T, text string, inputTokens int, outputTokens int) []byte {
	t.Helper()
	stream := bytes.NewBuffer(nil)
	_, _ = stream.Write(kiroChatTestEventStreamFrame(t, "assistantResponseEvent", map[string]any{
		"assistantResponseEvent": map[string]any{"content": text},
	}))
	_, _ = stream.Write(kiroChatTestEventStreamFrame(t, "messageMetadataEvent", map[string]any{
		"messageMetadataEvent": map[string]any{
			"tokenUsage": map[string]any{
				"uncachedInputTokens": inputTokens,
				"outputTokens":        outputTokens,
				"totalTokens":         inputTokens + outputTokens,
			},
		},
	}))
	return stream.Bytes()
}

func kiroChatTestEventStreamFrame(t *testing.T, eventType string, payload any) []byte {
	t.Helper()
	payloadBytes, err := json.Marshal(payload)
	require.NoError(t, err)

	headers := bytes.NewBuffer(nil)
	_ = headers.WriteByte(byte(len(":event-type")))
	_, _ = headers.WriteString(":event-type")
	_ = headers.WriteByte(7)
	require.NoError(t, binary.Write(headers, binary.BigEndian, uint16(len(eventType))))
	_, _ = headers.WriteString(eventType)

	totalLength := uint32(12 + headers.Len() + len(payloadBytes) + 4)
	frame := bytes.NewBuffer(nil)
	require.NoError(t, binary.Write(frame, binary.BigEndian, totalLength))
	require.NoError(t, binary.Write(frame, binary.BigEndian, uint32(headers.Len())))
	require.NoError(t, binary.Write(frame, binary.BigEndian, uint32(0)))
	_, _ = frame.Write(headers.Bytes())
	_, _ = frame.Write(payloadBytes)
	require.NoError(t, binary.Write(frame, binary.BigEndian, uint32(0)))
	return frame.Bytes()
}

// Chat Completions 入站同样走 CC→Responses→Anthropic 转换，转换本身不会补
// cache_control。这里守住真正的 /v1/chat/completions 出口：Claude 模型必须拿到
// 随对话前进的断点，非 Claude 上游保持原样。
func TestForwardAsChatCompletionsAppliesTurnFollowingCacheBreakpoints(t *testing.T) {
	body := `{"model":"public-opus","messages":[
		{"role":"user","content":"turn one"},
		{"role":"assistant","content":"answer one"},
		{"role":"user","content":"turn two"},
		{"role":"assistant","content":"answer two"},
		{"role":"user","content":"turn three"}
	]}`

	tests := []struct {
		name        string
		mappedModel string
		wantInject  bool
	}{
		{name: "claude family gets turn following breakpoints", mappedModel: "claude-opus-5-5", wantInject: true},
		{name: "non claude upstream untouched", mappedModel: "deepseek-v4-flash", wantInject: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))

			upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(namespaceToolAnthropicStream())),
			}}
			account := &Account{
				ID:          1,
				Platform:    PlatformAnthropic,
				Type:        AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "fixture-key", "model_mapping": map[string]any{"public-opus": tt.mappedModel}},
			}
			svc := &GatewayService{cfg: &config.Config{}, httpUpstream: upstream}

			result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, []byte(body), nil)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotNil(t, upstream.lastReq)
			require.Equal(t, tt.mappedModel, gjson.GetBytes(upstream.lastBody, "model").String())
			require.Len(t, gjson.GetBytes(upstream.lastBody, "messages").Array(), 5)

			if !tt.wantInject {
				require.Equal(t, 0, countAnthropicCacheBreakpoints(upstream.lastBody))
				return
			}

			// 断点落在当前最后一条 message 与倒数第二个 user message 上。
			require.Equal(t, "ephemeral", gjson.GetBytes(upstream.lastBody, "messages.4.content.0.cache_control.type").String())
			require.Equal(t, "ephemeral", gjson.GetBytes(upstream.lastBody, "messages.2.content.0.cache_control.type").String())
			require.False(t, gjson.GetBytes(upstream.lastBody, "messages.0.content.0.cache_control").Exists())
			require.LessOrEqual(t, countAnthropicCacheBreakpoints(upstream.lastBody), maxCacheControlBlocks)
		})
	}
}

func TestAnthropicBridgesTerminalUsageWithToolNameCarry(t *testing.T) {
	for _, bridge := range []string{"chat", "responses"} {
		t.Run(bridge, func(t *testing.T) {
			c, rec := tnStaticContext(t)
			c.Request.Header.Set(upstreamCreditsRequestHeader, "1")
			// 紧凑且没有 JSON type 的头尾必须按 SSE event 名解码；block_stop 还原时产生两帧。
			stream := "event:message_start\ndata:{\"message\":{\"id\":\"msg_bridge\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-5\",\"content\":[]}}\n\n" +
				tnSSEEvent(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
				tnSSEEvent(tnSSEDelta(t, 0, "text_delta", "text", "use cc_sess")) +
				tnSSEEvent(`{"type":"content_block_stop","index":0}`) +
				"event:message_stop\ndata:{\"usage\":{\"input_tokens\":2,\"output_tokens\":12,\"output_tokens_details\":{\"thinking_tokens\":4},\"_sub2api_kiro_credits\":0.23}}\n\n"
			resp := &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader(stream))}
			svc := newToolNameSplitGatewayService()
			var result *ForwardResult
			var err error
			if bridge == "chat" {
				result, err = svc.handleCCStreamingFromAnthropic(resp, c, "model", "model", nil, time.Now())
			} else {
				result, err = svc.handleResponsesStreamingResponse(resp, c, "model", "model", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
			}
			require.NoError(t, err)
			require.Equal(t, 12, result.Usage.OutputTokens)
			require.InDelta(t, 0.23, result.Usage.KiroCredits, 1e-9)
			require.Equal(t, "claude-sonnet-4-5", result.UpstreamResponseModel)
			body := rec.Body.String()
			require.NotContains(t, body, "_sub2api_kiro_credits")
			if bridge == "chat" {
				require.Equal(t, "use cc_sess", tnClientJoined(body, "choices.0.delta.content"))
				require.Contains(t, body, `"completion_tokens":12`)
				require.Contains(t, body, `"reasoning_tokens":4`)
				require.Equal(t, 1, strings.Count(body, "data: [DONE]"))
			} else {
				require.Equal(t, "use cc_sess", tnClientJoined(body, "delta"))
				require.Contains(t, body, `"output_tokens":12`)
				require.Contains(t, body, `"reasoning_tokens":4`)
				require.Contains(t, body, `"upstream_credits":0.23`)
				require.Equal(t, 1, strings.Count(body, "event: response.completed\n"))
			}
		})
	}
}

// Anthropic 在 usage.output_tokens_details.thinking_tokens 单列思考 token（output_tokens 的子集），
// 转成 Chat Completions 后应出现在 completion_tokens_details.reasoning_tokens，计费用的 output_tokens 不变。
func TestHandleCCFromAnthropic_ThinkingTokensBecomeReasoningTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := func() *http.Response {
		return &http.Response{
			Header: http.Header{"x-request-id": []string{"rid_cc_thinking"}},
			Body: io.NopCloser(strings.NewReader(strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_t","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4.5","stop_reason":"","usage":{"input_tokens":12,"output_tokens":1}}}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"brief summary"}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":"hello"}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":1}`,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":120,"output_tokens_details":{"thinking_tokens":40}}}`,
				``,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
			}, "\n"))),
		}
	}

	t.Run("buffered", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		result, err := (&GatewayService{}).handleCCBufferedFromAnthropic(upstream(), c, "claude-sonnet-4.5", "claude-sonnet-4.5", nil, time.Now())
		require.NoError(t, err)
		require.Equal(t, 120, result.Usage.OutputTokens)

		var body struct {
			Usage struct {
				CompletionTokens        int `json:"completion_tokens"`
				CompletionTokensDetails struct {
					ReasoningTokens int `json:"reasoning_tokens"`
				} `json:"completion_tokens_details"`
			} `json:"usage"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, 120, body.Usage.CompletionTokens)
		require.Equal(t, 40, body.Usage.CompletionTokensDetails.ReasoningTokens)
	})

	t.Run("streaming", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		result, err := (&GatewayService{}).handleCCStreamingFromAnthropic(upstream(), c, "claude-sonnet-4.5", "claude-sonnet-4.5", nil, time.Now())
		require.NoError(t, err)
		require.Equal(t, 120, result.Usage.OutputTokens)

		usageChunks := 0
		for _, line := range strings.Split(rec.Body.String(), "\n") {
			payload, ok := strings.CutPrefix(line, "data: ")
			if !ok || payload == "[DONE]" || !strings.Contains(payload, `"usage":{`) {
				continue
			}
			var chunk struct {
				Usage struct {
					CompletionTokens        int `json:"completion_tokens"`
					CompletionTokensDetails struct {
						ReasoningTokens int `json:"reasoning_tokens"`
					} `json:"completion_tokens_details"`
				} `json:"usage"`
			}
			require.NoError(t, json.Unmarshal([]byte(payload), &chunk))
			require.Equal(t, 120, chunk.Usage.CompletionTokens)
			require.Equal(t, 40, chunk.Usage.CompletionTokensDetails.ReasoningTokens)
			usageChunks++
		}
		require.Equal(t, 1, usageChunks)
	})
}
