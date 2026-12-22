package service

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

type stubAntigravityQuotaReader struct {
	data map[int64]*UsageInfo
}

func (s stubAntigravityQuotaReader) PeekCachedAntigravityUsage(accountID int64) *UsageInfo {
	if s.data == nil {
		return nil
	}
	return s.data[accountID]
}

func TestSmartRouting_PrefersSoonestExpiringWithQuota(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	reset30m := now.Add(30 * time.Minute)
	reset4h30m := now.Add(4*time.Hour + 30*time.Minute)
	reset3d := now.Add(72 * time.Hour)

	accExpiring := &Account{
		ID: 1, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Priority: 10,
		SessionWindowEnd: &reset30m,
		Extra: map[string]any{
			"session_window_utilization":   0.60, // 40% remaining, resets in 30m
			"passive_usage_7d_utilization": 0.30, // 70% remaining, resets in 3d
			"passive_usage_7d_reset":       reset3d.Unix(),
		},
	}
	accFresh := &Account{
		ID: 2, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Priority: 10,
		SessionWindowEnd: &reset4h30m,
		Extra: map[string]any{
			"session_window_utilization":   0.10, // 90% remaining, resets in 4h30m
			"passive_usage_7d_utilization": 0.10,
			"passive_usage_7d_reset":       reset3d.Unix(),
		},
	}

	cfg := DefaultSmartRoutingConfig()
	cfg.DefaultMode = RoutingStrategySmartWithinPriority
	ordered := OrderAccountWithLoadBySmartRouting(
		[]accountWithLoad{
			{account: accFresh, loadInfo: &AccountLoadInfo{AccountID: 2, LoadRate: 0}},
			{account: accExpiring, loadInfo: &AccountLoadInfo{AccountID: 1, LoadRate: 0}},
		},
		"claude-sonnet-4-5",
		RoutingStrategySmartWithinPriority,
		cfg, nil, false, now,
	)

	require.Len(t, ordered, 2)
	require.Equal(t, int64(1), ordered[0].account.ID, "account with 40% quota expiring in 30m must beat account with 4h30m left")
}

func TestSmartRouting_SameResetPrefersHigherBurnableQuotaAndBeatsDistantReset(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	reset30m := now.Add(30 * time.Minute)
	reset4h45m := now.Add(4*time.Hour + 45*time.Minute)
	reset3d := now.Add(72 * time.Hour)

	acc40in30m := &Account{
		ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Priority: 10,
		Extra: map[string]any{
			"codex_5h_used_percent": 60.0,
			"codex_5h_reset_at":     reset30m.Format(time.RFC3339),
			"codex_7d_used_percent": 20.0,
			"codex_7d_reset_at":     reset3d.Format(time.RFC3339),
		},
	}
	acc8in30m := &Account{
		ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Priority: 10,
		Extra: map[string]any{
			"codex_5h_used_percent": 92.0, // only 8% left, resets in 30m
			"codex_5h_reset_at":     reset30m.Format(time.RFC3339),
			"codex_7d_used_percent": 20.0,
			"codex_7d_reset_at":     reset3d.Format(time.RFC3339),
		},
	}
	acc95in4h45m := &Account{
		ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Priority: 10,
		Extra: map[string]any{
			"codex_5h_used_percent": 5.0,
			"codex_5h_reset_at":     reset4h45m.Format(time.RFC3339),
			"codex_7d_used_percent": 10.0,
			"codex_7d_reset_at":     reset3d.Format(time.RFC3339),
		},
	}

	cfg := DefaultSmartRoutingConfig()
	scores := EvaluateSmartRoutingCandidates([]*Account{acc40in30m, acc8in30m, acc95in4h45m}, nil, "gpt-5.3-codex", RoutingStrategySmartWithinPriority, cfg, nil, now)
	require.Greater(t, scores[1].Score, scores[2].Score, "40% expiring in 30m should beat 8% expiring in 30m")
	require.Greater(t, scores[2].Score, scores[3].Score, "8% expiring in 30m should still finish before 95% expiring in 4h45m")
}

