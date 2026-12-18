//go:build unit

package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	kiropkg "github.com/Wei-Shaw/sub2api/internal/pkg/kiro"
	"github.com/stretchr/testify/require"
)

// 流式联网搜索：最后一轮的结束事件要交给客户端，最终用量要和开头的缓存拆分一致。
// 之前 message_delta / message_stop 被一起过滤，网关判为 "missing terminal event"，请求必失败。
func TestKiroWebSearchStreamEndsWithMessageStopAndConsistentUsage(t *testing.T) {
	account := newKiroErrorReportingTestAccount()
	// 预置工具描述缓存，跳过 tools/list 预取，响应队列只需 MCP 搜索 + 上游生成两步。
	endpoint := kiropkg.BuildMcpEndpoint(kiroAPIRegion(account))
	kiroWebSearchDescCache.Store(endpoint, "Search the web.")
	t.Cleanup(func() { kiroWebSearchDescCache.Delete(endpoint) })

	var upstreamStream bytes.Buffer
	upstreamStream.Write(kiroChatTestEventStreamFrame(t, "assistantResponseEvent", map[string]any{
		"assistantResponseEvent": map[string]any{"content": "Go 1.26 was released in February."},
	}))
	// claude-sonnet-4.5 窗口 200k，1% → 上下文总量 2000。
	upstreamStream.Write(kiroChatTestEventStreamFrame(t, "contextUsageEvent", map[string]any{
		"contextUsageEvent": map[string]any{"contextUsagePercentage": 1.0},
	}))
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":"web_search_1","result":{"content":[]}}`)),
		},
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/vnd.amazon.eventstream"}},
			Body:       io.NopCloser(bytes.NewReader(upstreamStream.Bytes())),
		},
	}}
	svc := newKiroErrorReportingTestService(upstream)
	body := []byte(`{"model":"claude-sonnet-4-5","max_tokens":1024,"stream":true,` +
		`"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":8}],` +
		`"messages":[{"role":"user","content":"Perform a web search for the query: go release"}]}`)
	plan := &kiroCacheEmulationPlan{usage: &kiroCacheEmulationUsage{
		InputTokens: 20, CacheReadInputTokens: 70, CacheCreationInputTokens: 10,
	}}

	var out bytes.Buffer
	err := svc.streamKiroWebSearchAsAnthropic(context.Background(), account, body,
		"claude-sonnet-4-5", "claude-sonnet-4-5", "ksk_test", 100, http.Header{}, &out, plan)
	require.NoError(t, err)
	require.Len(t, upstream.requests, 2, "expected MCP search + one generation call")

	var types []string
	usage := &ClaudeUsage{}
	scanner := bufio.NewScanner(&out)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event map[string]any
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event))
		eventType, _ := event["type"].(string)
		types = append(types, eventType)
		mergeSSEUsagePatch(usage, svc.extractSSEUsagePatch(event))
	}
	require.NoError(t, scanner.Err())

	require.Equal(t, "message_start", types[0])
	require.Equal(t, "message_stop", types[len(types)-1], out.String())
	require.Equal(t, 1, countString(types, "message_start"))
	require.Equal(t, 1, countString(types, "message_delta"))
	require.Equal(t, 1, countString(types, "message_stop"))

	// 网关按 message_start + message_delta 合并后的计费用量：input + 缓存 = 上下文总量 − 本轮输出，
	// 缓存不能沿用 message_start 的原始数再叠加到全量 input 上。
	require.Positive(t, usage.OutputTokens)
	require.Positive(t, usage.CacheReadInputTokens)
	require.Equal(t, 2000-usage.OutputTokens,
		usage.InputTokens+usage.CacheReadInputTokens+usage.CacheCreationInputTokens)
}

func countString(items []string, want string) int {
	n := 0
	for _, item := range items {
		if item == want {
			n++
		}
	}
	return n
}

