//go:build unit

package antigravity

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Gemini usageMetadata 只有 cachedContentTokenCount（缓存命中），没有缓存写入的 token 类别：
// 两条转换路径产出的 Claude usage 中 cache_creation_input_tokens 恒为 0，缓存命中计入
// cache_read_input_tokens 并从 input_tokens 中扣除。
func TestGeminiUsageMapping_NoCacheCreationTokens(t *testing.T) {
	const geminiBody = `{"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"finishReason":"STOP"}],` +
		`"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"cachedContentTokenCount":30,"thoughtsTokenCount":5}}`

	t.Run("non-stream", func(t *testing.T) {
		_, usage, err := TransformGeminiToClaude([]byte(geminiBody), "gemini-3.1-pro-preview")
		require.NoError(t, err)
		require.NotNil(t, usage)
		require.Equal(t, 70, usage.InputTokens)
		require.Equal(t, 25, usage.OutputTokens)
		require.Equal(t, 30, usage.CacheReadInputTokens)
		require.Zero(t, usage.CacheCreationInputTokens)
	})

	t.Run("stream", func(t *testing.T) {
		p := NewStreamingProcessor("gemini-3.1-pro-preview")
		out := p.ProcessLine(`data: {"response":` + geminiBody + `}`)
		require.True(t, strings.Contains(string(out), `"message_start"`))
		require.NotContains(t, string(out), `"cache_creation_input_tokens"`, "message_start 的 usage 不应携带缓存写入分项")
		_, usage := p.Finish()
		require.NotNil(t, usage)
		require.Equal(t, 70, usage.InputTokens)
		require.Equal(t, 30, usage.CacheReadInputTokens)
		require.Zero(t, usage.CacheCreationInputTokens)
	})
}

// usageMetadata 缺 promptTokenCount、只有 cachedContentTokenCount 时，input_tokens 下限为 0，
// 缓存命中仍计入 cache_read_input_tokens。
func TestGeminiUsageMapping_MissingPromptTokenCountKeepsInputNonNegative(t *testing.T) {
	const geminiBody = `{"candidates":[{"content":{"parts":[{"text":"hi"}],"role":"model"},"finishReason":"STOP"}],` +
		`"usageMetadata":{"cachedContentTokenCount":30}}`

	t.Run("non-stream", func(t *testing.T) {
		_, usage, err := TransformGeminiToClaude([]byte(geminiBody), "gemini-3.1-pro-preview")
		require.NoError(t, err)
		require.NotNil(t, usage)
		require.Zero(t, usage.InputTokens)
		require.Equal(t, 30, usage.CacheReadInputTokens)
	})

	t.Run("stream", func(t *testing.T) {
		p := NewStreamingProcessor("gemini-3.1-pro-preview")
		out := p.ProcessLine(`data: {"response":` + geminiBody + `}`)
		require.True(t, strings.Contains(string(out), `"message_start"`))
		require.NotContains(t, string(out), `"input_tokens":-`, "message_start 的 input_tokens 不应为负")
		_, usage := p.Finish()
		require.NotNil(t, usage)
		require.Zero(t, usage.InputTokens)
		require.Equal(t, 30, usage.CacheReadInputTokens)
	})
}

func TestGeminiStreamingUsageAccumulatesPresentCounters(t *testing.T) {
	const first = `{"usageMetadata":{"promptTokenCount":1000,"cachedContentTokenCount":800,"candidatesTokenCount":5}}`
	for _, tc := range []struct {
		name  string
		usage string
		want  ClaudeUsage
	}{
		{"empty", `{}`, ClaudeUsage{InputTokens: 200, CacheReadInputTokens: 800, OutputTokens: 5}},
		{"null", `null`, ClaudeUsage{InputTokens: 200, CacheReadInputTokens: 800, OutputTokens: 5}},
		{"null counters and auxiliary field", `{"promptTokenCount":null,"cachedContentTokenCount":null,"trafficType":"ON_DEMAND"}`, ClaudeUsage{InputTokens: 200, CacheReadInputTokens: 800, OutputTokens: 5}},
		{"no cache counter", `{"promptTokenCount":1000,"candidatesTokenCount":20,"thoughtsTokenCount":10}`, ClaudeUsage{InputTokens: 200, CacheReadInputTokens: 800, OutputTokens: 30}},
		{"only candidates", `{"candidatesTokenCount":20}`, ClaudeUsage{InputTokens: 200, CacheReadInputTokens: 800, OutputTokens: 20}},
		{"explicit zero cache", `{"promptTokenCount":1000,"cachedContentTokenCount":0,"candidatesTokenCount":20}`, ClaudeUsage{InputTokens: 1000, OutputTokens: 20}},
		{"only image count", `{"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":12}]}`, ClaudeUsage{InputTokens: 200, CacheReadInputTokens: 800, OutputTokens: 5, ImageOutputTokens: 12}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewStreamingProcessor("gemini-4-hydrogen")
			start := p.ProcessLine(`data: {"response":` + first + `}`)
			require.Contains(t, string(start), `"cache_read_input_tokens":800`)
			delta := p.ProcessLine(`data: {"candidates":[{"finishReason":"STOP"}],"usageMetadata":` + tc.usage + `}`)
			require.Contains(t, string(delta), "event: message_delta")
			require.Contains(t, string(delta), "event: message_stop")
			end, finalUsage := p.Finish()
			require.Empty(t, end)
			require.Equal(t, &tc.want, finalUsage)
		})
	}
}

func TestGeminiStreamingUsageObservesFramesAfterFinish(t *testing.T) {
	p := NewStreamingProcessor("gemini-4-hydrogen")
	finished := p.ProcessLine(`data: {"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1000,"cachedContentTokenCount":800,"candidatesTokenCount":5,"thoughtsTokenCount":10,"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":12}]}}`)
	require.Contains(t, string(finished), "event: message_stop")
	tail := p.ProcessLine(`data: {"response":{"usageMetadata":{"candidatesTokenCount":20,"candidatesTokensDetails":[{"modality":"TEXT","tokenCount":20}]}}}`)
	require.Empty(t, tail)
	end, usage := p.Finish()
	require.Empty(t, end)
	require.Equal(t, &ClaudeUsage{InputTokens: 200, CacheReadInputTokens: 800, OutputTokens: 30, ImageOutputTokens: 12}, usage)
}
