package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// 后扣在 worker background ctx 上运行：组合分组必须按 handler 算定的实际平台
// （QuotaPlatform）查渠道定价，而不是按组合分组的回退顺序取到其他平台的价格。
func TestUsagePricingContextScopesCompositeGroupToActualPlatform(t *testing.T) {
	composite := &APIKey{Group: &Group{ID: 1, Platform: PlatformComposite}}

	ctx := usagePricingContext(context.Background(), composite, PlatformKimi)
	require.Equal(t, PlatformKimi, channelLookupPlatform(ctx, PlatformComposite))

	// 未算定具体平台：保持组合分组回退语义。
	ctx = usagePricingContext(context.Background(), composite, PlatformComposite)
	require.Equal(t, PlatformComposite, channelLookupPlatform(ctx, PlatformComposite))
	ctx = usagePricingContext(context.Background(), composite, "")
	require.Equal(t, PlatformComposite, channelLookupPlatform(ctx, PlatformComposite))

	// 请求期已解析的目标平台不被覆盖。
	resolved := WithResolvedTargetPlatform(context.Background(), PlatformOpenAI)
	ctx = usagePricingContext(resolved, composite, PlatformKimi)
	require.Equal(t, PlatformOpenAI, channelLookupPlatform(ctx, PlatformComposite))

	// 非组合分组不受影响。
	concrete := &APIKey{Group: &Group{ID: 2, Platform: PlatformKimi}}
	base := context.Background()
	require.Equal(t, base, usagePricingContext(base, concrete, PlatformOpenAI))
	require.Equal(t, base, usagePricingContext(base, &APIKey{}, PlatformOpenAI))
}

func TestCyberUsageWithoutObservedUsageDoesNotChargePerRequestPrice(t *testing.T) {
	logs := &openAIRecordUsageLogRepoStub{inserted: true}
	billing := &openAIRecordUsageBillingRepoStub{}
	svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, billing, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	svc.resolver = NewModelPricingResolver(nil, svc.billingService)
	price := 0.5
	apiKey := &APIKey{ID: 2, User: &User{ID: 1}, GroupID: i64p(70), Group: &Group{
		ID: 70, Platform: PlatformOpenAI, RateMultiplier: 1,
		ModelPricing: []ChannelModelPricing{{
			Models: []string{"gpt-5.1"}, BillingMode: BillingModePerRequest, PerRequestPrice: &price,
		}},
	}}
	in := CyberPolicyUsageInput{APIKey: apiKey, Account: &Account{ID: 3, Platform: PlatformOpenAI}, Model: "gpt-5.1"}

	in.RequestID = "cyber-usage-absent"
	svc.RecordCyberPolicyUsageLog(context.Background(), in)
	require.Equal(t, 1, logs.calls)
	require.Equal(t, 1, billing.calls)
	require.Equal(t, RequestTypeCyberBlocked, logs.lastLog.RequestType)
	require.Zero(t, logs.lastLog.ActualCost)
	require.Zero(t, billing.lastCmd.BalanceCost)

	in.RequestID = "cyber-usage-observed"
	in.Result = &OpenAIForwardResult{Usage: OpenAIUsage{CacheCreation5mTokens: 10}}
	svc.RecordCyberPolicyUsageLog(context.Background(), in)
	require.Equal(t, 2, logs.calls)
	require.Equal(t, 2, billing.calls)
	require.InDelta(t, price, logs.lastLog.ActualCost, 1e-12)
	require.InDelta(t, price, billing.lastCmd.BalanceCost, 1e-12)
}

func TestCyberUsageOllamaScalarPricesTheActualUpstreamModel(t *testing.T) {
	logs := &openAIRecordUsageLogRepoStub{inserted: true}
	billing := &openAIRecordUsageBillingRepoStub{}
	svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, billing, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	apiKey := &APIKey{ID: 2, User: &User{ID: 1}, GroupID: i64p(70), Group: &Group{ID: 70, Platform: PlatformComposite, RateMultiplier: 1}}
	const sentModel = "gpt-oss:120b"
	svc.RecordCyberPolicyUsageLog(context.Background(), CyberPolicyUsageInput{
		APIKey: apiKey, Account: &Account{ID: 3, Platform: PlatformOllamaCloud, Type: AccountTypeAPIKey},
		RequestID: "ollama-cyber", Model: "gpt-oss:20b", UpstreamModel: sentModel, InputTokens: 60,
	})
	require.Equal(t, 1, logs.calls)
	require.Equal(t, 1, billing.calls)
	require.Equal(t, "gpt-oss:20b", logs.lastLog.Model)
	require.Equal(t, sentModel, optionalStringValue(logs.lastLog.UpstreamModel))
	want := expectedOpenAICost(t, svc, sentModel, OpenAIUsage{InputTokens: 60}, 1)
	require.Positive(t, want.ActualCost)
	require.InDelta(t, want.ActualCost, logs.lastLog.ActualCost, 1e-12)
	require.InDelta(t, want.ActualCost, billing.lastCmd.BalanceCost, 1e-12)
}
