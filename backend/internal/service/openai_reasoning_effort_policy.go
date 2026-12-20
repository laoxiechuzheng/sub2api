package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	maxReasoningEffortMappings = 64
	maxReasoningEffortValueLen = 64
	maxReasoningEffortModelLen = 200

	// ReasoningEffortOverLimitDowngrade rewrites values above the ceiling.
	ReasoningEffortOverLimitDowngrade = "downgrade"
	// ReasoningEffortOverLimitDeny rejects the request when the ceiling is exceeded.
	ReasoningEffortOverLimitDeny = "deny"
	// ReasoningEffortMappingDeny is a mapping target that rejects the request
	// when the matching source reasoning effort is present.
	ReasoningEffortMappingDeny = "deny"
)

var openAIReasoningEffortValues = []string{"minimal", "low", "medium", "high", "xhigh", "max"}
var anthropicReasoningEffortValues = []string{"low", "medium", "high", "xhigh", "max"}

// Request aliases must participate in caps without widening the admin API.
func canonicalRequestedEffort(raw string) string { return openai.CanonicalEffort(raw) }

func claudeEffortCeiling(ctx context.Context, parsed *ParsedRequest) string {
	if parsed != nil && parsed.Group != nil {
		return NormalizeMaxReasoningEffort(parsed.Group.MaxReasoningEffort)
	}
	if ctx != nil {
		if policy, ok := ctx.Value(openAIReasoningEffortPolicyContextKey{}).(openAIReasoningEffortPolicy); ok {
			return NormalizeMaxReasoningEffort(policy.maxEffort)
		}
		if group, _ := ctx.Value(ctxkey.Group).(*Group); group != nil {
			return NormalizeMaxReasoningEffort(group.MaxReasoningEffort)
		}
	}
	return ""
}

func normalizeReasoningEffortMappingSource(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "none") {
		return "none"
	}
	return NormalizeMaxReasoningEffort(raw)
}

func normalizeReasoningEffortMappingTarget(raw string) string {
	if isReasoningEffortMappingDeny(raw) {
		return ReasoningEffortMappingDeny
	}
	return NormalizeMaxReasoningEffort(raw)
}

func isReasoningEffortMappingDeny(raw string) bool {
	return strings.EqualFold(strings.TrimSpace(raw), ReasoningEffortMappingDeny)
}

type openAIReasoningEffortPolicyContextKey struct{}
type requestedReasoningEffortContextKey struct{}

type openAIReasoningEffortPolicy struct {
	model string
	// Explicit Messages intent is evaluated before either bridge can rewrite
	// the model or clamp the tier. Both bridges consume the same decision.
	messagesRewrite string
	messagesDenied  error
	maxEffort       string
	overLimit       string
	mappings        []ReasoningEffortMapping
}

// ReasoningEffortOverLimitError is returned when a group policy is set to deny
// requests whose explicit reasoning effort exceeds the ceiling.
type ReasoningEffortOverLimitError struct {
	Requested string
	Max       string
}

func (e *ReasoningEffortOverLimitError) Error() string {
	if e == nil {
		return "reasoning effort exceeds this group's limit"
	}
	requested := strings.TrimSpace(e.Requested)
	max := strings.TrimSpace(e.Max)
	if requested == "" && max == "" {
		return "reasoning effort exceeds this group's limit"
	}
	if requested == "" {
		return fmt.Sprintf("reasoning effort exceeds this group's limit of %q", max)
	}
	if max == "" {
		return fmt.Sprintf("reasoning effort %q exceeds this group's limit", requested)
	}
	return fmt.Sprintf("reasoning effort %q exceeds this group's limit of %q", requested, max)
}

// ReasoningEffortMappingDeniedError is returned when a group mapping target is
// set to deny the explicit reasoning effort on the request.
type ReasoningEffortMappingDeniedError struct {
	Requested string
}

func (e *ReasoningEffortMappingDeniedError) Error() string {
	if e == nil {
		return "reasoning effort is denied by this group's mapping policy"
	}
	requested := strings.TrimSpace(e.Requested)
	if requested == "" {
		return "reasoning effort is denied by this group's mapping policy"
	}
	return fmt.Sprintf("reasoning effort %q is denied by this group's mapping policy", requested)
}

