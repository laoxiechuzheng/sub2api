//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 原生 /v1/messages 的两个 SSE 用量解析器必须保留 message_start 已上报的
// output_tokens（与 Antigravity 解析器、兼容路径的 mergeAnthropicUsage 一致），
// 否则流在 message_delta 之前中断时已观测到的输出用量会被记成 0。
func messageStartUsageParsers() map[string]func(string, *ClaudeUsage) {
	svc := newMinimalGatewayService()
	return map[string]func(string, *ClaudeUsage){
		"standard":    svc.parseSSEUsage,
		"passthrough": parseSSEUsagePassthrough,
	}
}

func TestMessageStartOutputTokens_RetainedWithoutMessageDelta(t *testing.T) {
	for name, parse := range messageStartUsageParsers() {
		t.Run(name, func(t *testing.T) {
			usage := &ClaudeUsage{}
			parse(`{"type":"message_start","message":{"usage":{"input_tokens":2,"output_tokens":8,"cache_read_input_tokens":1000}}}`, usage)

			require.Equal(t, 8, usage.OutputTokens)
			require.Equal(t, 2, usage.InputTokens)
			require.Equal(t, 1000, usage.CacheReadInputTokens)
		})
	}
}

// message_delta 的 output_tokens 是累计值：必须覆盖起始值，不能与之相加。
func TestMessageStartOutputTokens_CumulativeDeltaOverridesStart(t *testing.T) {
	for name, parse := range messageStartUsageParsers() {
		t.Run(name, func(t *testing.T) {
			usage := &ClaudeUsage{}
			parse(`{"type":"message_start","message":{"usage":{"input_tokens":2,"output_tokens":8}}}`, usage)
			parse(`{"type":"message_delta","usage":{"output_tokens":20}}`, usage)

			require.Equal(t, 20, usage.OutputTokens)
			require.Equal(t, 2, usage.InputTokens)
		})
	}
}

func TestMessageStartOutputTokens_NonPositiveOrMissingIgnored(t *testing.T) {
	cases := map[string]string{
		"missing":  `{"type":"message_start","message":{"usage":{"input_tokens":2}}}`,
		"zero":     `{"type":"message_start","message":{"usage":{"input_tokens":2,"output_tokens":0}}}`,
		"negative": `{"type":"message_start","message":{"usage":{"input_tokens":2,"output_tokens":-3}}}`,
	}
	for name, parse := range messageStartUsageParsers() {
		for caseName, data := range cases {
			t.Run(name+"/"+caseName, func(t *testing.T) {
				usage := &ClaudeUsage{}
				parse(data, usage)

				require.Equal(t, 0, usage.OutputTokens)
				require.Equal(t, 2, usage.InputTokens)
			})
		}
	}
}

// 接线级回归：上游发出 message_start(output_tokens=8) 后断流，流处理器返回的
// 已收集用量必须带上这 8 个输出 token，供部分用量结算。
func TestHandleStreamingResponse_ReadErrorAfterMessageStartKeepsObservedOutputTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := newMinimalGatewayService()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: &streamReadCloser{
			payload: []byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":2,\"output_tokens\":8,\"cache_read_input_tokens\":1000}}}\n\n"),
			err:     io.ErrUnexpectedEOF,
		},
	}

	result, err := svc.handleStreamingResponse(context.Background(), resp, c, &Account{ID: 1}, time.Now(), "model", "model", false)

	require.Error(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.usage)
	require.Equal(t, 8, result.usage.OutputTokens)
	require.Equal(t, 2, result.usage.InputTokens)
	require.Equal(t, 1000, result.usage.CacheReadInputTokens)
}

func TestHandleStreamingResponse_MessageStartOutputOnlyProtectsIncompleteStream(t *testing.T) {
	start := tnSSEEvent(`{"type":"message_start","message":{"usage":{"input_tokens":2,"output_tokens":8}}}`)
	for _, tc := range []struct {
		name, payload string
		wantFailover  bool
	}{
		{name: "clean EOF without terminal", payload: start},
		{name: "positive start and later cumulative output", payload: start + tnSSEEvent(`{"type":"message_delta","usage":{"output_tokens":20}}`)},
		{name: "positive start but legal empty terminal", payload: start + tnSSEEvent(`{"type":"message_stop"}`), wantFailover: true},
		{name: "only later positive output", payload: tnSSEEvent(`{"type":"message_start","message":{"usage":{"input_tokens":2,"output_tokens":0}}}`) + tnSSEEvent(`{"type":"message_delta","usage":{"output_tokens":20}}`), wantFailover: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, rec, err := runAnthropicVisibleOutputStream(t, tc.payload)
			require.Error(t, err)
			var failover *UpstreamFailoverError
			if tc.wantFailover {
				require.ErrorAs(t, err, &failover)
				require.Nil(t, result)
			} else {
				require.NotErrorAs(t, err, &failover)
				require.NotNil(t, result)
				require.Nil(t, result.firstTokenMs)
				wantOutput := 8
				if strings.Contains(tc.payload, `"output_tokens":20`) {
					wantOutput = 20
				}
				require.Equal(t, wantOutput, result.usage.OutputTokens)
			}
			require.Empty(t, rec.Body.String())
			require.Empty(t, rec.Header().Get("X-Request-Id"))
		})
	}
}

func TestHandleStreamingResponse_ReportedOutputTerminatesAfterHeartbeat(t *testing.T) {
	for _, exit := range []string{"read error", "EOF", "idle"} {
		t.Run(exit, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, rec := tnStaticContext(t)
				svc := newToolNameSplitGatewayService()
				svc.cfg.Gateway.StreamKeepaliveInterval = 1
				if exit == "idle" {
					svc.cfg.Gateway.StreamDataIntervalTimeout = 2
				}
				reader, writer := io.Pipe()
				defer func() { _ = writer.Close() }()
				resp := &http.Response{Header: http.Header{"X-Request-Id": {"private-attempt"}}, Body: reader}
				held := tnSSEEvent(tnSSEDelta(t, 0, "text_delta", "text", "cc_sess"))
				go func() {
					_, _ = io.WriteString(writer, tnSSEEvent(`{"type":"message_start","message":{"usage":{"input_tokens":2,"output_tokens":8}}}`)+held)
					if exit == "idle" {
						return // 保持连接开启，等闲置超时关闭 reader。
					}
					time.Sleep(1500 * time.Millisecond)
					if exit == "EOF" {
						_ = writer.Close()
					} else {
						_ = writer.CloseWithError(io.ErrUnexpectedEOF)
					}
				}()

				result, err := svc.handleStreamingResponse(context.Background(), resp, c, &Account{ID: 1}, time.Now(), "model", "model", false)
				var failover *UpstreamFailoverError
				require.Error(t, err)
				require.NotErrorAs(t, err, &failover)
				require.NotNil(t, result)
				require.Equal(t, 8, result.usage.OutputTokens)
				require.Nil(t, result.firstTokenMs)
				body := rec.Body.String()
				require.True(t, strings.HasPrefix(body, ": ping\n\n"))
				require.Equal(t, 1, strings.Count(body, "event: error\n"))
				require.NotContains(t, body, "message_start")
				require.NotContains(t, body, "cc_sess")
				require.Empty(t, rec.Header().Get("X-Request-Id"))
				require.True(t, IsResponseCommitted(c), "handler must not append a second error frame")
			})
		})
	}
}