func TestSmartRouting_SevenDayBottleneckDampensFiveHourUrgency(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	reset30m := now.Add(30 * time.Minute)
	reset45m := now.Add(45 * time.Minute)
	reset5d := now.Add(120 * time.Hour)
	reset2d := now.Add(48 * time.Hour)

	accBottlenecked := &Account{
		ID: 1, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Priority: 10,
		SessionWindowEnd: &reset30m,
		Extra: map[string]any{
			"session_window_utilization":   0.20, // 5h has 80% remaining
			"passive_usage_7d_utilization": 0.98, // BUT 7d only has 2% remaining for 5 days!
			"passive_usage_7d_reset":       reset5d.Unix(),
		},
	}
	accHealthyExpiring := &Account{
		ID: 2, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Priority: 10,
		SessionWindowEnd: &reset45m,
		Extra: map[string]any{
			"session_window_utilization":   0.60, // 5h has 40% remaining
			"passive_usage_7d_utilization": 0.40, // 7d has 60% remaining
			"passive_usage_7d_reset":       reset2d.Unix(),
		},
	}

	cfg := DefaultSmartRoutingConfig()
	scores := EvaluateSmartRoutingCandidates([]*Account{accBottlenecked, accHealthyExpiring}, nil, "claude-sonnet-4-5", RoutingStrategySmartWithinPriority, cfg, nil, now)
	require.InDelta(t, 2.0, scores[1].EffectiveRemainingPct, 0.2)
	require.Greater(t, scores[2].Score, scores[1].Score, "healthy expiring account must beat 7d-bottlenecked account")
}

func TestSmartRouting_ColdShortWindowDeferralAndSevenDayWakeup(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	reset3h := now.Add(3 * time.Hour)
	reset6h := now.Add(6 * time.Hour)
	reset6d := now.Add(144 * time.Hour)

	accActive5h := &Account{
		ID: 1, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Priority: 10,
		SessionWindowEnd: &reset3h,
		Extra: map[string]any{
			"session_window_utilization":   0.40,
			"passive_usage_7d_utilization": 0.30,
			"passive_usage_7d_reset":       reset6d.Unix(),
		},
	}
	accColdSafe := &Account{
		ID: 2, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Priority: 10,
		SessionWindowEnd: nil, // 5h cold/unopened
		Extra: map[string]any{
			"passive_usage_7d_utilization": 0.10,
			"passive_usage_7d_reset":       reset6d.Unix(), // 7d resets in 6 days (no emergency)
		},
	}
	accCold7dExpiring := &Account{
		ID: 3, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Priority: 10,
		SessionWindowEnd: nil, // 5h cold/unopened
		Extra: map[string]any{
			"passive_usage_7d_utilization": 0.60, // 40% weekly quota remaining
			"passive_usage_7d_reset":       reset6h.Unix(), // expires in 6 hours!
		},
	}

	cfg := DefaultSmartRoutingConfig()
	scores := EvaluateSmartRoutingCandidates([]*Account{accActive5h, accColdSafe, accCold7dExpiring}, nil, "claude-sonnet-4-5", RoutingStrategySmartWithinPriority, cfg, nil, now)

	require.True(t, scores[2].IsColdDeferred, "cold account with distant 7d reset must be deferred")
	require.False(t, scores[3].IsColdDeferred, "cold account with imminent 7d reset must wake up")
	require.Equal(t, "long_window_wake", scores[3].ReasonCode)
	require.Greater(t, scores[3].Score, scores[1].Score, "7d expiring in 6h must wake cold account ahead of normal 3h active account")
	require.Greater(t, scores[1].Score, scores[2].Score, "active 5h account must drain before cold deferred account")
}

