package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type antigravityCompatTokenCache struct {
	token string
}

type antigravityCompatErrorReader struct {
	data []byte
	off  int
	err  error
}

type antigravityCompatNotifyingWriter struct {
	gin.ResponseWriter
	wrote chan struct{}
}

func (w *antigravityCompatNotifyingWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	select {
	case w.wrote <- struct{}{}:
	default:
	}
	return n, err
}

func (r *antigravityCompatErrorReader) Read(p []byte) (int, error) {
	if r.off < len(r.data) {
		n := copy(p, r.data[r.off:])
		r.off += n
		return n, nil
	}
	return 0, r.err
}

func (r *antigravityCompatErrorReader) Close() error { return nil }

func (c *antigravityCompatTokenCache) GetAccessToken(context.Context, string) (string, error) {
	return c.token, nil
}

func (c *antigravityCompatTokenCache) SetAccessToken(context.Context, string, string, time.Duration) error {
	return nil
}

func (c *antigravityCompatTokenCache) DeleteAccessToken(context.Context, string) error {
	return nil
}

func (c *antigravityCompatTokenCache) AcquireRefreshLock(context.Context, string, time.Duration) (bool, error) {
	return true, nil
}

func (c *antigravityCompatTokenCache) ReleaseRefreshLock(context.Context, string) error {
	return nil
}

func newAntigravityCompatService(cfg config.GatewayConfig, upstream HTTPUpstream) *AntigravityGatewayService {
	tokenProvider := NewAntigravityTokenProvider(
		nil,
		&antigravityCompatTokenCache{token: "fresh-oauth-token"},
		nil,
	)
	return NewAntigravityGatewayService(
		nil,
		nil,
		nil,
		tokenProvider,
		nil,
		upstream,
		NewSettingService(&antigravitySettingRepoStub{}, &config.Config{Gateway: cfg}),
		nil,
	)
}

func newAntigravityCompatAccount(accountType string) *Account {
	return &Account{
		ID:          3757,
		Name:        "antigravity-compat",
		Platform:    PlatformAntigravity,
		Type:        accountType,
		Status:      StatusActive,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token": "stale-account-token",
			"project_id":   "project-3757",
			"model_mapping": map[string]any{
				"gemini-3.1-pro-high":      "gemini-3.1-pro-high",
				"claude-sonnet-4-5":        "claude-sonnet-4-5",
				"claude-sonnet-4-6":        "claude-sonnet-4-6",
				"claude-opus-4-6-thinking": "claude-opus-4-6-thinking",
			},
		},
	}
}

func newAntigravityCompatContext(method, path string, body []byte) (*gin.Context, *httptest.ResponseRecorder) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(method, path, bytes.NewReader(body))
	return c, recorder
}

func antigravityCompatSuccessResponse() *http.Response {
	body := `data: {"response":{"responseId":"resp_3757","candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":3}}}` + "\n\n"
	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
			"X-Request-Id": []string{"request-3757"},
		},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

func TestAntigravityCompatToolSchemaItemsMatchSelectedType(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const schema = `{"type":"object","properties":{
		"uri":{"type":["string","array"],"items":{"type":"string"}},
		"paths":{"type":["array","string"],"items":{"type":"integer"}},
		"nested":{"type":"array","items":{"type":"object","properties":{
			"uri":{"type":["string","array"],"items":{"type":"string"}}
		}}},
		"fallback":{"type":"array","items":17},
		"inferred":{"items":{"type":"integer"}},
		"items":{"type":"string"}
	}}`
	const expected = `{"type":"object","properties":{
		"uri":{"type":"string"},
		"paths":{"type":"array","items":{"type":"integer"}},
		"nested":{"type":"array","items":{"type":"object","properties":{
			"uri":{"type":"string"}
		}}},
		"fallback":{"type":"array","items":{"type":"string"}},
		"inferred":{"type":"array","items":{"type":"integer"}},
		"items":{"type":"string"}
	}}`
	for _, protocol := range []string{"chat", "responses", "messages"} {
		t.Run(protocol, func(t *testing.T) {
			var parameters map[string]any
			require.NoError(t, json.Unmarshal([]byte(schema), &parameters))
			tool := map[string]any{"name": "inspect", "parameters": parameters}
			request := map[string]any{"model": "gemini-3.1-pro-high", "max_tokens": 128}
			switch protocol {
			case "chat":
				request["messages"] = []map[string]any{{"role": "user", "content": "inspect URI"}}
				request["tools"] = []any{map[string]any{"type": "function", "function": tool}}
			case "responses":
				request["input"] = "inspect URI"
				tool["type"] = "function"
				request["tools"] = []any{tool}
			case "messages":
				request["messages"] = []map[string]any{{"role": "user", "content": "inspect URI"}}
				request["tools"] = []any{map[string]any{"name": "inspect", "input_schema": parameters}}
			}
			body, err := json.Marshal(request)
			require.NoError(t, err)
			var forwarded []byte
			upstream := &queuedHTTPUpstreamStub{
				responses: []*http.Response{antigravityCompatSuccessResponse()},
				onCall: func(req *http.Request, _ *queuedHTTPUpstreamStub) {
					forwarded, err = io.ReadAll(req.Body)
					require.NoError(t, err)
				},
			}
			svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
			account := newAntigravityCompatAccount(AccountTypeOAuth)
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/"+protocol, body)
			switch protocol {
			case "chat":
				_, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body, nil)
			case "responses":
				_, err = svc.ForwardAsResponses(context.Background(), c, account, body, nil)
			case "messages":
				_, err = svc.Forward(context.Background(), c, account, body, false)
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.JSONEq(t, expected, gjson.GetBytes(forwarded, "request.tools.0.functionDeclarations.0.parameters").Raw)
		})
	}
}

func TestConvertAntigravityCompatResponsesToAnthropic_VersionlessCodex(t *testing.T) {
	const identity = "You are Codex, a coding agent."
	const task = "\n  Keep subsequent instructions and GPT-6 model ids."
	for _, placement := range []string{"instructions", "system/string", "system/array", "developer/string", "developer/array"} {
		for _, text := range []string{identity + task, "Example:\n" + identity, identity + "example", "You are Codex, a coding agent helping with tests."} {
			t.Run(placement+"/"+text, func(t *testing.T) {
				input := []map[string]any{{"role": "user", "content": identity}}
				body := map[string]any{
					"model": "gemini-3.1-pro-high",
					"tools": []map[string]any{{
						"type": "function", "name": "example", "description": identity,
						"parameters": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]string{"type": "string", "description": identity}}},
					}},
				}
				if placement == "instructions" {
					body["instructions"] = text
				} else {
					role, form, _ := strings.Cut(placement, "/")
					var content any = text
					if form == "array" {
						content = []map[string]string{{"type": "input_text", "text": text}}
					}
					input = append([]map[string]any{{"role": role, "content": content}}, input...)
				}
				body["input"] = input
				encoded, err := json.Marshal(body)
				require.NoError(t, err)
				var request apicompat.ResponsesRequest
				require.NoError(t, json.Unmarshal(encoded, &request))
				got, err := convertAntigravityCompatResponsesToAnthropic(&request)
				require.NoError(t, err)
				want := text
				if text == identity+task {
					want = "You are an AI agent." + task
				}
				var system string
				require.NoError(t, json.Unmarshal(got.System, &system))
				require.Equal(t, want, system)
				require.Len(t, got.Messages, 1)
				require.Equal(t, "user", got.Messages[0].Role)
				var userText string
				require.NoError(t, json.Unmarshal(got.Messages[0].Content, &userText))
				require.Equal(t, identity, userText)
				require.Len(t, got.Tools, 1)
				require.Equal(t, "example", got.Tools[0].Name)
				require.Equal(t, identity, got.Tools[0].Description)
				require.JSONEq(t, gjson.GetBytes(encoded, "tools.0.parameters").Raw, string(got.Tools[0].InputSchema))
			})
		}
	}
}

func TestAntigravitySystemIdentityAcrossProtocols(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const task = "\nKeep GPT-5.6, gpt-6 and Claude model ids unchanged."
	for _, identity := range []string{"You are Codex, based on GPT-5.6.", "You are Codex, an agent based on GPT-6.", "You are Codex, a coding agent.", "You are GPT-6 running in the Codex CLI.", "You are Claude Code, Anthropic's official CLI for Claude."} {
		for _, model := range []string{"gemini-3.1-pro-high", "claude-sonnet-4-6"} {
			for _, protocol := range []string{"responses", "chat", "messages"} {
				for _, arraySystem := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/array=%t", identity, model, protocol, arraySystem), func(t *testing.T) {
						text := "x-anthropic-billing-header: cc_version=example;\n" + identity + task
						var system any = text
						if arraySystem {
							system = []map[string]any{{"type": "text", "text": text}}
						}
						request := map[string]any{"model": model, "max_tokens": 128}
						switch protocol {
						case "responses":
							request["input"] = identity
							request["instructions"] = text
							if arraySystem {
								delete(request, "instructions")
								request["input"] = []map[string]any{
									{"type": "message", "role": "developer", "content": []map[string]string{{"type": "input_text", "text": text}}},
									{"type": "message", "role": "user", "content": identity},
								}
							}
						case "chat":
							request["messages"] = []map[string]any{{"role": "system", "content": system}, {"role": "user", "content": identity}}
						case "messages":
							request["system"] = system
							request["messages"] = []map[string]any{{"role": "user", "content": identity}}
						}
						body, err := json.Marshal(request)
						require.NoError(t, err)
						var forwarded []byte
						upstream := &queuedHTTPUpstreamStub{
							responses: []*http.Response{antigravityCompatSuccessResponse()},
							onCall: func(req *http.Request, _ *queuedHTTPUpstreamStub) {
								forwarded, err = io.ReadAll(req.Body)
								require.NoError(t, err)
							},
						}
						svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
						account := newAntigravityCompatAccount(AccountTypeOAuth)
						c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/"+protocol, body)
						switch protocol {
						case "responses":
							_, err = svc.ForwardAsResponses(context.Background(), c, account, body, nil)
						case "chat":
							_, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body, nil)
						case "messages":
							_, err = svc.Forward(context.Background(), c, account, body, false)
						}
						require.NoError(t, err)
						systemText := gjson.GetBytes(forwarded, "request.systemInstruction.parts").Raw
						require.Contains(t, systemText, "You are an AI agent.")
						require.Contains(t, systemText, "Keep GPT-5.6, gpt-6 and Claude model ids unchanged.")
						require.NotContains(t, systemText, identity)
						require.NotContains(t, systemText, "x-anthropic-billing-header:")
						require.Equal(t, identity, gjson.GetBytes(forwarded, "request.contents.0.parts.0.text").String())
						require.Equal(t, model, gjson.GetBytes(forwarded, "model").String())
					})
				}
			}
		}
	}
}

