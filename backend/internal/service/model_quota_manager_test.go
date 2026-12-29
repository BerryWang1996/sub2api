//go:build unit

package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

type stubModelQuotaConcurrencyCache struct {
	ConcurrencyCache
	loads map[int64]*AccountLoadInfo
	err   error
	calls int
}

func (c *stubModelQuotaConcurrencyCache) GetAccountsLoadBatch(_ context.Context, accounts []AccountWithConcurrency) (map[int64]*AccountLoadInfo, error) {
	c.calls++
	if c.err != nil {
		return nil, c.err
	}
	out := make(map[int64]*AccountLoadInfo, len(accounts))
	for _, a := range accounts {
		if info, ok := c.loads[a.ID]; ok {
			cp := *info
			out[a.ID] = &cp
		} else {
			out[a.ID] = &AccountLoadInfo{AccountID: a.ID}
		}
	}
	return out, nil
}

type stubModelQuotaAccountRepo struct {
	AccountRepository
	catalog   ModelQuotaCatalogInventory
	targets   ModelQuotaTargetInventory
	accounts  map[int64]*Account
	readCalls int
}

func (r *stubModelQuotaAccountRepo) ReadModelQuotaCatalog(context.Context, int64, bool) (ModelQuotaCatalogInventory, error) {
	return r.catalog, nil
}

func (r *stubModelQuotaAccountRepo) ReadModelQuotaTargets(context.Context, []int64, []int64, int) (ModelQuotaTargetInventory, error) {
	r.readCalls++
	return r.targets, nil
}

func (r *stubModelQuotaAccountRepo) GetByIDs(_ context.Context, ids []int64) ([]*Account, error) {
	out := make([]*Account, 0, len(ids))
	for _, id := range ids {
		if acc, ok := r.accounts[id]; ok {
			out = append(out, acc)
		}
	}
	return out, nil
}

