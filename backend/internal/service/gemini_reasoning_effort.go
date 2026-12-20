package service

import (
	"context"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Resolve each JSON key independently because clients also mix naming styles.
func geminiThinkingFields(body []byte) (string, gjson.Result, gjson.Result) {
	generation := "generationConfig"
	config := gjson.GetBytes(body, generation)
	if !config.Exists() {
		generation = "generation_config"
		config = gjson.GetBytes(body, generation)
	}
	key := "thinkingConfig"
	thinking := config.Get(key)
	if !thinking.Exists() {
		key = "thinking_config"
		thinking = config.Get(key)
	}
	path := generation + "." + key + "."
	field := "thinkingLevel"
	level := thinking.Get(field)
	if !level.Exists() {
		field = "thinking_level"
		level = thinking.Get(field)
	}
	budget := thinking.Get("thinkingBudget")
	if !budget.Exists() {
		budget = thinking.Get("thinking_budget")
	}
	return path + field, level, budget
}

// A fixed variant already selects the tier. On bare models normalize only an
// explicit level, leaving native budget and includeThoughts behavior intact.
func normalizeNativeGeminiLevel(body []byte, model string) []byte {
	path, level, _ := geminiThinkingFields(body)
	if !level.Exists() {
		return body
	}
	if geminiModelNameCarriesThinkingTier(model) {
		if out, err := sjson.DeleteBytes(body, path); err == nil {
			return out
		}
	} else if geminiThinkingParamForModel(model) == geminiThinkingParamLevel {
		tier := strings.ToLower(strings.TrimSpace(level.String()))
		if resolved := geminiThinkingLevelFor(model, claudeThinkingIntent{tier: tier}); resolved != "" && resolved != tier {
			if out, err := sjson.SetBytes(body, path, resolved); err == nil {
				return out
			}
		}
	}
	return body
}

func forwardedGeminiEffort(model string, body []byte) *string {
	if geminiModelNameCarriesThinkingTier(model) {
		name := strings.ToLower(strings.TrimSpace(model))
		tier := name[strings.LastIndexByte(name, '-')+1:]
		if tier == "tiered" {
			return nil
		}
		return &tier
	}
	return extractGeminiReasoningEffortFromBody(body)
}

// extractGeminiReasoningEffortFromBody reads only an explicit level from the
// forwarded Gemini request. A budget or an omitted level does not define a
// billing level, even when the upstream model enables thinking by default.
func extractGeminiReasoningEffortFromBody(body []byte) *string {
	_, level, _ := geminiThinkingFields(body)
	effort := strings.ToLower(strings.TrimSpace(level.String()))
	switch effort {
	case "minimal", "low", "medium", "high", "xhigh", "max":
		return &effort
	default:
		return nil
	}
}

// Prefer the original client effort captured before group policy rewrites.
// Direct service callers may only have the pre-conversion request body.
func geminiRequestedEffort(ctx context.Context, body []byte) *string {
	if requested := RequestedReasoningEffortFromContext(ctx); requested != nil {
		return requested
	}
	if requested := CanonicalRequestedReasoningEffort(body); requested != nil {
		return requested
	}
	return extractGeminiReasoningEffortFromBody(body)
}