func TestAntigravitySystemIdentityMultipleBlocksForward(test *testing.T) {
	gin.SetMode(gin.TestMode)
	const model = "gemini-3.1-pro-high"
	const stale = "You are Codex, based on GPT-6."
	const otherStale = "You are Claude Code, Anthropic's official CLI for Claude."
	const benign = "Keep GPT-5.6, gpt-6 and Claude model ids unchanged."
	const quoted = `"You are Codex, based on GPT-6."`
	const embedded = "Example identity:\nYou are Codex, based on GPT-6."
	const userText = stale + "\n" + otherStale
	for _, scenario := range []struct {
		name   string
		blocks []string
	}{
		{"benign_then_stale", []string{benign, stale}},
		{"native_then_stale", []string{"You are Antigravity, a helpful assistant.", stale}},
		{"multiple_stale", []string{stale, otherStale}},
	} {
		for _, protocol := range []string{"responses", "chat", "messages"} {
			for _, separateMessages := range []bool{false, true} {
				if protocol == "messages" && separateMessages {
					continue
				}
				test.Run(fmt.Sprintf("%s/%s/separate=%t", scenario.name, protocol, separateMessages), func(test *testing.T) {
					texts := append(append([]string{}, scenario.blocks...), quoted, embedded, benign)
					blocks := make([]map[string]any, 0, len(texts))
					for _, text := range texts {
						blocks = append(blocks, map[string]any{"type": "text", "text": text})
					}
					request := map[string]any{"model": model, "max_tokens": 128}
					tool := map[string]any{"name": "example", "description": userText, "parameters": map[string]any{"type": "object"}}
					switch protocol {
					case "responses", "chat":
						if protocol == "responses" {
							for _, block := range blocks {
								block["type"] = "input_text"
							}
							tool["type"] = "function"
							request["tools"] = []any{tool}
						} else {
							request["tools"] = []any{map[string]any{"type": "function", "function": tool}}
						}
						messages := []map[string]any{{"role": "system", "content": blocks}}
						if separateMessages {
							messages = nil
							for index, text := range texts {
								role := "system"
								if index%2 == 1 {
									role = "developer"
								}
								if protocol == "responses" && index == 0 {
									request["instructions"] = text
									continue
								}
								messages = append(messages, map[string]any{"role": role, "content": text})
							}
						}
						messages = append(messages, map[string]any{"role": "user", "content": userText})
						if protocol == "responses" {
							request["input"] = messages
						} else {
							request["messages"] = messages
						}
					case "messages":
						request["system"] = blocks
						request["messages"] = []map[string]any{{"role": "user", "content": userText}}
						request["tools"] = []any{map[string]any{"name": "example", "description": userText, "input_schema": map[string]any{"type": "object"}}}
					}
					body, err := json.Marshal(request)
					require.NoError(test, err)
					var forwarded []byte
					upstream := &queuedHTTPUpstreamStub{
						responses: []*http.Response{antigravityCompatSuccessResponse()},
						onCall: func(req *http.Request, _ *queuedHTTPUpstreamStub) {
							forwarded, err = io.ReadAll(req.Body)
							require.NoError(test, err)
						},
					}
					svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
					account := newAntigravityCompatAccount(AccountTypeOAuth)
					requestContext, _ := newAntigravityCompatContext(http.MethodPost, "/v1/"+protocol, body)
					switch protocol {
					case "responses":
						_, err = svc.ForwardAsResponses(context.Background(), requestContext, account, body, nil)
					case "chat":
						_, err = svc.ForwardAsChatCompletions(context.Background(), requestContext, account, body, nil)
					case "messages":
						_, err = svc.Forward(context.Background(), requestContext, account, body, false)
					}
					require.NoError(test, err)
					parts := gjson.GetBytes(forwarded, "request.systemInstruction.parts").Array()
					var systemTexts []string
					for _, part := range parts {
						systemTexts = append(systemTexts, part.Get("text").String())
					}
					require.NotEmpty(test, systemTexts)
					wantTexts := append([]string{}, texts...)
					for index, text := range wantTexts {
						if text == stale || text == otherStale {
							wantTexts[index] = "You are an AI agent."
						}
					}
					if scenario.name != "native_then_stale" {
						require.Contains(test, systemTexts[0], "You are Antigravity")
						systemTexts = systemTexts[1:]
						if protocol == "messages" {
							require.GreaterOrEqual(test, len(systemTexts), 2)
							require.Contains(test, systemTexts[0], "Below are your system instructions.")
							require.Equal(test, "\n--- [SYSTEM_PROMPT_END] ---", systemTexts[len(systemTexts)-1])
							systemTexts = systemTexts[1 : len(systemTexts)-1]
						}
					}
					separator := "\n\n"
					if protocol == "messages" {
						separator = "\n"
					}
					require.Equal(test, strings.Join(wantTexts, separator), strings.Join(systemTexts, "\n"))
					require.Equal(test, userText, gjson.GetBytes(forwarded, "request.contents.0.parts.0.text").String())
					require.Equal(test, userText, gjson.GetBytes(forwarded, "request.tools.0.functionDeclarations.0.description").String())
					require.Equal(test, model, gjson.GetBytes(forwarded, "model").String())
				})
			}
		}
	}
}

func TestInjectAntigravityGeminiSystemIdentity(t *testing.T) {
	const identity = "You are Codex, based on GPT-6."
	const mention = "Example: You are GPT-5.6 running in the Codex CLI."
	for _, existingIdentity := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing identity=%t", existingIdentity), func(t *testing.T) {
			parts := []map[string]any{
				{"text": "x-anthropic-billing-header: cc_version=example;"},
				{"text": identity, "custom": "preserved"},
				{"text": mention},
				{"text": `"You are Codex, based on GPT-6."`},
			}
			if existingIdentity {
				parts = append([]map[string]any{{"text": "You are Antigravity."}}, parts...)
			}
			body, err := json.Marshal(map[string]any{
				"systemInstruction": map[string]any{"parts": parts},
				"contents":          []map[string]any{{"role": "user", "parts": []map[string]string{{"text": identity}}}},
				"tools":             []map[string]any{{"functionDeclarations": []map[string]string{{"name": "example", "description": identity}}}},
			})
			require.NoError(t, err)
			got, err := injectIdentityPatchToGeminiRequest(body)
			require.NoError(t, err)
			require.Equal(t, "You are an AI agent.", gjson.GetBytes(got, "systemInstruction.parts.2.text").String())
			require.Equal(t, "preserved", gjson.GetBytes(got, "systemInstruction.parts.2.custom").String())
			require.Equal(t, mention, gjson.GetBytes(got, "systemInstruction.parts.3.text").String())
			require.Equal(t, `"You are Codex, based on GPT-6."`, gjson.GetBytes(got, "systemInstruction.parts.4.text").String())
			for _, field := range []string{"contents", "tools"} {
				require.JSONEq(t, gjson.GetBytes(body, field).Raw, gjson.GetBytes(got, field).Raw)
			}
			again, err := injectIdentityPatchToGeminiRequest(got)
			require.NoError(t, err)
			require.Equal(t, string(got), string(again))
		})
	}
}

func TestAntigravityCompatOAuthUsesNativeTokenAndRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name string
		path string
		body []byte
		call func(*AntigravityGatewayService, context.Context, *gin.Context, *Account, []byte) (*ForwardResult, error)
	}{
		{
			name: "chat completions",
			path: "/v1/chat/completions",
			body: []byte(`{"model":"gemini-3.1-pro-high","messages":[{"role":"user","content":"Reply exactly: ok"}]}`),
			call: func(svc *AntigravityGatewayService, ctx context.Context, c *gin.Context, account *Account, body []byte) (*ForwardResult, error) {
				return svc.ForwardAsChatCompletions(ctx, c, account, body, nil)
			},
		},
		{
			name: "responses",
			path: "/v1/responses",
			body: []byte(`{"model":"gemini-3.1-pro-high","input":"Reply exactly: ok"}`),
			call: func(svc *AntigravityGatewayService, ctx context.Context, c *gin.Context, account *Account, body []byte) (*ForwardResult, error) {
				return svc.ForwardAsResponses(ctx, c, account, body, nil)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var authorization string
			var upstreamPath string
			var upstreamAlt string
			upstream := &queuedHTTPUpstreamStub{
				responses: []*http.Response{antigravityCompatSuccessResponse()},
				onCall: func(req *http.Request, _ *queuedHTTPUpstreamStub) {
					authorization = req.Header.Get("Authorization")
					upstreamPath = req.URL.Path
					upstreamAlt = req.URL.Query().Get("alt")
				},
			}
			svc := newAntigravityCompatService(
				config.GatewayConfig{MaxLineSize: defaultMaxLineSize},
				upstream,
			)
			c, recorder := newAntigravityCompatContext(http.MethodPost, tt.path, tt.body)

			result, err := tt.call(svc, context.Background(), c, newAntigravityCompatAccount(AccountTypeOAuth), tt.body)

			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, "Bearer fresh-oauth-token", authorization)
			require.Equal(t, "/v1internal:streamGenerateContent", upstreamPath)
			require.Equal(t, "sse", upstreamAlt)
			require.Equal(t, "request-3757", result.RequestID)
			require.Equal(t, 8, result.Usage.InputTokens)
			require.Equal(t, 3, result.Usage.OutputTokens)
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Contains(t, recorder.Body.String(), "ok")
			if tt.name == "chat completions" {
				require.Equal(t, "stop", gjson.Get(recorder.Body.String(), "choices.0.finish_reason").String())
				require.Equal(t, int64(8), gjson.Get(recorder.Body.String(), "usage.prompt_tokens").Int())
				require.Equal(t, int64(3), gjson.Get(recorder.Body.String(), "usage.completion_tokens").Int())
			}
		})
	}
}

func TestAntigravityCompatRejectsUnsupportedAccountType(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name        string
		path        string
		accountType string
		call        func(*AntigravityGatewayService, context.Context, *gin.Context, *Account, []byte) (*ForwardResult, error)
	}{
		{
			name:        "chat completions upstream",
			path:        "/v1/chat/completions",
			accountType: AccountTypeUpstream,
			call: func(svc *AntigravityGatewayService, ctx context.Context, c *gin.Context, account *Account, body []byte) (*ForwardResult, error) {
				return svc.ForwardAsChatCompletions(ctx, c, account, body, nil)
			},
		},
		{
			name:        "responses setup token",
			path:        "/v1/responses",
			accountType: AccountTypeSetupToken,
			call: func(svc *AntigravityGatewayService, ctx context.Context, c *gin.Context, account *Account, body []byte) (*ForwardResult, error) {
				return svc.ForwardAsResponses(ctx, c, account, body, nil)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := []byte(`{"model":"gemini-3.1-pro-high"}`)
			c, recorder := newAntigravityCompatContext(http.MethodPost, tt.path, body)

			result, err := tt.call(&AntigravityGatewayService{}, context.Background(), c, newAntigravityCompatAccount(tt.accountType), body)

			require.Error(t, err)
			require.Nil(t, result)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Contains(t, recorder.Body.String(), "native OAuth account required for antigravity compatibility mode")
		})
	}
}

func TestBuildAntigravityCompatGeminiBody_BillingHeader(t *testing.T) {
	const header = "x-anthropic-billing-header: cch=abc;"
	svc := &AntigravityGatewayService{}
	for _, tail := range []string{"x-anthropic-billing-header:value", "  Hello"} {
		request, err := convertAntigravityCompatResponsesToAnthropic(&apicompat.ResponsesRequest{
			Model:        "gemini-2.5-flash",
			Instructions: header + "\n" + header + "\n" + tail,
			Input:        json.RawMessage(`"hi"`),
		})
		require.NoError(t, err)
		body, err := json.Marshal(request)
		require.NoError(t, err)
		wrapped, err := svc.buildAntigravityCompatGeminiBody(context.Background(), body, nil, "project-1", request.Model)
		require.NoError(t, err)
		if got := gjson.GetBytes(wrapped, "request.systemInstruction.parts.1.text").String(); got != tail {
			t.Errorf("system text = %q, want %q", got, tail)
		}
	}
}

