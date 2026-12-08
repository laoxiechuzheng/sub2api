package service

import (
	"context"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const (
	CompositeRouteMatchExact    = "exact"
	CompositeRouteMatchPrefix   = "prefix"
	CompositeRouteMatchContains = "contains"

	CompositeRouteEndpointAny             = "any"
	CompositeRouteEndpointMessages        = "messages"
	CompositeRouteEndpointCountTokens     = "count_tokens"
	CompositeRouteEndpointResponses       = "responses"
	CompositeRouteEndpointChatCompletions = "chat_completions"
	CompositeRouteEndpointEmbeddings      = "embeddings"
	CompositeRouteEndpointImages          = "images"
	CompositeRouteEndpointGemini          = "gemini"

	CompositeRouteRequestKindAny          = "any"
	CompositeRouteRequestKindCompaction   = "compaction"
	CompositeRouteRequestKindConversation = "conversation"

	CompositeRouteBodyScopeFullBody     = "full_body"
	CompositeRouteBodyScopeInstructions = "instructions"
	CompositeRouteBodyScopeLastMessage  = "last_message"
	CompositeRouteBodyScopeCurrentTurn  = "current_turn"

	CompositeRouteBodyMatchAny    = "any"
	CompositeRouteBodyMatchAll    = "all"
	CompositeRouteBodyMatchPrefix = "prefix"

	CompositeRouteSourceExplicit = "route"
	CompositeRouteSourceDetector = "detector"
	CompositeRouteSourceAccount  = "account_model"
	// CompositeRouteSourceAccountPool 标识「同一公开模型由多个平台同时提供」的
	// 稳定候选池决策：Matched=true 且 TargetPlatform 为空，CandidatePlatforms
	// 列出去重升序后的参与平台，最终平台由统一 OpenAI 兼容 selector 按既有
	// priority/load/sticky 选定，池决策不改写请求体模型。
	CompositeRouteSourceAccountPool = "account_pool"
)

// CompositeModelOwnership captures configured claims for a public model.
// Ordered exact account tiers can coexist with claim candidates in this snapshot.
// The route resolver chooses one target representation for each request.
type CompositeModelOwnership struct {
	TargetPlatform     string
	Matched            bool
	Ambiguous          bool
	AccountTargets     []CompositeAccountTarget
	KiroDefaultClaimed bool
	CandidatePlatforms []string
	// RequiredClaimStrength 是构成归属时采用的声明层级：存在强声明平台时为
	// CompositeClaimExplicit，否则为 CompositeClaimWildcard。
	RequiredClaimStrength CompositeClaimStrength
	// OpenAIGatewayOAuthClaimed 表示声明方中含 OpenAI 网关族平台的 OAuth /
	// setup-token 凭据。歧义请求无法解析平台，会落到默认的 Anthropic 网关
	// handler：Anthropic / Gemini / Antigravity 的 OAuth 在那里有原生或兼容
	// 转发，API Key 上游可能兼容多种格式，唯独这类凭据只能走 OpenAI 网关。
	OpenAIGatewayOAuthClaimed bool
}

// CompositeAccountTarget identifies a priority tier served by one provider.
// Keeping tiers separate lets a priority-2 channel run before priority-3
// accounts on a provider that already attempted priority 1.
type CompositeAccountTarget struct {
	Platform   string
	Priority   int
	accountIDs []int64
}

type CompositeModelOwnershipResolver func(context.Context, int64, string) (CompositeModelOwnership, error)

var (
	ErrCompositeRouteNotFound = infraerrors.NotFound("COMPOSITE_ROUTE_NOT_FOUND", "composite route not found")
	ErrCompositeRouteExists   = infraerrors.Conflict("COMPOSITE_ROUTE_EXISTS", "composite route already exists")
)

// CompositeModelRoute maps one public model identifier in a composite group to
// the concrete provider/model that should handle the request.
type CompositeModelRoute struct {
	ID                int64  `json:"id"`
	GroupID           int64  `json:"group_id"`
	PublicModel       string `json:"public_model"`
	MatchType         string `json:"match_type"`
	TargetPlatform    string `json:"target_platform"`
	UpstreamModel     string `json:"upstream_model"`
	Endpoint          string `json:"endpoint"`
	UserAgentContains string `json:"user_agent_contains"`
	BodyContains      string `json:"body_contains"`
	RequestKind       string `json:"request_kind"`
	BodyMatchScope    string `json:"body_match_scope"`
	BodyMatchMode     string `json:"body_match_mode"`
	BodyNotContains   string `json:"body_not_contains"`
	// FallbackModels 按顺序在主上游模型失败且尚未向客户端输出可见内容时接管。
	FallbackModels []CompositeRouteFallback `json:"fallback_models"`
	Priority       int                      `json:"priority"`
	Enabled        bool                     `json:"enabled"`
	Notes          string                   `json:"notes"`
	CreatedAt      time.Time                `json:"created_at"`
	UpdatedAt      time.Time                `json:"updated_at"`
}

// CompositeRouteFallback is one ordered fallback target; an empty platform
// reuses the route's target platform.
type CompositeRouteFallback = domain.CompositeRouteFallback

type CompositeRoutePreviewRequest struct {
	Model                string `json:"model"`
	Endpoint             string `json:"endpoint"`
	UserAgent            string `json:"user_agent"`
	Body                 string `json:"body"`
	NativeCompaction     bool   `json:"native_compaction"`
	ClaudeCompactionHint string `json:"claude_compaction_hint,omitempty"`
}

// CompositeRouteRequestMatch carries request-level facts used by conditional
// routes. Empty conditions never match a conditional rule.
type CompositeRouteRequestMatch struct {
	UserAgent            string
	Body                 []byte
	NativeCompaction     bool
	ClaudeCompactionHint string
	Explain              bool
	facts                *compositeRequestFacts
	// IgnoreRequestConditions is used by catalog/model-list resolution, which
	// asks whether a model is routable at all rather than resolving one live
	// request.
	IgnoreRequestConditions bool
	// AllowAccountFallback is set by HTTP handlers that can switch gateway protocols.
	AllowAccountFallback bool
}

// CompositeRouteDecision describes the executable targets for one request.
//
// A concrete platform may have an explicit route or ordered AccountTargets.
// A pool has only CandidatePlatforms and leaves the request model unchanged.
type CompositeRouteDecision struct {
	Matched            bool                     `json:"matched"`
	Source             string                   `json:"source"`
	GroupID            int64                    `json:"group_id"`
	PublicModel        string                   `json:"public_model"`
	TargetPlatform     string                   `json:"target_platform"`
	UpstreamModel      string                   `json:"upstream_model"`
	Endpoint           string                   `json:"endpoint"`
	CandidatePlatforms []string                 `json:"candidate_platforms,omitempty"`
	Route              *CompositeModelRoute     `json:"route,omitempty"`
	AccountTargets     []CompositeAccountTarget `json:"-"`
	// RequestKind is set for live explicit matches: compaction, conversation or unknown.
	RequestKind           string                              `json:"request_kind,omitempty"`
	Reason                string                              `json:"reason,omitempty"`
	RequestClassification *CompositeRequestClassification     `json:"request_classification,omitempty"`
	ConditionEvaluations  []CompositeRouteConditionEvaluation `json:"condition_evaluations,omitempty"`
	// RequiredClaimStrength 仅账号归属决策携带：选号时账号对公开模型的声明须达到
	// 该层级（见 CompositeAccountMeetsClaimTier）。
	RequiredClaimStrength CompositeClaimStrength `json:"-"`
}

// isCompositePoolDecision reports whether the decision carries a multi-platform
// candidate pool (as opposed to a single concrete target platform).
func isCompositePoolDecision(decision CompositeRouteDecision) bool {
	return len(decision.AccountTargets) == 0 && strings.TrimSpace(decision.TargetPlatform) == "" && len(decision.CandidatePlatforms) > 0
}

type CompositeRouteInput struct {
	PublicModel       string
	MatchType         string
	TargetPlatform    string
	UpstreamModel     string
	Endpoint          string
	UserAgentContains string
	BodyContains      string
	RequestKind       string `json:"request_kind"`
	BodyMatchScope    string `json:"body_match_scope"`
	BodyMatchMode     string `json:"body_match_mode"`
	BodyNotContains   string `json:"body_not_contains"`
	FallbackModels    []CompositeRouteFallback
	Priority          int
	Enabled           bool
	Notes             string
	// Nonempty values are provided; these flags additionally allow explicit empty updates.
	RequestKindProvided     bool `json:"-"`
	BodyMatchScopeProvided  bool `json:"-"`
	BodyMatchModeProvided   bool `json:"-"`
	BodyNotContainsProvided bool `json:"-"`
	FallbackModelsProvided  bool `json:"-"`
}

type CompositeModelRouteRepository interface {
	ListByGroup(ctx context.Context, groupID int64, includeDisabled bool) ([]CompositeModelRoute, error)
	Create(ctx context.Context, route *CompositeModelRoute) error
	Update(ctx context.Context, route *CompositeModelRoute) error
	Delete(ctx context.Context, id int64) error
	DeleteByGroup(ctx context.Context, groupID int64) error
}

func normalizeCompositeRouteEndpoint(endpoint string) string {
	endpoint = strings.ToLower(strings.TrimSpace(endpoint))
	if endpoint == "" {
		return CompositeRouteEndpointAny
	}
	switch endpoint {
	case CompositeRouteEndpointMessages,
		CompositeRouteEndpointCountTokens,
		CompositeRouteEndpointResponses,
		CompositeRouteEndpointChatCompletions,
		CompositeRouteEndpointEmbeddings,
		CompositeRouteEndpointImages,
		CompositeRouteEndpointGemini:
		return endpoint
	default:
		return CompositeRouteEndpointAny
	}
}

func normalizeCompositeRouteMatchType(matchType string) string {
	matchType = strings.ToLower(strings.TrimSpace(matchType))
	switch matchType {
	case CompositeRouteMatchPrefix:
		return CompositeRouteMatchPrefix
	case CompositeRouteMatchContains:
		return CompositeRouteMatchContains
	default:
		return CompositeRouteMatchExact
	}
}

func normalizeCompositeRouteInput(input CompositeRouteInput) CompositeRouteInput {
	input.PublicModel = strings.TrimSpace(input.PublicModel)
	input.MatchType = normalizeCompositeRouteMatchType(input.MatchType)
	input.TargetPlatform = strings.TrimSpace(input.TargetPlatform)
	input.UpstreamModel = strings.TrimSpace(input.UpstreamModel)
	input.Endpoint = normalizeCompositeRouteEndpoint(input.Endpoint)
	input.UserAgentContains = normalizeCompositeRouteConditionPatterns(input.UserAgentContains)
	input.BodyContains = normalizeCompositeRouteConditionPatterns(input.BodyContains)
	input.RequestKind = normalizeCompositeRouteRequestKind(input.RequestKind)
	input.BodyMatchScope = normalizeCompositeRouteBodyMatchScope(input.BodyMatchScope)
	input.BodyMatchMode = normalizeCompositeRouteBodyMatchMode(input.BodyMatchMode)
	input.BodyNotContains = normalizeCompositeRouteConditionPatterns(input.BodyNotContains)
	// 仅对 exact 路由把空 upstream_model 回填成 public_model：exact 命中时请求模型
	// 恒等于 public_model，回填只影响持久化/后台展示，保留原有契约不变。
	// prefix/contains 路由留空则不回填——Resolve 会回退到具体请求模型，从而透传
	// 原始模型（否则 public=deepseek-v4 的模糊路由会把 deepseek-v4-flash /
	// deepseek-v4-pro 都塌缩成固定的 deepseek-v4）。显式填写 upstream_model 时
	// 任何模式都原样固定转发。
	if input.UpstreamModel == "" && input.MatchType == CompositeRouteMatchExact {
		input.UpstreamModel = input.PublicModel
	}
	input.Notes = strings.TrimSpace(input.Notes)
	input.FallbackModels = normalizeCompositeRouteFallbacks(input.FallbackModels, input.TargetPlatform)
	return input
}

// normalizeCompositeRouteFallbacks trims entries, folds a platform equal to the
// route's own into the empty "same platform" form, and drops blank and
// duplicate targets in first-seen order.
func normalizeCompositeRouteFallbacks(fallbacks []CompositeRouteFallback, routePlatform string) []CompositeRouteFallback {
	// An explicit platform is kept even when it equals the route platform, so
	// changing the primary platform later never silently moves this fallback;
	// only an empty platform follows the route. Duplicates are detected on the
	// effective platform.
	out := make([]CompositeRouteFallback, 0, len(fallbacks))
	routePlatform = strings.TrimSpace(routePlatform)
	seen := make(map[CompositeRouteFallback]struct{}, len(fallbacks))
	for _, fallback := range fallbacks {
		fallback.TargetPlatform = strings.TrimSpace(fallback.TargetPlatform)
		fallback.UpstreamModel = strings.TrimSpace(fallback.UpstreamModel)
		if fallback.UpstreamModel == "" {
			continue
		}
		effective := fallback
		if effective.TargetPlatform == "" {
			effective.TargetPlatform = routePlatform
		}
		if _, ok := seen[effective]; ok {
			continue
		}
		seen[effective] = struct{}{}
		out = append(out, fallback)
	}
	return out
}

// Keep unknown values so admin validation can reject them without widening a rule.
func normalizeCompositeRouteRequestKind(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return CompositeRouteRequestKindAny
	}
	return value
}

func normalizeCompositeRouteBodyMatchScope(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return CompositeRouteBodyScopeFullBody
	}
	return value
}

func normalizeCompositeRouteBodyMatchMode(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return CompositeRouteBodyMatchAny
	}
	return value
}

// normalizeCompositeRouteConditionPatterns turns a multi-line admin input into
// a stable newline-separated pattern list: blank lines are dropped and duplicates
// are removed in first-seen order.
func normalizeCompositeRouteConditionPatterns(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	lines := strings.Split(value, "\n")
	out := make([]string, 0, len(lines))
	seen := make(map[string]struct{}, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if _, ok := seen[line]; ok {
			continue
		}
		seen[line] = struct{}{}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func splitCompositeRouteConditionPatterns(value string) []string {
	normalized := normalizeCompositeRouteConditionPatterns(value)
	if normalized == "" {
		return nil
	}
	return strings.Split(normalized, "\n")
}