func TestSmartRouting_ModelSpecificQuotaAntigravityAndAnthropicFable(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	reset20m := now.Add(20 * time.Minute)
	reset4h := now.Add(4 * time.Hour)

	agAcc1 := &Account{ID: 10, Platform: PlatformAntigravity, Type: AccountTypeOAuth, Priority: 10}
	agAcc2 := &Account{ID: 11, Platform: PlatformAntigravity, Type: AccountTypeOAuth, Priority: 10}
	agReader := stubAntigravityQuotaReader{
		data: map[int64]*UsageInfo{
			10: {
				AntigravityQuota: map[string]*AntigravityModelQuota{
					"claude-sonnet-4-5": {Utilization: 75, ResetTime: reset20m.Format(time.RFC3339)},
					"gemini-2.5-pro":    {Utilization: 10, ResetTime: reset4h.Format(time.RFC3339)},
				},
			},
			11: {
				AntigravityQuota: map[string]*AntigravityModelQuota{
					"claude-sonnet-4-5": {Utilization: 20, ResetTime: reset4h.Format(time.RFC3339)},
					"gemini-2.5-pro":    {Utilization: 70, ResetTime: reset20m.Format(time.RFC3339)},
				},
			},
		},
	}

	cfg := DefaultSmartRoutingConfig()
	sonnetScores := EvaluateSmartRoutingCandidates([]*Account{agAcc1, agAcc2}, nil, "claude-sonnet-4-5", RoutingStrategySmartWithinPriority, cfg, agReader, now)
	require.Greater(t, sonnetScores[10].Score, sonnetScores[11].Score, "claude-sonnet request should prefer agAcc1 whose claude-sonnet quota resets in 20m")
	require.Equal(t, "model_expiring", sonnetScores[10].ReasonCode)

	geminiScores := EvaluateSmartRoutingCandidates([]*Account{agAcc1, agAcc2}, nil, "gemini-2.5-pro", RoutingStrategySmartWithinPriority, cfg, agReader, now)
	require.Greater(t, geminiScores[11].Score, geminiScores[10].Score, "gemini-pro request should prefer agAcc2 whose gemini-pro quota resets in 20m")

	// Anthropic 7d_oi only applies to Fable models, not Sonnet.
	reset3h := now.Add(3 * time.Hour)
	reset5d := now.Add(120 * time.Hour)
	fableAcc := &Account{
		ID: 20, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Priority: 10,
		SessionWindowEnd: &reset4h,
		Extra: map[string]any{
			"session_window_utilization":      0.20,
			"passive_usage_7d_utilization":    0.20,
			"passive_usage_7d_reset":          reset5d.Unix(),
			"passive_usage_7d_oi_utilization": 0.65, // 35% left, resets in 3h
			"passive_usage_7d_oi_reset":       reset3h.Unix(),
		},
	}
	normalAcc := &Account{
		ID: 21, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Priority: 10,
		SessionWindowEnd: &reset4h,
		Extra: map[string]any{
			"session_window_utilization":   0.20,
			"passive_usage_7d_utilization": 0.20,
			"passive_usage_7d_reset":       reset5d.Unix(),
		},
	}
	fableScores := EvaluateSmartRoutingCandidates([]*Account{fableAcc, normalAcc}, nil, "claude-fable-5-5-fable", RoutingStrategySmartWithinPriority, cfg, nil, now)
	require.Greater(t, fableScores[20].Score, fableScores[21].Score, "Fable request must factor in expiring 7d_oi quota")
	require.Equal(t, "7d_oi", fableScores[20].WinningWindow)

	nonFableScores := EvaluateSmartRoutingCandidates([]*Account{fableAcc, normalAcc}, nil, "claude-sonnet-4-5", RoutingStrategySmartWithinPriority, cfg, nil, now)
	require.InDelta(t, nonFableScores[20].Score, nonFableScores[21].Score, 0.001, "non-Fable request must ignore 7d_oi window")
}

func TestSmartRouting_PeriodicAccountsBeatPayAsYouGoAndModesRespectPriority(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	reset20m := now.Add(20 * time.Minute)
	reset4h := now.Add(4 * time.Hour)

	highPrioNotUrgent := &Account{
		ID: 1, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Priority: 10,
		Extra: map[string]any{
			"codex_5h_used_percent": 10.0,
			"codex_5h_reset_at":     reset4h.Format(time.RFC3339),
		},
	}
	lowPrioExpiring := &Account{
		ID: 2, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Priority: 50,
		Extra: map[string]any{
			"codex_5h_used_percent": 55.0,
			"codex_5h_reset_at":     reset20m.Format(time.RFC3339),
		},
	}
	paygSamePrio := &Account{
		ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Priority: 10,
	}

	cfg := DefaultSmartRoutingConfig()
	// 1. Within-priority mode keeps Priority=10 ahead of Priority=50, and periodic ahead of PAYG inside Priority=10.
	tiered := OrderAccountWithLoadBySmartRouting(
		[]accountWithLoad{
			{account: lowPrioExpiring, loadInfo: &AccountLoadInfo{AccountID: 2}},
			{account: paygSamePrio, loadInfo: &AccountLoadInfo{AccountID: 3}},
			{account: highPrioNotUrgent, loadInfo: &AccountLoadInfo{AccountID: 1}},
		},
		"gpt-5.3-codex",
		RoutingStrategySmartWithinPriority,
		cfg, nil, false, now,
	)
	require.Equal(t, []int64{1, 3, 2}, []int64{tiered[0].account.ID, tiered[1].account.ID, tiered[2].account.ID})

	// 2. Global mode lets expiring Priority=50 overtake non-urgent Priority=10, while PAYG stays last.
	global := OrderAccountWithLoadBySmartRouting(
		[]accountWithLoad{
			{account: paygSamePrio, loadInfo: &AccountLoadInfo{AccountID: 3}},
			{account: highPrioNotUrgent, loadInfo: &AccountLoadInfo{AccountID: 1}},
			{account: lowPrioExpiring, loadInfo: &AccountLoadInfo{AccountID: 2}},
		},
		"gpt-5.3-codex",
		RoutingStrategySmartGlobal,
		cfg, nil, false, now,
	)
	require.Equal(t, int64(2), global[0].account.ID, "smart_global must let expiring lower-priority subscription account overtake distant higher-priority account")
	require.Equal(t, int64(3), global[2].account.ID, "PAYG API key without reset cycle must stay behind periodic subscription accounts")
}