// IsReasoningEffortPolicyDenied reports whether err is a local reasoning-effort
// policy rejection (ceiling deny or mapping deny).
func IsReasoningEffortPolicyDenied(err error) bool {
	if err == nil {
		return false
	}
	var overLimit *ReasoningEffortOverLimitError
	if errors.As(err, &overLimit) {
		return true
	}
	var mappingDenied *ReasoningEffortMappingDeniedError
	return errors.As(err, &mappingDenied)
}

// NormalizeMaxReasoningEffort validates a configured limit. Do not accept
// request-only aliases such as ultra in administrator settings.
func NormalizeMaxReasoningEffort(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "ultra") {
		return ""
	}
	value := openai.CanonicalEffort(raw)
	if value == "none" {
		return ""
	}
	return value
}

func reasoningEffortValuesForPlatform(platform string) []string {
	switch platform {
	case PlatformOpenAI, PlatformComposite:
		return openAIReasoningEffortValues
	case PlatformAnthropic:
		return anthropicReasoningEffortValues
	default:
		return nil
	}
}

func normalizeMaxReasoningEffortForPlatform(platform, raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}

	allowedValues := reasoningEffortValuesForPlatform(platform)
	if len(allowedValues) == 0 {
		return "", fmt.Errorf(
			"reasoning effort policy is only supported for platforms %q, %q, and %q",
			PlatformAnthropic,
			PlatformOpenAI,
			PlatformComposite,
		)
	}

	value := NormalizeMaxReasoningEffort(raw)
	for _, allowed := range allowedValues {
		if value == allowed {
			return value, nil
		}
	}
	return "", fmt.Errorf(
		"reasoning effort %q is not supported for platform %q; allowed values: %s",
		raw,
		platform,
		strings.Join(allowedValues, ", "),
	)
}

// NormalizeMaxReasoningEffortOverLimit canonicalizes the over-limit action.
// Empty means the historical default: automatically downgrade to the ceiling.
func NormalizeMaxReasoningEffortOverLimit(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ReasoningEffortOverLimitDowngrade:
		return ReasoningEffortOverLimitDowngrade
	case ReasoningEffortOverLimitDeny:
		return ReasoningEffortOverLimitDeny
	default:
		return ""
	}
}

func normalizeMaxReasoningEffortOverLimitForPlatform(platform, raw string) (string, error) {
	value := NormalizeMaxReasoningEffortOverLimit(raw)
	if value == "" {
		return "", fmt.Errorf(
			"reasoning effort over-limit action %q is not supported; allowed values: %s, %s",
			raw,
			ReasoningEffortOverLimitDowngrade,
			ReasoningEffortOverLimitDeny,
		)
	}
	if value == ReasoningEffortOverLimitDowngrade {
		return value, nil
	}
	if len(reasoningEffortValuesForPlatform(platform)) == 0 {
		return "", fmt.Errorf(
			"reasoning effort policy is only supported for platforms %q, %q, and %q",
			PlatformAnthropic,
			PlatformOpenAI,
			PlatformComposite,
		)
	}
	return value, nil
}

func reasoningEffortRank(raw string) (int, bool) {
	switch NormalizeMaxReasoningEffort(raw) {
	case "minimal":
		return 1, true
	case "low":
		return 2, true
	case "medium":
		return 3, true
	case "high":
		return 4, true
	case "xhigh":
		return 5, true
	case "max":
		return 6, true
	default:
		return 0, false
	}
}

func normalizeReasoningEffortMatchType(matchType, model string) (string, error) {
	model = strings.TrimSpace(model)
	matchType = strings.ToLower(strings.TrimSpace(matchType))
	if model == "" {
		return "", nil
	}
	switch matchType {
	case "", domain.ReasoningEffortMatchExact:
		return domain.ReasoningEffortMatchExact, nil
	case domain.ReasoningEffortMatchPrefix:
		return domain.ReasoningEffortMatchPrefix, nil
	case domain.ReasoningEffortMatchSuffix:
		return domain.ReasoningEffortMatchSuffix, nil
	default:
		return "", fmt.Errorf("invalid match_type %q", matchType)
	}
}

func reasoningEffortMappingDuplicateKey(from, matchType, model string) string {
	return from + "\x00" + matchType + "\x00" + strings.ToLower(strings.TrimSpace(model))
}