func TestKiroWebSearchNonStreamPriorUsage(t *testing.T) {
	const body = `{"model":"claude-sonnet-4-5","max_tokens":1024,"stream":false,"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"Perform a web search for the query: go release"}]}`
	for _, tc := range []struct {
		name              string
		stop              int
		missingLaterInput bool
	}{
		{name: "cancel second", stop: 2},
		{name: "cancel third", stop: 3},
		{name: "success"},
		{name: "no repeated estimate", stop: 3, missingLaterInput: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop := tc.stop
			client, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx, drain := WithNonStreamDisconnectDrain(client, time.Hour)
			defer drain.Stop()
			account := newKiroErrorReportingTestAccount()
			endpoint := kiropkg.BuildMcpEndpoint(kiroAPIRegion(account))
			kiroWebSearchDescCache.Store(endpoint, "Search the web.")
			t.Cleanup(func() { kiroWebSearchDescCache.Delete(endpoint) })
			searches, turns := 0, 0
			svc := newKiroErrorReportingTestService(nil)
			svc.httpUpstream = &systemOneHTTPUpstream{do: func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == endpoint {
					searches++
					if searches == stop {
						go cancel()
						select {
						case <-req.Context().Done():
							return nil, req.Context().Err()
						case <-time.After(time.Second):
							t.Fatal("MCP did not cancel")
						}
					}
					return newJSONResponse(http.StatusOK, `{"jsonrpc":"2.0","result":{"content":[]}}`), nil
				}
				turns++
				var frames bytes.Buffer
				if turns < 3 {
					_, _ = frames.Write(buildKiroEventStreamFrame(t, "toolUseEvent", map[string]any{"toolUseEvent": map[string]any{"toolUseId": "next", "name": "remote_web_search", "input": `{"query":"next"}`, "stop": true}}))
				} else {
					_, _ = frames.Write(buildKiroEventStreamFrame(t, "assistantResponseEvent", map[string]any{"assistantResponseEvent": map[string]any{"content": "done"}}))
				}
				tokens := map[string]any{"outputTokens": 7}
				if turns == 1 || !tc.missingLaterInput {
					tokens["uncachedInputTokens"] = 12
				}
				_, _ = frames.Write(buildKiroEventStreamFrame(t, "messageMetadataEvent", map[string]any{"messageMetadataEvent": map[string]any{"tokenUsage": tokens}}))
				_, _ = frames.Write(buildKiroEventStreamFrame(t, "meteringEvent", map[string]any{"meteringEvent": map[string]any{"usage": 0.3}}))
				return &http.Response{StatusCode: 200, Header: http.Header{"X-Amzn-Requestid": {"first-turn"}}, Body: io.NopCloser(&frames)}, nil
			}}
			c, _ := newKiroErrorReportingTestContext("/v1/messages", []byte(body))
			c.Request = c.Request.WithContext(ctx)
			parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
			require.NoError(t, err)
			result, err := svc.Forward(ctx, c, account, parsed)
			want := 3
			if stop > 0 {
				want = stop - 1
				require.Equal(t, stop, searches)
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, want, turns)
			require.NotNil(t, result)
			if stop > 0 {
				require.ErrorIs(t, err, context.Canceled)
				require.True(t, result.ClientDisconnect)
			}
			wantInput := 12 * want
			if tc.missingLaterInput {
				wantInput = 12
			}
			require.Equal(t, wantInput, result.Usage.InputTokens)
			require.Equal(t, 7*want, result.Usage.OutputTokens)
			require.InDelta(t, 0.3*float64(want), result.Usage.KiroCredits, 1e-9)
		})
	}
}

func kiroSearchTurnResponse(t *testing.T, input int, more bool) *http.Response {
	t.Helper()
	var frames bytes.Buffer
	if more {
		_, _ = frames.Write(buildKiroEventStreamFrame(t, "toolUseEvent", map[string]any{"toolUseEvent": map[string]any{"toolUseId": "next", "name": "remote_web_search", "input": `{"query":"next"}`, "stop": true}}))
	} else {
		_, _ = frames.Write(buildKiroEventStreamFrame(t, "assistantResponseEvent", map[string]any{"assistantResponseEvent": map[string]any{"content": "done"}}))
	}
	_, _ = frames.Write(buildKiroEventStreamFrame(t, "messageMetadataEvent", map[string]any{"messageMetadataEvent": map[string]any{"tokenUsage": map[string]any{"uncachedInputTokens": input, "outputTokens": 7}}}))
	_, _ = frames.Write(buildKiroEventStreamFrame(t, "meteringEvent", map[string]any{"meteringEvent": map[string]any{"usage": 0.3}}))
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Amzn-Requestid": {"kiro-search"}}, Body: io.NopCloser(&frames)}
}

