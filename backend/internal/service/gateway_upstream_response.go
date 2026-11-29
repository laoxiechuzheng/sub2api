package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/gin-gonic/gin"
)

// isClaudeCodeClient 判断请求是否来自真正的 Claude Code 客户端。
// 判定条件：
//  1. User-Agent 匹配 claude-cli/X.Y.Z（大小写不敏感）
//  2. metadata.user_id 符合 Claude Code 格式（legacy 或 JSON 格式）
//
// 只检查 metadata.user_id 非空不够严格：第三方工具（opencode 等）可能伪造 UA
// 并附带任意 metadata.user_id 字符串，从而绕过 mimicry。必须通过 ParseMetadataUserID
// 验证格式才能确认是真正的 Claude Code 客户端。
func isClaudeCodeClient(userAgent string, metadataUserID string) bool {
	if !claudeCliUserAgentRe.MatchString(userAgent) {
		return false
	}
	return ParseMetadataUserID(metadataUserID) != nil
}

func shouldUseClaudeCodeNoopDeltaKeepalive(userAgent string) bool {
	version := ExtractCLIVersion(userAgent)
	if version == "" {
		return false
	}
	return CompareVersions(version, claudeCodeNoopDeltaKeepaliveMinVersion) >= 0
}

func claudeCodeKeepaliveDeltaTypeForContentBlock(blockType string) string {
	switch blockType {
	case "text":
		return "text_delta"
	case "tool_use":
		return "input_json_delta"
	case "thinking":
		return "thinking_delta"
	default:
		return ""
	}
}

func claudeCodeKeepaliveFieldForDeltaType(deltaType string) string {
	switch deltaType {
	case "text_delta":
		return "text"
	case "input_json_delta":
		return "partial_json"
	case "thinking_delta":
		return "thinking"
	default:
		return ""
	}
}

func buildClaudeCodeNoopDeltaKeepalive(index int, deltaType string) (string, bool) {
	fieldName := claudeCodeKeepaliveFieldForDeltaType(deltaType)
	if fieldName == "" {
		return "", false
	}
	return fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":%d,\"delta\":{\"type\":\"%s\",\"%s\":\"\"}}\n\n", index, deltaType, fieldName), true
}

func sseEventIndex(event map[string]any) (int, bool) {
	switch v := event["index"].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	case json.Number:
		i, err := v.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	default:
		return 0, false
	}
}

// shouldRectifySignatureError 统一判断是否应触发签名整流（strip thinking blocks 并重试）。
// 根据账号类型检查对应的开关和匹配模式。
//
// mappedModel 用于按 thinking 协议族分流：passback-required (DeepSeek/Kimi/GLM 等) 上游
// 的 400 不是签名缺失问题，retry 任何 thinking 变形都会破坏「原样回传」契约——直接透传
// 错误给客户端。详见 thinking_protocol.go。
func (s *GatewayService) shouldRectifySignatureError(ctx context.Context, account *Account, respBody []byte, mappedModel string) bool {
	if !ShouldRectifyThinkingSignatureError(mappedModel) {
		return false
	}
	if account.Type == AccountTypeAPIKey {
		// API Key 账号：独立开关，一次读取配置
		settings, err := s.settingService.GetRectifierSettings(ctx)
		if err != nil || !settings.Enabled || !settings.APIKeySignatureEnabled {
			return false
		}
		// 先检查内置模式（同 OAuth），再检查自定义关键词
		if s.isThinkingBlockSignatureError(respBody) {
			return true
		}
		return matchSignaturePatterns(respBody, settings.APIKeySignaturePatterns)
	}
	// OAuth/SetupToken/Upstream/Bedrock 等：保持原有行为（内置模式 + 原开关）
	return s.isThinkingBlockSignatureError(respBody) && s.settingService.IsSignatureRectifierEnabled(ctx)
}

// isAssistantThinkingTailError 匹配 Anthropic 的结构性 400：
// "The final block in an assistant message cannot be `thinking`"。
//
// assistant 消息的末块只能是 text / tool_use 等可结束回合的块；历史里被
// max_output_tokens 截断的助手回合（只产出 thinking、没有正文）重放时就违反这条约束，
// 整轮请求会被上游拒收。整流方式唯一且确定（删掉尾部的 thinking 块）。
func (s *GatewayService) isAssistantThinkingTailError(respBody []byte) bool {
	msg := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
	if msg == "" {
		return false
	}
	return strings.Contains(msg, "final block in an assistant message") &&
		(strings.Contains(msg, "thinking") || strings.Contains(msg, "redacted_thinking"))
}

// shouldRectifyThinkingTailError 判断是否应对该 400 触发「thinking 尾部」整流重试。
//
// 与签名错误不同，这是 Anthropic 的硬性结构约束、整流方式唯一，因此不受面板
// 「签名整流」开关影响：命中即整流重试，避免整轮请求直接失败。仅在 anthropic-strict
// 协议族触发；passback-required/unknown 上游（DeepSeek/Kimi/GLM 等）保持原样透传。
func (s *GatewayService) shouldRectifyThinkingTailError(respBody []byte, mappedModel string) bool {
	return ShouldRectifyThinkingSignatureError(mappedModel) && s.isAssistantThinkingTailError(respBody)
}

// isSignatureErrorPattern 仅做模式匹配，不检查开关。
// 用于已进入重试流程后的二阶段检测（此时开关已在首次调用时验证过）。
func (s *GatewayService) isSignatureErrorPattern(ctx context.Context, account *Account, respBody []byte) bool {
	if s.isThinkingBlockSignatureError(respBody) {
		return true
	}
	if account.Type == AccountTypeAPIKey {
		settings, err := s.settingService.GetRectifierSettings(ctx)
		if err != nil {
			return false
		}
		return matchSignaturePatterns(respBody, settings.APIKeySignaturePatterns)
	}
	return false
}

// matchSignaturePatterns 检查响应体是否匹配自定义关键词列表（不区分大小写）。
func matchSignaturePatterns(respBody []byte, patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	bodyLower := strings.ToLower(string(respBody))
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.Contains(bodyLower, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

// isThinkingBlockSignatureError 检测是否是thinking block相关错误
// 这类错误可以通过过滤thinking blocks并重试来解决
func (s *GatewayService) isThinkingBlockSignatureError(respBody []byte) bool {
	msg := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
	if msg == "" {
		return false
	}

	// 结构错误：assistant 消息的最后一块不能是 thinking / redacted_thinking。
	// 例如: "messages.77: The final block in an assistant message cannot be `thinking`."
	if s.isAssistantThinkingTailError(respBody) {
		logger.LegacyPrintf("service.gateway", "[SignatureCheck] Detected assistant thinking tail error")
		return true
	}

	// 检测signature相关的错误（更宽松的匹配）
	// 例如: "Invalid `signature` in `thinking` block", "***.signature" 等
	if strings.Contains(msg, "signature") {
		return true
	}

	// 检测 thinking block 顺序/类型错误
	// 例如: "Expected `thinking` or `redacted_thinking`, but found `text`"
	if strings.Contains(msg, "expected") && (strings.Contains(msg, "thinking") || strings.Contains(msg, "redacted_thinking")) {
		logger.LegacyPrintf("service.gateway", "[SignatureCheck] Detected thinking block type error")
		return true
	}

	// 检测 thinking block 被修改的错误
	// 例如: "thinking or redacted_thinking blocks in the latest assistant message cannot be modified"
	if strings.Contains(msg, "cannot be modified") && (strings.Contains(msg, "thinking") || strings.Contains(msg, "redacted_thinking")) {
		logger.LegacyPrintf("service.gateway", "[SignatureCheck] Detected thinking block modification error")
		return true
	}

	// 检测空消息内容错误（可能是过滤 thinking blocks 后导致的，或客户端发送了空 text block）
	// 例如: "all messages must have non-empty content"
	//       "messages: text content blocks must be non-empty"
	if strings.Contains(msg, "non-empty content") || strings.Contains(msg, "empty content") ||
		strings.Contains(msg, "content blocks must be non-empty") {
		logger.LegacyPrintf("service.gateway", "[SignatureCheck] Detected empty content error")
		return true
	}

	// 检测 thinking block 缺少 thinking 字段的错误（跨模型切换时常见：
	// 其他模型回过的 assistant 历史里有 type=thinking 但没有 thinking 文本，
	// 喂给开启 extended thinking 的 claude 时会被拒）
	// 例如: "messages.1.content.0.thinking: each thinking block must contain thinking"
	if strings.Contains(msg, "thinking block must contain") {
		logger.LegacyPrintf("service.gateway", "[SignatureCheck] Detected thinking block missing content error")
		return true
	}

	return false
}

func (s *GatewayService) shouldFailoverOn400(respBody []byte) bool {
	// 只对"可能是兼容性差异导致"的 400 允许切换，避免无意义重试。
	// 默认保守：无法识别则不切换。
	msg := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
	if msg == "" {
		return false
	}

	// 缺少/错误的 beta header：换账号/链路可能成功（尤其是混合调度时）。
	// 更精确匹配 beta 相关的兼容性问题，避免误触发切换。
	if strings.Contains(msg, "anthropic-beta") ||
		strings.Contains(msg, "beta feature") ||
		strings.Contains(msg, "requires beta") {
		return true
	}

	// thinking/tool streaming 等兼容性约束（常见于中间转换链路）
	if strings.Contains(msg, "thinking") || strings.Contains(msg, "thought_signature") || strings.Contains(msg, "signature") {
		return true
	}
	if strings.Contains(msg, "tool_use") || strings.Contains(msg, "tool_result") || strings.Contains(msg, "tools") {
		return true
	}

	return false
}

// sanitizeStreamError 返回不含网络地址的客户端可见错误描述。
// 默认 (*net.OpError).Error() 会拼接 Source/Addr 字段，泄露内部 IP/端口与上游
// 服务器地址（例如 "read tcp 10.0.0.1:54321->52.1.2.3:443: read: connection
// reset by peer"）。该函数只保留可识别的错误类别，原始 err 仍在调用点写入日志。
func sanitizeStreamError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected EOF"
	case errors.Is(err, io.EOF):
		return "EOF"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection reset by peer"
	case errors.Is(err, syscall.ECONNABORTED):
		return "connection aborted"
	case errors.Is(err, syscall.ETIMEDOUT):
		return "connection timed out"
	case errors.Is(err, syscall.EPIPE):
		return "broken pipe"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	}
	var netErr *net.OpError
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			if netErr.Op != "" {
				return netErr.Op + " timeout"
			}
			return "i/o timeout"
		}
		if netErr.Op != "" {
			return netErr.Op + " network error"
		}
	}
	return "upstream connection error"
}