func TestSmartRouting_CNProvidersOllamaAndExpiredWindowIgnored(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	reset15m := now.Add(15 * time.Minute)
	expired := now.Add(-10 * time.Minute)

	kimiExpiring := &Account{
		ID: 1, Platform: PlatformKimi, Type: AccountTypeAPIKey, Priority: 10,
		Extra: map[string]any{
			"kimi_5h_used_percent": 50.0,
			"kimi_5h_reset_at":     reset15m.Format(time.RFC3339),
		},
	}
	kimiExpired := &Account{
		ID: 2, Platform: PlatformKimi, Type: AccountTypeAPIKey, Priority: 10,
		Extra: map[string]any{
			"kimi_5h_used_percent": 90.0,
			"kimi_5h_reset_at":     expired.Format(time.RFC3339), // already reset -> cold!
		},
	}

	cfg := DefaultSmartRoutingConfig()
	scores := EvaluateSmartRoutingCandidates([]*Account{kimiExpiring, kimiExpired}, nil, "kimi-k2", RoutingStrategySmartWithinPriority, cfg, nil, now)
	require.Greater(t, scores[1].Score, scores[2].Score)
	require.True(t, scores[2].IsColdDeferred, "expired reset window should be treated as reset/cold, not urgent")
}

func TestSmartRouting_LoadBalancingBreaksCloseUrgency(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	reset1h := now.Add(1 * time.Hour)

	accBusy := &Account{
		ID: 1, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Priority: 10,
		SessionWindowEnd: &reset1h,
		Extra:            map[string]any{"session_window_utilization": 0.50},
	}
	accIdle := &Account{
		ID: 2, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Priority: 10,
		SessionWindowEnd: &reset1h,
		Extra:            map[string]any{"session_window_utilization": 0.50},
	}

	cfg := DefaultSmartRoutingConfig()
	ordered := OrderAccountWithLoadBySmartRouting(
		[]accountWithLoad{
			{account: accBusy, loadInfo: &AccountLoadInfo{AccountID: 1, LoadRate: 90}},
			{account: accIdle, loadInfo: &AccountLoadInfo{AccountID: 2, LoadRate: 0}},
		},
		"claude-sonnet-4-5",
		RoutingStrategySmartWithinPriority,
		cfg, nil, false, now,
	)
	require.Equal(t, int64(2), ordered[0].account.ID, "idle account must beat 90%-loaded account with identical quota/reset")
}