func TestBuildAntigravityCompatGeminiBody_ConfiguresMixedToolInvocations(t *testing.T) {
	svc := &AntigravityGatewayService{}
	tests := []struct {
		name           string
		tools          string
		wantFuncs      bool
		wantGoogle     bool
		wantServerFlag bool
	}{
		{
			name:       "mixed server and client tools prefer client tools",
			tools:      `[{"name":"get_weather","input_schema":{"type":"object"}},{"type":"web_search_20250305","name":"web_search"}]`,
			wantFuncs:  true,
			wantGoogle: false,
		},
		{
			name:      "client tools only",
			tools:     `[{"name":"get_weather","input_schema":{"type":"object"}}]`,
			wantFuncs: true,
		},
		{
			name:       "server tools only",
			tools:      `[{"type":"web_search_20250305","name":"web_search"}]`,
			wantGoogle: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claudeBody := []byte(`{"messages":[{"role":"user","content":"hello"}],"tools":` + tt.tools + `}`)
			claudeBody = bytes.ReplaceAll(claudeBody, []byte{92}, nil)
			body, err := svc.buildAntigravityCompatGeminiBody(context.Background(), claudeBody, nil, "project-1", "gemini-2.5-flash")
			require.NoError(t, err)

			var wrapped map[string]any
			require.NoError(t, json.Unmarshal(body, &wrapped))
			request, ok := wrapped["request"].(map[string]any)
			require.True(t, ok)

			tools, _ := request["tools"].([]any)
			hasFuncs, hasGoogle := false, false
			for _, raw := range tools {
				tool, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if decls, ok := tool["functionDeclarations"].([]any); ok && len(decls) > 0 {
					hasFuncs = true
				}
				if _, ok := tool["googleSearch"]; ok {
					hasGoogle = true
				}
			}
			require.Equal(t, tt.wantFuncs, hasFuncs)
			require.Equal(t, tt.wantGoogle, hasGoogle)

			toolConfig, exists := request["toolConfig"].(map[string]any)
			if !tt.wantServerFlag {
				if exists {
					require.NotContains(t, toolConfig, "includeServerSideToolInvocations")
				}
				return
			}
			require.True(t, exists)
			require.Equal(t, true, toolConfig["includeServerSideToolInvocations"])
		})
	}
}

func TestAntigravityCompatChatMixedBuiltInToolsPreferClientFunctions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
	svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
	body := []byte(`{
		"model":"claude-opus-4-6-thinking",
		"messages":[{"role":"user","content":"hello"}],
		"stream":true,
		"tools":[
			{"type":"function","function":{"name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}},
			{"type":"function","function":{"name":"terminal","parameters":{"type":"object","properties":{"command":{"type":"string"}}}}},
			{"type":"web_search"},
			{"type":"code_execution"}
		]
	}`)
	c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", body)

	result, err := svc.ForwardAsChatCompletions(context.Background(), c, newAntigravityCompatAccount(AccountTypeOAuth), body, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.requestBodies, 1)
	requestBody := upstream.requestBodies[0]
	require.False(t, gjson.GetBytes(requestBody, "request.toolConfig.includeServerSideToolInvocations").Exists())
	require.Len(t, gjson.GetBytes(requestBody, "request.tools.0.functionDeclarations").Array(), 2)
	// No built-in tool entries should remain once client functions are present.
	for _, tool := range gjson.GetBytes(requestBody, "request.tools").Array() {
		require.False(t, tool.Get("googleSearch").Exists())
		require.False(t, tool.Get("codeExecution").Exists())
	}
}

func TestAntigravityCompatResponsesCodexWebSearchMixedWithFunctionsDropsBuiltins(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
	svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
	body := []byte(`{
		"model":"claude-sonnet-4-6",
		"input":"Reply with exactly: pong",
		"stream":true,
		"tools":[
			{"type":"function","name":"shell","description":"Run a shell command","parameters":{"type":"object","properties":{"command":{"type":"array","items":{"type":"string"}}},"required":["command"],"additionalProperties":false},"strict":true},
			{"type":"web_search"}
		]
	}`)
	c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)

	result, err := svc.ForwardAsResponses(context.Background(), c, newAntigravityCompatAccount(AccountTypeOAuth), body, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.requestBodies, 1)
	requestBody := upstream.requestBodies[0]
	require.Equal(t, "agent", gjson.GetBytes(requestBody, "requestType").String())
	require.NotEqual(t, "gemini-2.5-flash", gjson.GetBytes(requestBody, "model").String())
	require.True(t, gjson.GetBytes(requestBody, "request.tools.0.functionDeclarations.#(name==\"shell\")").Exists())
	for _, tool := range gjson.GetBytes(requestBody, "request.tools").Array() {
		require.False(t, tool.Get("googleSearch").Exists())
	}
	require.False(t, gjson.GetBytes(requestBody, "request.toolConfig.includeServerSideToolInvocations").Exists())
}

func TestAntigravityCompatPreservesChatTokenLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name string
		body string
		want int64
	}{
		{
			name: "legacy max_tokens below bridge floor",
			body: `{"model":"gemini-3.1-pro-high","messages":[{"role":"user","content":"ok"}],"max_tokens":8}`,
			want: 8,
		},
		{
			name: "max_completion_tokens takes precedence",
			body: `{"model":"gemini-3.1-pro-high","messages":[{"role":"user","content":"ok"}],"max_tokens":8,"max_completion_tokens":13}`,
			want: 13,
		},
		{
			name: "max_tokens at safe ceiling is preserved",
			body: `{"model":"gemini-3.1-pro-high","messages":[{"role":"user","content":"ok"}],"max_tokens":64000}`,
			want: 64000,
		},
		{
			name: "max_tokens above safe ceiling is clamped",
			body: `{"model":"gemini-3.1-pro-high","messages":[{"role":"user","content":"ok"}],"max_tokens":64001}`,
			want: 64000,
		},
		{
			name: "precedence applies before clamping",
			body: `{"model":"gemini-3.1-pro-high","messages":[{"role":"user","content":"ok"}],"max_tokens":8,"max_completion_tokens":64001}`,
			want: 64000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
			svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
			body := []byte(tt.body)
			c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", body)

			result, err := svc.ForwardAsChatCompletions(
				context.Background(),
				c,
				newAntigravityCompatAccount(AccountTypeOAuth),
				body,
				nil,
			)

			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.requestBodies, 1)
			require.Equal(t, tt.want, gjson.GetBytes(upstream.requestBodies[0], "request.generationConfig.maxOutputTokens").Int())
		})
	}
}

func TestPreserveChatCompletionTokenLimitIgnoresAbsentAndNonPositiveValues(t *testing.T) {
	tests := []struct {
		name    string
		request apicompat.ChatCompletionsRequest
	}{
		{name: "absent"},
		{name: "zero max_tokens", request: apicompat.ChatCompletionsRequest{MaxTokens: antigravityCompatIntPtr(0)}},
		{name: "negative max_completion_tokens takes precedence", request: apicompat.ChatCompletionsRequest{MaxTokens: antigravityCompatIntPtr(12), MaxCompletionTokens: antigravityCompatIntPtr(-1)}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claudeRequest := &apicompat.AnthropicRequest{MaxTokens: 99}
			preserveChatCompletionTokenLimit(&tt.request, claudeRequest)
			require.Equal(t, 99, claudeRequest.MaxTokens)
		})
	}
}

func antigravityCompatIntPtr(v int) *int { return &v }

func TestAntigravityCompatRoutesByMappedModelFamily(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		model          string
		wantClaudeBody bool
	}{
		{model: "gemini-3.1-pro-high"},
		{model: "claude-sonnet-4-5", wantClaudeBody: true},
	}

	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
			svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
			body := []byte(`{"model":"` + tt.model + `","messages":[{"role":"system","content":"Keep replies brief."},{"role":"user","content":"ok"}],"max_tokens":8}`)
			c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", body)

			result, err := svc.ForwardAsChatCompletions(
				context.Background(),
				c,
				newAntigravityCompatAccount(AccountTypeOAuth),
				body,
				nil,
			)

			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.requestBodies, 1)
			require.Equal(t, tt.model, gjson.GetBytes(upstream.requestBodies[0], "model").String())
			wire := upstream.requestBodies[0]
			toolConfig := gjson.GetBytes(wire, "request.toolConfig")
			systemParts := gjson.GetBytes(wire, "request.systemInstruction.parts").Raw
			if tt.wantClaudeBody {
				require.Equal(t, "VALIDATED", toolConfig.Get("functionCallingConfig.mode").String())
				require.Contains(t, systemParts, "--- [SYSTEM_PROMPT_END] ---")
			} else {
				require.False(t, toolConfig.Exists())
				require.NotContains(t, systemParts, "--- [SYSTEM_PROMPT_END] ---")
			}
			require.Regexp(t, `^-\d+$`, gjson.GetBytes(wire, "request.sessionId").String())
		})
	}
}

func TestAntigravityCompatGeminiSessionID_ChatAndResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, protocol := range []struct {
		name, path, messages, system string
		forward                      func(*AntigravityGatewayService, context.Context, *gin.Context, *Account, []byte, *ParsedRequest) (*ForwardResult, error)
	}{
		{"chat_completions", "/v1/chat/completions", "messages", `{"role":"system","content":"Shared system"},`, (*AntigravityGatewayService).ForwardAsChatCompletions},
		{"responses", "/v1/responses", "input", `{"role":"developer","content":"Shared system"},`, (*AntigravityGatewayService).ForwardAsResponses},
	} {
		t.Run(protocol.name, func(t *testing.T) {
			const first = `{"role":"user","content":"first"}`
			const other = `{"role":"user","content":"other"}`
			const continued = first + `,{"role":"assistant","content":"reply"},{"role":"user","content":"next"}`
			forward := func(t *testing.T, apiKeyID int64, hints, header, turns string) string {
				t.Helper()
				body := []byte(fmt.Sprintf(`{"model":"gemini-3.1-pro-high",%q:[%s%s]%s}`, protocol.messages, protocol.system, turns, hints))
				c, _ := newAntigravityCompatContext(http.MethodPost, protocol.path, body)
				c.Request.Header.Set("X-Session-ID", header)
				var parsed *ParsedRequest
				if apiKeyID != 0 {
					var err error
					parsed, err = ParseGatewayRequest(NewRequestBodyRef(body), protocol.name)
					require.NoError(t, err)
					parsed.SessionContext = &SessionContext{APIKeyID: apiKeyID}
					parsed.ExplicitSessionID = strings.TrimSpace(header)
				}
				upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
				svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
				result, err := protocol.forward(svc, c.Request.Context(), c, newAntigravityCompatAccount(AccountTypeOAuth), body, parsed)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Len(t, upstream.requestBodies, 1)
				wire := upstream.requestBodies[0]
				for _, raw := range []string{"private-cache-a", "private-cache-b", "private-session-a", "private-session-b", "private-body-id", "private-meta-id"} {
					require.NotContains(t, string(wire), raw)
				}
				id := gjson.GetBytes(wire, "request.sessionId")
				require.Equal(t, gjson.String, id.Type)
				require.Regexp(t, `^-\d+$`, id.String())
				return id.String()
			}
			const cacheA = `,"prompt_cache_key":"private-cache-a"`
			const cacheB = `,"prompt_cache_key":"private-cache-b"`
			const headerA = "private-session-a"
			const headerB = "private-session-b"
			t.Run("cache key shares across user text and wins over headers", func(t *testing.T) {
				id := forward(t, 17, cacheA, "", first)
				require.Equal(t, id, forward(t, 17, cacheA, "", other))
				require.Equal(t, id, forward(t, 17, cacheA, headerA, first))
				require.Equal(t, id, forward(t, 17, cacheA, headerB, first))
				require.NotEqual(t, id, forward(t, 17, cacheB, headerA, first))
				require.NotEqual(t, id, forward(t, 18, cacheA, "", first))
			})
			t.Run("header survives changed first user and appended history", func(t *testing.T) {
				id := forward(t, 17, "", headerA, first)
				require.Equal(t, id, forward(t, 17, "", headerA, other))
				require.Equal(t, id, forward(t, 17, "", headerA, continued))
				require.NotEqual(t, id, forward(t, 17, "", headerB, first))
			})
			t.Run("body and metadata are stable and namespaced", func(t *testing.T) {
				const bodyID = `,"conversation_id":"private-body-id"`
				const meta = `,"metadata":{"user_id":"private-meta-id"}`
				body := forward(t, 17, bodyID, "", first)
				require.Equal(t, body, forward(t, 17, bodyID+meta, "", other))
				require.Equal(t, forward(t, 17, "", headerA, first), forward(t, 17, bodyID+meta, headerA, other))
				metadata := forward(t, 17, meta, "", first)
				require.Equal(t, metadata, forward(t, 17, meta, "", other))
				require.NotEqual(t, body, metadata)
				require.NotEqual(t, body, forward(t, 17, "", "private-body-id", first))
			})
			t.Run("implicit session anchors to first user", func(t *testing.T) {
				id := forward(t, 17, "", "", first)
				require.Equal(t, id, forward(t, 17, "", "", continued))
				require.NotEqual(t, id, forward(t, 17, "", "", other))
			})
			t.Run("nil parsed request still reads original hints", func(t *testing.T) {
				const metadataCache = `,"metadata":{"promptCacheKey":"private-cache-a"}`
				id := forward(t, 0, cacheA, "", first)
				require.Equal(t, id, forward(t, 0, metadataCache, headerA, other))
				require.Equal(t, forward(t, 0, "", headerA, first), forward(t, 0, "", headerA, continued))
			})
		})
	}
}