// ExtractUpstreamErrorMessage 从上游响应体中提取错误消息
// 支持 Claude 风格的错误格式：{"type":"error","error":{"type":"...","message":"..."}}
func ExtractUpstreamErrorMessage(body []byte) string {
	return extractUpstreamErrorMessage(body)
}

// SanitizeUpstreamErrorMessage redacts sensitive query parameter values before
// an upstream error message is recorded or returned to a client.
func SanitizeUpstreamErrorMessage(message string) string {
	return sanitizeUpstreamErrorMessage(message)
}

func extractUpstreamErrorMessage(body []byte) string {
	// Claude 风格：{"type":"error","error":{"type":"...","message":"..."}}
	if m := gjson.GetBytes(body, "error.message").String(); strings.TrimSpace(m) != "" {
		inner := strings.TrimSpace(m)
		// 有些上游会把完整 JSON 作为字符串塞进 message
		if strings.HasPrefix(inner, "{") {
			if innerMsg := gjson.Get(inner, "error.message").String(); strings.TrimSpace(innerMsg) != "" {
				return innerMsg
			}
		}
		return m
	}

	// ChatGPT 内部 API 风格：{"detail":"..."}
	if d := gjson.GetBytes(body, "detail").String(); strings.TrimSpace(d) != "" {
		return d
	}

	// 兜底：尝试顶层 message
	return gjson.GetBytes(body, "message").String()
}

func extractUpstreamErrorCode(body []byte) string {
	if code := strings.TrimSpace(gjson.GetBytes(body, "error.code").String()); code != "" {
		return code
	}

	inner := strings.TrimSpace(gjson.GetBytes(body, "error.message").String())
	if !strings.HasPrefix(inner, "{") {
		return ""
	}

	if code := strings.TrimSpace(gjson.Get(inner, "error.code").String()); code != "" {
		return code
	}

	if lastBrace := strings.LastIndex(inner, "}"); lastBrace >= 0 {
		if code := strings.TrimSpace(gjson.Get(inner[:lastBrace+1], "error.code").String()); code != "" {
			return code
		}
	}

	return ""
}

func isCountTokensUnsupported404(statusCode int, body []byte) bool {
	if statusCode != http.StatusNotFound {
		return false
	}
	msg := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(body)))
	if msg == "" {
		return false
	}
	if strings.Contains(msg, "/v1/messages/count_tokens") {
		return true
	}
	return strings.Contains(msg, "count_tokens") && strings.Contains(msg, "not found")
}