func runKiroSearchTurns(t *testing.T, cancelThird bool, generate func(int) (*http.Response, error)) (*ForwardResult, error) {
	t.Helper()
	const body = `{"model":"claude-sonnet-4-5","max_tokens":1024,"stream":false,"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"Perform a web search for the query: go release"}]}`
	client, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, drain := WithNonStreamDisconnectDrain(client, time.Hour)
	defer drain.Stop()
	account := newKiroErrorReportingTestAccount()
	endpoint := kiropkg.BuildMcpEndpoint(kiroAPIRegion(account))
	kiroWebSearchDescCache.Store(endpoint, "Search the web.")
	t.Cleanup(func() { kiroWebSearchDescCache.Delete(endpoint) })
	svc := newKiroErrorReportingTestService(nil)
	searches, turns := 0, 0
	svc.httpUpstream = &systemOneHTTPUpstream{do: func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == endpoint {
			searches++
			if cancelThird && searches == 3 {
				cancel()
				return nil, req.Context().Err()
			}
			return newJSONResponse(http.StatusOK, `{"jsonrpc":"2.0","result":{"content":[]}}`), nil
		}
		turns++
		if turns > 2 {
			t.Fatalf("unexpected third inference request to %s", req.URL.Host)
		}
		return generate(turns)
	}}
	c, _ := newKiroErrorReportingTestContext("/v1/messages", []byte(body))
	c.Request = c.Request.WithContext(ctx)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
	require.NoError(t, err)
	result, err := svc.Forward(ctx, c, account, parsed)
	require.Equal(t, 2, turns)
	if cancelThird {
		require.Equal(t, 3, searches)
	}
	return result, err
}

func TestKiroWebSearchTurnBilling(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		second                          int
		cancelThird, perRequest, tiered bool
		want                            float64
	}{
		{name: "separate contexts", second: 65000, want: 0.125},
		{name: "second above threshold", second: 110000, want: 0.280},
		{name: "output excluded at boundary", second: 100000, want: 0.160},
		{name: "third MCP canceled", second: 65000, cancelThird: true, want: 0.125},
		{name: "per request", second: 65000, perRequest: true, want: 0.4},
		{name: "per request intervals only", second: 65000, perRequest: true, tiered: true, want: 0.4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := runKiroSearchTurns(t, tc.cancelThird, func(n int) (*http.Response, error) {
				if n == 1 {
					return kiroSearchTurnResponse(t, 60000, true), nil
				}
				return kiroSearchTurnResponse(t, tc.second, tc.cancelThird), nil
			})
			if tc.cancelThird {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
			}
			require.NotNil(t, result)
			require.Len(t, result.TurnUsages, 2)
			require.Equal(t, 60000, result.TurnUsages[0].InputTokens)
			require.Equal(t, tc.second, result.TurnUsages[1].InputTokens)
			require.Equal(t, 60000+tc.second, result.Usage.InputTokens)
			require.Equal(t, 14, result.Usage.OutputTokens)
			price := ChannelModelPricing{Platform: PlatformKiro, Models: []string{result.Model}, BillingMode: BillingModeToken, Intervals: []PricingInterval{
				{MaxTokens: testPtrInt(100000), InputPrice: testPtrFloat64(1e-6), OutputPrice: testPtrFloat64(0)},
				{MinTokens: 100000, InputPrice: testPtrFloat64(2e-6), OutputPrice: testPtrFloat64(0)},
			}}
			if tc.perRequest {
				price.BillingMode = BillingModePerRequest
				price.Intervals = nil
				price.PerRequestPrice = testPtrFloat64(0.4)
				if tc.tiered {
					price.PerRequestPrice = nil
					price.Intervals = []PricingInterval{
						{MaxTokens: testPtrInt(60000), PerRequestPrice: testPtrFloat64(0.2)},
						{MinTokens: 60000, MaxTokens: testPtrInt(100000), PerRequestPrice: testPtrFloat64(0.4)},
						{MinTokens: 100000, PerRequestPrice: testPtrFloat64(0.8)},
					}
				}
			}
			svc, group, logs, bills := newKiroSearchBillingFixture(price)
			err = svc.RecordUsage(context.Background(), &RecordUsageInput{
				Result: result, APIKey: &APIKey{ID: 12, GroupID: &group.ID, Group: group}, User: &User{ID: 21}, Account: newKiroErrorReportingTestAccount(),
			})
			require.NoError(t, err)
			require.Equal(t, 1, logs.calls)
			require.Equal(t, 1, bills.calls)
			require.Equal(t, 60000+tc.second, logs.lastLog.InputTokens)
			require.Equal(t, 14, logs.lastLog.OutputTokens)
			require.NotNil(t, logs.lastLog.KiroCredits)
			require.InDelta(t, 0.6, *logs.lastLog.KiroCredits, 1e-12)
			require.InDelta(t, tc.want, logs.lastLog.TotalCost, 1e-12)
			require.InDelta(t, tc.want, logs.lastLog.ActualCost, 1e-12)
			require.InDelta(t, tc.want, bills.lastCmd.BalanceCost, 1e-12)
			require.NotNil(t, logs.lastLog.AccountStatsCost)
			require.InDelta(t, tc.want, *logs.lastLog.AccountStatsCost, 1e-12)
			if !tc.perRequest {
				require.InDelta(t, tc.want, logs.lastLog.InputCost, 1e-12)
			}
		})
	}
}