func TestAntigravityCompatGeminiSessionIDWithoutContentUsesRandomFallback(t *testing.T) {
	svc := &AntigravityGatewayService{}
	body := []byte(`{"messages":[{"role":"user","content":"  "}]}`)
	var ids [2]string
	for i := range ids {
		wire, err := svc.buildAntigravityCompatGeminiBody(context.Background(), body, nil, "test-project", "gemini-3.1-pro-high")
		require.NoError(t, err)
		require.True(t, gjson.GetBytes(wire, "request.systemInstruction.parts.0.text").Exists())
		ids[i] = gjson.GetBytes(wire, "request.sessionId").String()
		require.Regexp(t, `^-\d+$`, ids[i])
	}
	require.NotEqual(t, ids[0], ids[1])
}

func TestAntigravityCompatGeminiSessionIDUsesAuthenticatedContextAndOriginalBody(t *testing.T) {
	const apiKeyID = int64(17)
	const model = "gemini-3.1-pro-high"
	for _, tc := range []struct {
		name, hints, seed string
		ginAPIKey         bool
		parsed            *ParsedRequest
	}{
		{"nil parsed uses Gin API key", `,"prompt_cache_key":"cache"`, "ag:k=17:pck=cache", true, nil},
		{"partial parse uses HTTP context and original cache key", `,"prompt_cache_key":"cache"`, "ag:k=17:pck=cache", false, &ParsedRequest{}},
		{"partial parse uses original body ID", `,"conversation_id":"thread"`, "ag:k=17:body=thread", false, &ParsedRequest{}},
		{"partial parse uses original metadata", `,"metadata":{"user_id":"metadata-user"}`, "ag:k=17:meta=metadata-user", true, &ParsedRequest{}},
		{"nonzero parsed API key remains first", `,"prompt_cache_key":"cache"`, "ag:k=18:pck=cache", true, &ParsedRequest{SessionContext: &SessionContext{APIKeyID: 18}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"` + model + `","input":"first question"` + tc.hints + `}`)
			c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
			if tc.ginAPIKey {
				c.Set("api_key", &APIKey{ID: apiKeyID})
			} else {
				c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), ctxkey.APIKeyID, apiKeyID))
			}
			upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
			svc := newAntigravityCompatService(config.GatewayConfig{}, upstream)
			_, err := svc.ForwardAsResponses(c.Request.Context(), c, newAntigravityCompatAccount(AccountTypeOAuth), body, tc.parsed)
			require.NoError(t, err)
			require.Len(t, upstream.requestBodies, 1)
			require.Equal(t, antigravity.GenerateStableSessionIDFromSeed(tc.seed), gjson.GetBytes(upstream.requestBodies[0], "request.sessionId").String())
		})
	}
}

func TestAntigravityCompatQuotaExhaustedClearsSelectedSessionWithoutCacheBilling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
		StatusCode: http.StatusTooManyRequests,
		Body:       io.NopCloser(strings.NewReader(quotaExhaustedAntigravity429Body)),
	}}}
	svc := newAntigravityCompatService(config.GatewayConfig{}, upstream)
	svc.accountRepo = &stubAntigravityAccountRepo{}
	cache := &stubSmartRetryCache{}
	svc.cache = cache
	body := []byte(`{"model":"gemini-3.1-pro-high","input":"first"}`)
	c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
	groupID := int64(19)
	const selectedKey = "gemini:selected-session"
	parsed := &ParsedRequest{GroupID: &groupID, StickySessionKey: selectedKey}
	result, err := svc.ForwardAsResponses(c.Request.Context(), c, newAntigravityCompatAccount(AccountTypeOAuth), body, parsed)
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
	require.Nil(t, result)
	require.Equal(t, http.StatusServiceUnavailable, failover.StatusCode)
	require.False(t, failover.ForceCacheBilling)
	require.Len(t, upstream.requestBodies, 1)
	require.Len(t, cache.deleteCalls, 1)
	require.Equal(t, groupID, cache.deleteCalls[0].groupID)
	require.Equal(t, selectedKey, cache.deleteCalls[0].sessionHash)
}

func TestAntigravityCompatSessionIDStaysOutOfDirectGeminiRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		host    string
		account *Account
	}{
		{
			host: "generativelanguage.googleapis.com",
			account: &Account{Platform: PlatformGemini, Type: AccountTypeAPIKey,
				Credentials: map[string]any{"api_key": "studio-key"}},
		},
		{
			host: "aiplatform.googleapis.com",
			account: &Account{Platform: PlatformGemini, Type: AccountTypeServiceAccount,
				Credentials: map[string]any{"auth_mode": "apikey", "api_key": "vertex-key", "location": "us-central1"}},
		},
	} {
		t.Run(tc.host, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)),
			}
			var upstreamHost string
			upstream := &queuedHTTPUpstreamStub{
				responses: []*http.Response{resp},
				onCall: func(req *http.Request, _ *queuedHTTPUpstreamStub) {
					upstreamHost = req.URL.Hostname()
				},
			}
			svc := &GeminiMessagesCompatService{httpUpstream: upstream, cfg: &config.Config{}}
			body := []byte(`{"model":"gemini-3-flash-preview","messages":[{"role":"user","content":"first"}],"prompt_cache_key":"private-cache-key"}`)
			c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", body)
			c.Request.Header.Set("X-Session-ID", "private-session-id")
			result, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, tc.account, body)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, tc.host, upstreamHost)
			require.Len(t, upstream.requestBodies, 1)
			wire := upstream.requestBodies[0]
			require.False(t, gjson.GetBytes(wire, "sessionId").Exists())
			require.False(t, gjson.GetBytes(wire, "request.sessionId").Exists())
		})
	}
}

func TestAntigravityCompatUnauthorizedIsCredentialFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{"X-Request-Id": []string{"auth-3757"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Invalid bearer token"}}`)),
	}}}
	svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
	body := []byte(`{"model":"gemini-3.1-pro-high","messages":[{"role":"user","content":"ok"}]}`)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", body)

	result, err := svc.ForwardAsChatCompletions(
		context.Background(),
		c,
		newAntigravityCompatAccount(AccountTypeOAuth),
		body,
		nil,
	)

	require.Nil(t, result)
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Equal(t, GatewayFailureStageAccountAuth, failoverErr.Stage)
	require.Equal(t, GatewayFailureScopeAccount, failoverErr.Scope)
	require.Equal(t, AntigravityCredentialRejectedReason, failoverErr.Reason)
	require.Equal(t, NextAccountRetry, failoverErr.NextAccountAction)
	require.Equal(t, http.StatusBadGateway, failoverErr.ClientStatusCode)
	require.Equal(t, AntigravityCredentialRejectedClientMessage, failoverErr.ClientMessage)
	require.Equal(t, "auth-3757", failoverErr.ResponseHeaders.Get("X-Request-Id"))
	require.Empty(t, recorder.Body.String())
}

func TestAntigravityCompatEmptyStreamTriggersFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name string
		run  func(*AntigravityGatewayService, *gin.Context, *http.Response) (*antigravityStreamResult, error)
	}{
		{
			name: "chat completions",
			run: func(svc *AntigravityGatewayService, c *gin.Context, resp *http.Response) (*antigravityStreamResult, error) {
				return svc.handleChatCompletionsStreamingFromAntigravity(c, resp, time.Now(), "gemini-3.1-pro-high", true)
			},
		},
		{
			name: "responses",
			run: func(svc *AntigravityGatewayService, c *gin.Context, resp *http.Response) (*antigravityStreamResult, error) {
				return svc.handleResponsesStreamingFromAntigravity(c, resp, time.Now(), "gemini-3.1-pro-high")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, nil)
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/", nil)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: malformed\n\ndata: [DONE]\n\n")),
			}

			result, err := tt.run(svc, c, resp)

			require.Nil(t, result)
			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.True(t, failoverErr.RetryableOnSameAccount)
			require.Empty(t, recorder.Body.String())
			require.Empty(t, recorder.Header().Get("Content-Type"))
		})
	}
}

func TestAntigravityCompatUsageOnlyStreamTriggersFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name string
		run  func(*AntigravityGatewayService, *gin.Context, *http.Response) (*antigravityStreamResult, error)
	}{
		{
			name: "chat completions",
			run: func(svc *AntigravityGatewayService, c *gin.Context, resp *http.Response) (*antigravityStreamResult, error) {
				return svc.handleChatCompletionsStreamingFromAntigravity(c, resp, time.Now(), "gemini-3.1-pro-high", true)
			},
		},
		{
			name: "responses",
			run: func(svc *AntigravityGatewayService, c *gin.Context, resp *http.Response) (*antigravityStreamResult, error) {
				return svc.handleResponsesStreamingFromAntigravity(c, resp, time.Now(), "gemini-3.1-pro-high")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, nil)
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/", nil)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: io.NopCloser(strings.NewReader(
					`data: {"response":{"responseId":"resp_3757","usageMetadata":{"promptTokenCount":8}}}` + "\n\n",
				)),
			}

			result, err := tt.run(svc, c, resp)

			require.Nil(t, result)
			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.True(t, failoverErr.RetryableOnSameAccount)
			require.Empty(t, recorder.Body.String())
			require.Empty(t, recorder.Header().Get("Content-Type"))
		})
	}
}

func TestAntigravityCompatUsageOnlyNonStreamingTriggersFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name string
		path string
		body []byte
		call func(*AntigravityGatewayService, context.Context, *gin.Context, *Account, []byte) (*ForwardResult, error)
	}{
		{
			name: "chat completions",
			path: "/v1/chat/completions",
			body: []byte(`{"model":"gemini-3.1-pro-high","messages":[{"role":"user","content":"ok"}]}`),
			call: func(svc *AntigravityGatewayService, ctx context.Context, c *gin.Context, account *Account, body []byte) (*ForwardResult, error) {
				return svc.ForwardAsChatCompletions(ctx, c, account, body, nil)
			},
		},
		{
			name: "responses",
			path: "/v1/responses",
			body: []byte(`{"model":"gemini-3.1-pro-high","input":"ok"}`),
			call: func(svc *AntigravityGatewayService, ctx context.Context, c *gin.Context, account *Account, body []byte) (*ForwardResult, error) {
				return svc.ForwardAsResponses(ctx, c, account, body, nil)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: io.NopCloser(strings.NewReader(
					`data: {"response":{"responseId":"resp_3757","usageMetadata":{"promptTokenCount":8}}}` + "\n\n",
				)),
			}}}
			svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
			c, recorder := newAntigravityCompatContext(http.MethodPost, tt.path, tt.body)

			result, err := tt.call(
				svc,
				context.Background(),
				c,
				newAntigravityCompatAccount(AccountTypeOAuth),
				tt.body,
			)

			require.Nil(t, result)
			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.True(t, failoverErr.RetryableOnSameAccount)
			require.Empty(t, recorder.Body.String())
			require.Empty(t, recorder.Header().Get("Content-Type"))
		})
	}
}