func (s *GatewayService) readUpstreamErrorBody(resp *http.Response) ([]byte, error) {
	if resp == nil || resp.Body == nil {
		return nil, nil
	}
	limit := gatewayUpstreamErrorBodyReadLimit
	if s != nil && s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody && s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes > int(limit) {
		limit = int64(s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
	}
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

func (s *GatewayService) handleErrorResponse(ctx context.Context, resp *http.Response, c *gin.Context, account *Account, requestedModel ...string) (*ForwardResult, error) {
	// Upstream returned a non-success HTTP status; count Ollama Cloud / OpenCode Go activity.
	scheduleOllamaCloudUsageActivity(s.deferredService, account)
	scheduleOpenCodeGoUsageActivity(s.deferredService, account)
	body, readErr := s.readUpstreamErrorBody(resp)
	if readErr != nil {
		// 读取失败时 body 可能被截断，错误分类会基于不完整数据；记录日志以便排查，
		// 避免静默吞掉导致误判。
		logger.LegacyPrintf("service.gateway", "[Forward] Failed to fully read upstream error body: Account=%d(%s) Status=%d err=%v",
			account.ID, account.Name, resp.StatusCode, readErr)
	}

	// 调试日志：打印上游错误响应
	logger.LegacyPrintf("service.gateway", "[Forward] Upstream error (non-retryable): Account=%d(%s) Status=%d RequestID=%s Body=%s",
		account.ID, account.Name, resp.StatusCode, resp.Header.Get("x-request-id"), truncateString(string(body), 1000))

	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(body))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)

	// Print a compact upstream request fingerprint when we hit the Claude Code OAuth
	// credential scope error. This avoids requiring env-var tweaks in a fixed deploy.
	if isClaudeCodeCredentialScopeError(upstreamMsg) && c != nil {
		if line := claudeMimicDebugLineFromContext(c); strings.TrimSpace(line) != "" {
			logger.LegacyPrintf("service.gateway", "[ClaudeMimicDebugOnError] status=%d request_id=%s %s",
				resp.StatusCode,
				resp.Header.Get("x-request-id"),
				line,
			)
		}
	}

	// Enrich Ops error logs with upstream status + message, and optionally a truncated body snippet.
	upstreamDetail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(body), maxBytes)
	}
	setOpsUpstreamError(c, resp.StatusCode, upstreamMsg, upstreamDetail)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID:  resp.Header.Get("x-request-id"),
		Kind:               "http_error",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})

	// 处理上游错误，标记账号状态
	shouldDisable := false
	if s.rateLimitService != nil {
		if len(requestedModel) > 0 {
			shouldDisable = s.rateLimitService.HandleUpstreamError(ctx, account, resp.StatusCode, resp.Header, body, requestedModel[0])
		} else {
			shouldDisable = s.rateLimitService.HandleUpstreamError(ctx, account, resp.StatusCode, resp.Header, body)
		}
	}
	if shouldDisable {
		return nil, &UpstreamFailoverError{StatusCode: resp.StatusCode, ResponseBody: body}
	}

	MarkResponseCommitted(c)

	// 记录上游错误响应体摘要便于排障（可选：由配置控制；不回显到客户端）
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		logger.LegacyPrintf("service.gateway",
			"Upstream error %d (account=%d platform=%s type=%s): %s",
			resp.StatusCode,
			account.ID,
			account.Platform,
			account.Type,
			truncateForLog(body, s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes),
		)
	}

	// 非 failover 错误也支持错误透传规则匹配。
	if status, errType, errMsg, matched := applyErrorPassthroughRule(
		c,
		account.Platform,
		resp.StatusCode,
		body,
		http.StatusBadGateway,
		"upstream_error",
		"Upstream request failed",
	); matched {
		writeGatewayErrorResponse(c, status, errType, errMsg)

		summary := upstreamMsg
		if summary == "" {
			summary = errMsg
		}
		if summary == "" {
			return nil, fmt.Errorf("upstream error: %d (passthrough rule matched)", resp.StatusCode)
		}
		return nil, fmt.Errorf("upstream error: %d (passthrough rule matched) message=%s", resp.StatusCode, summary)
	}

	// 根据状态码返回适当的自定义错误响应（不透传上游详细信息）
	var errType, errMsg string
	var statusCode int

	switch resp.StatusCode {
	case 400:
		if gatewaySSEStarted(c) {
			errType := strings.TrimSpace(gjson.GetBytes(body, "error.type").String())
			if errType == "" {
				errType = "invalid_request_error"
			}
			message := upstreamMsg
			if message == "" {
				message = "Upstream rejected the request"
			}
			writeGatewayErrorResponse(c, http.StatusBadRequest, errType, message)
		} else {
			c.Data(http.StatusBadRequest, "application/json", body)
		}
		summary := upstreamMsg
		if summary == "" {
			summary = truncateForLog(body, 512)
		}
		if summary == "" {
			return nil, fmt.Errorf("upstream error: %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("upstream error: %d message=%s", resp.StatusCode, summary)
	case 401:
		statusCode = http.StatusBadGateway
		errType = "upstream_error"
		errMsg = "Upstream authentication failed, please contact administrator"
	case 403:
		statusCode = http.StatusBadGateway
		errType = "upstream_error"
		errMsg = "Upstream access forbidden, please contact administrator"
	case 429:
		statusCode = http.StatusTooManyRequests
		errType = "rate_limit_error"
		errMsg = "Upstream rate limit exceeded, please retry later"
	case 529:
		statusCode = http.StatusServiceUnavailable
		errType = "overloaded_error"
		errMsg = "Upstream service overloaded, please retry later"
	case 500, 502, 503, 504:
		// Bedrock 内容过滤是请求级的确定性结果，按请求错误返回，客户端不应原样重试。
		if account.IsBedrock() && isBedrockContentFilterError(resp.StatusCode, body) && upstreamMsg != "" {
			statusCode = http.StatusBadRequest
			errType = "invalid_request_error"
			errMsg = upstreamMsg
			break
		}
		statusCode = http.StatusBadGateway
		errType = "upstream_error"
		errMsg = "Upstream service temporarily unavailable"
	default:
		statusCode = http.StatusBadGateway
		errType = "upstream_error"
		errMsg = "Upstream request failed"
	}

	// 返回自定义错误响应
	writeGatewayErrorResponse(c, statusCode, errType, errMsg)

	if upstreamMsg == "" {
		return nil, fmt.Errorf("upstream error: %d", resp.StatusCode)
	}
	return nil, fmt.Errorf("upstream error: %d message=%s", resp.StatusCode, upstreamMsg)
}

// handleRetryExhaustedSideEffects 在重试耗尽后标记账号状态；requestedModel 是实际发往上游的模型，
// 临时不可调度规则据此按模型隔离。
func (s *GatewayService) handleRetryExhaustedSideEffects(ctx context.Context, resp *http.Response, account *Account, requestedModel ...string) {
	body, _ := s.readUpstreamErrorBody(resp)
	statusCode := resp.StatusCode

	// OAuth/Setup Token 账号的 403：标记账号异常
	if account.IsOAuth() && statusCode == 403 {
		if len(requestedModel) > 0 {
			s.rateLimitService.HandleUpstreamError(ctx, account, statusCode, resp.Header, body, requestedModel[0])
		} else {
			s.rateLimitService.HandleUpstreamError(ctx, account, statusCode, resp.Header, body)
		}
		logger.LegacyPrintf("service.gateway", "Account %d: marked as error after %d retries for status %d", account.ID, maxRetryAttempts, statusCode)
	} else {
		// API Key 未配置错误码：不标记账号状态
		logger.LegacyPrintf("service.gateway", "Account %d: upstream error %d after %d retries (not marking account)", account.ID, statusCode, maxRetryAttempts)
	}
}

func (s *GatewayService) handleFailoverSideEffects(ctx context.Context, resp *http.Response, account *Account, requestedModel ...string) {
	body, _ := s.readUpstreamErrorBody(resp)
	if len(requestedModel) > 0 {
		s.rateLimitService.HandleUpstreamError(ctx, account, resp.StatusCode, resp.Header, body, requestedModel[0])
		return
	}
	s.rateLimitService.HandleUpstreamError(ctx, account, resp.StatusCode, resp.Header, body)
}

// handleRetryExhaustedError 处理重试耗尽后的错误
// OAuth 403：标记账号异常
// API Key 未配置错误码：仅返回错误，不标记账号
func (s *GatewayService) handleRetryExhaustedError(ctx context.Context, resp *http.Response, c *gin.Context, account *Account, requestedModel ...string) (*ForwardResult, error) {
	MarkResponseCommitted(c)
	// Capture upstream error body before side-effects consume the stream.
	respBody, _ := s.readUpstreamErrorBody(resp)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(respBody))

	s.handleRetryExhaustedSideEffects(ctx, resp, account, requestedModel...)

	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)

	if isClaudeCodeCredentialScopeError(upstreamMsg) && c != nil {
		if line := claudeMimicDebugLineFromContext(c); strings.TrimSpace(line) != "" {
			logger.LegacyPrintf("service.gateway", "[ClaudeMimicDebugOnError] status=%d request_id=%s %s",
				resp.StatusCode,
				resp.Header.Get("x-request-id"),
				line,
			)
		}
	}

	upstreamDetail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(respBody), maxBytes)
	}
	setOpsUpstreamError(c, resp.StatusCode, upstreamMsg, upstreamDetail)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID:  resp.Header.Get("x-request-id"),
		Kind:               "retry_exhausted",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})

	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		logger.LegacyPrintf("service.gateway",
			"Upstream error %d retries_exhausted (account=%d platform=%s type=%s): %s",
			resp.StatusCode,
			account.ID,
			account.Platform,
			account.Type,
			truncateForLog(respBody, s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes),
		)
	}

	if status, errType, errMsg, matched := applyErrorPassthroughRule(
		c,
		account.Platform,
		resp.StatusCode,
		respBody,
		http.StatusBadGateway,
		"upstream_error",
		"Upstream request failed after retries",
	); matched {
		writeGatewayErrorResponse(c, status, errType, errMsg)

		summary := upstreamMsg
		if summary == "" {
			summary = errMsg
		}
		if summary == "" {
			return nil, fmt.Errorf("upstream error: %d (retries exhausted, passthrough rule matched)", resp.StatusCode)
		}
		return nil, fmt.Errorf("upstream error: %d (retries exhausted, passthrough rule matched) message=%s", resp.StatusCode, summary)
	}

	// 返回统一的重试耗尽错误响应
	writeGatewayErrorResponse(c, http.StatusBadGateway, "upstream_error", "Upstream request failed after retries")

	if upstreamMsg == "" {
		return nil, fmt.Errorf("upstream error: %d (retries exhausted)", resp.StatusCode)
	}
	return nil, fmt.Errorf("upstream error: %d (retries exhausted) message=%s", resp.StatusCode, upstreamMsg)
}

func gatewaySSEStarted(c *gin.Context) bool {
	return c.Writer.Written() && strings.HasPrefix(strings.ToLower(c.Writer.Header().Get("Content-Type")), "text/event-stream")
}

// A concurrency or user-message queue may have already flushed a keepalive.
// In that case the HTTP status is fixed, and a JSON body would be lost by SSE clients.
func writeGatewayErrorResponse(c *gin.Context, status int, errType, message string) {
	payload := gin.H{
		"type": "error",
		"error": gin.H{
			"type":    errType,
			"message": message,
		},
	}
	if gatewaySSEStarted(c) {
		MarkOpsStreamError(c, errType, message, status)
		c.SSEvent("error", payload)
		c.Writer.Flush()
		return
	}
	c.JSON(status, payload)
}

// streamingResult 流式响应结果
type streamingResult struct {
	usage            *ClaudeUsage
	firstTokenMs     *int
	clientDisconnect bool // 客户端是否在流式传输过程中断开
}

// hasObservedTokens 报告流式过程中是否已观测到任何上游计量的 token。
func (u *ClaudeUsage) hasObservedTokens() bool {
	if u == nil {
		return false
	}
	return u.InputTokens > 0 || u.OutputTokens > 0 ||
		u.CacheCreationInputTokens > 0 || u.CacheReadInputTokens > 0 ||
		u.CacheCreation5mTokens > 0 || u.CacheCreation1hTokens > 0 ||
		u.ImageOutputTokens > 0
}

// partialStreamUsageResult 在流式转发中途出错时，把已观测到 usage 的部分结果包装为
// ForwardResult（与错误一起返回给 handler 记录）。上游一旦下发过 message_start，
// input/cache token 就已计量，直接丢弃会让请求完全漏记漏计费（issue #5148）。
// 无已观测 usage 时返回 nil。
//
// 不变式：UpstreamFailoverError 必须保持 result=nil——failover 重试成功后按成功请求
// 计费，若同时返回部分 usage 会造成双重计费，此处显式拦截兜底。
func partialStreamUsageResult(c *gin.Context, resp *http.Response, streamResult *streamingResult, model, upstreamModel string, startTime time.Time, err error) *ForwardResult {
	if streamResult == nil || !streamResult.usage.hasObservedTokens() {
		return nil
	}
	var failoverErr *UpstreamFailoverError
	if errors.As(err, &failoverErr) {
		return nil
	}
	return &ForwardResult{
		RequestID:                     resp.Header.Get("x-request-id"),
		UpstreamHeaders:               resp.Header,
		Usage:                         *streamResult.usage,
		Model:                         model,
		UpstreamModel:                 upstreamModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		Stream:                        true,
		Duration:                      time.Since(startTime),
		FirstTokenMs:                  streamResult.firstTokenMs,
		ClientDisconnect:              streamResult.clientDisconnect,
	}
}

