package antigravity

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCarbonGenerationThinkingLevels(t *testing.T) {
	for _, tc := range []struct {
		name, body, level string
		thoughts          bool
	}{
		{"default", `{}`, "", false},
		{"low", `{"output_config":{"effort":"low"}}`, "low", false},
		{"medium", `{"output_config":{"effort":"medium"}}`, "medium", false},
		{"high", `{"output_config":{"effort":"high"}}`, "high", false},
		{"disabled wins", `{"thinking":{"type":"disabled"},"output_config":{"effort":"high"}}`, "low", false},
		{"low budget", `{"thinking":{"type":"enabled","budget_tokens":1024}}`, "low", true},
		{"medium budget", `{"thinking":{"type":"enabled","budget_tokens":4096}}`, "medium", true},
		{"high budget", `{"thinking":{"type":"enabled","budget_tokens":32768}}`, "high", true},
		{"adaptive default", `{"thinking":{"type":"adaptive"}}`, "", true},
		{"effort wins", `{"thinking":{"type":"enabled","budget_tokens":32768},"output_config":{"effort":"medium"}}`, "medium", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req ClaudeRequest
			require.NoError(t, json.Unmarshal([]byte(tc.body), &req))
			req.Model = "gemini-4-carbon"
			req.MaxTokens = 1000
			config := buildGenerationConfig(&req)
			data, err := json.Marshal(config)
			require.NoError(t, err)
			require.NotContains(t, string(data), "thinkingBudget")
			require.Equal(t, 1000, config.MaxOutputTokens, "Carbon budgets must not raise output limits")
			if tc.level == "" && !tc.thoughts {
				require.Nil(t, config.ThinkingConfig)
				return
			}
			require.NotNil(t, config.ThinkingConfig)
			require.Equal(t, tc.level, config.ThinkingConfig.ThinkingLevel)
			require.Equal(t, tc.thoughts, config.ThinkingConfig.IncludeThoughts)
		})
	}
}

func TestCarbonTierPreservesUpstreamSelection(t *testing.T) {
	for _, tier := range []string{"low", "medium", "high"} {
		cfg := buildGenerationConfig(&ClaudeRequest{Model: "gemini-4-carbon-" + tier, Thinking: &ThinkingConfig{Type: "enabled", BudgetTokens: 32768}, OutputConfig: &ClaudeOutputConfig{Effort: "low"}})
		require.NotNil(t, cfg.ThinkingConfig)
		require.True(t, cfg.ThinkingConfig.IncludeThoughts)
		require.Empty(t, cfg.ThinkingConfig.ThinkingLevel)
		require.Zero(t, cfg.ThinkingConfig.ThinkingBudget)
	}
	// Other models retain the existing budget behavior.
	cfg := buildGenerationConfig(&ClaudeRequest{Model: "claude-sonnet-4-6", Thinking: &ThinkingConfig{Type: "enabled", BudgetTokens: 4096}})
	require.Equal(t, 4096, cfg.ThinkingConfig.ThinkingBudget)
	require.Empty(t, cfg.ThinkingConfig.ThinkingLevel)
}

func TestCarbonTransformUsesMappedModelForThinking(t *testing.T) {
	req := &ClaudeRequest{Model: "client-alias", MaxTokens: 4096, Messages: []ClaudeMessage{{Role: "user", Content: json.RawMessage(`"hello"`)}}, Thinking: &ThinkingConfig{Type: "enabled", BudgetTokens: 4096}}
	data, err := TransformClaudeToGeminiWithOptions(req, "project", "gemini-4-carbon", TransformOptions{})
	require.NoError(t, err)
	require.Contains(t, string(data), `"thinkingLevel":"medium"`)
	require.NotContains(t, string(data), `thinkingBudget`)
	require.NotContains(t, string(data), `stopSequences`)
}

func TestGeminiBareModelEffort(t *testing.T) {
	for _, tc := range []struct{ model, raw, want string }{
		{"gemini-4-neon", "medium", "medium"}, {"gemini-4-hydrogen", "max", "xhigh"},
		{"gemini-helium", "minimal", "minimal"}, {"gemini-4-helium", "xhigh", "xhigh"},
		{"gemini-4-argon", "max", "high"}, {"gemini-3-pro", "medium", "high"},
		{"gemini-3.8-flash", "minimal", "minimal"}, {"gemini-4-flash", "minimal", "low"},
		{"gemini-4-neon-flash-preview", "minimal", "low"},
	} {
		cfg := buildGenerationConfig(&ClaudeRequest{Model: tc.model, OutputConfig: &ClaudeOutputConfig{Effort: tc.raw}})
		require.NotNil(t, cfg.ThinkingConfig, tc.model)
		require.Equal(t, tc.want, cfg.ThinkingConfig.ThinkingLevel, tc.model)
		require.Zero(t, cfg.ThinkingConfig.ThinkingBudget)
	}
}

func TestClaudeAdaptiveExplicitEffortBudget(t *testing.T) {
	for _, tc := range []struct {
		model, raw string
		budget     int
	}{
		{"claude-opus-5-5", "low", 1024}, {"claude-opus-5", "medium", 8192},
		{"claude-opus-5", "high", 24576}, {"claude-sonnet-4-6", "high", 10240},
		{"claude-opus-4-7", "xhigh", 24576}, {"claude-opus-4-6", "xhigh", 32768},
		{"claude-opus-4-5", "max", 10240}, {"claude-opus-5", "max", 32768},
	} {
		for _, thinking := range []*ThinkingConfig{nil, {Type: "adaptive"}} {
			cfg := buildGenerationConfig(&ClaudeRequest{Model: tc.model, MaxTokens: 256, Thinking: thinking, OutputConfig: &ClaudeOutputConfig{Effort: tc.raw}})
			require.NotNil(t, cfg.ThinkingConfig)
			require.Equal(t, tc.budget, cfg.ThinkingConfig.ThinkingBudget, tc.model)
			require.Greater(t, cfg.MaxOutputTokens, tc.budget)
		}
	}
}