func TestAntigravityCompatChatStreamMapsToolCallAndUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, nil)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", nil)
	body := `data: {"response":{"responseId":"resp_3757","candidates":[{"content":{"parts":[{"functionCall":{"id":"call_3757","name":"get_weather","args":{"city":"Tokyo"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":3}}}` + "\n\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	result, err := svc.handleChatCompletionsStreamingFromAntigravity(
		c,
		resp,
		time.Now(),
		"gemini-3.1-pro-high",
		true,
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 8, result.usage.InputTokens)
	require.Equal(t, 3, result.usage.OutputTokens)
	require.Contains(t, recorder.Body.String(), `"tool_calls"`)
	require.Contains(t, recorder.Body.String(), `"get_weather"`)
	require.Contains(t, recorder.Body.String(), `"finish_reason":"tool_calls"`)
	require.Contains(t, recorder.Body.String(), `"prompt_tokens":8`)
	require.Equal(t, 1, strings.Count(recorder.Body.String(), "data: [DONE]"))
}

func TestAntigravityCompatFirstEventTimeoutTriggersFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := newAntigravityCompatService(
		config.GatewayConfig{MaxLineSize: defaultMaxLineSize, StreamDataIntervalTimeout: 1},
		nil,
	)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", nil)
	reader, writer := io.Pipe()
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: reader}
	type outcome struct {
		result *antigravityStreamResult
		err    error
	}
	done := make(chan outcome, 1)

	go func() {
		result, err := svc.handleChatCompletionsStreamingFromAntigravity(c, resp, time.Now(), "gemini-3.1-pro-high", false)
		done <- outcome{result: result, err: err}
	}()

	select {
	case got := <-done:
		require.Nil(t, got.result)
		var failoverErr *UpstreamFailoverError
		require.ErrorAs(t, got.err, &failoverErr)
		require.True(t, failoverErr.RetryableOnSameAccount)
		require.Empty(t, recorder.Header().Get("Content-Type"))
	case <-time.After(2 * time.Second):
		_ = writer.Close()
		_ = reader.Close()
		t.Fatal("compat stream ignored StreamDataIntervalTimeout")
	}
	_ = writer.Close()
	_ = reader.Close()
}

func TestAntigravityCompatClientDisconnectDrainsUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, nil)
	c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", nil)
	c.Writer = &antigravityFailingWriter{ResponseWriter: c.Writer, failAfter: 0}
	body := strings.Join([]string{
		`data: {"response":{"responseId":"resp_3757","candidates":[{"content":{"parts":[{"text":"partial"}]}}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":1}}}`,
		"",
		`data: {"response":{"responseId":"resp_3757","candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":15}}}`,
		"",
	}, "\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	result, err := svc.handleChatCompletionsStreamingFromAntigravity(c, resp, time.Now(), "gemini-3.1-pro-high", false)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.clientDisconnect)
	require.Equal(t, 15, result.usage.OutputTokens)
}

func TestAntigravityCompatStreamErrorCommitsSingleTerminalFrame(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, nil)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", nil)
	body := []byte(`data: {"response":{"responseId":"resp_3757","candidates":[{"content":{"parts":[{"text":"partial"}]}}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":1}}}` + "\n\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: &antigravityCompatErrorReader{
			data: body,
			err:  io.ErrUnexpectedEOF,
		},
	}

	result, err := svc.handleResponsesStreamingFromAntigravity(c, resp, time.Now(), "gemini-3.1-pro-high")

	require.Error(t, err)
	require.Nil(t, result)
	require.True(t, IsResponseCommitted(c))
	require.Equal(t, 1, strings.Count(recorder.Body.String(), "event: error"))
}

func TestAntigravityCompatKeepaliveAfterFirstEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := newAntigravityCompatService(
		config.GatewayConfig{MaxLineSize: defaultMaxLineSize, StreamKeepaliveInterval: 1},
		nil,
	)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", nil)
	reader, writer := io.Pipe()
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: reader}
	done := make(chan error, 1)

	go func() {
		_, err := svc.handleResponsesStreamingFromAntigravity(c, resp, time.Now(), "gemini-3.1-pro-high")
		done <- err
	}()
	_, err := io.WriteString(
		writer,
		`data: {"response":{"responseId":"resp_3757","candidates":[{"content":{"parts":[{"text":"partial"}]}}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":1}}}`+"\n\n",
	)
	require.NoError(t, err)
	time.Sleep(1200 * time.Millisecond)
	require.NoError(t, writer.Close())
	require.NoError(t, <-done)
	require.Contains(t, recorder.Body.String(), ": ping\n\n")
	require.Contains(t, recorder.Header().Get("Content-Type"), "text/event-stream")
	require.NoError(t, reader.Close())
}

func TestAntigravityCompatPreContentKeepalive(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tt := range []struct {
		name    string
		adapter antigravityCompatStreamAdapter
		want    string
	}{
		{"chat completions", newAntigravityChatStreamAdapter("gemini-3.1-pro", false), "data: "},
		{"responses", newAntigravityResponsesStreamAdapter("gemini-3.1-pro"), "event: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/", nil)
			writer := newAntigravityClientWriter(c.Writer, c.Writer, "test")
			writer.beforeFirstWrite = func() { c.Header("Content-Type", "text/event-stream") }
			start := time.Now().Add(-20 * time.Second)
			session := newAntigravityCompatStreamSession("gemini-3.1-pro", start, tt.adapter, writer)
			session.writePreContentKeepalive(start.Add(14 * time.Second))
			require.Empty(t, recorder.Body.String())
			session.consumeClaudeData("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant"}}`)
			require.False(t, session.hasMeaningfulData())
			session.writePreContentKeepalive(start.Add(14 * time.Second))
			require.Empty(t, recorder.Body.String())
			session.writePreContentKeepalive(start.Add(15 * time.Second))
			require.Equal(t, ": ping\n\n", recorder.Body.String())
			require.Nil(t, session.firstTokenMs)
			session.consumeClaudeData("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`)
			require.True(t, session.hasMeaningfulData())
			require.NotNil(t, session.firstTokenMs)
			require.GreaterOrEqual(t, *session.firstTokenMs, 20000)
			require.Contains(t, recorder.Body.String(), tt.want)
			require.Greater(t, strings.Index(recorder.Body.String(), tt.want), strings.Index(recorder.Body.String(), ": ping"))
			before := recorder.Body.String()
			session.writePreContentKeepalive(start.Add(30 * time.Second))
			require.Equal(t, before, recorder.Body.String())
		})
	}
}

func TestAntigravityCompatHandlerPreContentKeepalive(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tt := range []struct {
		name    string
		adapter func() antigravityCompatStreamAdapter
		line    string
		want    string
	}{
		{"silent chat", func() antigravityCompatStreamAdapter { return newAntigravityChatStreamAdapter("gemini-3.1-pro", false) }, "", `"upstream_error"`},
		{"signature-only responses", func() antigravityCompatStreamAdapter { return newAntigravityResponsesStreamAdapter("gemini-3.1-pro") }, `data: {"response":{"candidates":[{"content":{"parts":[{"thoughtSignature":"sig","text":""}]}}]}}` + "\n\n", "event: error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize, StreamDataIntervalTimeout: 30}, nil)
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/", nil)
			notifier := &antigravityCompatNotifyingWriter{ResponseWriter: c.Writer, wrote: make(chan struct{}, 1)}
			c.Writer = notifier
			reader, pipeWriter := io.Pipe()
			defer func() { _ = reader.Close() }()
			resp := &http.Response{StatusCode: http.StatusOK, Body: reader}
			done := make(chan error, 1)
			go func() {
				_, err := svc.handleAntigravityCompatStream(c, resp, time.Now().Add(-antigravityCompatPreContentKeepaliveInterval+200*time.Millisecond), "gemini-3.1-pro", tt.adapter(), "test")
				done <- err
			}()
			if tt.line != "" {
				_, err := io.WriteString(pipeWriter, tt.line)
				require.NoError(t, err)
			}
			select {
			case <-notifier.wrote:
			case <-time.After(2 * time.Second):
				_ = pipeWriter.Close()
				t.Fatal("no pre-content keepalive before read timeout")
			}
			require.Equal(t, ": ping\n\n", recorder.Body.String())
			require.NoError(t, pipeWriter.Close())
			require.Error(t, <-done)
			require.Contains(t, recorder.Body.String(), tt.want)
			require.True(t, IsResponseCommitted(c))
		})
	}
}

func TestAntigravityCompatHandlerRepeatsPreContentKeepalive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := newAntigravityCompatService(config.GatewayConfig{
			MaxLineSize: defaultMaxLineSize, StreamDataIntervalTimeout: 30, StreamKeepaliveInterval: 0,
		}, nil)
		c, recorder := newAntigravityCompatContext(http.MethodPost, "/", nil)
		reader, pipeWriter := io.Pipe()
		defer func() { _ = reader.Close() }()
		resp := &http.Response{StatusCode: http.StatusOK, Body: reader}
		done := make(chan error, 1)
		go func() {
			_, err := svc.handleAntigravityCompatStreamWithKeepaliveInterval(
				c, resp, time.Now().Add(-15*time.Millisecond), "gemini-3.1-pro",
				newAntigravityResponsesStreamAdapter("gemini-3.1-pro"), "test", 15*time.Millisecond, time.Second,
			)
			done <- err
		}()
		// Start the handler and scanner before advancing the virtual clock.
		synctest.Wait()
		time.Sleep(55 * time.Millisecond)
		require.NoError(t, pipeWriter.Close())
		require.Error(t, <-done)
		require.GreaterOrEqual(t, strings.Count(recorder.Body.String(), ": ping\n\n"), 3)
		require.Contains(t, recorder.Body.String(), "event: error")
		require.True(t, IsResponseCommitted(c))
	})
}

func TestAntigravityCompatHandlerPreContentDeadlineWithCommentOnlyStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize, StreamDataIntervalTimeout: 1}, nil)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", nil)
	reader, pipeWriter := io.Pipe()
	defer func() { _ = reader.Close() }()
	resp := &http.Response{StatusCode: http.StatusOK, Body: reader}
	done := make(chan error, 1)
	go func() {
		_, err := svc.handleAntigravityCompatStreamWithKeepaliveInterval(c, resp, time.Now(), "gemini-3.1-pro",
			newAntigravityResponsesStreamAdapter("gemini-3.1-pro"), "test", 10*time.Millisecond, 100*time.Millisecond)
		done <- err
	}()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if _, err := io.WriteString(pipeWriter, ": upstream ping\n\n"); err != nil {
					return
				}
			}
		}
	}()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "pre-content stream timeout")
	case <-time.After(time.Second):
		t.Fatal("comment-only stream exceeded pre-content deadline")
	}
	require.Contains(t, recorder.Body.String(), ": ping\n\n")
	require.Contains(t, recorder.Body.String(), "event: error")
	require.True(t, IsResponseCommitted(c))
	_ = pipeWriter.Close()
}