func TestKiroWebSearchRetryBoundary(t *testing.T) {
	for _, failure := range []string{"502", "reset", "first turn retries"} {
		t.Run(failure, func(t *testing.T) {
			result, err := runKiroSearchTurns(t, false, func(n int) (*http.Response, error) {
				if failure == "first turn retries" {
					if n == 1 {
						return newJSONResponse(http.StatusBadGateway, `{"message":"bad gateway"}`), nil
					}
					return kiroSearchTurnResponse(t, 12, false), nil
				}
				if n == 1 {
					return kiroSearchTurnResponse(t, 12, true), nil
				}
				if failure == "reset" {
					return nil, syscall.ECONNRESET
				}
				return newJSONResponse(http.StatusBadGateway, `{"message":"bad gateway"}`), nil
			})
			if failure == "first turn retries" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.NotNil(t, result)
			require.Equal(t, 12, result.Usage.InputTokens)
			require.Equal(t, 7, result.Usage.OutputTokens)
			require.InDelta(t, 0.3, result.Usage.KiroCredits, 1e-12)
		})
	}
}

func newKiroSearchBillingFixture(price ChannelModelPricing) (*GatewayService, *Group, *openAIRecordUsageLogRepoStub, *openAIRecordUsageBillingRepoStub) {
	logs := &openAIRecordUsageLogRepoStub{inserted: true}
	bills := &openAIRecordUsageBillingRepoStub{}
	svc := newGatewayRecordUsageServiceWithBillingRepoForTest(logs, bills, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})
	group := &Group{ID: 19, Platform: PlatformKiro, RateMultiplier: 1, LongContextPricingEnabled: true}
	stats := price
	stats.Models = []string{"*"}
	cache := newEmptyChannelCache()
	cache.channelByGroupID[group.ID] = &Channel{ID: 1, Status: StatusActive, AccountStatsPricingRules: []AccountStatsPricingRule{{GroupIDs: []int64{group.ID}, Pricing: []ChannelModelPricing{stats}}}}
	cache.pricingByGroupModel[channelModelKey{groupID: group.ID, platform: PlatformKiro, model: price.Models[0]}] = &price
	cache.groupPlatform[group.ID] = PlatformKiro
	cache.loadedAt = time.Now()
	svc.channelService = &ChannelService{}
	svc.channelService.cache.Store(cache)
	svc.resolver = NewModelPricingResolver(svc.channelService, svc.billingService)

	return svc, group, logs, bills
}