// SSE fast-path predicates. Package-level byte slices keep the per-event
// checks allocation-free.
var (
	sseUsageFieldBytes   = []byte(`"usage"`)
	sseMessageFieldBytes = []byte(`"message"`)
	sseModelFieldBytes   = []byte(`"model"`)
)

// sseEventNeedsJSONParse reports whether an Anthropic SSE data line must be
// decoded into map[string]any. Most stream events (content_block_delta, ping,
// etc.) are forwarded verbatim; decoding them only adds allocations and GC
// pressure on the hot path.
func sseEventNeedsJSONParse(eventName string, data []byte, useNoopDeltaKeepalive, needModelReplace bool) bool {
	eventName = strings.ToLower(strings.TrimSpace(eventName))
	if eventName == "" || eventName == "message_start" || eventName == "message_delta" {
		return true
	}
	if useNoopDeltaKeepalive {
		switch eventName {
		case "content_block_start", "content_block_delta", "content_block_stop", "message_stop":
			return true
		}
	}
	if needModelReplace && bytes.Contains(data, sseMessageFieldBytes) {
		return true
	}
	return bytes.Contains(data, sseUsageFieldBytes)
}

func (s *GatewayService) handleStreamingResponse(ctx context.Context, resp *http.Response, c *gin.Context, account *Account, startTime time.Time, originalModel, mappedModel string, mimicClaudeCode bool) (*streamingResult, error) {
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	// 更新5h窗口状态
	s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)

	// 首次可见输出被接受前，不暴露本次账号尝试的响应头。
	// 空流失败不得污染下一次账号重试。
	applyStreamHeaders := func(includeUpstream bool) {
		if includeUpstream && s.responseHeaderFilter != nil {
			responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
		}
		c.Header("Content-Type", "text/event-stream")
		c.Header("Cache-Control", "no-cache")
		c.Header("Connection", "keep-alive")
		c.Header("X-Accel-Buffering", "no")
		if includeUpstream {
			if v := resp.Header.Get("x-request-id"); v != "" {
				c.Header("x-request-id", v)
			}
		}
	}

	w := c.Writer
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming not supported")
	}

	usage := &ClaudeUsage{}
	var firstTokenMs *int
	var messageStartReportedOutput bool
	var firstVisibleOutputScanGuard atomic.Bool
	var pendingCarryBytes int
	var scanCarryBytes atomic.Int64
	firstVisibleOutputScanGuard.Store(true)
	scanner := bufio.NewScanner(resp.Body)
	// 设置更大的buffer以处理长行
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	scanBuf := getSSEScannerBuf64K()
	scanner.Buffer(scanBuf[:0], maxLineSize)
	scanFirstVisibleLine := anthropicFirstVisibleOutputScanLines(&firstVisibleOutputScanGuard)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, func(data []byte, atEOF bool) (int, []byte, error) {
		advance, token, err := scanFirstVisibleLine(data, atEOF)
		if err == nil && firstVisibleOutputScanGuard.Load() {
			limit := int64(anthropicFirstVisibleOutputMaxBytes) - scanCarryBytes.Load()
			if int64(len(token)) > limit || (token == nil && int64(len(data)) > limit) {
				return 0, nil, errAnthropicFirstVisibleOutputLimit
			}
		}
		return advance, token, err
	}))

	type scanEvent struct {
		line      string
		err       error
		processed chan struct{}
	}
	// 独立 goroutine 读取上游，避免读取阻塞导致超时/keepalive无法处理
	events := make(chan scanEvent, 16)
	done := make(chan struct{})
	queueBudget := newSSEQueueBudget(s.cfg)
	sendEvent := func(ev scanEvent) bool {
		if !queueBudget.acquire(len(ev.line), done) {
			return false
		}
		select {
		case events <- ev:
			return true
		case <-done:
			queueBudget.release(len(ev.line))
			return false
		}
	}
	var lastReadAt int64
	atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
	go func(scanBuf *sseScannerBuf64K) {
		defer close(events)
		// 私有生命周期通知必须在 buffer 归还后、events 关闭前发布。
		if observer, ok := resp.Body.(interface{ sseReaderCompleted(*sseQueueBudget) }); ok {
			defer observer.sseReaderCompleted(queueBudget)
		}
		defer putSSEScannerBuf64K(scanBuf)
		for scanner.Scan() {
			atomic.StoreInt64(&lastReadAt, time.Now().UnixNano())
			ev := scanEvent{line: scanner.Text()}
			if firstVisibleOutputScanGuard.Load() && strings.TrimSpace(ev.line) == "" {
				// 首可见输出前不能跨事件预读；先让消费方判定本事件并释放缓冲。
				// 否则下一条合法大行可能仍被旧的 8 MiB 限制误判。
				ev.processed = make(chan struct{})
			}
			if !sendEvent(ev) {
				return
			}
			if ev.processed != nil {
				select {
				case <-ev.processed:
				case <-done:
					return
				}
			}
		}
		if err := scanner.Err(); err != nil {
			_ = sendEvent(scanEvent{err: err})
		}
	}(scanBuf)
	defer func() {
		// 先停止发送，再关闭 body 解除 Scan 阻塞，并等待读取协程退出。
		// 避免终态/超时返回后仍读取上游，或与调用方的取消和 Close 并发。
		close(done)
		_ = resp.Body.Close()
		for ev := range events {
			queueBudget.release(len(ev.line))
		}
	}()

	streamInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamDataIntervalTimeout > 0 {
		streamInterval = time.Duration(s.cfg.Gateway.StreamDataIntervalTimeout) * time.Second
	}
	// 仅监控上游数据间隔超时，避免下游写入阻塞导致误判
	var intervalTicker *time.Ticker
	if streamInterval > 0 {
		intervalTicker = time.NewTicker(streamInterval)
		defer intervalTicker.Stop()
	}
	var intervalCh <-chan time.Time
	if intervalTicker != nil {
		intervalCh = intervalTicker.C
	}

	// 下游 keepalive：防止代理/Cloudflare Tunnel 因连接空闲而断开
	keepaliveInterval := time.Duration(0)
	if s.cfg != nil && s.cfg.Gateway.StreamKeepaliveInterval > 0 {
		keepaliveInterval = time.Duration(s.cfg.Gateway.StreamKeepaliveInterval) * time.Second
	}
	var keepaliveTimer *time.Timer
	if keepaliveInterval > 0 {
		keepaliveTimer = time.NewTimer(keepaliveInterval)
		defer keepaliveTimer.Stop()
	}
	var keepaliveCh <-chan time.Time
	if keepaliveTimer != nil {
		keepaliveCh = keepaliveTimer.C
	}
	lastDataAt := time.Now()
	resetKeepaliveTimer := func() {
		if keepaliveTimer == nil {
			return
		}
		if !keepaliveTimer.Stop() {
			select {
			case <-keepaliveTimer.C:
			default:
			}
		}
		keepaliveTimer.Reset(keepaliveInterval)
	}

	needModelReplace := originalModel != mappedModel
	clientModel := compositeClientModel(ctx, "")
	clientDisconnected := false // 客户端断开标志，断开后继续读取上游以获取完整usage
	toolNameRestorer := newToolNameStreamRestorer(toolNameRewriteFromContext(c))
	sawTerminalEvent := false
	var terminalDeadline time.Time
	var terminalTimer *time.Timer
	var terminalCh <-chan time.Time
	defer func() {
		if terminalTimer != nil {
			terminalTimer.Stop()
		}
	}()
	markTerminal := func() {
		if sawTerminalEvent {
			return // 上游 ping 或重复 stop 都不能延长固定尾窗口。
		}
		sawTerminalEvent = true
		terminalDeadline = time.Now().Add(anthropicTerminalUsageGrace)
		terminalTimer = time.NewTimer(anthropicTerminalUsageGrace)
		terminalCh = terminalTimer.C
	}
	visibleOutput := &anthropicVisibleOutputTracker{}
	outputCommitted := false
	var stagedOutput bytes.Buffer
	failBeforeVisibleOutput := func(reason, message string) (*streamingResult, error) {
		body, _ := json.Marshal(map[string]any{
			"type":  "error",
			"error": map[string]string{"type": reason, "message": message},
		})
		return nil, &UpstreamFailoverError{
			StatusCode:               http.StatusBadGateway,
			ResponseBody:             body,
			ResponseHeaders:          resp.Header.Clone(),
			RetryableOnSameAccount:   true,
			SafeToFailoverAfterWrite: true, // 此前最多只写过传输注释，可以安全重试。
			// Kiro 收尾却零可见输出：若近期只有这一条请求在空回复，说明是请求内容触发的，
			// 同账号其他请求照常成功。按请求级处理，不对账号做一分钟临时封禁，否则该账号
			// 若是分组里某模型唯一的来源，这一条坏请求会让所有用户在冷却期内 503。
			// 不同请求都空回复时（账号级故障）仍保留冷却，见 kiroEmptyReplyTracker。
			// 不要求已见终态：上游直接断流（无 message_stop）时同样只说明这条请求出了问题，
			// 是否账号级由近期成功与指纹判断。指纹用提示词总量，同一请求各次重试一致。
			RequestScopedTransient: reason == "empty_visible_output" && account != nil && account.IsKiro() &&
				defaultKiroEmptyReplyTracker.recordAndIsRequestScoped(account.ID, mappedModel,
					usage.InputTokens+usage.CacheReadInputTokens+usage.CacheCreationInputTokens),
		}
	}
	useNoopDeltaKeepalive := c != nil && c.Request != nil && shouldUseClaudeCodeNoopDeltaKeepalive(c.GetHeader("User-Agent"))
	noopDeltaKeepaliveBlockIndex := -1
	noopDeltaKeepaliveDeltaType := ""

	pendingEventLines := make([]string, 0, 4)
	pendingEventBytes := 0

	type sseFrame struct {
		prefix   string // data 前缀；没有 data 时为整个 SSE block
		data     string
		decoded  map[string]any
		terminal bool
	}
	dataPrefix := func(eventName string) string {
		if eventName == "" {
			return "data: "
		}
		return "event: " + eventName + "\ndata: "
	}

	// 用量、模型和终态都来自原始事件，不能按还原后输出的帧数计算。
	processSSEEvent := func(lines []string) (sseFrame, error) {
		eventName := ""
		dataLine := ""
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "event:") {
				eventName = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
				continue
			}
			if dataLine == "" && strings.HasPrefix(trimmed, "data:") {
				dataLine = strings.TrimLeft(strings.TrimPrefix(trimmed, "data:"), " \t\n\f\r")
			}
		}

		if eventName == "error" {
			return sseFrame{}, &sseStreamErrorEventError{RawData: dataLine}
		}
		if dataLine == "" {
			return sseFrame{prefix: strings.Join(lines, "\n") + "\n\n"}, nil
		}

		frame := sseFrame{prefix: dataPrefix(eventName), data: dataLine}
		if dataLine == "[DONE]" {
			frame.terminal = true
			return frame, nil
		}

		dataLineBytes := streamEventBytes(dataLine)
		if (outputCommitted || clientDisconnected) && !sseEventNeedsJSONParse(eventName, dataLineBytes, useNoopDeltaKeepalive, needModelReplace) {
			// 普通内容帧无需整段解码。仅合法的 message_stop JSON 进入固定尾窗。
			if bytes.Contains(dataLineBytes, sseModelFieldBytes) {
				observer.ObserveAnthropic(dataLineBytes)
			}
			switch gjson.GetBytes(dataLineBytes, "type").String() {
			case "message_stop":
				frame.terminal = gjson.ValidBytes(dataLineBytes)
			case "error":
				if gjson.ValidBytes(dataLineBytes) {
					return sseFrame{}, &sseStreamErrorEventError{RawData: dataLine}
				}
			}
			return frame, nil
		}

		var event map[string]any
		if err := json.Unmarshal(dataLineBytes, &event); err != nil {
			return frame, nil // 原样透传无法解码的 data。
		}

		eventType, _ := event["type"].(string)
		observer.ObserveAnthropic(dataLineBytes)
		if eventType == "error" {
			return sseFrame{}, &sseStreamErrorEventError{RawData: dataLine}
		}
		if eventName == "" {
			frame.prefix = dataPrefix(eventType)
		}
		frame.decoded = event
		frame.terminal = eventType == "message_stop"
		eventChanged := false

		if useNoopDeltaKeepalive {
			switch eventType {
			case "content_block_start":
				if idx, ok := sseEventIndex(event); ok {
					noopDeltaKeepaliveBlockIndex = -1
					noopDeltaKeepaliveDeltaType = ""
					if contentBlock, ok := event["content_block"].(map[string]any); ok {
						blockType, _ := contentBlock["type"].(string)
						if deltaType := claudeCodeKeepaliveDeltaTypeForContentBlock(blockType); deltaType != "" {
							noopDeltaKeepaliveBlockIndex = idx
							noopDeltaKeepaliveDeltaType = deltaType
						}
					}
				}
			case "content_block_delta":
				if idx, ok := sseEventIndex(event); ok {
					if delta, ok := event["delta"].(map[string]any); ok {
						deltaType, _ := delta["type"].(string)
						if claudeCodeKeepaliveFieldForDeltaType(deltaType) != "" {
							noopDeltaKeepaliveBlockIndex = idx
							noopDeltaKeepaliveDeltaType = deltaType
						}
					}
				}
			case "content_block_stop":
				if idx, ok := sseEventIndex(event); ok && idx == noopDeltaKeepaliveBlockIndex {
					noopDeltaKeepaliveBlockIndex = -1
					noopDeltaKeepaliveDeltaType = ""
				}
			case "message_stop":
				noopDeltaKeepaliveBlockIndex = -1
				noopDeltaKeepaliveDeltaType = ""
			}
		}

		// 兼容 Kimi cached_tokens → cache_read_input_tokens
		if eventType == "message_start" {
			if msg, ok := event["message"].(map[string]any); ok {
				if u, ok := msg["usage"].(map[string]any); ok {
					eventChanged = reconcileCachedTokens(u) || eventChanged
				}
			}
		}
		if eventType == "message_delta" {
			if u, ok := event["usage"].(map[string]any); ok {
				eventChanged = reconcileCachedTokens(u) || eventChanged
			}
		}

		// Cache TTL Override: 重写 SSE 事件中的 cache_creation 分类。
		// 账号级设置优先；全局 1h 请求注入开启时，默认把 usage 计费归回 5m。
		if overrideTarget, ok := s.resolveCacheTTLUsageOverrideTarget(ctx, account); ok {
			if eventType == "message_start" {
				if msg, ok := event["message"].(map[string]any); ok {
					if u, ok := msg["usage"].(map[string]any); ok {
						eventChanged = rewriteCacheCreationJSON(u, overrideTarget) || eventChanged
					}
				}
			}
			if eventType == "message_delta" {
				if u, ok := event["usage"].(map[string]any); ok {
					eventChanged = rewriteCacheCreationJSON(u, overrideTarget) || eventChanged
				}
			}
		}

		if needModelReplace {
			if msg, ok := event["message"].(map[string]any); ok {
				if model, ok := msg["model"].(string); ok && model == mappedModel {
					msg["model"] = originalModel
					eventChanged = true
				}
			}
		}
		if clientModel != "" && eventType == "message_start" {
			if msg, ok := event["message"].(map[string]any); ok {
				if _, ok := msg["model"].(string); ok {
					msg["model"] = clientModel
					eventChanged = true
				}
			}
		}

		if patch := s.extractSSEUsagePatch(event); patch != nil {
			if eventType == "message_start" && patch.hasOutputTokens {
				// 只有起始事件明确报告的正输出才阻止未见正文的提前断流换号。
				messageStartReportedOutput = true
			}
			mergeSSEUsagePatch(usage, patch)
		}
		if eventType == "message_delta" {
			if usageObj, ok := event["usage"].(map[string]any); ok {
				if raw, exists := usageObj["_sub2api_kiro_credits"]; exists {
					delete(usageObj, "_sub2api_kiro_credits")
					// 调用方用请求头显式要积分时，改名为公开字段输出；否则照旧删除。
					if v, ok := parseSSEUsageFloat(raw); ok && v > 0 && upstreamCreditsRequested(c) {
						usageObj[upstreamCreditsUsageField] = raw
					}
					eventChanged = true
				}
			}
		}
		if eventChanged {
			if newData, err := json.Marshal(event); err == nil {
				frame.data = string(newData)
			}
		}
		return frame, nil
	}

	markDisconnected := func() {
		clientDisconnected = true
		logger.LegacyPrintf("service.gateway", "Client disconnected during streaming, continuing to drain upstream for billing")
		// 不 break：客户端断开后仍需继续合并本事件及后续事件的 usage，
		// 否则会漏计当前事件携带的 usage 导致少计费。后续写入由
		// clientDisconnected 守卫跳过。
	}

	// 所有恢复帧（包括 carry）走同一条输出路径。未改写的 JSON 保留原始字节，
	// 改写后的 JSON 分段写，不重建整块 SSE。只有真正可见的帧可释放前导。
	emitFrame := func(prefix string, payload []byte, decoded map[string]any, rewritten bool) bool {
		if clientDisconnected {
			return true
		}
		suffix := ""
		if payload == nil {
			prefix = reverseToolNamesIfPresentString(c, prefix)
		} else {
			suffix = "\n\n"
			payload = reverseToolNamesIfPresent(c, payload)
		}
		if !outputCommitted {
			if payload != nil {
				if decoded != nil || json.Unmarshal(payload, &decoded) == nil {
					visibleOutput.observe(decoded)
				}
			}
			if !visibleOutput.visible {
				if len(prefix)+len(payload)+len(suffix) > anthropicFirstVisibleOutputMaxBytes-stagedOutput.Len()-pendingCarryBytes {
					return false
				}
				// bytes.Buffer writes always return a nil error.
				_, _ = stagedOutput.WriteString(prefix)
				_, _ = stagedOutput.Write(payload)
				_, _ = stagedOutput.WriteString(suffix)
				return true
			}

			outputCommitted = true
			firstVisibleOutputScanGuard.Store(false)
			applyStreamHeaders(true)
			ms := int(time.Since(startTime).Milliseconds())
			firstTokenMs = &ms
			if account != nil && account.IsKiro() {
				defaultKiroEmptyReplyTracker.recordSuccess(account.ID)
			}
			if stagedOutput.Len() > 0 {
				_, err := w.Write(stagedOutput.Bytes())
				stagedOutput = bytes.Buffer{}
				if err != nil {
					markDisconnected()
					return true
				}
			}
		}
		if !rewritten || payload == nil {
			// 普通帧维持原先的 Write 调用，保留下游包装器的帧边界与写失败检测。
			block := prefix + openAIWSPayloadStringView(payload) + suffix
			if _, err := w.Write(streamEventBytes(block)); err != nil {
				markDisconnected()
				return true
			}
		} else {
			if _, err := w.Write(streamEventBytes(prefix)); err != nil {
				markDisconnected()
				return true
			}
			if _, err := w.Write(payload); err != nil {
				markDisconnected()
				return true
			}
			if _, err := w.Write(streamEventBytes(suffix)); err != nil {
				markDisconnected()
				return true
			}
		}
		flusher.Flush()
		lastDataAt = time.Now()
		resetKeepaliveTimer()
		return true
	}

	const carryPrefix = "event: content_block_delta\ndata: "
	flushCarry := func(beforeCleanTerminal bool) bool {
		if clientDisconnected || (!outputCommitted && !beforeCleanTerminal) || toolNameRestorer == nil || len(toolNameRestorer.carry) == 0 {
			return true
		}
		// 合法终态可先交付因匹配分片而暂扣的真实文本。其它退出路径只补发已提交的流。
		pendingCarryBytes = 0
		for _, restored := range toolNameRestorer.flush() {
			if !emitFrame(carryPrefix, restored, nil, true) {
				return false
			}
		}
		return true
	}

	emitRestored := func(frame sseFrame) bool {
		if clientDisconnected {
			return true // 下游断开后只保留原始事件解析和 usage 尾排。
		}
		if frame.data == "" {
			return emitFrame(frame.prefix, nil, nil, false)
		}
		payload := streamEventBytes(frame.data)
		if toolNameRestorer == nil || (!outputCommitted && frame.decoded == nil) {
			return emitFrame(frame.prefix, payload, frame.decoded, false)
		}
		var restored [2][]byte
		var n int
		if outputCommitted {
			n = toolNameRestorer.restoreInto(payload, &restored)
		} else {
			// restoreInto 至多修改本事件的 index；不要每帧扫描所有留尾的 index。
			idx := int(gjson.Get(frame.data, "index").Int())
			before := len(toolNameRestorer.carry[idx].text)
			n = toolNameRestorer.restoreInto(payload, &restored)
			pendingCarryBytes += len(toolNameRestorer.carry[idx].text) - before
			if pendingCarryBytes > anthropicFirstVisibleOutputMaxBytes-stagedOutput.Len() {
				return false
			}
		}
		for i, event := range restored[:n] {
			prefix := frame.prefix
			var decoded map[string]any
			unchanged := len(event) == len(payload) && len(event) > 0 && &event[0] == &payload[0]
			if i == 0 && n == 2 {
				prefix = carryPrefix // 合成 delta 不能继承原事件（例如 block_stop）的 event 名。
			} else if unchanged {
				decoded = frame.decoded
			}
			if !emitFrame(prefix, event, decoded, !unchanged) {
				return false
			}
		}
		return true
	}

	result := func() *streamingResult {
		return &streamingResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnected}
	}
	finishTerminal := func() (*streamingResult, error) {
		flushCarry(false)
		if !outputCommitted && !clientDisconnected {
			return failBeforeVisibleOutput("empty_visible_output", "Upstream stream ended without client-visible output")
		}
		return result(), nil
	}
	// 终止帧自己负责完整的 Anthropic SSE 错误，防止 handler 又补一帧。
	sendErrorEvent := func(reason, message string) {
		if clientDisconnected || (c.Request != nil && c.Request.Context().Err() != nil) {
			return
		}
		MarkResponseCommitted(c)
		MarkOpsStreamError(c, reason, message, http.StatusBadGateway)
		body, _ := json.Marshal(map[string]any{
			"type": "error", "error": map[string]string{"type": reason, "message": message},
		})
		if _, err := fmt.Fprintf(w, "event: error\ndata: %s\n\n", body); err != nil {
			markDisconnected()
			return
		}
		flusher.Flush()
	}
	finishReportedOutputError := func(reason, message string, err error) (*streamingResult, error) {
		// 未提交的前导和 carry 不能随错误泄漏；若心跳已提交 HTTP，只补一帧终止错误。
		flushCarry(false)
		if gatewaySSEStarted(c) {
			sendErrorEvent(reason, message)
		}
		return result(), err
	}
	preVisibleOverflow := func() (*streamingResult, error) {
		const reason = "first_visible_output_buffer_overflow"
		const message = "Upstream SSE exceeded the 8 MiB first-visible-output buffer limit"
		if messageStartReportedOutput {
			// 已计量的尝试必须结算；超限不应释放前导或触发换号。
			return finishReportedOutputError(reason, message, errAnthropicFirstVisibleOutputLimit)
		}
		return failBeforeVisibleOutput(reason, message)
	}

	for {
		// 队列持续 ready 时 select 可能一直处理 ping；绝对期限必须优先检查。
		if sawTerminalEvent && !time.Now().Before(terminalDeadline) {
			return finishTerminal()
		}
		select {
		case ev, ok := <-events:
			if !ok {
				if sawTerminalEvent {
					return finishTerminal()
				}
				if !outputCommitted && !clientDisconnected {
					if messageStartReportedOutput {
						return finishReportedOutputError("stream_read_error", "upstream stream ended without a terminal event", fmt.Errorf("stream usage incomplete: missing terminal event"))
					}
					return failBeforeVisibleOutput("empty_visible_output", "Upstream stream ended without client-visible output")
				}
				flushCarry(false)
				return result(), fmt.Errorf("stream usage incomplete: missing terminal event")
			}
			queueBudget.release(len(ev.line))
			if ev.err != nil {
				if sawTerminalEvent {
					return finishTerminal()
				}
				if !outputCommitted && !clientDisconnected &&
					(errors.Is(ev.err, errAnthropicFirstVisibleOutputLimit) || errors.Is(ev.err, bufio.ErrTooLong)) {
					return preVisibleOverflow()
				}
				// 断流根因发给客户端前去除内部网络地址。
				disconnectMsg := "upstream stream disconnected: " + sanitizeStreamError(ev.err)
				if !outputCommitted && !clientDisconnected && messageStartReportedOutput {
					if c.Request != nil && c.Request.Context().Err() != nil {
						clientDisconnected = true
					}
					return finishReportedOutputError("stream_read_error", disconnectMsg, fmt.Errorf("stream read error: %w", ev.err))
				}
				// 取消不允许再写下游；仍保留已观测的用量。
				if errors.Is(ev.err, context.Canceled) || errors.Is(ev.err, context.DeadlineExceeded) {
					clientDisconnected = true
					flushCarry(false)
					return result(), fmt.Errorf("stream usage incomplete: %w", ev.err)
				}
				if clientDisconnected {
					return result(), fmt.Errorf("stream usage incomplete after disconnect: %w", ev.err)
				}
				if !outputCommitted {
					return failBeforeVisibleOutput("upstream_disconnected", disconnectMsg)
				}
				flushCarry(false)
				if errors.Is(ev.err, bufio.ErrTooLong) {
					logger.LegacyPrintf("service.gateway", "SSE line too long: account=%d max_size=%d error=%v", account.ID, maxLineSize, ev.err)
					sendErrorEvent("response_too_large", fmt.Sprintf("upstream SSE line exceeded %d bytes", maxLineSize))
					return result(), ev.err
				}
				sendErrorEvent("stream_read_error", disconnectMsg)
				return result(), fmt.Errorf("stream read error: %w", ev.err)
			}
			line := ev.line
			trimmed := strings.TrimSpace(line)

			if trimmed == "" {
				if len(pendingEventLines) == 0 {
					if ev.processed != nil {
						close(ev.processed)
					}
					continue
				}

				frame, err := processSSEEvent(pendingEventLines)
				clear(pendingEventLines)
				pendingEventLines = pendingEventLines[:0]
				pendingEventBytes = 0
				if err != nil {
					var streamErr *sseStreamErrorEventError
					if errors.As(err, &streamErr) {
						streamErr.SafeToFailoverAfterWrite = !outputCommitted && !clientDisconnected
					}
					if clientDisconnected {
						return result(), nil
					}
					flushCarry(false)
					return nil, err
				}

				if frame.terminal {
					markTerminal()
					if !flushCarry(true) {
						return preVisibleOverflow()
					}
				}
				if !emitRestored(frame) {
					return preVisibleOverflow()
				}
				if ev.processed != nil {
					// 在 scanner 开始下一事件前公布本次恢复器留下的字节数。
					scanCarryBytes.Store(int64(pendingCarryBytes))
					close(ev.processed)
				}
				continue
			}

			if !outputCommitted && !clientDisconnected && len(line)+1 > anthropicFirstVisibleOutputMaxBytes-stagedOutput.Len()-pendingEventBytes-pendingCarryBytes {
				return preVisibleOverflow()
			}
			pendingEventBytes += len(line) + 1
			pendingEventLines = append(pendingEventLines, line)

		case <-terminalCh:
			return finishTerminal()

		case <-intervalCh:
			if sawTerminalEvent {
				continue // 终态后由固定尾窗口收集迟到 usage，不再使用闲置超时。
			}
			lastRead := time.Unix(0, atomic.LoadInt64(&lastReadAt))
			if time.Since(lastRead) < streamInterval {
				continue
			}
			if clientDisconnected {
				return result(), fmt.Errorf("stream usage incomplete after timeout")
			}
			if !outputCommitted && !messageStartReportedOutput {
				return failBeforeVisibleOutput("empty_visible_output", "Upstream stream produced no client-visible output before the idle timeout")
			}
			logger.LegacyPrintf("service.gateway", "Stream data interval timeout: account=%d model=%s interval=%s", account.ID, originalModel, streamInterval)
			// 处理流超时，可能标记账户为临时不可调度或错误状态
			if s.rateLimitService != nil {
				s.rateLimitService.HandleStreamTimeout(ctx, account, originalModel)
			}
			timeoutMessage := fmt.Sprintf("upstream stream idle for %s", streamInterval)
			timeoutErr := errors.New("stream data interval timeout")
			if !outputCommitted {
				return finishReportedOutputError("stream_timeout", timeoutMessage, timeoutErr)
			}
			flushCarry(false)
			sendErrorEvent("stream_timeout", timeoutMessage)
			return result(), timeoutErr

		case <-keepaliveCh:
			if clientDisconnected {
				continue
			}
			if time.Since(lastDataAt) < keepaliveInterval {
				resetKeepaliveTimer()
				continue
			}
			keepaliveBlock := ": ping\n\n"
			if outputCommitted {
				keepaliveBlock = "event: ping\ndata: {\"type\": \"ping\"}\n\n"
				if useNoopDeltaKeepalive && noopDeltaKeepaliveBlockIndex >= 0 {
					if block, ok := buildClaudeCodeNoopDeltaKeepalive(noopDeltaKeepaliveBlockIndex, noopDeltaKeepaliveDeltaType); ok {
						keepaliveBlock = block
					}
				}
			} else {
				applyStreamHeaders(false)
			}
			if _, werr := fmt.Fprint(w, keepaliveBlock); werr != nil {
				clientDisconnected = true
				logger.LegacyPrintf("service.gateway", "Client disconnected during keepalive ping, continuing to drain upstream for billing")
				continue
			}
			flusher.Flush()
			lastDataAt = time.Now()
			resetKeepaliveTimer()
		}
	}

}