func TestSmartRouting_OpenAISelectBestAccountRespectsGroupOverride(t *testing.T) {
	now := time.Now().UTC()
	oldUsed := now.Add(-2 * time.Hour)
	recentUsed := now.Add(-2 * time.Minute)
	resetSoon := now.Add(20 * time.Minute)
	resetLater := now.Add(4*time.Hour + 30*time.Minute)

	gid := int64(77)
	smartGroup := &Group{
		ID:              gid,
		Name:            "openai-smart",
		Platform:        PlatformOpenAI,
		Status:          StatusActive,
		RoutingStrategy: RoutingStrategySmartWithinPriority,
	}
	classicGroup := &Group{
		ID:              gid,
		Name:            "openai-classic",
		Platform:        PlatformOpenAI,
		Status:          StatusActive,
		RoutingStrategy: RoutingStrategyPriority,
	}

	// Account 1 was used recently (loses LRU) but its 5h window resets in 20m with 50% left.
	// Account 2 was used 2h ago (wins classic LRU) and its 5h window resets in 4h30m.
	accounts := []Account{
		{
			ID: 1, Name: "soon-reset", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Status: StatusActive, Schedulable: true, Concurrency: 5, Priority: 10,
			LastUsedAt:       &recentUsed,
			SessionWindowEnd: &resetSoon,
			Extra: map[string]any{
				"codex_5h_used_percent": 50.0,
				"codex_5h_reset_at":     resetSoon.Format(time.RFC3339),
				"codex_usage_updated_at": now.Format(time.RFC3339),
			},
		},
		{
			ID: 2, Name: "later-reset-lru", Platform: PlatformOpenAI, Type: AccountTypeOAuth,
			Status: StatusActive, Schedulable: true, Concurrency: 5, Priority: 10,
			LastUsedAt:       &oldUsed,
			SessionWindowEnd: &resetLater,
			Extra: map[string]any{
				"codex_5h_used_percent": 50.0,
				"codex_5h_reset_at":     resetLater.Format(time.RFC3339),
				"codex_usage_updated_at": now.Format(time.RFC3339),
			},
		},
	}

	svc := &OpenAIGatewayService{}

	smartCtx := context.WithValue(context.Background(), ctxkey.Group, smartGroup)
	pickedSmart, _, _ := svc.selectBestAccount(smartCtx, &gid, PlatformOpenAI, accounts, "gpt-5.3-codex", nil, false, "", false)
	require.NotNil(t, pickedSmart)
	require.Equal(t, int64(1), pickedSmart.ID, "smart_within_priority must pick soon-expiring account over LRU winner")

	classicCtx := context.WithValue(context.Background(), ctxkey.Group, classicGroup)
	pickedClassic, _, _ := svc.selectBestAccount(classicCtx, &gid, PlatformOpenAI, accounts, "gpt-5.3-codex", nil, false, "", false)
	require.NotNil(t, pickedClassic)
	require.Equal(t, int64(2), pickedClassic.ID, "classic priority must preserve LRU ordering")
}

func TestSmartRouting_GeminiSelectBestAccountRespectsGroupOverride(t *testing.T) {
	now := time.Now().UTC()
	oldUsed := now.Add(-3 * time.Hour)
	recentUsed := now.Add(-1 * time.Minute)
	resetSoon := now.Add(25 * time.Minute)
	resetLater := now.Add(4 * time.Hour)

	gid := int64(88)
	smartGroup := &Group{
		ID:              gid,
		Name:            "gemini-smart",
		Platform:        PlatformGemini,
		Status:          StatusActive,
		RoutingStrategy: RoutingStrategySmartWithinPriority,
	}

	accounts := []Account{
		{
			ID: 10, Name: "ag-soon", Platform: PlatformAntigravity, Type: AccountTypeOAuth,
			Status: StatusActive, Schedulable: true, Concurrency: 5, Priority: 5,
			LastUsedAt: &recentUsed,
			Extra:      map[string]any{"mixed_scheduling": true},
		},
		{
			ID: 11, Name: "ag-later-lru", Platform: PlatformAntigravity, Type: AccountTypeOAuth,
			Status: StatusActive, Schedulable: true, Concurrency: 5, Priority: 5,
			LastUsedAt: &oldUsed,
			Extra:      map[string]any{"mixed_scheduling": true},
		},
	}

	agReader := stubAntigravityQuotaReader{
		data: map[int64]*UsageInfo{
			10: {AntigravityQuota: map[string]*AntigravityModelQuota{
				"gemini-2.5-pro": {Utilization: 45, ResetTime: resetSoon.Format(time.RFC3339)},
			}},
			11: {AntigravityQuota: map[string]*AntigravityModelQuota{
				"gemini-2.5-pro": {Utilization: 45, ResetTime: resetLater.Format(time.RFC3339)},
			}},
		},
	}
	svc := &GeminiMessagesCompatService{}
	svc.SetSmartRoutingDeps(nil, agReader)

	smartCtx := context.WithValue(context.Background(), ctxkey.Group, smartGroup)
	picked := svc.selectBestGeminiAccountForGroup(smartCtx, &gid, accounts, "gemini-2.5-pro", nil, PlatformGemini, true)
	require.NotNil(t, picked)
	require.Equal(t, int64(10), picked.ID, "Gemini mixed scheduler must pick Antigravity account whose model quota resets soonest")
}