func TestModelQuotaManagerPoolBreakdownConcurrencyAndNextRecovery(t *testing.T) {
	now := time.Date(2026, 12, 29, 9, 30, 0, 0, modelQuotaDisplayZone)
	obsFresh := now.Add(-10 * time.Minute)
	reset5h := now.Add(4 * time.Hour)
	reset7d := now.Add(26 * time.Hour)
	rl1 := now.Add(15 * time.Minute)
	rl2 := now.Add(18 * time.Minute)

	acc1 := &Account{
		ID: 101, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Concurrency: 4, Priority: 1,
		Extra: map[string]any{
			"session_window_utilization":   0.10,
			"passive_usage_5h_sampled_at":  obsFresh.Format(time.RFC3339),
			"passive_usage_5h_reset":       reset5h.Unix(),
			"passive_usage_7d_utilization": 0.95,
			"passive_usage_7d_sampled_at":  obsFresh.Format(time.RFC3339),
			"passive_usage_7d_reset":       reset7d.Unix(),
		},
	}
	acc2 := &Account{
		ID: 102, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Concurrency: 4, Priority: 1,
		RateLimitResetAt: &rl1,
	}
	acc3 := &Account{
		ID: 103, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Concurrency: 4, Priority: 1,
		RateLimitResetAt: &rl2,
	}

	cands := []modelQuotaCandidate{
		{
			account:        acc1,
			targetPlatform: PlatformAnthropic,
			upstreamModel:  "claude-sonnet-4-6",
			constraints:    projectAccountModelQuota(acc1, "claude-sonnet-4-6", now),
			loadInfo:       &AccountLoadInfo{AccountID: acc1.ID, CurrentConcurrency: 2, LoadRate: 50},
			hasLoadInfo:    true,
		},
		{
			account:        acc2,
			targetPlatform: PlatformAnthropic,
			upstreamModel:  "claude-sonnet-4-6",
			constraints:    projectAccountModelQuota(acc2, "claude-sonnet-4-6", now),
			cooldownUntil:  &rl1,
			loadInfo:       &AccountLoadInfo{AccountID: acc2.ID, CurrentConcurrency: 0},
			hasLoadInfo:    true,
		},
		{
			account:        acc3,
			targetPlatform: PlatformAnthropic,
			upstreamModel:  "claude-sonnet-4-6",
			constraints:    projectAccountModelQuota(acc3, "claude-sonnet-4-6", now),
			cooldownUntil:  &rl2,
			loadInfo:       &AccountLoadInfo{AccountID: acc3.ID, CurrentConcurrency: 0},
			hasLoadInfo:    true,
		},
	}

	got := aggregateModelQuotaEnriched(cands, modelQuotaAggregateOptions{
		routingStrategy:      RoutingStrategySmartWithinPriority,
		smartRoutingCfg:      DefaultSmartRoutingConfig(),
		concurrencyEvaluated: true,
		targetPlatform:       PlatformAnthropic,
		requestedModel:       "claude-sonnet-4-6",
	}, make(modelQuotaPoolIDs), now)

	require.Equal(t, modelQuotaAvailable, got.Status)
	require.Nil(t, got.RecoversAt, "v1 recovers_at stays nil when available")
	require.Equal(t, 1, got.AccountsAvailable)
	require.Equal(t, 3, got.AccountsTotal)
	require.Equal(t, PlatformAnthropic, got.ProviderFamily)

	require.NotNil(t, got.AccountsBreakdown)
	require.Equal(t, 1, got.AccountsBreakdown.Available)
	require.Equal(t, 2, got.AccountsBreakdown.RateLimited)

	require.NotNil(t, got.Concurrency)
	require.Equal(t, 2, got.Concurrency.InUse)
	require.Equal(t, 4, got.Concurrency.Limit, "only available accounts contribute to dispatchable concurrency limit")
	require.Equal(t, 2, got.Concurrency.Available)
	require.Equal(t, 1, got.Concurrency.AccountsWithFreeSlot)
	require.False(t, got.Concurrency.Saturated)

	require.NotNil(t, got.PoolSummary)
	require.Equal(t, 0.05, got.PoolSummary.RemainingCapacityEquiv)
	require.Equal(t, 1, got.PoolSummary.ObservedAccounts)
	require.NotNil(t, got.PoolSummary.NextAccountRecoversAt)
	require.Equal(t, rl1.Format(time.RFC3339), got.PoolSummary.NextAccountRecoversAt.Format(time.RFC3339))
	require.Equal(t, 2, got.PoolSummary.NextRecoveringAccounts, "both rate-limited accounts recover within 5 minutes of earliest recovery")
	require.Len(t, got.PoolSummary.WindowRanges, 2)

	require.NotNil(t, got.BillingPosture)
	require.Equal(t, modelQuotaBillingModePeriodic, got.BillingPosture.Mode)
	require.Equal(t, modelQuotaExhaustionHard, got.BillingPosture.ExhaustionBehavior)

	require.NotNil(t, got.DispatchHint)
	require.Equal(t, modelQuotaRecommendTight, got.DispatchHint.Recommendation)
	require.Equal(t, "high_utilization", got.DispatchHint.ReasonCode)

	require.NotNil(t, got.Evidence)
	require.False(t, got.Evidence.Stale)
	require.NotNil(t, got.Evidence.AgeSeconds)
	require.Equal(t, int64(600), *got.Evidence.AgeSeconds)
}