func TestKiroWebSearchTurnCachePricing(t *testing.T) {
	for _, force := range []bool{false, true} {
		name := "ordinary"
		if force {
			name = "forced cache"
		}
		t.Run(name, func(t *testing.T) {
			const model = "claude-sonnet-4-5"
			price := ChannelModelPricing{Platform: PlatformKiro, Models: []string{model}, BillingMode: BillingModeToken, Intervals: []PricingInterval{
				{MaxTokens: testPtrInt(100000), InputPrice: testPtrFloat64(1e-6), OutputPrice: testPtrFloat64(3e-6), CacheReadPrice: testPtrFloat64(0.1e-6), CacheWritePrice: testPtrFloat64(4e-6), CacheWrite1hPrice: testPtrFloat64(5e-6)},
				{MinTokens: 100000, InputPrice: testPtrFloat64(2e-6), OutputPrice: testPtrFloat64(6e-6), CacheReadPrice: testPtrFloat64(0.2e-6), CacheWritePrice: testPtrFloat64(8e-6), CacheWrite1hPrice: testPtrFloat64(10e-6)},
			}}
			svc, group, logs, bills := newKiroSearchBillingFixture(price)
			group.RateMultiplier = 0.8
			result := &ForwardResult{RequestID: "search-cache", Model: model,
				Usage: ClaudeUsage{InputTokens: 198000, OutputTokens: 14, CacheReadInputTokens: 1001, CacheCreationInputTokens: 1000, CacheCreation5mTokens: 500, CacheCreation1hTokens: 500},
				TurnUsages: []ClaudeUsage{
					{InputTokens: 99000, OutputTokens: 7, CacheReadInputTokens: 500, CacheCreationInputTokens: 500, CacheCreation5mTokens: 500},
					{InputTokens: 99000, OutputTokens: 7, CacheReadInputTokens: 501, CacheCreationInputTokens: 500, CacheCreation1hTokens: 500},
				},
			}
			err := svc.RecordUsage(context.Background(), &RecordUsageInput{Result: result, APIKey: &APIKey{ID: 12, GroupID: &group.ID, Group: group}, User: &User{ID: 21}, Account: newKiroErrorReportingTestAccount(), ForceCacheBilling: force})
			require.NoError(t, err)
			require.Equal(t, 1, logs.calls)
			require.Equal(t, 1, bills.calls)
			input, read := 99000*3e-6, 500*0.1e-6+501*0.2e-6
			if force {
				input = 0
				read += 99000 * 0.3e-6
			}
			const output, write = 7 * 9e-6, 500 * 14e-6
			want := input + output + read + write
			log := logs.lastLog
			require.InDelta(t, input, log.InputCost, 1e-12)
			require.InDelta(t, output, log.OutputCost, 1e-12)
			require.InDelta(t, read, log.CacheReadCost, 1e-12)
			require.InDelta(t, write, log.CacheCreationCost, 1e-12)
			require.InDelta(t, want, log.TotalCost, 1e-12)
			require.InDelta(t, want*0.8, log.ActualCost, 1e-12)
			require.InDelta(t, want*0.8, bills.lastCmd.BalanceCost, 1e-12)
			require.NotNil(t, log.AccountStatsCost)
			require.InDelta(t, want, *log.AccountStatsCost, 1e-12)
		})
	}
}

func TestKiroWebSearchGroupContextLadder(t *testing.T) {
	for _, tc := range []struct {
		name             string
		second           int
		enabled, applied bool
		want             float64
	}{
		{"two short", 120000, true, false, 0.48},
		{"one long", 200000, true, true, 1.04},
		{"disabled", 200000, false, false, 0.64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, key := newGatewayRecordUsageServiceWithResolverForTest(&openAIRecordUsageLogRepoStub{})
			key.Group.Platform = PlatformKiro
			key.Group.LongContextPricingEnabled = tc.enabled
			result := &ForwardResult{Model: "grok-4.5", Usage: ClaudeUsage{InputTokens: 120000 + tc.second}, TurnUsages: []ClaudeUsage{{InputTokens: 120000}, {InputTokens: tc.second}}}
			cost := svc.calculateTokenCost(context.Background(), result, key, result.Model, 1, time.Now(), &recordUsageOpts{IsKiroAccount: true})
			require.InDelta(t, tc.want, cost.TotalCost, 1e-12)
			require.Equal(t, tc.applied, cost.LongContextBillingApplied)
		})
	}
}

func TestKiroWebSearchSingleAttemptBlocksAutoEndpointFallback(t *testing.T) {
	account := newKiroErrorReportingTestAccount()
	account.Type = AccountTypeOAuth
	account.Credentials = map[string]any{"profile_arn": "arn:aws:codewhisperer:us-east-1:123456789012:profile/FIXTURE"}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{newJSONResponse(http.StatusBadGateway, `{"message":"bad gateway"}`), newJSONResponse(http.StatusOK, `{}`)}}
	svc := newKiroErrorReportingTestService(upstream)
	parsed := &ParsedRequest{Group: &Group{Platform: PlatformKiro, KiroEndpointMode: KiroEndpointModeAuto}}
	body := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]}`)
	resp, _, err := svc.executeKiroUpstreamWithPolicy(context.Background(), account, parsed, body, "claude-sonnet-4-5", "claude-sonnet-4-5", "fixture", nil, true)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	require.Len(t, upstream.requests, 1)
}
