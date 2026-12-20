package claude

import (
	"slices"
	"strings"
	"unicode"
)

var (
	effortLowMediumHigh         = []string{"low", "medium", "high"}
	effortLowMediumHighMax      = []string{"low", "medium", "high", "max"}
	effortLowMediumHighXHighMax = []string{"low", "medium", "high", "xhigh", "max"}
)

var effortFamilies = []struct {
	family string
	levels []string
}{
	{family: "claude-mythos-preview", levels: effortLowMediumHighMax},
	{family: "claude-mythos-5", levels: effortLowMediumHighXHighMax},
	{family: "claude-fable-5", levels: effortLowMediumHighXHighMax},
	{family: "claude-sonnet-4-6", levels: effortLowMediumHighMax},
	{family: "claude-sonnet-5-5", levels: effortLowMediumHighXHighMax},
	{family: "claude-sonnet-5", levels: effortLowMediumHighXHighMax},
	{family: "claude-opus-4-8", levels: effortLowMediumHighXHighMax},
	{family: "claude-opus-4-7", levels: effortLowMediumHighXHighMax},
	{family: "claude-opus-4-6", levels: effortLowMediumHighMax},
	{family: "claude-opus-4-5", levels: effortLowMediumHigh},
	{family: "claude-opus-5-5", levels: effortLowMediumHighXHighMax},
	{family: "claude-opus-5", levels: effortLowMediumHighXHighMax},
	{family: "claude-haiku-5-5", levels: effortLowMediumHighXHighMax},
}

// EffortLevelsForModel returns the output_config.effort values accepted by a
// Claude model, ordered from the lightest to the deepest reasoning level.
func EffortLevelsForModel(model string) []string {
	id := normalizeEffortModelID(model)
	for _, entry := range effortFamilies {
		if id == entry.family || strings.HasPrefix(id, entry.family+"-") {
			return append([]string(nil), entry.levels...)
		}
	}
	return nil
}

// ClampEffortForModel resolves explicit effort against the target catalog.
// Callers handle disabled thinking and protocol-specific validation separately.
func ClampEffortForModel(model, effort string) (string, bool) {
	levels := EffortLevelsForModel(model)
	if len(levels) == 0 {
		return "", false
	}
	effort = strings.ToLower(strings.TrimSpace(effort))
	switch effort {
	case "extrahigh", "x-high":
		effort = "xhigh"
	case "ultra":
		effort = "max"
	}
	if slices.Contains(levels, effort) {
		return effort, true
	}
	switch effort {
	case "minimal":
		return levels[0], true
	case "xhigh", "max":
		return levels[len(levels)-1], true
	}
	return "", false
}

// ClampEffortWithCeiling applies a previously evaluated policy limit without
// evaluating its (possibly non-idempotent) mappings again.
func ClampEffortWithCeiling(model, effort, ceiling string) (string, bool) {
	resolved, ok := ClampEffortForModel(model, effort)
	if !ok || ceiling == "" {
		return resolved, ok
	}
	capRank := slices.Index(effortLowMediumHighXHighMax, ceiling)
	if capRank >= 0 && slices.Index(effortLowMediumHighXHighMax, resolved) > capRank {
		levels := EffortLevelsForModel(model)
		for i := len(levels) - 1; i >= 0; i-- {
			if slices.Index(effortLowMediumHighXHighMax, levels[i]) <= capRank {
				return levels[i], true
			}
		}
	}
	return resolved, true
}

// IsOpus55 identifies the fixed Opus 5.5 ID after provider/local suffix normalization.
func IsOpus55(model string) bool {
	return normalizeEffortModelID(model) == "claude-opus-5-5"
}

// IsSonnet55 identifies the fixed Sonnet 5.5 ID after provider/local suffix normalization.
func IsSonnet55(model string) bool {
	return normalizeEffortModelID(model) == "claude-sonnet-5-5"
}

// IsHaiku55 identifies the fixed Haiku 5.5 ID after provider/local suffix normalization.
func IsHaiku55(model string) bool {
	return normalizeEffortModelID(model) == "claude-haiku-5-5"
}

// IsFable52 identifies Fable 5.2 after provider/local suffix normalization.
func IsFable52(model string) bool {
	return normalizeEffortModelID(model) == "claude-fable-5-2"
}

// IsMythos52 identifies Mythos 5.2 after provider/local suffix normalization.
func IsMythos52(model string) bool {
	return normalizeEffortModelID(model) == "claude-mythos-5-2"
}

func normalizeEffortModelID(model string) string {
	id := strings.ToLower(strings.TrimSpace(model))
	id = strings.TrimPrefix(id, "models/")
	if slash := strings.IndexByte(id, '/'); slash >= 0 {
		id = strings.TrimPrefix(strings.TrimSpace(id[slash+1:]), "models/")
	}
	for _, prefix := range []string{"us.", "eu.", "apac.", "jp.", "au.", "us-gov.", "global."} {
		id = strings.TrimPrefix(id, prefix)
	}
	id = strings.TrimPrefix(id, "anthropic.")
	id = strings.TrimSuffix(id, "-thinking")
	if mapped, ok := ModelIDReverseOverrides[id]; ok {
		id = mapped
	}
	if len(id) >= 9 {
		suffix := id[len(id)-9:]
		if suffix[0] == '-' || suffix[0] == '@' {
			digits := true
			for _, r := range suffix[1:] {
				if !unicode.IsDigit(r) {
					digits = false
					break
				}
			}
			if digits {
				id = id[:len(id)-9]
			}
		}
	}
	// Restrict dotted aliases to published versions. In particular, a 5.5
	// preview must not inherit the fixed 5.5 validation contract.
	switch id {
	case "claude-opus-5.5", "claude-sonnet-5.5", "claude-haiku-5.5", "claude-fable-5.2", "claude-mythos-5.2":
		return strings.Replace(id, ".", "-", 1)
	}
	if strings.Contains(id, "-4.") {
		base, _, _ := strings.Cut(id, "-4.")
		version, _, _ := strings.Cut(strings.TrimPrefix(id, base+"-4."), "-")
		switch base + "-4." + version {
		case "claude-opus-4.5", "claude-opus-4.6", "claude-opus-4.7", "claude-opus-4.8", "claude-sonnet-4.6":
			return strings.Replace(id, "-4.", "-4-", 1)
		}
	}
	return id
}