func TestModelQuotaManagerSmartRoutingRepresentativeAndPreferDrain(t *testing.T) {
	now := time.Date(2026, 12, 29, 9, 30, 0, 0, modelQuotaDisplayZone)
	obs := now.Add(-5 * time.Minute)
	soonReset := now.Add(45 * time.Minute)
	farReset := now.Add(4*time.Hour + 50*time.Minute)

	// Account A: 30% used (70% remaining), resets in 45m -> urgent burn opportunity.
	accUrgent := &Account{
		ID: 201, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 4, Priority: 1,
		Extra: map[string]any{
			"codex_5h_used_percent": 30.0,
			"codex_5h_observed_at":  obs.Format(time.RFC3339),
			"codex_5h_reset_at":     soonReset.Format(time.RFC3339),
		},
	}
	// Account B: 5% used (95% remaining), resets in 4h50m -> higher headroom, lower urgency.
	accFresh := &Account{
		ID: 202, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 4, Priority: 1,
		Extra: map[string]any{
			"codex_5h_used_percent": 5.0,
			"codex_5h_observed_at":  obs.Format(time.RFC3339),
			"codex_5h_reset_at":     farReset.Format(time.RFC3339),
		},
	}

	cands := []modelQuotaCandidate{
		{
			account:        accUrgent,
			targetPlatform: PlatformOpenAI,
			upstreamModel:  "gpt-5.4",
			constraints:    projectAccountModelQuota(accUrgent, "gpt-5.4", now),
			loadInfo:       &AccountLoadInfo{AccountID: accUrgent.ID, CurrentConcurrency: 0},
			hasLoadInfo:    true,
		},
		{
			account:        accFresh,
			targetPlatform: PlatformOpenAI,
			upstreamModel:  "gpt-5.4",
			constraints:    projectAccountModelQuota(accFresh, "gpt-5.4", now),
			loadInfo:       &AccountLoadInfo{AccountID: accFresh.ID, CurrentConcurrency: 0},
			hasLoadInfo:    true,
		},
	}

	// Classic priority mode preserves headroom-first representative selection (5% used).
	classic := aggregateModelQuotaEnriched(cands, modelQuotaAggregateOptions{
		routingStrategy:      RoutingStrategyPriority,
		smartRoutingCfg:      DefaultSmartRoutingConfig(),
		concurrencyEvaluated: true,
		targetPlatform:       PlatformOpenAI,
		requestedModel:       "gpt-5.4",
	}, make(modelQuotaPoolIDs), now)
	require.Len(t, classic.Windows, 1)
	require.Equal(t, 5.0, classic.Windows[0].UsedPercent)

	// Smart routing mode picks the urgent expiring account (30% used) matching real scheduling.
	smart := aggregateModelQuotaEnriched(cands, modelQuotaAggregateOptions{
		routingStrategy:      RoutingStrategySmartWithinPriority,
		smartRoutingCfg:      DefaultSmartRoutingConfig(),
		concurrencyEvaluated: true,
		targetPlatform:       PlatformOpenAI,
		requestedModel:       "gpt-5.4",
	}, make(modelQuotaPoolIDs), now)
	require.Len(t, smart.Windows, 1)
	require.Equal(t, 30.0, smart.Windows[0].UsedPercent)
	require.NotNil(t, smart.DispatchHint)
	require.Equal(t, modelQuotaRecommendPreferDrain, smart.DispatchHint.Recommendation)
	require.NotNil(t, smart.DispatchHint.BurnOpportunity)
	require.Equal(t, "5h", smart.DispatchHint.BurnOpportunity.Window)
	require.Equal(t, 70.0, smart.DispatchHint.BurnOpportunity.RemainingPercent)
	require.Equal(t, 45, smart.DispatchHint.BurnOpportunity.ResetsInMinutes)

	// Pool summary captures full range across both available accounts.
	require.NotNil(t, smart.PoolSummary)
	require.Equal(t, 1.65, smart.PoolSummary.RemainingCapacityEquiv)
	require.Len(t, smart.PoolSummary.WindowRanges, 1)
	require.Equal(t, 5.0, smart.PoolSummary.WindowRanges[0].MinUsedPercent)
	require.Equal(t, 30.0, smart.PoolSummary.WindowRanges[0].MaxUsedPercent)
	require.Equal(t, 17.5, smart.PoolSummary.WindowRanges[0].AvgUsedPercent)
	require.Equal(t, 2, smart.PoolSummary.WindowRanges[0].AccountsObserved)
}

