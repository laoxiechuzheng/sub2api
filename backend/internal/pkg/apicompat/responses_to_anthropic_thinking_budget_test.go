package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// #6569: Anthropic rejects thinking.budget_tokens >= max_tokens. The matrix
// covers the custom default and the explicit limits that need padding.
func TestResponsesToAnthropicRequestKeepsMaxTokensAboveThinkingBudget(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	tests := []struct {
		name          string
		effort        string
		maxOutput     *int
		wantBudget    int
		wantMaxTokens int
	}{
		{name: "medium default fits", effort: "medium", wantBudget: 4096, wantMaxTokens: 81920},
		{name: "high default fits", effort: "high", wantBudget: 10240, wantMaxTokens: 81920},
		{name: "high 8192 is raised", effort: "high", maxOutput: intPtr(8192), wantBudget: 10240, wantMaxTokens: 11240},
		{name: "high 10000 is raised", effort: "high", maxOutput: intPtr(10000), wantBudget: 10240, wantMaxTokens: 11240},
		{name: "high equal to budget is raised", effort: "high", maxOutput: intPtr(10240), wantBudget: 10240, wantMaxTokens: 11240},
		{name: "high 12000 already fits", effort: "high", maxOutput: intPtr(12000), wantBudget: 10240, wantMaxTokens: 12000},
		{name: "xhigh default fits", effort: "xhigh", wantBudget: 32768, wantMaxTokens: 81920},
		{name: "xhigh 32000 is raised", effort: "xhigh", maxOutput: intPtr(32000), wantBudget: 32768, wantMaxTokens: 33768},
		{name: "xhigh 64000 already fits", effort: "xhigh", maxOutput: intPtr(64000), wantBudget: 32768, wantMaxTokens: 64000},
		{name: "max default fits", effort: "max", wantBudget: 32768, wantMaxTokens: 81920},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
				Model:           "claude-opus-4-6",
				Input:           json.RawMessage(`"hi"`),
				MaxOutputTokens: tt.maxOutput,
				Reasoning:       &ResponsesReasoning{Effort: tt.effort},
			})

			require.NoError(t, err)
			require.NotNil(t, out.Thinking)
			require.Equal(t, "enabled", out.Thinking.Type)
			require.Equal(t, tt.wantBudget, out.Thinking.BudgetTokens)
			require.Equal(t, tt.wantMaxTokens, out.MaxTokens)
			require.Greater(t, out.MaxTokens, out.Thinking.BudgetTokens)
		})
	}
}

func TestResponsesToAnthropicRequestLeavesMaxTokensWithoutEnabledThinking(t *testing.T) {
	low, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model: "claude-opus-4-6", Input: json.RawMessage(`"hi"`), Reasoning: &ResponsesReasoning{Effort: "low"},
	})
	require.NoError(t, err)
	require.Nil(t, low.Thinking)
	require.Equal(t, 81920, low.MaxTokens)

	noReasoning, err := ResponsesToAnthropicRequest(&ResponsesRequest{Model: "claude-opus-4-6", Input: json.RawMessage(`"hi"`)})
	require.NoError(t, err)
	require.Nil(t, noReasoning.Thinking)
	require.Equal(t, 81920, noReasoning.MaxTokens)

	blank, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model: "claude-opus-4-6", Input: json.RawMessage(`"hi"`), Reasoning: &ResponsesReasoning{Effort: "  "},
	})
	require.NoError(t, err)
	require.Nil(t, blank.Thinking)
	require.Nil(t, blank.OutputConfig)
}

func TestEnsureMaxTokensAboveThinkingBudgetIgnoresNonEnabledThinking(t *testing.T) {
	adaptive := &AnthropicRequest{MaxTokens: 8192, Thinking: &AnthropicThinking{Type: "adaptive", BudgetTokens: 10240}}
	ensureMaxTokensAboveThinkingBudget(adaptive)
	require.Equal(t, 8192, adaptive.MaxTokens)

	ensureMaxTokensAboveThinkingBudget(nil)
	noThinking := &AnthropicRequest{MaxTokens: 100}
	ensureMaxTokensAboveThinkingBudget(noThinking)
	require.Equal(t, 100, noThinking.MaxTokens)
}

func TestResponsesToAnthropicModelEffort(t *testing.T) {
	for _, tc := range []struct {
		model, effort, want string
		budget              int
	}{
		{"claude-opus-4-5", "xhigh", "high", 10240},
		{"claude-opus-4-5", "max", "high", 10240},
		{"claude-opus-4-6", "xhigh", "max", 32768},
		{"claude-opus-4-6", "none", "", 0},
		{"claude-opus-4-6", "minimal", "low", 0},
		{"claude-opus-4-8", "xhigh", "xhigh", 24576},
		{"claude-opus-4-8", "max", "max", 32768},
		{"claude-opus-5", "xhigh", "xhigh", 24576},
		{"claude-opus-5", "max", "max", 32768},
		{"claude-sonnet-4-5", "minimal", "low", 0},
		{"anthropic/claude-sonnet-4-5", "xhigh", "max", 32768},
		{"us.anthropic.claude-sonnet-4-5", "minimal", "low", 0},
		{"not-anthropic.claude-alias", "xhigh", "xhigh", 24576},
		{"glm-5.4", "minimal", "minimal", 0},
		{"client-alias", "xhigh", "xhigh", 24576},
	} {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			limit := 2048
			out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
				Model: tc.model, Input: json.RawMessage(`"hi"`), MaxOutputTokens: &limit,
				Reasoning: &ResponsesReasoning{Effort: tc.effort},
			})
			require.NoError(t, err)
			if tc.effort == "none" {
				require.Nil(t, out.OutputConfig)
				require.Equal(t, &AnthropicThinking{Type: "disabled"}, out.Thinking)
				require.Equal(t, limit, out.MaxTokens)
				return
			}
			require.NotNil(t, out.OutputConfig)
			require.Equal(t, tc.want, out.OutputConfig.Effort)
			if tc.budget == 0 {
				require.Nil(t, out.Thinking)
				require.Equal(t, limit, out.MaxTokens)
				return
			}
			require.Equal(t, &AnthropicThinking{Type: "enabled", BudgetTokens: tc.budget}, out.Thinking)
			require.Equal(t, tc.budget+thinkingBudgetMaxTokensPadding, out.MaxTokens)
		})
	}
}

func TestResponsesToAnthropicAdaptiveEffortValidation(t *testing.T) {
	for _, model := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-fable-5-2", "claude-mythos-5-2"} {
		_, err := ResponsesToAnthropicRequest(&ResponsesRequest{
			Model: model, Input: json.RawMessage(`"hi"`), Reasoning: &ResponsesReasoning{Effort: "minimal"},
		})
		require.ErrorContains(t, err, "reasoning effort", model)
	}
}