func (s *GatewayService) parseSSEUsage(data string, usage *ClaudeUsage) {
	if usage == nil {
		return
	}

	var event map[string]any
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		return
	}

	if patch := s.extractSSEUsagePatch(event); patch != nil {
		mergeSSEUsagePatch(usage, patch)
	}
}

type sseUsagePatch struct {
	promptTokens             int
	promptCacheMissTokens    *int
	inputTokens              int
	hasInputTokens           bool
	outputTokens             int
	hasOutputTokens          bool
	cacheCreationInputTokens int
	hasCacheCreationInput    bool
	cacheReadInputTokens     int
	hasCacheReadInput        bool
	cacheCreation5mTokens    int
	hasCacheCreation5m       bool
	cacheCreation1hTokens    int
	hasCacheCreation1h       bool
	kiroCredits              float64
	hasKiroCredits           bool
}

func (s *GatewayService) extractSSEUsagePatch(event map[string]any) *sseUsagePatch {
	if len(event) == 0 {
		return nil
	}

	eventType, _ := event["type"].(string)
	switch eventType {
	case "message_start":
		msg, _ := event["message"].(map[string]any)
		usageObj, _ := msg["usage"].(map[string]any)
		if len(usageObj) == 0 {
			return nil
		}

		patch := extractAnthropicPromptPatch(usageObj)
		patch.hasInputTokens = true
		if v, ok := parseSSEUsageInt(usageObj["input_tokens"]); ok {
			patch.inputTokens = v
		}
		if v, ok := parseSSEUsageInt(usageObj["cache_creation_input_tokens"]); ok {
			patch.cacheCreationInputTokens = v
			patch.hasCacheCreationInput = true
		}
		if v, ok := parseSSEUsageInt(usageObj["cache_read_input_tokens"]); ok {
			patch.cacheReadInputTokens = max(v, 0)
			patch.hasCacheReadInput = true
		}
		applyAnthropicCacheReadAliases(patch, usageObj)
		// message_start 可能已带非零 output_tokens；流在 message_delta 前中断时它是
		// 唯一已观测到的输出用量。message_delta 的 output_tokens 是累计值，后续覆盖即可。
		if v, ok := parseSSEUsageInt(usageObj["output_tokens"]); ok && v > 0 {
			patch.outputTokens = v
			patch.hasOutputTokens = true
		}
		if cc, ok := usageObj["cache_creation"].(map[string]any); ok {
			if v, exists := parseSSEUsageInt(cc["ephemeral_5m_input_tokens"]); exists {
				patch.cacheCreation5mTokens = v
				patch.hasCacheCreation5m = true
			}
			if v, exists := parseSSEUsageInt(cc["ephemeral_1h_input_tokens"]); exists {
				patch.cacheCreation1hTokens = v
				patch.hasCacheCreation1h = true
			}
		}
		return patch

	case "message_delta":
		usageObj, _ := event["usage"].(map[string]any)
		if len(usageObj) == 0 {
			return nil
		}

		patch := extractAnthropicPromptPatch(usageObj)
		if v, ok := parseSSEUsageInt(usageObj["input_tokens"]); ok && v > 0 {
			patch.inputTokens = v
			patch.hasInputTokens = true
		}
		if v, ok := parseSSEUsageInt(usageObj["output_tokens"]); ok && v > 0 {
			patch.outputTokens = v
			patch.hasOutputTokens = true
		}
		if v, ok := parseSSEUsageInt(usageObj["cache_creation_input_tokens"]); ok && v >= 0 {
			patch.cacheCreationInputTokens = v
			patch.hasCacheCreationInput = true
		}
		if v, ok := parseSSEUsageInt(usageObj["cache_read_input_tokens"]); ok {
			patch.cacheReadInputTokens = max(v, 0)
			patch.hasCacheReadInput = true
		}
		applyAnthropicCacheReadAliases(patch, usageObj)
		if cc, ok := usageObj["cache_creation"].(map[string]any); ok {
			if v, exists := parseSSEUsageInt(cc["ephemeral_5m_input_tokens"]); exists {
				patch.cacheCreation5mTokens = v
				patch.hasCacheCreation5m = true
			}
			if v, exists := parseSSEUsageInt(cc["ephemeral_1h_input_tokens"]); exists {
				patch.cacheCreation1hTokens = v
				patch.hasCacheCreation1h = true
			}
		}
		if v, ok := parseSSEUsageFloat(usageObj["_sub2api_kiro_credits"]); ok && v > 0 {
			patch.kiroCredits = v
			patch.hasKiroCredits = true
		}
		return patch
	}

	return nil
}