func TestAntigravityCompatExpiredPreContentDeadlineDoesNotCommit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, nil)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", nil)
	reader, pipeWriter := io.Pipe()
	defer func() { _ = reader.Close() }()
	defer func() { _ = pipeWriter.Close() }()
	resp := &http.Response{StatusCode: http.StatusOK, Body: reader}
	result, err := svc.handleAntigravityCompatStreamWithKeepaliveInterval(c, resp,
		time.Now().Add(-time.Minute), "gemini-3.1-pro",
		newAntigravityResponsesStreamAdapter("gemini-3.1-pro"), "test", 10*time.Millisecond, 20*time.Millisecond)
	require.Nil(t, result)
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Empty(t, recorder.Body.String())
	require.False(t, IsResponseCommitted(c))
}

func TestAntigravityCompatHandlerErrorsAfterPreContentPing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name string
		wait time.Duration
		want string
	}{
		{"read error", time.Second, "stream_read_error"},
		{"timeout", 25 * time.Millisecond, "stream_timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, nil)
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", nil)
			reader, pipeWriter := io.Pipe()
			defer func() { _ = reader.Close() }()
			defer func() { _ = pipeWriter.Close() }()
			if tc.name == "read error" {
				go func() {
					time.Sleep(15 * time.Millisecond)
					_ = pipeWriter.CloseWithError(io.ErrUnexpectedEOF)
				}()
			}
			resp := &http.Response{StatusCode: http.StatusOK, Body: reader}
			_, err := svc.handleAntigravityCompatStreamWithKeepaliveInterval(c, resp,
				time.Now().Add(-20*time.Millisecond), "gemini-3.1-pro",
				newAntigravityResponsesStreamAdapter("gemini-3.1-pro"), "test", 10*time.Millisecond, tc.wait)
			require.Error(t, err)
			require.Contains(t, recorder.Body.String(), ": ping\n\n")
			require.Contains(t, recorder.Body.String(), tc.want)
			require.True(t, IsResponseCommitted(c))
		})
	}
}

func TestAntigravityCompatEmptyAfterKeepaliveReportsStreamError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tt := range []struct {
		name    string
		adapter antigravityCompatStreamAdapter
		want    string
	}{
		{"chat completions", newAntigravityChatStreamAdapter("gemini-3.1-pro", false), `"upstream_error"`},
		{"responses", newAntigravityResponsesStreamAdapter("gemini-3.1-pro"), "event: error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, recorder := newAntigravityCompatContext(http.MethodPost, "/", nil)
			writer := newAntigravityClientWriter(c.Writer, c.Writer, "test")
			writer.beforeFirstWrite = func() { c.Header("Content-Type", "text/event-stream") }
			start := time.Now().Add(-20 * time.Second)
			session := newAntigravityCompatStreamSession("gemini-3.1-pro", start, tt.adapter, writer)
			session.consumeClaudeData("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant"}}`)
			session.writePreContentKeepalive(start.Add(15 * time.Second))
			result, err := handleAntigravityCompatEmptyStream(c, session)
			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			require.NotErrorAs(t, err, &failoverErr)
			require.NotNil(t, result)
			require.True(t, IsResponseCommitted(c))
			require.Contains(t, recorder.Body.String(), tt.want)
		})
	}
}

func TestAntigravityCompatGeminiThinkingConfig(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("streaming responses tier suffix enables includeThoughts without thinkingLevel", func(t *testing.T) {
		upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
		svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
		account := newAntigravityCompatAccount(AccountTypeOAuth)
		mapping, ok := account.Credentials["model_mapping"].(map[string]any)
		require.True(t, ok)
		mapping["gemini-4-argon-high"] = "gemini-4-argon-high"

		body := []byte(`{"model":"gemini-4-argon-high","stream":true,"input":"inspect repository"}`)
		c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)

		_, err := svc.ForwardAsResponses(context.Background(), c, account, body, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, recorder.Code)
		require.Len(t, upstream.requestBodies, 1)

		cfg := gjson.GetBytes(upstream.requestBodies[0], "request.generationConfig.thinkingConfig")
		require.True(t, cfg.Get("includeThoughts").Bool(), "thinkingConfig=%s", cfg.Raw)
		require.False(t, cfg.Get("thinkingLevel").Exists(), "tier-suffixed model must not set thinkingLevel: %s", cfg.Raw)
		require.False(t, cfg.Get("thinkingBudget").Exists(), "tier-suffixed model must not set thinkingBudget: %s", cfg.Raw)
	})

	t.Run("streaming chat completions tier suffix enables includeThoughts without thinkingLevel", func(t *testing.T) {
		upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
		svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
		account := newAntigravityCompatAccount(AccountTypeOAuth)
		mapping, ok := account.Credentials["model_mapping"].(map[string]any)
		require.True(t, ok)
		mapping["gemini-4-argon-high"] = "gemini-4-argon-high"

		body := []byte(`{"model":"gemini-4-argon-high","stream":true,"messages":[{"role":"user","content":"inspect repository"}]}`)
		c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", body)

		_, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, recorder.Code)
		require.Len(t, upstream.requestBodies, 1)

		cfg := gjson.GetBytes(upstream.requestBodies[0], "request.generationConfig.thinkingConfig")
		require.True(t, cfg.Get("includeThoughts").Bool(), "thinkingConfig=%s", cfg.Raw)
		require.False(t, cfg.Get("thinkingLevel").Exists(), "thinkingConfig=%s", cfg.Raw)
	})

	t.Run("streaming responses bare model with low effort selects low variant and enables includeThoughts", func(t *testing.T) {
		upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
		svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
		account := newAntigravityCompatAccount(AccountTypeOAuth)
		mapping, ok := account.Credentials["model_mapping"].(map[string]any)
		require.True(t, ok)
		mapping["gemini-4-argon-low"] = "gemini-4-argon-low"
		mapping["gemini-4-argon-high"] = "gemini-4-argon-high"

		body := []byte(`{"model":"gemini-4-argon","stream":true,"reasoning":{"effort":"low"},"input":"quick check"}`)
		c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)

		result, err := svc.ForwardAsResponses(context.Background(), c, account, body, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, recorder.Code)
		require.Len(t, upstream.requestBodies, 1)
		require.Equal(t, "gemini-4-argon-low", gjson.GetBytes(upstream.requestBodies[0], "model").String())
		require.Equal(t, "gemini-4-argon-low", result.UpstreamModel)

		cfg := gjson.GetBytes(upstream.requestBodies[0], "request.generationConfig.thinkingConfig")
		require.True(t, cfg.Get("includeThoughts").Bool(), "thinkingConfig=%s", cfg.Raw)
		require.False(t, cfg.Get("thinkingLevel").Exists(), "thinkingConfig=%s", cfg.Raw)
	})

	t.Run("streaming responses explicit bare model sets thinkingLevel and includeThoughts", func(t *testing.T) {
		upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
		svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
		account := newAntigravityCompatAccount(AccountTypeOAuth)
		mapping, ok := account.Credentials["model_mapping"].(map[string]any)
		require.True(t, ok)
		mapping["gemini-3.5-flash"] = "gemini-3.5-flash"

		body := []byte(`{"model":"gemini-3.5-flash","stream":true,"reasoning":{"effort":"medium"},"input":"check"}`)
		c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)

		_, err := svc.ForwardAsResponses(context.Background(), c, account, body, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, recorder.Code)
		require.Len(t, upstream.requestBodies, 1)

		cfg := gjson.GetBytes(upstream.requestBodies[0], "request.generationConfig.thinkingConfig")
		require.Equal(t, "medium", cfg.Get("thinkingLevel").String(), "thinkingConfig=%s", cfg.Raw)
		require.True(t, cfg.Get("includeThoughts").Bool(), "thinkingConfig=%s", cfg.Raw)
	})

	t.Run("streaming chat can omit includeThoughts and keep the requested effort", func(t *testing.T) {
		reply := antigravityCompatSuccessResponse()
		reply.Body = io.NopCloser(strings.NewReader(`data: {"response":{"candidates":[{"content":{"parts":[{"thought":true,"text":"summary"},{"text":"answer"}]},"finishReason":"STOP"}]}}` + "\n\n"))
		upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{reply}}
		svc := newAntigravityCompatService(config.GatewayConfig{AntigravityGeminiOmitIncludeThoughts: true}, upstream)
		account := newAntigravityCompatAccount(AccountTypeOAuth)
		account.Credentials["model_mapping"] = map[string]any{"gemini-3.5-flash": "gemini-3.5-flash"}
		body := []byte(`{"model":"gemini-3.5-flash","reasoning_effort":"medium","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
		c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/chat/completions", body)
		_, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, nil)
		require.NoError(t, err)
		require.Len(t, upstream.requestBodies, 1)
		cfg := gjson.GetBytes(upstream.requestBodies[0], "request.generationConfig.thinkingConfig")
		require.False(t, cfg.Get("includeThoughts").Exists())
		require.Equal(t, "medium", cfg.Get("thinkingLevel").String())
		require.Contains(t, recorder.Body.String(), `"reasoning_content":"summary"`)
		require.Contains(t, recorder.Body.String(), `"content":"answer"`)
	})

	t.Run("non-streaming responses do not force includeThoughts", func(t *testing.T) {
		upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
		svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
		account := newAntigravityCompatAccount(AccountTypeOAuth)
		mapping, ok := account.Credentials["model_mapping"].(map[string]any)
		require.True(t, ok)
		mapping["gemini-4-argon-high"] = "gemini-4-argon-high"

		nonStreamBody := []byte(`{"model":"gemini-4-argon-high","stream":false,"input":"inspect"}`)
		c, rec := newAntigravityCompatContext(http.MethodPost, "/v1/responses", nonStreamBody)
		_, err := svc.ForwardAsResponses(context.Background(), c, account, nonStreamBody, nil)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Len(t, upstream.requestBodies, 1)
		require.False(t, gjson.GetBytes(upstream.requestBodies[0], "request.generationConfig.thinkingConfig.includeThoughts").Bool())
	})
}

// Google 在 5h/周配额窗口耗尽时返回的 429：带 QUOTA_EXHAUSTED 与 quotaResetDelay。
const quotaExhaustedAntigravity429Body = `{"error":{"code":429,"message":"You have exhausted your capacity on this model. Your quota will reset after 2h.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetDelay":"2h0m0s"}}]}}`