func TestModelQuotaManagerBillingPostureSoftOverageAndPayg(t *testing.T) {
	now := time.Date(2026, 12, 29, 9, 30, 0, 0, modelQuotaDisplayZone)
	obs := now.Add(-3 * time.Hour)
	reset := now.Add(2 * time.Hour)
	bal := "50.00"

	t.Run("openai oauth with confirmed credits is soft_overage", func(t *testing.T) {
		acc := &Account{
			ID: 301, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 2,
			Extra: map[string]any{
				"codex_5h_used_percent": 100.0,
				"codex_5h_observed_at":  obs.Format(time.RFC3339),
				"codex_5h_reset_at":     reset.Format(time.RFC3339),
				openaiQuotaCreditsKey: map[string]any{
					"credits":    map[string]any{"has_credits": true, "unlimited": false, "balance": bal},
					"fetched_at": obs.Unix(),
				},
			},
		}
		got := aggregateModelQuotaEnriched([]modelQuotaCandidate{{
			account: acc, targetPlatform: PlatformOpenAI, upstreamModel: "gpt-5.4",
			constraints: projectAccountModelQuota(acc, "gpt-5.4", now),
		}}, modelQuotaAggregateOptions{targetPlatform: PlatformOpenAI, requestedModel: "gpt-5.4"}, make(modelQuotaPoolIDs), now)

		require.Equal(t, modelQuotaExhausted, got.Status)
		require.NotNil(t, got.BillingPosture)
		require.Equal(t, modelQuotaBillingModePeriodic, got.BillingPosture.Mode)
		require.Equal(t, modelQuotaExhaustionSoftOverage, got.BillingPosture.ExhaustionBehavior)
		require.True(t, got.BillingPosture.HasOverageCredits)
		require.Equal(t, 1, got.AccountsBreakdown.SoftExhausted)
		require.Zero(t, got.AccountsBreakdown.Exhausted)
		require.Equal(t, modelQuotaRecommendConserve, got.DispatchHint.Recommendation)
		require.Equal(t, "soft_overage_available", got.DispatchHint.ReasonCode)
		require.NotNil(t, got.Evidence)
		require.True(t, got.Evidence.Stale, "3h-old observation exceeds 2h staleness threshold")
	})

	t.Run("openai oauth with zero credits is hard exhausted", func(t *testing.T) {
		acc := &Account{
			ID: 302, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 2,
			Extra: map[string]any{
				"codex_5h_used_percent": 100.0,
				"codex_5h_observed_at":  now.Add(-5 * time.Minute).Format(time.RFC3339),
				"codex_5h_reset_at":     reset.Format(time.RFC3339),
				openaiQuotaCreditsKey: map[string]any{
					"credits":    map[string]any{"has_credits": false, "unlimited": false, "balance": "0"},
					"fetched_at": now.Unix(),
				},
			},
		}
		got := aggregateModelQuotaEnriched([]modelQuotaCandidate{{
			account: acc, targetPlatform: PlatformOpenAI, upstreamModel: "gpt-5.4",
			constraints: projectAccountModelQuota(acc, "gpt-5.4", now),
		}}, modelQuotaAggregateOptions{targetPlatform: PlatformOpenAI, requestedModel: "gpt-5.4"}, make(modelQuotaPoolIDs), now)

		require.Equal(t, modelQuotaExhausted, got.Status)
		require.Equal(t, modelQuotaExhaustionHard, got.BillingPosture.ExhaustionBehavior)
		require.False(t, got.BillingPosture.HasOverageCredits)
		require.Equal(t, 1, got.AccountsBreakdown.Exhausted)
		require.Equal(t, modelQuotaRecommendAvoid, got.DispatchHint.Recommendation)
	})

	t.Run("pure payg api key recommends conserve without stale warning", func(t *testing.T) {
		acc := &Account{
			ID: 303, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Concurrency: 5,
		}
		got := aggregateModelQuotaEnriched([]modelQuotaCandidate{{
			account: acc, targetPlatform: PlatformAnthropic, upstreamModel: "claude-sonnet-4-6",
			constraints: projectAccountModelQuota(acc, "claude-sonnet-4-6", now),
			loadInfo:    &AccountLoadInfo{AccountID: acc.ID, CurrentConcurrency: 0},
			hasLoadInfo: true,
		}}, modelQuotaAggregateOptions{concurrencyEvaluated: true, targetPlatform: PlatformAnthropic, requestedModel: "claude-sonnet-4-6"}, make(modelQuotaPoolIDs), now)

		require.Equal(t, modelQuotaAvailable, got.Status)
		require.Equal(t, modelQuotaBillingModePayg, got.BillingPosture.Mode)
		require.Equal(t, modelQuotaExhaustionNone, got.BillingPosture.ExhaustionBehavior)
		require.True(t, got.BillingPosture.HasPaygFallback)
		require.Equal(t, modelQuotaRecommendConserve, got.DispatchHint.Recommendation)
		require.Equal(t, "payg_only", got.DispatchHint.ReasonCode)
	})

	t.Run("saturated concurrency flags tight recommendation", func(t *testing.T) {
		acc := &Account{ID: 304, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Concurrency: 2}
		got := aggregateModelQuotaEnriched([]modelQuotaCandidate{{
			account: acc, targetPlatform: PlatformAnthropic, upstreamModel: "claude-sonnet-4-6",
			constraints: projectAccountModelQuota(acc, "claude-sonnet-4-6", now),
			loadInfo:    &AccountLoadInfo{AccountID: acc.ID, CurrentConcurrency: 2, WaitingCount: 1, LoadRate: 100},
			hasLoadInfo: true,
		}}, modelQuotaAggregateOptions{concurrencyEvaluated: true, targetPlatform: PlatformAnthropic, requestedModel: "claude-sonnet-4-6"}, make(modelQuotaPoolIDs), now)

		require.True(t, got.Concurrency.Saturated)
		require.Zero(t, got.Concurrency.Available)
		require.Equal(t, 1, got.Concurrency.Waiting)
		require.Equal(t, modelQuotaRecommendTight, got.DispatchHint.Recommendation)
		require.Equal(t, "concurrency_saturated", got.DispatchHint.ReasonCode)
	})

	t.Run("cold unopened periodic oauth recommends conserve cold_window_only", func(t *testing.T) {
		acc := &Account{ID: 305, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Concurrency: 4}
		got := aggregateModelQuotaEnriched([]modelQuotaCandidate{{
			account: acc, targetPlatform: PlatformAnthropic, upstreamModel: "claude-sonnet-4-6",
			constraints: projectAccountModelQuota(acc, "claude-sonnet-4-6", now),
			loadInfo:    &AccountLoadInfo{AccountID: acc.ID, CurrentConcurrency: 0},
			hasLoadInfo: true,
		}}, modelQuotaAggregateOptions{
			routingStrategy:      RoutingStrategySmartWithinPriority,
			smartRoutingCfg:      DefaultSmartRoutingConfig(),
			concurrencyEvaluated: true,
			targetPlatform:       PlatformAnthropic,
			requestedModel:       "claude-sonnet-4-6",
		}, make(modelQuotaPoolIDs), now)

		require.Equal(t, modelQuotaAvailable, got.Status)
		require.Equal(t, modelQuotaBillingModePeriodic, got.BillingPosture.Mode)
		require.Equal(t, 1, got.PoolSummary.ColdWindowAccounts)
		require.Equal(t, modelQuotaRecommendConserve, got.DispatchHint.Recommendation)
		require.Equal(t, "cold_window_only", got.DispatchHint.ReasonCode)
	})
}