func requestModelMatchesReasoningEffortMapping(requestModel, matchType, mappingModel string) bool {
	scope := strings.ToLower(strings.TrimSpace(mappingModel))
	req := strings.ToLower(strings.TrimSpace(requestModel))
	switch matchType {
	case "":
		return true
	case domain.ReasoningEffortMatchExact:
		return scope != "" && scope == req
	case domain.ReasoningEffortMatchPrefix:
		return scope != "" && req != "" && strings.HasPrefix(req, scope)
	case domain.ReasoningEffortMatchSuffix:
		return scope != "" && req != "" && strings.HasSuffix(req, scope)
	default:
		return false
	}
}

func selectReasoningEffortMapping(mappings []ReasoningEffortMapping, from, requestModel string) (ReasoningEffortMapping, bool) {
	type candidate struct {
		mapping       ReasoningEffortMapping
		matchStrength int
		patternLen    int
		index         int
	}
	candidates := make([]candidate, 0, len(mappings))
	for i, mapping := range mappings {
		if normalizeReasoningEffortMappingSource(mapping.From) != from {
			continue
		}
		model := strings.TrimSpace(mapping.Model)
		matchType, err := normalizeReasoningEffortMatchType(mapping.MatchType, model)
		if err != nil {
			continue
		}
		if !requestModelMatchesReasoningEffortMapping(requestModel, matchType, model) {
			continue
		}
		strength := 1
		patternLen := 0
		switch matchType {
		case domain.ReasoningEffortMatchExact:
			strength = 3
		case domain.ReasoningEffortMatchPrefix, domain.ReasoningEffortMatchSuffix:
			strength = 2
			patternLen = len(strings.ToLower(model))
		}
		candidates = append(candidates, candidate{
			mapping:       mapping,
			matchStrength: strength,
			patternLen:    patternLen,
			index:         i,
		})
	}
	if len(candidates) == 0 {
		return ReasoningEffortMapping{}, false
	}
	best := candidates[0]
	for _, item := range candidates[1:] {
		if item.matchStrength != best.matchStrength {
			if item.matchStrength > best.matchStrength {
				best = item
			}
			continue
		}
		if item.patternLen != best.patternLen {
			if item.patternLen > best.patternLen {
				best = item
			}
			continue
		}
		if item.index < best.index {
			best = item
		}
	}
	return best.mapping, true
}