func TestAntigravityCompatQuotaExhaustedUsesWireModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const requested = "gemini-4-argon"
	const wireModel = "gemini-4-argon-high"
	for _, tc := range []struct {
		name, plan, body, wantModel, wantFamily string
	}{
		{"pro/no-model", "Pro", quotaExhaustedAntigravity429Body, wireModel, antigravityArgonModelRateLimitKey},
		{"ultra/no-model", "Ultra", quotaExhaustedAntigravity429Body, wireModel, antigravityGeminiModelRateLimitKey},
		{"pro/trusted-model", "Pro", strings.Replace(quotaExhaustedAntigravity429Body, `"quotaResetDelay"`, `"model":"publishers/google/models/gemini-4-argon-medium","quotaResetDelay"`, 1), "gemini-4-argon-medium", antigravityArgonModelRateLimitKey},
		{"pro/untrusted-model", "Pro", strings.Replace(quotaExhaustedAntigravity429Body, `"metadata":`, `"model":"gemini-4-neon","metadata":`, 1), wireModel, antigravityArgonModelRateLimitKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := newAntigravityCompatAccount(AccountTypeOAuth)
			account.Credentials["plan_type"] = tc.plan
			account.Credentials["model_mapping"] = map[string]any{requested: requested, wireModel: wireModel}
			upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{{
				StatusCode: http.StatusTooManyRequests,
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}}}
			svc := newAntigravityCompatService(config.GatewayConfig{AntigravityGeminiOmitIncludeThoughts: true}, upstream)
			repo := &stubAntigravityAccountRepo{}
			svc.accountRepo = repo
			body := []byte(`{"model":"gemini-4-argon","stream":true,"input":"test","reasoning":{"effort":"high"}}`)
			c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
			// 不带 wire model 的旧回退仅能查到裸名；家族级键相同会掩盖精确键错位。
			require.Equal(t, requested, resolveFinalAntigravityModelKey(c.Request.Context(), account, requested))
			result, err := svc.ForwardAsResponses(c.Request.Context(), c, account, body, nil)
			var failover *UpstreamFailoverError
			require.ErrorAs(t, err, &failover)
			require.Equal(t, http.StatusServiceUnavailable, failover.StatusCode)
			require.Nil(t, result)
			require.False(t, c.Writer.Written())
			require.Len(t, upstream.requestBodies, 1)
			require.Equal(t, wireModel, gjson.GetBytes(upstream.requestBodies[0], "model").String())
			require.Len(t, repo.modelRateLimitCalls, 2)
			require.Equal(t, tc.wantModel, repo.modelRateLimitCalls[0].modelKey)
			require.Equal(t, tc.wantFamily, repo.modelRateLimitCalls[1].modelKey)
			require.Empty(t, repo.rateCalls)

			if tc.wantModel == wireModel {
				// 单独回放精确限流键，确认预检不是靠家族键碰巧命中。
				now := time.Now()
				setAccountModelRateLimitSnapshot(account, wireModel, now.Add(time.Minute), "", now)
				c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
				_, err := svc.ForwardAsResponses(c.Request.Context(), c, account, body, nil)
				require.ErrorAs(t, err, &failover)
				require.Len(t, upstream.requestBodies, 1, "wire-model cooldown must block before the next upstream request")
			}
		})
	}
}

func TestAntigravitySmartRetryQuotaExhaustedUsesLatestReset(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const requested = "gemini-4-argon"
	const wireModel = "gemini-4-argon-high"
	const limiterBody = `{"error":{"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"model":"gemini-4-argon"}},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0.5s"}]}}`
	account := newAntigravityCompatAccount(AccountTypeOAuth)
	account.Credentials["plan_type"] = "Pro"
	account.Credentials["model_mapping"] = map[string]any{requested: requested, wireModel: wireModel}
	upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{
		{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader(limiterBody))},
		{StatusCode: http.StatusTooManyRequests, Header: http.Header{"X-Request-Id": {"quota-retry"}}, Body: io.NopCloser(strings.NewReader(quotaExhaustedAntigravity429Body))},
	}}
	repo := &stubAntigravityAccountRepo{}
	cache := &stubSmartRetryCache{}
	svc := &AntigravityGatewayService{accountRepo: repo, cache: cache}
	body := []byte(`{"model":"gemini-4-argon-high","request":{}}`)
	c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/responses", body)
	start := time.Now().Truncate(time.Second)
	result, err := svc.antigravityRetryLoop(antigravityRetryLoopParams{
		ctx: c.Request.Context(), c: c, prefix: "test-quota-retry", account: account,
		accessToken: "synthetic-test-token", action: "streamGenerateContent", body: body,
		httpUpstream: upstream, accountRepo: repo, handleError: svc.handleUpstreamError,
		requestedModel: requested, mappedModel: wireModel, isStickySession: true, groupID: 12, sessionHash: "sticky-test",
	})
	end := time.Now().Truncate(time.Second)
	require.Nil(t, result)
	switchErr, ok := IsAntigravityAccountSwitchError(err)
	require.True(t, ok, "expected account switch, got %v", err)
	require.Equal(t, account.ID, switchErr.OriginalAccountID)
	require.True(t, switchErr.IsStickySession)
	require.Len(t, upstream.requestBodies, 2, "initial 429 plus one retry only")
	require.Len(t, repo.modelRateLimitCalls, 2)
	for _, call := range repo.modelRateLimitCalls {
		require.False(t, call.resetAt.Before(start.Add(2*time.Hour)), "must not reuse the initial 0.5s delay: %s", call.resetAt)
		require.False(t, call.resetAt.After(end.Add(2*time.Hour)))
	}
	require.Equal(t, wireModel, switchErr.RateLimitedModel)
	require.Equal(t, wireModel, repo.modelRateLimitCalls[0].modelKey)
	require.Equal(t, antigravityArgonModelRateLimitKey, repo.modelRateLimitCalls[1].modelKey)
	require.Empty(t, repo.rateCalls)
	require.Len(t, cache.deleteCalls, 1)
	require.Equal(t, int64(12), cache.deleteCalls[0].groupID)
	require.Equal(t, "sticky-test", cache.deleteCalls[0].sessionHash)
	rawEvents, ok := c.Get(OpsUpstreamErrorsKey)
	require.True(t, ok)
	events, ok := rawEvents.([]*OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.Len(t, events, 1)
	require.Equal(t, "quota-retry", events[0].UpstreamRequestID)
}

func TestAntigravityTempUnscheduleSwitchReportsWireModel(t *testing.T) {
	const requested = "gemini-4-argon"
	const wireModel = "gemini-4-argon-high"
	for _, mapped := range []string{"", wireModel} {
		t.Run("mapped="+mapped, func(t *testing.T) {
			account := newAntigravityCompatAccount(AccountTypeOAuth)
			account.Credentials["model_mapping"] = map[string]any{requested: requested, wireModel: wireModel}
			account.Credentials["temp_unschedulable_enabled"] = true
			account.Credentials["temp_unschedulable_rules"] = []any{map[string]any{
				"error_code": float64(http.StatusServiceUnavailable), "keywords": []any{"maintenance"},
				"duration_minutes": float64(30), "scope": TempUnschedScopeModel,
			}}
			repo := &stubAntigravityAccountRepo{}
			svc := &AntigravityGatewayService{rateLimitService: NewRateLimitService(repo, nil, &config.Config{}, nil, nil)}
			handled, status, err := svc.applyErrorPolicy(antigravityRetryLoopParams{
				ctx: withAntigravityWireModel(context.Background(), mapped), account: account,
				requestedModel: requested, mappedModel: mapped, isStickySession: true,
			}, http.StatusServiceUnavailable, nil, []byte(`{"error":{"message":"maintenance"}}`))
			require.True(t, handled)
			require.Equal(t, http.StatusServiceUnavailable, status)
			switchErr, ok := IsAntigravityAccountSwitchError(err)
			require.True(t, ok, "expected account switch, got %v", err)
			require.True(t, switchErr.IsStickySession)
			require.Len(t, repo.modelRateLimitCalls, 1)
			require.Equal(t, repo.modelRateLimitCalls[0].modelKey, switchErr.RateLimitedModel)
		})
	}
}

