package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestResolveUpstreamResponseReadLimit(t *testing.T) {
	t.Run("use default when config missing", func(t *testing.T) {
		require.Equal(t, defaultUpstreamResponseReadMaxBytes, resolveUpstreamResponseReadLimit(nil))
	})

	t.Run("use configured value", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Gateway.UpstreamResponseReadMaxBytes = 1234
		require.Equal(t, int64(1234), resolveUpstreamResponseReadLimit(cfg))
	})
}

func TestReadUpstreamResponseBodyLimited(t *testing.T) {
	t.Run("within limit", func(t *testing.T) {
		body, err := readUpstreamResponseBodyLimited(bytes.NewReader([]byte("ok")), 2)
		require.NoError(t, err)
		require.Equal(t, []byte("ok"), body)
	})

	t.Run("exceeds limit", func(t *testing.T) {
		body, err := readUpstreamResponseBodyLimited(bytes.NewReader([]byte("toolong")), 3)
		require.Nil(t, body)
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrUpstreamResponseBodyTooLarge))
	})
}

func TestReadUpstreamResponseBody(t *testing.T) {
	t.Run("within limit", func(t *testing.T) {
		body, err := ReadUpstreamResponseBody(bytes.NewReader([]byte("ok")), nil, nil, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("ok"), body)
	})

	t.Run("exceeds limit calls onTooLarge", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Gateway.UpstreamResponseReadMaxBytes = 3

		called := false
		onTooLarge := func(_ *gin.Context) { called = true }

		body, err := ReadUpstreamResponseBody(bytes.NewReader([]byte("toolong")), cfg, nil, onTooLarge)
		require.Nil(t, body)
		require.True(t, errors.Is(err, ErrUpstreamResponseBodyTooLarge))
		require.True(t, called)
	})

	t.Run("nil onTooLarge does not panic", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Gateway.UpstreamResponseReadMaxBytes = 3

		body, err := ReadUpstreamResponseBody(bytes.NewReader([]byte("toolong")), cfg, nil, nil)
		require.Nil(t, body)
		require.True(t, errors.Is(err, ErrUpstreamResponseBodyTooLarge))
	})

	t.Run("io error does not call onTooLarge", func(t *testing.T) {
		called := false
		onTooLarge := func(_ *gin.Context) { called = true }

		body, err := ReadUpstreamResponseBody(iotest.ErrReader(errors.New("disk failure")), nil, nil, onTooLarge)
		require.Nil(t, body)
		require.Error(t, err)
		require.False(t, errors.Is(err, ErrUpstreamResponseBodyTooLarge))
		require.False(t, called)
	})
}

func TestReadUpstreamResponseBodyDiscardsPartialOutsideResponses(t *testing.T) {
	body, err := ReadUpstreamResponseBody(io.MultiReader(strings.NewReader("data: {}\n\n"), iotest.ErrReader(io.ErrUnexpectedEOF)), nil, nil, nil)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Nil(t, body)
}

func TestResponsesBoundedReadErrorOnlyCompleteEvents(t *testing.T) {
	const positive = `data: {"type":"response.in_progress","response":{"usage":{"input_tokens":120}}}`
	const cyber = `data: {"type":"response.failed","response":{"error":{"code":"cyber_policy","message":"blocked"},"usage":{"input_tokens":999}}}`
	for _, tc := range []struct {
		name, body string
		limit      int64
		want       int
	}{
		{"no blank line", cyber + "\n", 0, 0},
		{"success frame still returns error", strings.Replace(positive, "response.in_progress", "response.completed", 1) + "\n\n", 0, 120},
		{"complete then unterminated", positive + "\n\n" + cyber + "\n", 0, 120},
		{"CRLF", positive + "\r\n\r\n" + cyber, 0, 120},
		{"over limit", positive + "\n\n" + cyber, int64(len(positive) + 2), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Gateway.UpstreamResponseReadMaxBytes = tc.limit
			svc := &OpenAIGatewayService{cfg: cfg}
			for _, convert := range []func(context.Context, *http.Response, *gin.Context, *Account, string, string) (*openaiNonStreamingResult, error){svc.handleNonStreamingResponse, svc.handleNonStreamingResponsePassthrough} {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(io.MultiReader(strings.NewReader(tc.body), iotest.ErrReader(io.ErrUnexpectedEOF)))}
				result, err := convert(c.Request.Context(), resp, c, &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, "gpt-4o", "gpt-4o")
				require.Nil(t, GetOpsCyberPolicy(c))
				if tc.limit > 0 {
					require.ErrorIs(t, err, ErrUpstreamResponseBodyTooLarge)
					require.Equal(t, http.StatusBadGateway, rec.Code)
				} else {
					require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				}
				if tc.want == 0 {
					require.Nil(t, result)
				} else {
					require.NotNil(t, result)
					require.Equal(t, tc.want, result.InputTokens)
				}
			}
		})
	}
}
