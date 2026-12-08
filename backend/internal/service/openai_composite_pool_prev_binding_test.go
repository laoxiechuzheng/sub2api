package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// composite 账号池要求续链命中归属账号：归属账号限流等瞬态不可用时只跳过本次复用，
// 不删除续链绑定，否则冷却结束后整条会话链被永久拒绝。永久不可用（关闭调度）仍删除。
func TestSelectAccountByPreviousResponseIDKeepsBindingOnTransientOwnerStateInPool(t *testing.T) {
	groupID := int64(31)
	poolCtx := WithCompositeCandidatePlatforms(context.Background(), []string{PlatformDeepseek, PlatformKimi})
	rateLimitedUntil := time.Now().Add(30 * time.Minute)
	newSvc := func(account Account) (*OpenAIGatewayService, OpenAIWSStateStore) {
		cache := &stubGatewayCache{}
		store := NewOpenAIWSStateStore(cache)
		return &OpenAIGatewayService{
			accountRepo:        stubOpenAIAccountRepo{accounts: []Account{account}},
			cache:              cache,
			cfg:                newOpenAIWSV2TestConfig(),
			concurrencyService: NewConcurrencyService(stubConcurrencyCache{}),
			openaiWSStateStore: store,
		}, store
	}

	rateLimited := Account{ID: 41, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
		Schedulable: true, Concurrency: 1, RateLimitResetAt: &rateLimitedUntil}
	svc, store := newSvc(rateLimited)
	require.NoError(t, store.BindResponseAccount(poolCtx, groupID, "resp_pool_rl", rateLimited.ID, time.Hour))
	selection, err := svc.SelectAccountByPreviousResponseID(poolCtx, &groupID, "resp_pool_rl", "gpt-5.1", nil, false)
	require.NoError(t, err)
	require.Nil(t, selection)
	bound, err := store.GetResponseAccount(poolCtx, groupID, "resp_pool_rl")
	require.NoError(t, err)
	require.Equal(t, rateLimited.ID, bound, "瞬态不可用不得删除池内续链绑定")
	require.True(t, svc.HasPreviousResponseBinding(poolCtx, &groupID, "resp_pool_rl"))

	disabled := Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive,
		Schedulable: false, Concurrency: 1}
	svc, store = newSvc(disabled)
	require.NoError(t, store.BindResponseAccount(poolCtx, groupID, "resp_pool_off", disabled.ID, time.Hour))
	selection, err = svc.SelectAccountByPreviousResponseID(poolCtx, &groupID, "resp_pool_off", "gpt-5.1", nil, false)
	require.NoError(t, err)
	require.Nil(t, selection)
	bound, err = store.GetResponseAccount(poolCtx, groupID, "resp_pool_off")
	require.NoError(t, err)
	require.Zero(t, bound, "关闭调度属永久不可用，删除绑定")
	require.False(t, svc.HasPreviousResponseBinding(poolCtx, &groupID, "resp_pool_off"))
}

func TestPreviousResponseHTTPOwnerInCompositeFallback(t *testing.T) {
	groupID := int64(31)
	const responseID = "resp_fallback"
	for _, platform := range []string{PlatformDeepseek, PlatformOpenCodeGo} {
		t.Run(platform, func(t *testing.T) {
			for _, tc := range []struct {
				name        string
				trace       *CompositeRouteTrace
				rateLimited bool
				wantOwner   bool
			}{
				{name: "ordered", trace: &CompositeRouteTrace{AccountFallback: true, HasFallbacks: true}, wantOwner: true},
				{name: "explicit", trace: &CompositeRouteTrace{RouteID: 42, HasFallbacks: true}, wantOwner: true},
				{name: "transient", trace: &CompositeRouteTrace{AccountFallback: true, HasFallbacks: true}, rateLimited: true},
				{name: "no fallback", trace: &CompositeRouteTrace{RouteID: 42}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx := WithCompositeRouteTrace(context.Background(), tc.trace)
					account := Account{
						ID:          41,
						Platform:    platform,
						Type:        AccountTypeAPIKey,
						Status:      StatusActive,
						Schedulable: true,
						Credentials: map[string]any{"api_protocol": APIProtocolResponses},
					}
					if tc.rateLimited {
						until := time.Now().Add(time.Hour)
						account.RateLimitResetAt = &until
					}
					cache := &stubGatewayCache{}
					store := NewOpenAIWSStateStore(cache)
					svc := &OpenAIGatewayService{
						accountRepo:        stubOpenAIAccountRepo{accounts: []Account{account}},
						cache:              cache,
						cfg:                newOpenAIWSV2TestConfig(),
						openaiWSStateStore: store,
					}
					require.NoError(t, store.BindResponseAccount(ctx, groupID, responseID, account.ID, time.Hour))
					ownerID := svc.ResolveAccountIDByPreviousResponseIDForScheduler(ctx, &groupID, responseID, "", nil, OpenAIEndpointCapabilityResponses, false)
					if tc.wantOwner {
						require.Equal(t, account.ID, ownerID)
					} else {
						require.Zero(t, ownerID)
					}
					bound, err := store.GetResponseAccount(ctx, groupID, responseID)
					require.NoError(t, err)
					require.Equal(t, account.ID, bound)
				})
			}
		})
	}
}