// NormalizeReasoningEffortMappings validates group mapping rules against the
// fixed effort values supported by the selected platform. Optional model scopes are
// canonicalized to exact/prefix/suffix match; empty type and model keep the
// global all-models rule.
func NormalizeReasoningEffortMappings(platform string, raw []ReasoningEffortMapping) ([]ReasoningEffortMapping, error) {
	if len(raw) > maxReasoningEffortMappings {
		return nil, fmt.Errorf("reasoning effort mappings cannot exceed %d entries", maxReasoningEffortMappings)
	}

	normalized := make([]ReasoningEffortMapping, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for i, mapping := range raw {
		from := normalizeReasoningEffortMappingSource(mapping.From)
		to := normalizeReasoningEffortMappingTarget(mapping.To)
		if from == "" || to == "" {
			return nil, fmt.Errorf("reasoning effort mapping %d contains an empty or unknown value", i+1)
		}
		if len(from) > maxReasoningEffortValueLen || len(to) > maxReasoningEffortValueLen {
			return nil, fmt.Errorf("reasoning effort mapping %d values cannot exceed %d characters", i+1, maxReasoningEffortValueLen)
		}
		if from != "none" {
			if _, err := normalizeMaxReasoningEffortForPlatform(platform, from); err != nil {
				return nil, fmt.Errorf("reasoning effort mapping %d source: %w", i+1, err)
			}
		} else if len(reasoningEffortValuesForPlatform(platform)) == 0 {
			return nil, fmt.Errorf(
				"reasoning effort mapping %d source: reasoning effort policy is only supported for platforms %q, %q, and %q",
				i+1, PlatformAnthropic, PlatformOpenAI, PlatformComposite,
			)
		}
		if to != ReasoningEffortMappingDeny {
			if _, err := normalizeMaxReasoningEffortForPlatform(platform, to); err != nil {
				return nil, fmt.Errorf("reasoning effort mapping %d target: %w", i+1, err)
			}
		} else if len(reasoningEffortValuesForPlatform(platform)) == 0 {
			return nil, fmt.Errorf(
				"reasoning effort mapping %d target: reasoning effort policy is only supported for platforms %q, %q, and %q",
				i+1,
				PlatformAnthropic,
				PlatformOpenAI,
				PlatformComposite,
			)
		}
		model := strings.TrimSpace(mapping.Model)
		if len(model) > maxReasoningEffortModelLen {
			return nil, fmt.Errorf("reasoning effort mapping %d model cannot exceed %d characters", i+1, maxReasoningEffortModelLen)
		}
		matchType, err := normalizeReasoningEffortMatchType(mapping.MatchType, model)
		if err != nil {
			return nil, fmt.Errorf("reasoning effort mapping %d: %w", i+1, err)
		}
		key := reasoningEffortMappingDuplicateKey(from, matchType, model)
		if _, exists := seen[key]; exists {
			if model == "" {
				return nil, fmt.Errorf("duplicate reasoning effort mapping source %q", from)
			}
			return nil, fmt.Errorf("duplicate reasoning effort mapping source %q for %s model %q", from, matchType, strings.ToLower(model))
		}
		seen[key] = struct{}{}
		normalized = append(normalized, ReasoningEffortMapping{
			From:      from,
			To:        to,
			MatchType: matchType,
			Model:     model,
		})
	}
	return normalized, nil
}

// WithRequestedReasoningEffort stores the client-requested effort captured from
// the inbound body before group policy or model-family remapping.
func WithRequestedReasoningEffort(ctx context.Context, effort string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	effort = strings.TrimSpace(effort)
	if effort == "" {
		return ctx
	}
	return context.WithValue(ctx, requestedReasoningEffortContextKey{}, effort)
}

// RequestedReasoningEffortFromContext returns the inbound requested effort bound
// to ctx, or nil when none was captured.
func RequestedReasoningEffortFromContext(ctx context.Context) *string {
	if ctx == nil {
		return nil
	}
	value, ok := ctx.Value(requestedReasoningEffortContextKey{}).(string)
	if !ok {
		return nil
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

// WithOpenAIReasoningEffortPolicy binds a group policy to a request after its
// concrete target platform has been resolved to OpenAI. The policy is copied so
// retries and asynchronous forwarding cannot observe later slice mutations.
func WithOpenAIReasoningEffortPolicy(ctx context.Context, maxEffort string, mappings []ReasoningEffortMapping, overLimit string) context.Context {
	return bindReasoningEffortPolicy(ctx, openAIReasoningEffortPolicy{maxEffort: maxEffort, mappings: mappings, overLimit: overLimit})
}

func bindReasoningEffortPolicy(ctx context.Context, policy openAIReasoningEffortPolicy) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	policy.mappings = append([]ReasoningEffortMapping(nil), policy.mappings...)
	return context.WithValue(ctx, openAIReasoningEffortPolicyContextKey{}, policy)
}

// WithOpenAIReasoningEffortPolicyForMessages preserves ordinary bridge defaults,
// but retains ceilings and none mappings for explicitly disabled thinking.
func WithOpenAIReasoningEffortPolicyForMessages(ctx context.Context, body []byte, maxEffort string, mappings []ReasoningEffortMapping, overLimit string) context.Context {
	policy := openAIReasoningEffortPolicy{maxEffort: maxEffort, mappings: mappings, overLimit: overLimit}
	model := strings.TrimSpace(gjson.GetBytes(body, "model").Str)
	disabled := gjson.GetBytes(body, "thinking.type").Str == "disabled"
	source := strings.TrimSpace(gjson.GetBytes(body, "output_config.effort").Str)
	if disabled {
		// The disabled bridge synthesizes none. Preserve existing terminal model
		// overrides for rules scoped to the resolved model if no client rule matches.
		source = "none"
		if _, matched := selectReasoningEffortMapping(mappings, source, model); !matched {
			return bindReasoningEffortPolicy(ctx, policy)
		}
	} else if source == "" {
		_, source, _ = splitOpenAICompatReasoningModel(model)
		if source == "" {
			// A bridge default (normally medium) is not a client preference.
			return WithOpenAIReasoningEffortPolicy(ctx, "", nil, "")
		}
	}
	if len(mappings) > 0 || maxEffort != "" {
		effective, changed, err := policy.evaluateEffort(source, model, false)
		policy.messagesDenied = err
		if changed {
			policy.messagesRewrite = effective
		}
		// Never map the converted value a second time. Keep the ceiling to
		// constrain a provider promotion (e.g. GLM 5.2 low -> high).
		policy.mappings = nil
	}
	return bindReasoningEffortPolicy(ctx, policy)
}

// ApplyOpenAIReasoningEffortPolicyFromContext applies a policy previously bound
// to the request. An unbound request is returned byte-for-byte unchanged.
func ApplyOpenAIReasoningEffortPolicyFromContext(ctx context.Context, body []byte) ([]byte, bool, error) {
	if ctx == nil {
		return body, false, nil
	}
	policy, ok := ctx.Value(openAIReasoningEffortPolicyContextKey{}).(openAIReasoningEffortPolicy)
	if !ok {
		return body, false, nil
	}
	if policy.messagesDenied != nil {
		return body, false, policy.messagesDenied
	}
	if policy.messagesRewrite != "" {
		for _, path := range []string{"reasoning.effort", "reasoning_effort", "output_config.effort"} {
			if field := gjson.GetBytes(body, path); field.Type == gjson.String {
				if field.Str == policy.messagesRewrite {
					return body, false, nil
				}
				updated, err := sjson.SetBytes(body, path, policy.messagesRewrite)
				return updated, err == nil, err
			}
		}
		return body, false, nil
	}
	return applyReasoningEffortPolicy(body, policy, false)
}

func mapReasoningEffort(raw string, mappings []ReasoningEffortMapping, requestModel string) (string, bool) {
	value := strings.TrimSpace(raw)
	canonical := canonicalRequestedEffort(value)
	if canonical == "" {
		return value, false
	}
	mapping, ok := selectReasoningEffortMapping(mappings, canonical, requestModel)
	if !ok {
		return value, false
	}
	return strings.TrimSpace(mapping.To), true
}

func sanitizeGroupReasoningEffortPolicy(group *Group) {
	if group == nil {
		return
	}
	maxEffort, maxErr := normalizeMaxReasoningEffortForPlatform(group.Platform, group.MaxReasoningEffort)
	mappings, mappingsErr := NormalizeReasoningEffortMappings(group.Platform, group.ReasoningEffortMappings)
	overLimit := NormalizeMaxReasoningEffortOverLimit(group.MaxReasoningEffortOverLimit)
	if maxErr != nil {
		maxEffort = ""
	}
	if mappingsErr != nil {
		mappings = []ReasoningEffortMapping{}
	}
	if overLimit == "" || (group.Platform != PlatformAnthropic && group.Platform != PlatformOpenAI && group.Platform != PlatformComposite) {
		overLimit = ReasoningEffortOverLimitDowngrade
	}
	group.MaxReasoningEffort = maxEffort
	group.MaxReasoningEffortOverLimit = overLimit
	group.ReasoningEffortMappings = mappings
}

// ApplyReasoningEffortPolicy applies one mapping (optionally scoped to
// the request model by exact name, prefix, or suffix) and then either caps
// known effort levels or rejects the request when the group is configured to
// deny values above the ceiling. A mapping whose target is deny rejects the
// request when that source value is present. Omitted values remain untouched
// so upstream defaults stay in control. It understands both OpenAI and
// Anthropic request field shapes, including Responses input[] configuration_update
// items used by Codex CLI for mid-session reasoning effort updates.
func ApplyReasoningEffortPolicy(body []byte, maxEffort string, mappings []ReasoningEffortMapping, overLimit string) ([]byte, bool, error) {
	return applyReasoningEffortPolicy(body, openAIReasoningEffortPolicy{maxEffort: maxEffort, mappings: mappings, overLimit: overLimit}, false)
}

func (policy openAIReasoningEffortPolicy) evaluateEffort(original, requestModel string, gpt63PersistentOnly bool) (string, bool, error) {
	maxRank, hasMax := reasoningEffortRank(policy.maxEffort)
	deny := hasMax && NormalizeMaxReasoningEffortOverLimit(policy.overLimit) == ReasoningEffortOverLimitDeny
	canonicalMax := NormalizeMaxReasoningEffort(policy.maxEffort)
	effective := original
	if !gpt63PersistentOnly {
		mappedVal, mapped := mapReasoningEffort(original, policy.mappings, requestModel)
		effective = mappedVal
		if mapped && isReasoningEffortMappingDeny(effective) {
			requested := canonicalRequestedEffort(original)
			if requested == "" {
				requested = original
			}
			return "", false, &ReasoningEffortMappingDeniedError{Requested: requested}
		}
	}
	if isGPT63PersistentEffort(requestModel, effective) {
		if hasMax {
			if deny {
				return "", false, &ReasoningEffortOverLimitError{Requested: "disabled", Max: canonicalMax}
			}
			effective = canonicalMax
		}
	} else if !gpt63PersistentOnly {
		if currentRank, recognized := reasoningEffortRank(canonicalRequestedEffort(effective)); recognized {
			effective = canonicalRequestedEffort(effective)
			if hasMax && currentRank > maxRank {
				if deny {
					return "", false, &ReasoningEffortOverLimitError{Requested: effective, Max: canonicalMax}
				}
				effective = canonicalMax
			}
		}
	}
	return effective, effective != original, nil
}

func applyReasoningEffortPolicy(body []byte, policy openAIReasoningEffortPolicy, gpt63PersistentOnly bool) ([]byte, bool, error) {
	maxEffort, mappings, overLimit := policy.maxEffort, policy.mappings, policy.overLimit
	_, hasMax := reasoningEffortRank(maxEffort)
	if len(body) == 0 || (!hasMax && (gpt63PersistentOnly || len(mappings) == 0)) {
		return body, false, nil
	}
	requestModel := strings.TrimSpace(policy.model)
	if requestModel == "" {
		requestModel = strings.TrimSpace(gjson.GetBytes(body, "model").String())
	}
	if gpt63PersistentOnly && openai.GPT63ModelID(requestModel) == "" {
		return body, false, nil
	}
	deny := hasMax && NormalizeMaxReasoningEffortOverLimit(overLimit) == ReasoningEffortOverLimitDeny
	canonicalMax := NormalizeMaxReasoningEffort(maxEffort)

	result := body
	changed := false
	if !gpt63PersistentOnly {
		if _, suffix := codexModelEffort(requestModel); suffix != "" && !hasExplicitOpenAIEffort(body, requestModel) {
			effective, mutated, err := policy.evaluateEffort(suffix, requestModel, false)
			if err != nil {
				return body, false, err
			}
			if mutated {
				key := "reasoning.effort"
				if gjson.GetBytes(body, "messages").Exists() {
					key = "reasoning_effort"
				}
				updated, setErr := sjson.SetBytes(body, key, effective)
				return updated, true, setErr
			}
		}
	}
	for _, path := range []string{"reasoning.effort", "reasoning_effort", "output_config.effort"} {
		field := gjson.GetBytes(result, path)
		if !field.Exists() || field.Type != gjson.String {
			continue
		}
		original := strings.TrimSpace(field.String())
		if original == "" {
			continue
		}

		effective, mutated, err := policy.evaluateEffort(original, requestModel, gpt63PersistentOnly)
		if err != nil {
			return body, false, err
		}
		if !mutated {
			continue
		}

		updated, err := sjson.SetBytes(result, path, effective)
		if err != nil {
			continue
		}
		result = updated
		changed = true
	}

	// 公开 Responses API 用独立的持久推理配置，降档时不能同时保留该配置和固定档位。
	const persistentPath = "reasoning.experimental.persistent"
	if hasMax && openai.GPT63ModelID(requestModel) != "" && gjson.GetBytes(result, persistentPath).IsObject() {
		if deny {
			return body, false, &ReasoningEffortOverLimitError{Requested: "persistent", Max: canonicalMax}
		}
		updated, err := sjson.DeleteBytes(result, persistentPath)
		if err != nil {
			return body, false, err
		}
		if len(gjson.GetBytes(updated, "reasoning.experimental").Map()) == 0 {
			updated, err = sjson.DeleteBytes(updated, "reasoning.experimental")
			if err != nil {
				return body, false, err
			}
		}
		result, err = sjson.SetBytes(updated, "reasoning.effort", canonicalMax)
		if err != nil {
			return body, false, err
		}
		changed = true
	}

	// Inspect only the active turn. Earlier updates belong to the prompt-cache prefix.
	if lastIdx, lastEffort := latestResponsesInputEffort(result, recognizedResponsesEffort(requestModel)); lastIdx >= 0 {
		effective, mutated, err := policy.evaluateEffort(lastEffort, requestModel, gpt63PersistentOnly)
		if err != nil {
			return body, false, err
		}
		if mutated {
			updated, err := sjson.SetBytes(result, fmt.Sprintf("input.%d.reasoning.effort", lastIdx), effective)
			if err == nil {
				result = updated
				changed = true
			}
		}
	}

	return result, changed, nil
}

func applyOpenAIWSReasoningEffortPolicy(payload []byte, clientModel string, hooks *OpenAIWSIngressHooks) ([]byte, error) {
	if hooks == nil || (hooks.MaxReasoningEffort == "" && len(hooks.ReasoningEffortMappings) == 0) {
		return payload, nil
	}
	capped, changed, err := applyReasoningEffortPolicy(payload, openAIReasoningEffortPolicy{
		model: clientModel, maxEffort: hooks.MaxReasoningEffort, mappings: hooks.ReasoningEffortMappings, overLimit: hooks.MaxReasoningEffortOverLimit,
	}, false)
	if err != nil {
		return payload, err
	}
	if changed {
		return capped, nil
	}
	return payload, nil
}

// enforceOpenAIWSGPT63PersistentCeiling enforces max_reasoning_effort on GPT-6.3
// Persistent mode ("disabled") once the frame's effective model is resolved
// (after session-model inheritance or channel/account model_mapping).
func enforceOpenAIWSGPT63PersistentCeiling(payload []byte, model string, hooks *OpenAIWSIngressHooks) ([]byte, error) {
	normalized, err := normalizeGPT63ResponsesRequest(payload, model)
	if err != nil {
		return payload, err
	}
	payload = normalized
	if hooks == nil || strings.TrimSpace(hooks.MaxReasoningEffort) == "" || openai.GPT63ModelID(model) == "" {
		return payload, nil
	}
	capped, changed, err := applyReasoningEffortPolicy(payload, openAIReasoningEffortPolicy{model: model, maxEffort: hooks.MaxReasoningEffort, overLimit: hooks.MaxReasoningEffortOverLimit}, true)
	if err != nil {
		return payload, err
	}
	if changed {
		return capped, nil
	}
	return payload, nil
}

// enforceOpenAIGPT63PersistentCeilingFromContext enforces the group's
// max_reasoning_effort ceiling on GPT-6.3 Persistent mode ("disabled") once
// upstreamModel is resolved (after channel/account model_mapping), without
// re-applying ReasoningEffortMappings.
func enforceOpenAIGPT63PersistentCeilingFromContext(ctx context.Context, account *Account, upstreamModel string, body []byte) ([]byte, bool, error) {
	if account == nil || account.Platform != PlatformOpenAI || openai.GPT63ModelID(upstreamModel) == "" {
		return body, false, nil
	}
	maxEffort, overLimit := "", ""
	if ctx != nil {
		if policy, ok := ctx.Value(openAIReasoningEffortPolicyContextKey{}).(openAIReasoningEffortPolicy); ok {
			maxEffort, overLimit = policy.maxEffort, policy.overLimit
		} else if group, _ := ctx.Value(ctxkey.Group).(*Group); IsGroupContextValid(group) &&
			(group.Platform == PlatformOpenAI || group.Platform == PlatformComposite || group.Platform == PlatformAnthropic) {
			maxEffort, overLimit = group.MaxReasoningEffort, group.MaxReasoningEffortOverLimit
		}
	}
	if strings.TrimSpace(maxEffort) == "" {
		return body, false, nil
	}
	return applyReasoningEffortPolicy(body, openAIReasoningEffortPolicy{model: upstreamModel, maxEffort: maxEffort, overLimit: overLimit}, true)
}

// ApplyOpenAIReasoningEffortPolicy is retained for OpenAI forwarding callers.
func ApplyOpenAIReasoningEffortPolicy(body []byte, maxEffort string, mappings []ReasoningEffortMapping, overLimit string) ([]byte, bool, error) {
	return ApplyReasoningEffortPolicy(body, maxEffort, mappings, overLimit)
}

// isGPT63PersistentEffort reports Codex CLI's wire value ("disabled") for
// GPT-6.3 Persistent mode, which runs beyond fixed reasoning ceilings.
func isGPT63PersistentEffort(model, effort string) bool {
	return openai.GPT63ModelID(model) != "" && strings.EqualFold(strings.TrimSpace(effort), "disabled")
}
