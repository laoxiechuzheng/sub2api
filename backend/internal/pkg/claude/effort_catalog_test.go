package claude

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEffortLevelsForModel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		model string
		want  []string
	}{
		{model: "claude-opus-4-6", want: []string{"low", "medium", "high", "max"}},
		{model: "anthropic/claude-sonnet-4-6", want: []string{"low", "medium", "high", "max"}},
		{model: "claude-opus-5", want: []string{"low", "medium", "high", "xhigh", "max"}},
		{model: "anthropic/claude-opus-5.5", want: []string{"low", "medium", "high", "xhigh", "max"}},
		{model: "claude-sonnet-5-5", want: []string{"low", "medium", "high", "xhigh", "max"}},
		{model: "claude-haiku-5-5", want: []string{"low", "medium", "high", "xhigh", "max"}},
		{model: "anthropic/claude-haiku-5.5", want: []string{"low", "medium", "high", "xhigh", "max"}},
		{model: "us.anthropic.claude-haiku-5-5", want: []string{"low", "medium", "high", "xhigh", "max"}},
		{model: "us.anthropic.claude-sonnet-5-5", want: []string{"low", "medium", "high", "xhigh", "max"}},
		{model: "claude-opus-4-5-20251101", want: []string{"low", "medium", "high"}},
		{model: "claude-haiku-4-5-20251001", want: nil},
		{model: "gpt-5.6", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, EffortLevelsForModel(tt.model))
		})
	}
}

func TestIsOpus55OpenRouterExactAlias(t *testing.T) {
	t.Parallel()
	for _, model := range []string{"claude-opus-5-5", "anthropic/claude-opus-5.5"} {
		require.True(t, IsOpus55(model), model)
	}
	for _, model := range []string{"claude-opus-5", "anthropic/claude-opus-5.6", "anthropic/claude-opus-5.5-preview"} {
		require.False(t, IsOpus55(model), model)
	}
}

func TestIsSonnet55(t *testing.T) {
	t.Parallel()
	for _, model := range []string{
		"claude-sonnet-5-5",
		"anthropic/claude-sonnet-5.5",
		"anthropic.claude-sonnet-5-5",
		"us.anthropic.claude-sonnet-5-5",
		"us-gov.anthropic.claude-sonnet-5-5",
		"global.anthropic.claude-sonnet-5-5-thinking",
	} {
		require.True(t, IsSonnet55(model), model)
	}
	for _, model := range []string{"claude-sonnet-5", "claude-sonnet-5-5-preview", "claude-opus-5-5"} {
		require.False(t, IsSonnet55(model), model)
	}
}

func TestIsHaiku55(t *testing.T) {
	t.Parallel()
	for _, model := range []string{
		"claude-haiku-5-5",
		"anthropic/claude-haiku-5.5",
		"anthropic.claude-haiku-5-5",
		"us.anthropic.claude-haiku-5-5",
		"global.anthropic.claude-haiku-5-5-thinking",
	} {
		require.True(t, IsHaiku55(model), model)
	}
	for _, model := range []string{"claude-haiku-5", "claude-haiku-4-5", "claude-haiku-4-5-20251001", "claude-sonnet-5-5", "claude-opus-5-5"} {
		require.False(t, IsHaiku55(model), model)
	}
}

func TestClampEffortForModel(t *testing.T) {
	for _, tc := range []struct{ model, raw, want string }{
		{"us.anthropic.claude-opus-4-5-20251101-v1:0", "max", "high"},
		{"claude-opus-4-5@20251101", "max", "high"},
		{"claude-opus-4-5", "X-HIGH", "high"},
		{"claude-sonnet-4-6-thinking", "extrahigh", "max"},
		{"claude-mythos-preview", "xhigh", "max"},
		{"claude-opus-4-7", " XHIGH ", "xhigh"},
		{"claude-opus-5", "ultra", "max"},
		{"claude-haiku-5-5", "minimal", "low"},
		{"claude-opus-5", "none", ""},
		{"claude-opus-5", "unknown", ""},
		{"gemini-4-carbon", "max", ""},
	} {
		got, ok := ClampEffortForModel(tc.model, tc.raw)
		require.Equal(t, tc.want, got, tc.model)
		require.Equal(t, tc.want != "", ok, tc.model)
	}
}

func TestR1ClaudeDottedModel(t *testing.T) {
	for _, pair := range [][2]string{{"opus-4.5", "opus-4-5"}, {"sonnet-4.6", "sonnet-4-6"}, {"opus-4.6", "opus-4-6"}, {"opus-4.7", "opus-4-7"}, {"opus-4.8", "opus-4-8"}, {"opus-5.5", "opus-5-5"}, {"fable-5.2", "fable-5-2"}, {"mythos-5.2", "mythos-5-2"}} {
		for _, prefix := range []string{"", "anthropic/", "us.anthropic."} {
			for _, effort := range []string{"minimal", "low", "medium", "high", "xhigh", "max"} {
				want, known := ClampEffortForModel("claude-"+pair[1], effort)
				require.True(t, known)
				got, ok := ClampEffortForModel(prefix+"claude-"+pair[0], effort)
				require.True(t, ok, pair[0])
				require.Equal(t, want, got)
			}
		}
	}
	require.Nil(t, EffortLevelsForModel("thirdparty-opus-4.7"))
}