func TestModelQuotaKeyAdmissionUsageWindowsNoDollarLeak(t *testing.T) {
	now := time.Date(2026, 12, 29, 9, 30, 0, 0, time.UTC)
	key := testModelQuotaBillingKey()
	key.Quota = 100
	key.QuotaUsed = 25
	key.RateLimit5h = 20
	start := now.Add(-time.Hour)
	cache := &modelQuotaTestReadCache{
		balance: 80,
		keyRate: &APIKeyRateLimitCacheData{Usage5h: 15, Window5h: start.Unix()},
	}
	svc := &BillingCacheService{cfg: &config.Config{}, cache: cache}
	admission, _ := svc.ReadModelQuotaBilling(context.Background(), key, nil, nil, now)

	require.Equal(t, modelQuotaNotBlocked, admission.Status)
	require.Len(t, admission.UsageWindows, 2)
	require.Equal(t, "api_key_total", admission.UsageWindows[0].Window)
	require.Equal(t, 25.0, admission.UsageWindows[0].UsedPercent)
	require.Equal(t, "api_key_5h", admission.UsageWindows[1].Window)
	require.Equal(t, 75.0, admission.UsageWindows[1].UsedPercent)
	require.NotNil(t, admission.UsageWindows[1].ResetsAt)
}

func TestModelQuotaEndToEndSharedPoolsConcurrencyAndEndpointAll(t *testing.T) {
	now := time.Now()
	groupID := int64(10)
	group := &Group{
		ID:                  groupID,
		Platform:            PlatformComposite,
		Status:              StatusActive,
		AllowMessagesDispatch: true,
		RoutingStrategy:     RoutingStrategySmartWithinPriority,
		ModelAllowlist: GroupModelAllowlist{
			Enabled: true,
			Models:  []string{"claude-opus", "claude-sonnet", "gpt-5.4", "gemini-2.5-pro"},
		},
	}
	key := &APIKey{
		ID: 1, UserID: 2, Status: StatusAPIKeyActive, GroupID: &groupID, Group: group,
		User: &User{ID: 2, Status: StatusActive, Balance: 50},
	}

	accClaude := &Account{
		ID: 501, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 3, Priority: 1,
		AccountGroups: []AccountGroup{{GroupID: groupID, AccountID: 501}},
		Extra: map[string]any{
			"session_window_utilization":   0.20,
			"passive_usage_5h_sampled_at":  now.Add(-5 * time.Minute).Format(time.RFC3339),
			"passive_usage_5h_reset":       now.Add(40 * time.Minute).Unix(),
		},
	}
	accOpenAI := &Account{
		ID: 502, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Concurrency: 5, Priority: 1,
		AccountGroups: []AccountGroup{{GroupID: groupID, AccountID: 502}},
		Extra: map[string]any{
			"codex_5h_used_percent": 15.0,
			"codex_5h_observed_at":  now.Add(-5 * time.Minute).Format(time.RFC3339),
			"codex_5h_reset_at":     now.Add(4 * time.Hour).Format(time.RFC3339),
		},
	}
	accGemini := &Account{
		ID: 503, Platform: PlatformGemini, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 2, Priority: 1,
		AccountGroups: []AccountGroup{{GroupID: groupID, AccountID: 503}},
	}

	repo := &stubModelQuotaAccountRepo{
		catalog: ModelQuotaCatalogInventory{
			Accounts: []Account{*accClaude, *accOpenAI, *accGemini},
			Routes: []CompositeModelRoute{
				{ID: 1, GroupID: groupID, PublicModel: "claude-opus", MatchType: CompositeRouteMatchExact, TargetPlatform: PlatformAnthropic, UpstreamModel: "claude-opus-4-6", Endpoint: CompositeRouteEndpointAny, Enabled: true},
				{ID: 2, GroupID: groupID, PublicModel: "claude-sonnet", MatchType: CompositeRouteMatchExact, TargetPlatform: PlatformAnthropic, UpstreamModel: "claude-sonnet-4-6", Endpoint: CompositeRouteEndpointAny, Enabled: true},
				{ID: 3, GroupID: groupID, PublicModel: "gpt-5.4", MatchType: CompositeRouteMatchExact, TargetPlatform: PlatformOpenAI, UpstreamModel: "gpt-5.4", Endpoint: CompositeRouteEndpointAny, Enabled: true},
				{ID: 4, GroupID: groupID, PublicModel: "gemini-2.5-pro", MatchType: CompositeRouteMatchExact, TargetPlatform: PlatformGemini, UpstreamModel: "gemini-2.5-pro", Endpoint: CompositeRouteEndpointAny, Enabled: true},
			},
		},
		targets: ModelQuotaTargetInventory{
			Groups: map[int64]Group{groupID: *group},
			Accounts: []ModelQuotaAccountLink{
				{ID: accClaude.ID, Groups: []int64{groupID}},
				{ID: accOpenAI.ID, Groups: []int64{groupID}},
				{ID: accGemini.ID, Groups: []int64{groupID}},
			},
			Complete: true,
		},
		accounts: map[int64]*Account{
			accClaude.ID: accClaude,
			accOpenAI.ID: accOpenAI,
			accGemini.ID: accGemini,
		},
	}

	concCache := &stubModelQuotaConcurrencyCache{
		loads: map[int64]*AccountLoadInfo{
			accClaude.ID: {AccountID: accClaude.ID, CurrentConcurrency: 1, LoadRate: 33},
			accOpenAI.ID: {AccountID: accOpenAI.ID, CurrentConcurrency: 2, LoadRate: 40},
			accGemini.ID: {AccountID: accGemini.ID, CurrentConcurrency: 0, LoadRate: 0},
		},
	}
	gw := &GatewayService{
		accountRepo:         repo,
		concurrencyService:  NewConcurrencyService(concCache),
		billingCacheService: &BillingCacheService{cfg: &config.Config{}, cache: &modelQuotaTestReadCache{balance: 50}},
	}

	resp, err := gw.GetModelsWithQuota(context.Background(), key, nil, ModelQuotaEndpointAll)
	require.NoError(t, err)
	require.Equal(t, 1, resp.Quota.SchemaVersion)
	require.Equal(t, 2, resp.Quota.SchemaRevision)
	require.Equal(t, ModelQuotaEndpointAll, resp.Quota.Endpoint)
	require.Equal(t, RoutingStrategySmartWithinPriority, resp.Quota.RoutingStrategy)
	require.NotContains(t, resp.Quota.KeyAdmission.Unevaluated, "concurrency")
	require.Equal(t, 1, concCache.calls, "concurrency load should be fetched once in a single batch")

	// 3 distinct shared pools: Anthropic (2 models), OpenAI (1 model), Gemini (1 model).
	require.Len(t, resp.Quota.Pools, 3)

	byModel := make(map[string]ModelQuotaModel, len(resp.Data))
	for _, row := range resp.Data {
		var id string
		require.NoError(t, json.Unmarshal(row["id"], &id))
		var q ModelQuotaModel
		require.NoError(t, json.Unmarshal(row[modelQuotaOutputField], &q))
		byModel[id] = q
	}

	require.Equal(t, byModel["claude-opus"].SharedPoolID, byModel["claude-sonnet"].SharedPoolID, "models sharing the same Anthropic account must share pool_id")
	require.NotEqual(t, byModel["claude-opus"].SharedPoolID, byModel["gpt-5.4"].SharedPoolID)
	require.NotEqual(t, byModel["gpt-5.4"].SharedPoolID, byModel["gemini-2.5-pro"].SharedPoolID)
	require.Contains(t, byModel["gemini-2.5-pro"].SupportedEndpoints, CompositeRouteEndpointGemini)
	require.Contains(t, byModel["gemini-2.5-pro"].Endpoints, CompositeRouteEndpointGemini)
	require.Contains(t, byModel["claude-opus"].Endpoints, CompositeRouteEndpointMessages)
	require.Equal(t, 1, byModel["claude-opus"].Concurrency.InUse)
	require.Equal(t, 2, byModel["claude-opus"].Concurrency.Available)
	require.Equal(t, modelQuotaRecommendPreferDrain, byModel["claude-opus"].DispatchHint.Recommendation)

	// Verify no internal account IDs leak into the serialized response.
	raw, err := json.Marshal(resp)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "501")
	require.NotContains(t, string(raw), "502")
	require.NotContains(t, string(raw), "503")
}
