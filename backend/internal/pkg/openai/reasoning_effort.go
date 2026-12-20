package openai

import (
	"regexp"
	"strings"
)

const codexMaxModel = "gpt-5.1-codex-max"

// IsCodexMaxModelName distinguishes a model ID from an effort suffix.
func IsCodexMaxModelName(model string) bool {
	return strings.TrimSuffix(CanonicalizeOpenAIModelAliasSpelling(model), "-openai-compact") == codexMaxModel
}

var effortSeparatorRemover = strings.NewReplacer("-", "", "_", "", " ", "")

// CanonicalEffort returns a fixed tier for supported request spellings.
// Unknown provider extensions are left to the caller. This is not validation
// of upstream capabilities or of the administrator's policy vocabulary.
func CanonicalEffort(raw string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	switch value {
	case "none":
		return "none"
	case "ultra":
		return "max"
	}
	value = effortSeparatorRemover.Replace(value)
	switch value {
	case "minimal", "low", "medium", "high", "xhigh", "max":
		return value
	case "extrahigh":
		return "xhigh"
	}
	return ""
}

var legacyOpenAIDateSuffix = regexp.MustCompile(`-[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// UsesLegacyXHighCap lists models for which an explicit max means xhigh.
// Unknown models retain the client's explicit max preference.
func UsesLegacyXHighCap(model string) bool {
	id := strings.TrimSuffix(CanonicalizeOpenAIModelAliasSpelling(model), "-openai-compact")
	if i := strings.LastIndexByte(id, '-'); i >= 0 && id != codexMaxModel {
		switch id[i+1:] {
		case "none", "minimal", "low", "medium", "high", "xhigh", "max":
			id = id[:i]
		}
	}
	id = legacyOpenAIDateSuffix.ReplaceAllString(id, "")
	switch id {
	case "gpt-5", "gpt-5-mini", "gpt-5-nano", "gpt-5-codex", "codex-mini-latest",
		"gpt-5.1", "gpt-5.1-codex", "gpt-5.1-codex-mini", codexMaxModel,
		"gpt-5.2", "gpt-5.2-codex", "gpt-5.2-pro",
		"gpt-5.3", "gpt-5.3-codex", "gpt-5.3-codex-spark",
		"gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano", "gpt-5.4-pro", "gpt-5.4-chat-latest",
		"gpt-5.5", "gpt-5.5-pro":
		return true
	default:
		return false
	}
}