func extractAnthropicPromptPatch(usageObj map[string]any) *sseUsagePatch {
	patch := &sseUsagePatch{}
	patch.promptTokens, _ = parseSSEUsageInt(usageObj["prompt_tokens"])
	if value, ok := parseSSEUsageInt(usageObj["prompt_cache_miss_tokens"]); ok {
		patch.promptCacheMissTokens = &value
	}
	return patch
}

func applyAnthropicCacheReadAliases(patch *sseUsagePatch, usageObj map[string]any) {
	details, _ := usageObj["prompt_tokens_details"].(map[string]any)
	for _, alias := range []any{usageObj["cached_tokens"], details["cached_tokens"], usageObj["prompt_cache_hit_tokens"]} {
		if patch.cacheReadInputTokens != 0 {
			break
		}
		if value, ok := parseSSEUsageInt(alias); ok {
			patch.cacheReadInputTokens = max(value, 0)
			patch.hasCacheReadInput = true
		}
	}
}

func mergeSSEUsagePatch(usage *ClaudeUsage, patch *sseUsagePatch) {
	if usage == nil || patch == nil {
		return
	}

	if patch.hasInputTokens {
		usage.InputTokens = patch.inputTokens
	}
	if patch.hasCacheCreationInput && (patch.cacheCreationInputTokens > 0 || usage.CacheCreationInputTokens <= 0) {
		usage.CacheCreationInputTokens = patch.cacheCreationInputTokens
		usage.cacheCreationInputTokensPresent = true
		usage.cacheCreationInputTokensFromDetails = false
	}
	if patch.hasCacheReadInput && (patch.cacheReadInputTokens > 0 || usage.CacheReadInputTokens <= 0) {
		usage.CacheReadInputTokens = patch.cacheReadInputTokens
	}
	if patch.hasOutputTokens {
		usage.OutputTokens = patch.outputTokens
	}
	if patch.hasCacheCreation5m {
		usage.CacheCreation5mTokens = patch.cacheCreation5mTokens
	}
	if patch.hasCacheCreation1h {
		usage.CacheCreation1hTokens = patch.cacheCreation1hTokens
	}
	if (!usage.cacheCreationInputTokensPresent || usage.cacheCreationInputTokensFromDetails || usage.CacheCreationInputTokens <= 0) && (patch.hasCacheCreation5m || patch.hasCacheCreation1h) {
		usage.CacheCreationInputTokens = max(usage.CacheCreation5mTokens, 0) + max(usage.CacheCreation1hTokens, 0)
		usage.cacheCreationInputTokensFromDetails = true
	}
	normalizeAnthropicPromptTotal(usage, patch.promptTokens, patch.promptCacheMissTokens)
	if patch.hasKiroCredits {
		usage.KiroCredits = patch.kiroCredits
	}
}

func parseSSEUsageFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case int32:
		return float64(v), true
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return f, true
		}
	case string:
		if parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return parsed, true
		}
	}
	return 0, false
}

func parseSSEUsageInt(value any) (int, bool) {
	switch v := value.(type) {
	case float64:
		return int(v), true
	case float32:
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	case int32:
		return int(v), true
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return int(i), true
		}
		if f, err := v.Float64(); err == nil {
			return int(f), true
		}
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return parsed, true
		}
	}
	return 0, false
}

// applyCacheTTLOverride 将所有 cache creation tokens 归入指定的 TTL 类型。
// target 为 "5m" 或 "1h"。返回 true 表示发生了变更。
func applyCacheTTLOverride(usage *ClaudeUsage, target string) bool {
	total := max(usage.CacheCreationInputTokens, 0)
	if total == 0 {
		total = max(usage.CacheCreation5mTokens, 0) + max(usage.CacheCreation1hTokens, 0)
	}
	switch target {
	case "1h":
		if usage.CacheCreation1hTokens == total && usage.CacheCreation5mTokens == 0 {
			return false // 已经全是 1h
		}
		usage.CacheCreation1hTokens = total
		usage.CacheCreation5mTokens = 0
	default: // "5m"
		if usage.CacheCreation5mTokens == total && usage.CacheCreation1hTokens == 0 {
			return false // 已经全是 5m
		}
		usage.CacheCreation5mTokens = total
		usage.CacheCreation1hTokens = 0
	}
	return true
}