func TestAntigravityMessagesRectifierQuotaExhaustedUsesWireModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const requested = "gemini-4-argon"
	const wireModel = "gemini-4-argon-high"
	for _, tc := range []struct{ name, message string }{
		{"signature", "invalid thought_signature"},
		{"budget", "thinking.budget_tokens must be >= 1024"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := newAntigravityCompatAccount(AccountTypeOAuth)
			account.Credentials["plan_type"] = "Pro"
			account.Credentials["model_mapping"] = map[string]any{requested: requested, wireModel: wireModel}
			upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{
				{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"error":{"message":%q}}`, tc.message)))},
				{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader(quotaExhaustedAntigravity429Body))},
			}}
			svc := newAntigravityCompatService(config.GatewayConfig{}, upstream)
			repo := &stubAntigravityAccountRepo{}
			svc.accountRepo = repo
			body := []byte(`{"model":"gemini-4-argon","max_tokens":2048,"stream":true,"messages":[{"role":"user","content":"test"}],"output_config":{"effort":"high"},"thinking":{"type":"enabled","budget_tokens":1024}}`)
			c, _ := newAntigravityCompatContext(http.MethodPost, "/v1/messages", body)
			result, err := svc.Forward(c.Request.Context(), c, account, body, true)
			var failover *UpstreamFailoverError
			require.ErrorAs(t, err, &failover)
			require.Equal(t, http.StatusServiceUnavailable, failover.StatusCode)
			require.True(t, failover.ForceCacheBilling)
			require.Nil(t, result)
			require.False(t, c.Writer.Written())
			require.Len(t, upstream.requestBodies, 2)
			for _, wire := range upstream.requestBodies {
				require.Equal(t, wireModel, gjson.GetBytes(wire, "model").String())
			}
			require.Len(t, repo.modelRateLimitCalls, 2)
			require.Equal(t, wireModel, repo.modelRateLimitCalls[0].modelKey)
			require.Equal(t, antigravityArgonModelRateLimitKey, repo.modelRateLimitCalls[1].modelKey)
		})
	}
}

func TestAntigravityNativeGeminiQuotaExhaustedUsesWireModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const requested = "gemini-4-argon"
	const wireModel = "gemini-4-argon-high"
	for _, tc := range []struct {
		name           string
		signatureRetry bool
	}{
		{name: "initial"},
		{name: "signature_repair", signatureRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := newAntigravityCompatAccount(AccountTypeOAuth)
			account.Credentials["plan_type"] = "Pro"
			account.Credentials["model_mapping"] = map[string]any{requested: requested, wireModel: wireModel}
			var responses []*http.Response
			if tc.signatureRetry {
				responses = append(responses, &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(strings.NewReader(`{"response":{"error":{"message":"Corrupted thought signature."}}}`)),
				})
			}
			responses = append(responses, &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Body:       io.NopCloser(strings.NewReader(quotaExhaustedAntigravity429Body)),
			})
			upstream := &queuedHTTPUpstreamStub{responses: responses}
			svc := newAntigravityCompatService(config.GatewayConfig{}, upstream)
			repo := &stubAntigravityAccountRepo{}
			svc.accountRepo = repo
			body := []byte(`{"contents":[{"role":"model","parts":[{"text":"thinking","thought":true,"thoughtSignature":"stale-signature"}]},{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"high"}}}`)
			c, _ := newAntigravityCompatContext(http.MethodPost, "/v1beta/models/"+requested+":streamGenerateContent", body)
			require.Equal(t, requested, resolveFinalAntigravityModelKey(c.Request.Context(), account, requested))
			result, err := svc.ForwardGemini(c.Request.Context(), c, account, requested, "streamGenerateContent", true, body, true)
			var failover *UpstreamFailoverError
			require.ErrorAs(t, err, &failover)
			require.Equal(t, http.StatusServiceUnavailable, failover.StatusCode)
			require.True(t, failover.ForceCacheBilling)
			require.Nil(t, result)
			require.False(t, c.Writer.Written())
			require.Len(t, upstream.requestBodies, len(responses))
			for _, wire := range upstream.requestBodies {
				require.Equal(t, wireModel, gjson.GetBytes(wire, "model").String())
			}
			require.Len(t, repo.modelRateLimitCalls, 2)
			require.Equal(t, wireModel, repo.modelRateLimitCalls[0].modelKey)
			require.Equal(t, antigravityArgonModelRateLimitKey, repo.modelRateLimitCalls[1].modelKey)
			require.Empty(t, repo.rateCalls)
		})
	}
}

func TestAntigravityCompatOmitIncludeThoughtsPreservesThinkingVariants(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, route := range []struct {
		path    string
		request string
	}{
		{"/v1/responses", `{"model":%q,"stream":true,"input":"test","reasoning":{"effort":%q}}`},
		{"/v1/chat/completions", `{"model":%q,"stream":true,"messages":[{"role":"user","content":"test"}],"reasoning_effort":%q}`},
	} {
		for _, tc := range []struct {
			name, model, effort, wireModel, thinkingLevel string
		}{
			{"explicit", "gemini-4-argon-high", "low", "gemini-4-argon-high", ""},
			{"max", "gemini-4-neon", "max", "gemini-4-neon-xhigh", ""},
			{"bare-carbon", "gemini-4-carbon", "medium", "gemini-4-carbon", "medium"},
			{"tiered", "gemini-3.8-flash", "low", "gemini-3.8-flash-tiered", ""},
		} {
			for _, omit := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/omit=%t", strings.TrimPrefix(route.path, "/v1/"), tc.name, omit), func(t *testing.T) {
					account := newAntigravityCompatAccount(AccountTypeOAuth)
					mapping := map[string]any{tc.model: tc.model, tc.wireModel: tc.wireModel}
					if tc.name == "tiered" {
						// Built-in Flash passthroughs add -low; an explicit alias exercises -tiered.
						mapping[tc.model] = tc.wireModel
					}
					account.Credentials["model_mapping"] = mapping
					upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
					svc := newAntigravityCompatService(config.GatewayConfig{AntigravityGeminiOmitIncludeThoughts: omit}, upstream)
					body := []byte(fmt.Sprintf(route.request, tc.model, tc.effort))
					c, _ := newAntigravityCompatContext(http.MethodPost, route.path, body)
					forward := svc.ForwardAsResponses
					if route.path == "/v1/chat/completions" {
						forward = svc.ForwardAsChatCompletions
					}
					result, err := forward(c.Request.Context(), c, account, body, nil)
					require.NoError(t, err)
					require.Equal(t, tc.model, result.Model)
					require.Equal(t, tc.wireModel, result.UpstreamModel)
					require.Len(t, upstream.requestBodies, 1)
					wire := gjson.ParseBytes(upstream.requestBodies[0])
					require.Equal(t, tc.wireModel, wire.Get("model").String())
					cfg := wire.Get("request.generationConfig.thinkingConfig")
					require.False(t, cfg.Get("thinkingBudget").Exists())
					require.Equal(t, tc.thinkingLevel != "", cfg.Get("thinkingLevel").Exists())
					require.Equal(t, tc.thinkingLevel, cfg.Get("thinkingLevel").String())
					if omit {
						require.False(t, cfg.Get("includeThoughts").Exists())
					} else {
						require.Equal(t, gjson.True, cfg.Get("includeThoughts").Type)
					}
				})
			}
		}
	}
}

func TestAntigravityCompatHeaderWaitExceedingPreContentLimitDoesNotAbortStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, protocol := range []antigravityCompatProtocol{antigravityCompatResponses, antigravityCompatChatCompletions} {
		name := "responses"
		path := "/v1/responses"
		wantDone := "event: response.completed"
		if protocol == antigravityCompatChatCompletions {
			name = "chat_completions"
			path = "/v1/chat/completions"
			wantDone = "data: [DONE]"
		}
		for _, committedKeepalive := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/keepalive=%t", name, committedKeepalive), func(t *testing.T) {
				svc := newAntigravityCompatService(config.GatewayConfig{
					MaxLineSize:               defaultMaxLineSize,
					StreamDataIntervalTimeout: 180,
					StreamKeepaliveInterval:   10,
				}, nil)
				c, recorder := newAntigravityCompatContext(http.MethodPost, path, nil)
				if committedKeepalive {
					c.Header("Content-Type", "text/event-stream")
					c.Status(http.StatusOK)
					MarkResponseCommitted(c)
					_, err := c.Writer.Write([]byte(": ping\n\n"))
					require.NoError(t, err)
					c.Writer.Flush()
				}

				requestStart := time.Now().Add(-3 * time.Minute)
				call := &antigravityCompatUpstreamCall{
					request: antigravityCompatRequest{
						protocol:      protocol,
						originalModel: "gemini-4-argon-high",
						clientStream:  true,
						startTime:     requestStart,
					},
					billingModel: "gemini-4-argon-high",
					prefix:       "test-long-header-wait",
				}

				result, err := svc.consumeAntigravityCompatResponse(
					c.Request.Context(),
					c,
					newAntigravityCompatAccount(AccountTypeOAuth),
					call,
					antigravityCompatSuccessResponse(),
				)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.NotNil(t, result.FirstTokenMs)
				require.GreaterOrEqual(t, *result.FirstTokenMs, int((3*time.Minute - time.Second).Milliseconds()))
				require.Contains(t, recorder.Body.String(), wantDone)
				require.NotContains(t, recorder.Body.String(), "stream_timeout")
			})
		}
	}
}

func TestAntigravityCompatInterleavedThoughtChunksResetIdleTimeout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := newAntigravityCompatService(config.GatewayConfig{
		MaxLineSize:               defaultMaxLineSize,
		StreamDataIntervalTimeout: 1,
	}, nil)
	c, recorder := newAntigravityCompatContext(http.MethodPost, "/v1/responses", nil)
	reader, writer := io.Pipe()
	defer func() { _ = reader.Close() }()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       reader,
	}

	done := make(chan error, 1)
	go func() {
		_, err := svc.handleResponsesStreamingFromAntigravity(c, resp, time.Now(), "gemini-4-argon-high")
		done <- err
	}()

	_, err := io.WriteString(writer, `data: {"response":{"responseId":"resp_44276","candidates":[{"content":{"role":"model","parts":[{"text":"Checking files..."}]}}]}}`+"\n\n")
	require.NoError(t, err)
	for i := 0; i < 4; i++ {
		time.Sleep(350 * time.Millisecond)
		_, err = io.WriteString(writer, fmt.Sprintf(`data: {"response":{"responseId":"resp_44276","candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"step %d "}]}}]}}`+"\n\n", i+1))
		require.NoError(t, err)
	}
	_, err = io.WriteString(writer, `data: {"response":{"responseId":"resp_44276","candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"sig_done","functionCall":{"name":"exec_command","args":{"cmd":"ls"},"id":"call_1"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"thoughtsTokenCount":50}}}`+"\n\n")
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	require.NoError(t, <-done)
	out := recorder.Body.String()
	require.Contains(t, out, "event: response.reasoning_summary_text.delta")
	require.Contains(t, out, "event: response.completed")
	require.NotContains(t, out, "stream_timeout")
}

func TestAntigravityReasoningVariantsAcrossProtocols(t *testing.T) {
	gin.SetMode(gin.TestMode)

	type route struct {
		path    string
		request func(model, effort, thinking string) string
		forward func(*AntigravityGatewayService, *gin.Context, *Account, []byte) (*ForwardResult, error)
	}
	routes := []route{
		{
			path: "/v1/messages",
			request: func(model, effort, thinking string) string {
				return fmt.Sprintf(`{"model":%q,"max_tokens":2048,"stream":true,"messages":[{"role":"user","content":"test"}],"output_config":{"effort":%q}%s}`, model, effort, thinking)
			},
			forward: func(s *AntigravityGatewayService, c *gin.Context, a *Account, b []byte) (*ForwardResult, error) {
				return s.Forward(c.Request.Context(), c, a, b, false)
			},
		},
		{
			path: "/v1/chat/completions",
			request: func(model, effort, _ string) string {
				return fmt.Sprintf(`{"model":%q,"stream":true,"messages":[{"role":"user","content":"test"}],"reasoning_effort":%q}`, model, effort)
			},
			forward: func(s *AntigravityGatewayService, c *gin.Context, a *Account, b []byte) (*ForwardResult, error) {
				return s.ForwardAsChatCompletions(c.Request.Context(), c, a, b, nil)
			},
		},
		{
			path: "/v1/responses",
			request: func(model, effort, _ string) string {
				return fmt.Sprintf(`{"model":%q,"stream":true,"input":"test","reasoning":{"effort":%q}}`, model, effort)
			},
			forward: func(s *AntigravityGatewayService, c *gin.Context, a *Account, b []byte) (*ForwardResult, error) {
				return s.ForwardAsResponses(c.Request.Context(), c, a, b, nil)
			},
		},
	}

	check := func(t *testing.T, route route, model, effort, thinking, want string) {
		t.Helper()
		account := newAntigravityCompatAccount(AccountTypeOAuth)
		mapping, ok := account.Credentials["model_mapping"].(map[string]any)
		require.True(t, ok)
		for _, base := range []string{"gemini-3.8-flash", "gemini-4-argon", "gemini-4-neon"} {
			mapping[base] = base
			for _, level := range []string{"low", "medium", "high"} {
				variant := base + "-" + level
				mapping[variant] = variant
			}
		}
		mapping["gemini-4-neon-xhigh"] = "gemini-4-neon-xhigh"
		upstream := &queuedHTTPUpstreamStub{responses: []*http.Response{antigravityCompatSuccessResponse()}}
		svc := newAntigravityCompatService(config.GatewayConfig{MaxLineSize: defaultMaxLineSize}, upstream)
		body := []byte(route.request(model, effort, thinking))
		c, recorder := newAntigravityCompatContext(http.MethodPost, route.path, body)
		result, err := route.forward(svc, c, account, body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, recorder.Code)
		require.Len(t, upstream.requestBodies, 1)
		wire := upstream.requestBodies[0]
		require.Equal(t, want, gjson.GetBytes(wire, "model").String(), "wire model")
		require.Equal(t, want, result.UpstreamModel, "recorded upstream model")
		require.False(t, gjson.GetBytes(wire, "request.generationConfig.thinkingConfig.thinkingLevel").Exists())
		require.False(t, gjson.GetBytes(wire, "request.generationConfig.thinkingConfig.thinkingBudget").Exists())
	}

	for _, route := range routes {
		t.Run(strings.TrimPrefix(route.path, "/v1/"), func(t *testing.T) {
			for _, model := range []string{"gemini-3.8-flash", "gemini-4-argon", "gemini-4-neon"} {
				for _, level := range []string{"low", "medium", "high"} {
					t.Run(model+"/"+level, func(t *testing.T) {
						check(t, route, model, level, `,"thinking":{"type":"adaptive"}`, model+"-"+level)
					})
				}
			}
			t.Run("neon-xhigh", func(t *testing.T) {
				check(t, route, "gemini-4-neon", "xhigh", "", "gemini-4-neon-xhigh")
			})
			t.Run("neon-max-alias", func(t *testing.T) {
				check(t, route, "gemini-4-neon", "max", "", "gemini-4-neon-xhigh")
			})
			t.Run("missing-xhigh-keeps-configured-fallback", func(t *testing.T) {
				check(t, route, "gemini-4-argon", "xhigh", "", "gemini-4-argon-high")
			})
			t.Run("explicit-variant-takes-precedence", func(t *testing.T) {
				check(t, route, "gemini-4-neon-xhigh", "medium", "", "gemini-4-neon-xhigh")
			})
			t.Run("unspecified-effort-keeps-default", func(t *testing.T) {
				check(t, route, "gemini-4-neon", "", "", "gemini-4-neon-high")
			})
		})
	}

	t.Run("messages-effort-takes-precedence-over-budget", func(t *testing.T) {
		check(t, routes[0], "gemini-4-neon", "medium", `,"thinking":{"type":"enabled","budget_tokens":24576}`, "gemini-4-neon-medium")
	})
	t.Run("messages-budget-used-without-explicit-effort", func(t *testing.T) {
		check(t, routes[0], "gemini-4-neon", "", `,"thinking":{"type":"enabled","budget_tokens":4096}`, "gemini-4-neon-medium")
	})
	t.Run("messages-disabled-thinking-keeps-lowest-variant", func(t *testing.T) {
		check(t, routes[0], "gemini-4-neon", "high", `,"thinking":{"type":"disabled"}`, "gemini-4-neon-low")
	})
}