// rewriteCacheCreationJSON 在 JSON usage 对象中重写 cache_creation 嵌套对象的 TTL 分类。
// usageObj 是 usage JSON 对象（map[string]any）。
func rewriteCacheCreationJSON(usageObj map[string]any, target string) bool {
	ccObj, _ := usageObj["cache_creation"].(map[string]any)
	if ccObj == nil {
		return false
	}
	v5m, _ := parseSSEUsageInt(ccObj["ephemeral_5m_input_tokens"])
	v1h, _ := parseSSEUsageInt(ccObj["ephemeral_1h_input_tokens"])
	aggregate, present := parseSSEUsageInt(usageObj["cache_creation_input_tokens"])
	usage := ClaudeUsage{
		CacheCreationInputTokens:        aggregate,
		cacheCreationInputTokensPresent: present,
		CacheCreation5mTokens:           v5m,
		CacheCreation1hTokens:           v1h,
	}
	if !applyCacheTTLOverride(&usage, target) {
		return false
	}
	ccObj["ephemeral_5m_input_tokens"] = float64(usage.CacheCreation5mTokens)
	ccObj["ephemeral_1h_input_tokens"] = float64(usage.CacheCreation1hTokens)
	return true
}

func (s *GatewayService) resolveCacheTTLUsageOverrideTarget(ctx context.Context, account *Account) (string, bool) {
	if account == nil {
		return "", false
	}
	if account.IsCacheTTLOverrideEnabled() {
		return account.GetCacheTTLOverrideTarget(), true
	}
	if account.IsAnthropicOAuthOrSetupToken() && s != nil && s.settingService != nil && s.settingService.IsAnthropicCacheTTL1hInjectionEnabled(ctx) {
		return cacheTTLTarget5m, true
	}
	return "", false
}

func (s *GatewayService) handleNonStreamingResponse(ctx context.Context, resp *http.Response, c *gin.Context, account *Account, originalModel, mappedModel string) (*ClaudeUsage, error) {
	// 更新5h窗口状态
	s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)

	body, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, anthropicTooLargeError)
	if err != nil {
		return nil, err
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveAnthropic(body)

	// 解析usage
	var response struct {
		Usage ClaudeUsage `json:"usage"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			return nil, invalidNonStreamingJSONFailoverError(ctx, s.rateLimitService, resp, account, body, err, mappedModel)
		}
		return nil, fmt.Errorf("parse response: %w", err)
	}

	mergeRawAnthropicCacheCreationUsage(gjson.GetBytes(body, "usage"), &response.Usage)
	normalizeAnthropicCompatiblePromptUsage(gjson.GetBytes(body, "usage"), &response.Usage)

	// 兼容 Kimi cached_tokens → cache_read_input_tokens
	if response.Usage.CacheReadInputTokens == 0 {
		cachedTokens := gjson.GetBytes(body, "usage.cached_tokens").Int()
		if cachedTokens > 0 {
			response.Usage.CacheReadInputTokens = int(cachedTokens)
			if newBody, err := sjson.SetBytes(body, "usage.cache_read_input_tokens", cachedTokens); err == nil {
				body = newBody
			}
		}
	}

	// Cache TTL Override: 重写 non-streaming 响应中的 cache_creation 分类。
	// 账号级设置优先；全局 1h 请求注入开启时，默认把 usage 计费归回 5m。
	if overrideTarget, ok := s.resolveCacheTTLUsageOverrideTarget(ctx, account); ok {
		if changed := applyCacheTTLOverride(&response.Usage, overrideTarget); changed && gjson.GetBytes(body, "usage.cache_creation").IsObject() {
			// 同步更新 body JSON 中的嵌套 cache_creation 对象
			if newBody, err := sjson.SetBytes(body, "usage.cache_creation.ephemeral_5m_input_tokens", response.Usage.CacheCreation5mTokens); err == nil {
				body = newBody
			}
			if newBody, err := sjson.SetBytes(body, "usage.cache_creation.ephemeral_1h_input_tokens", response.Usage.CacheCreation1hTokens); err == nil {
				body = newBody
			}
		}
	}

	// 如果有模型映射，替换响应中的model字段
	if originalModel != mappedModel {
		body = s.replaceModelInResponseBody(body, mappedModel, originalModel)
	}
	body = restoreCompositeClientModel(ctx, body)

	responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)

	contentType := "application/json"
	if s.cfg != nil && !s.cfg.Security.ResponseHeaders.Enabled {
		if upstreamType := resp.Header.Get("Content-Type"); upstreamType != "" {
			contentType = upstreamType
		}
	}

	body = reverseToolNamesIfPresent(c, body)
	body = stripSub2apiInternalUsageFieldsFromBody(body)

	// 写入响应
	c.Data(resp.StatusCode, contentType, body)

	return &response.Usage, nil
}

// replaceModelInResponseBody 替换响应体中的model字段
// 使用 gjson/sjson 精确替换，避免全量 JSON 反序列化
func (s *GatewayService) replaceModelInResponseBody(body []byte, fromModel, toModel string) []byte {
	if m := gjson.GetBytes(body, "model"); m.Exists() && m.Str == fromModel {
		newBody, err := sjson.SetBytes(body, "model", toModel)
		if err != nil {
			return body
		}
		return newBody
	}
	return body
}

// reconcileCachedTokens 兼容 Kimi 等上游：
// 将 OpenAI 风格的 cached_tokens 映射到 Claude 标准的 cache_read_input_tokens
func reconcileCachedTokens(usage map[string]any) bool {
	if usage == nil {
		return false
	}
	cacheRead, _ := usage["cache_read_input_tokens"].(float64)
	if cacheRead > 0 {
		return false // 已有标准字段，无需处理
	}
	cached, _ := usage["cached_tokens"].(float64)
	if cached <= 0 {
		return false
	}
	usage["cache_read_input_tokens"] = cached
	return true
}
