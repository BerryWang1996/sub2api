package service

import (
	"context"
	"fmt"
	"math"
	mathrand "math/rand"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
)

const (
	// RoutingStrategyInherit inherits the global smart routing default mode (group-only).
	RoutingStrategyInherit = "inherit"
	// RoutingStrategyPriority preserves classic strict Priority -> LoadRate -> LRU routing.
	RoutingStrategyPriority = "priority"
	// RoutingStrategySmartWithinPriority keeps strict Priority tiers and applies smart
	// quota-exhaustion / burn-before-reset scoring within each priority tier.
	RoutingStrategySmartWithinPriority = "smart_within_priority"
	// RoutingStrategySmartGlobal scores all eligible candidates in one pool, blending
	// Priority as a configurable weight alongside quota urgency, reset imminence, and load.
	RoutingStrategySmartGlobal = "smart_global"

	defaultSmartRoutingGlobalPriorityWeight = 0.35
	defaultSmartRoutingLoadWeight           = 0.25
	maxSmartRoutingGlobalPriorityWeight     = 5.0
	maxSmartRoutingLoadWeight               = 2.0

	smartRoutingPeriodicTierBonus      = 0.40
	smartRoutingColdWindowPenalty      = 0.25
	smartRoutingColdWakeUrgencyFloor   = 0.55
	smartRoutingUnobservedPeriodicBase = 0.25
	smartRoutingPaygHeadroomWeight     = 0.15
	smartRoutingModelScopeBonus        = 0.10
	smartRoutingSecondarySynergyWeight = 0.08
	smartRoutingHeadroomGuardFloor     = 0.05
	smartRoutingScoreTieBucketScale    = 50.0 // 0.02 score band
	smartRoutingTinyRemainingCutoff    = 0.005
)

// AntigravityCachedQuotaReader reads cached Antigravity per-model quota snapshots
// without triggering upstream network requests on the scheduling hot path.
type AntigravityCachedQuotaReader interface {
	PeekCachedAntigravityUsage(accountID int64) *UsageInfo
}

// SmartRoutingConfig controls global smart routing behavior.
type SmartRoutingConfig struct {
	DefaultMode            string  `json:"default_mode"`
	GlobalPriorityWeight   float64 `json:"global_priority_weight"`
	LoadWeight             float64 `json:"load_weight"`
	ColdWindowDeferral     bool    `json:"cold_window_deferral"`
	PreferPeriodicOverPayg bool    `json:"prefer_periodic_over_payg"`
}

// DefaultSmartRoutingConfig returns backwards-compatible defaults.
// DefaultMode stays "priority" until explicitly enabled in Admin Settings or per-group.
func DefaultSmartRoutingConfig() SmartRoutingConfig {
	return SmartRoutingConfig{
		DefaultMode:            RoutingStrategyPriority,
		GlobalPriorityWeight:   defaultSmartRoutingGlobalPriorityWeight,
		LoadWeight:             defaultSmartRoutingLoadWeight,
		ColdWindowDeferral:     true,
		PreferPeriodicOverPayg: true,
	}
}

// NormalizeSmartRoutingConfig clamps weights and normalizes the default mode.
func NormalizeSmartRoutingConfig(cfg SmartRoutingConfig) SmartRoutingConfig {
	cfg.DefaultMode = NormalizeGlobalSmartRoutingMode(cfg.DefaultMode)
	if math.IsNaN(cfg.GlobalPriorityWeight) || math.IsInf(cfg.GlobalPriorityWeight, 0) || cfg.GlobalPriorityWeight < 0 {
		cfg.GlobalPriorityWeight = defaultSmartRoutingGlobalPriorityWeight
	} else if cfg.GlobalPriorityWeight > maxSmartRoutingGlobalPriorityWeight {
		cfg.GlobalPriorityWeight = maxSmartRoutingGlobalPriorityWeight
	}
	if math.IsNaN(cfg.LoadWeight) || math.IsInf(cfg.LoadWeight, 0) || cfg.LoadWeight < 0 {
		cfg.LoadWeight = defaultSmartRoutingLoadWeight
	} else if cfg.LoadWeight > maxSmartRoutingLoadWeight {
		cfg.LoadWeight = maxSmartRoutingLoadWeight
	}
	return cfg
}

// NormalizeGroupRoutingStrategy maps empty/unknown strings to inherit.
func NormalizeGroupRoutingStrategy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", RoutingStrategyInherit:
		return RoutingStrategyInherit
	case RoutingStrategyPriority:
		return RoutingStrategyPriority
	case RoutingStrategySmartWithinPriority:
		return RoutingStrategySmartWithinPriority
	case RoutingStrategySmartGlobal:
		return RoutingStrategySmartGlobal
	default:
		return RoutingStrategyInherit
	}
}

// ValidateGroupRoutingStrategy validates a group-level routing strategy value.
func ValidateGroupRoutingStrategy(raw string) error {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", RoutingStrategyInherit, RoutingStrategyPriority, RoutingStrategySmartWithinPriority, RoutingStrategySmartGlobal:
		return nil
	default:
		return fmt.Errorf("invalid routing_strategy %q: must be one of inherit, priority, smart_within_priority, smart_global", raw)
	}
}

// NormalizeGlobalSmartRoutingMode maps empty/unknown strings to priority.
func NormalizeGlobalSmartRoutingMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case RoutingStrategySmartWithinPriority:
		return RoutingStrategySmartWithinPriority
	case RoutingStrategySmartGlobal:
		return RoutingStrategySmartGlobal
	default:
		return RoutingStrategyPriority
	}
}

// ValidateGlobalSmartRoutingMode validates the global default smart routing mode.
func ValidateGlobalSmartRoutingMode(raw string) error {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", RoutingStrategyPriority, RoutingStrategySmartWithinPriority, RoutingStrategySmartGlobal:
		return nil
	default:
		return fmt.Errorf("invalid smart_routing_default_mode %q: must be one of priority, smart_within_priority, smart_global", raw)
	}
}

// ResolveEffectiveRoutingStrategy resolves the active routing mode for a group
// (or ungrouped request when group == nil) given the global SmartRoutingConfig.
func ResolveEffectiveRoutingStrategy(group *Group, cfg SmartRoutingConfig) string {
	if group != nil {
		strategy := NormalizeGroupRoutingStrategy(group.RoutingStrategy)
		if strategy != RoutingStrategyInherit {
			return strategy
		}
	}
	return NormalizeGlobalSmartRoutingMode(cfg.DefaultMode)
}

// IsSmartRoutingMode reports whether mode activates smart quota-exhaustion routing.
func IsSmartRoutingMode(mode string) bool {
	return mode == RoutingStrategySmartWithinPriority || mode == RoutingStrategySmartGlobal
}

// SmartQuotaWindow represents one normalized quota/rate-limit window on an account.
type SmartQuotaWindow struct {
	Scope     string        // "model" | "short" | "long" | "total"
	Name      string        // e.g. "5h", "7d", "7d_oi", "model", "daily", "weekly", "monthly", "total"
	Remaining float64       // [0, 1] remaining fraction
	ResetsAt  *time.Time    // nil if no active future reset (cold/unopened or non-resetting)
	Duration  time.Duration // nominal period duration for scale-invariant urgency
	Periodic  bool          // true for resetting subscription/plan windows; false for lifetime total cap
}

// SmartRoutingAccountScore captures the computed smart routing score and diagnostic breakdown.
type SmartRoutingAccountScore struct {
	AccountID             int64   `json:"account_id"`
	Mode                  string  `json:"mode"`
	Score                 float64 `json:"score"`
	Urgency               float64 `json:"urgency"`
	EffectiveRemainingPct float64 `json:"effective_remaining_pct"` // -1 if unobserved
	HasObservedQuota      bool    `json:"has_observed_quota"`
	IsPeriodic            bool    `json:"is_periodic"`
	IsColdDeferred        bool    `json:"is_cold_deferred"`
	WinningWindow         string  `json:"winning_window,omitempty"`
	WinningRemainingPct   float64 `json:"winning_remaining_pct,omitempty"`
	WinningResetInSeconds int64   `json:"winning_reset_in_seconds"` // -1 if none
	ReasonCode            string  `json:"reason_code"`
	ReasonSummary         string  `json:"reason_summary"`
}

func resolveGroupFromContextOrRepo(ctx context.Context, groupID *int64, repo GroupRepository) *Group {
	if ctx != nil {
		if g, ok := ctx.Value(ctxkey.Group).(*Group); ok && g != nil {
			if groupID == nil || g.ID == *groupID {
				return g
			}
		}
	}
	if groupID != nil && *groupID > 0 && repo != nil {
		if g, err := repo.GetByIDLite(ctx, *groupID); err == nil && g != nil {
			return g
		}
	}
	return nil
}

// EvaluateSmartRoutingCandidates computes smart routing scores for a candidate pool.
// It is pure, deterministic, and performs zero upstream network calls.
func EvaluateSmartRoutingCandidates(
	accounts []*Account,
	loadMap map[int64]*AccountLoadInfo,
	requestedModel string,
	mode string,
	cfg SmartRoutingConfig,
	agReader AntigravityCachedQuotaReader,
	now time.Time,
) map[int64]SmartRoutingAccountScore {
	cfg = NormalizeSmartRoutingConfig(cfg)
	if now.IsZero() {
		now = time.Now()
	}
	result := make(map[int64]SmartRoutingAccountScore, len(accounts))
	if len(accounts) == 0 {
		return result
	}

	minPriority, maxPriority := accounts[0].Priority, accounts[0].Priority
	for _, acc := range accounts[1:] {
		if acc == nil {
			continue
		}
		if acc.Priority < minPriority {
			minPriority = acc.Priority
		}
		if acc.Priority > maxPriority {
			maxPriority = acc.Priority
		}
	}

	for _, acc := range accounts {
		if acc == nil {
			continue
		}
		var loadInfo *AccountLoadInfo
		if loadMap != nil {
			loadInfo = loadMap[acc.ID]
		}
		var agUsage *UsageInfo
		if acc.Platform == PlatformAntigravity && agReader != nil {
			agUsage = agReader.PeekCachedAntigravityUsage(acc.ID)
		}
		result[acc.ID] = evaluateSingleSmartRoutingAccount(
			acc,
			loadInfo,
			requestedModel,
			mode,
			cfg,
			agUsage,
			minPriority,
			maxPriority,
			now,
		)
	}
	return result
}

func evaluateSingleSmartRoutingAccount(
	acc *Account,
	loadInfo *AccountLoadInfo,
	requestedModel string,
	mode string,
	cfg SmartRoutingConfig,
	agUsage *UsageInfo,
	minPriority int,
	maxPriority int,
	now time.Time,
) SmartRoutingAccountScore {
	windows, hasShortWindowCapability, inherentPeriodic := extractSmartRoutingWindows(acc, requestedModel, agUsage, now)

	isPeriodic := inherentPeriodic
	hasObservedQuota := false
	effectiveRemaining := 1.0
	hasActiveShortWindow := false
	hasObservedTotalCap := false

	for _, w := range windows {
		if w.Periodic {
			isPeriodic = true
		} else if w.Scope == "total" {
			hasObservedTotalCap = true
		}
		if w.Scope == "short" && w.ResetsAt != nil && w.ResetsAt.After(now) {
			hasActiveShortWindow = true
		}
		// Only active (unexpired) windows constrain current effective remaining.
		if w.ResetsAt == nil || w.ResetsAt.After(now) {
			hasObservedQuota = true
			if w.Remaining < effectiveRemaining {
				effectiveRemaining = w.Remaining
			}
		}
	}
	effectiveRemaining = clamp01(effectiveRemaining)

	// Evaluate urgency across all active resetting windows.
	bestUrgency := 0.0
	secondUrgency := 0.0
	bestLongOrModelUrgency := 0.0
	var winningWindow *SmartQuotaWindow

	for i := range windows {
		w := &windows[i]
		if !w.Periodic || w.ResetsAt == nil || !w.ResetsAt.After(now) {
			continue
		}
		u := computeSmartWindowUrgency(*w, effectiveRemaining, now)
		if (w.Scope == "long" || w.Scope == "model") && u > bestLongOrModelUrgency {
			bestLongOrModelUrgency = u
		}
		if u > bestUrgency {
			secondUrgency = bestUrgency
			bestUrgency = u
			winningWindow = w
		} else if u > secondUrgency {
			secondUrgency = u
		}
	}

	urgency := bestUrgency
	if secondUrgency > 0 {
		urgency += smartRoutingSecondarySynergyWeight * secondUrgency
	}

	isColdDeferred := false
	reasonCode := "active_drain"
	reasonSummary := ""

	switch {
	case winningWindow != nil:
		resetIn := winningWindow.ResetsAt.Sub(now)
		remPct := math.Round(winningWindow.Remaining * 100)
		effPct := math.Round(effectiveRemaining * 100)
		switch {
		case winningWindow.Scope == "model":
			reasonCode = "model_expiring"
			reasonSummary = formatSmartWindowReason(winningWindow.Name, remPct, effPct, resetIn, false)
		case !hasActiveShortWindow && hasShortWindowCapability && winningWindow.Scope == "long" && bestLongOrModelUrgency >= smartRoutingColdWakeUrgencyFloor:
			// 5h cold account woken up early because 7d/weekly/monthly quota is expiring soon.
			reasonCode = "long_window_wake"
			reasonSummary = formatSmartWindowReason(winningWindow.Name, remPct, effPct, resetIn, true)
		case resetIn <= winningWindow.Duration/3 || urgency >= 0.70:
			reasonCode = "expiring_soon"
			reasonSummary = formatSmartWindowReason(winningWindow.Name, remPct, effPct, resetIn, false)
		default:
			reasonCode = "active_drain"
			reasonSummary = formatSmartWindowReason(winningWindow.Name, remPct, effPct, resetIn, false)
		}
		// Even if an account has a distant 7d reset, if its 5h short window is still cold
		// and there is NO long/model emergency, defer opening the fresh 5h window.
		if cfg.ColdWindowDeferral && hasShortWindowCapability && !hasActiveShortWindow && bestLongOrModelUrgency < smartRoutingColdWakeUrgencyFloor {
			isColdDeferred = true
			reasonCode = "cold_deferred"
			reasonSummary = fmt.Sprintf("5h未开窗延后 (%s剩%.0f%%/%s后刷新)", winningWindow.Name, remPct, formatSmartResetDuration(resetIn))
		}
	case isPeriodic:
		if hasShortWindowCapability && !hasActiveShortWindow && cfg.ColdWindowDeferral {
			isColdDeferred = true
			urgency = smartRoutingUnobservedPeriodicBase
			reasonCode = "cold_deferred"
			if hasObservedQuota {
				reasonSummary = fmt.Sprintf("5h未开窗延后 (余量%.0f%%)", math.Round(effectiveRemaining*100))
			} else {
				reasonSummary = "5h未开窗延后"
			}
		} else {
			urgency = smartRoutingUnobservedPeriodicBase
			reasonCode = "unobserved_periodic"
			reasonSummary = "暂无额度观测"
		}
	default:
		// Non-periodic pay-as-you-go API key (optionally with a fixed total USD cap).
		urgency = smartRoutingPaygHeadroomWeight * effectiveRemaining
		reasonCode = "payg_fallback"
		if hasObservedTotalCap {
			reasonSummary = fmt.Sprintf("按量无周期 (总额剩%.0f%%)", math.Round(effectiveRemaining*100))
		} else {
			reasonSummary = "按量无刷新周期"
		}
	}

	score := urgency
	if cfg.PreferPeriodicOverPayg && isPeriodic {
		score += smartRoutingPeriodicTierBonus
	}
	if isColdDeferred {
		score -= smartRoutingColdWindowPenalty
	}

	loadRate := 0
	if loadInfo != nil {
		loadRate = loadInfo.LoadRate
	}
	loadFactor := 1.0 - clamp01(float64(loadRate)/100.0)
	score += cfg.LoadWeight * loadFactor

	if mode == RoutingStrategySmartGlobal {
		priorityFactor := 1.0
		if maxPriority > minPriority {
			priorityFactor = 1.0 - clamp01(float64(acc.Priority-minPriority)/float64(maxPriority-minPriority))
		}
		score += cfg.GlobalPriorityWeight * priorityFactor
	}

	effOut := -1.0
	if hasObservedQuota {
		effOut = math.Round(effectiveRemaining*1000) / 10
	}
	winName := ""
	winRemPct := 0.0
	winResetSec := int64(-1)
	if winningWindow != nil {
		winName = winningWindow.Name
		winRemPct = math.Round(winningWindow.Remaining*1000) / 10
		if winningWindow.ResetsAt != nil && winningWindow.ResetsAt.After(now) {
			winResetSec = int64(winningWindow.ResetsAt.Sub(now).Seconds())
		}
	}

	return SmartRoutingAccountScore{
		AccountID:             acc.ID,
		Mode:                  mode,
		Score:                 math.Round(score*1000) / 1000,
		Urgency:               math.Round(urgency*1000) / 1000,
		EffectiveRemainingPct: effOut,
		HasObservedQuota:      hasObservedQuota,
		IsPeriodic:            isPeriodic,
		IsColdDeferred:        isColdDeferred,
		WinningWindow:         winName,
		WinningRemainingPct:   winRemPct,
		WinningResetInSeconds: winResetSec,
		ReasonCode:            reasonCode,
		ReasonSummary:         reasonSummary,
	}
}

func computeSmartWindowUrgency(w SmartQuotaWindow, effectiveRemaining float64, now time.Time) float64 {
	if w.ResetsAt == nil || !w.ResetsAt.After(now) {
		return 0
	}
	burnable := math.Min(clamp01(w.Remaining), clamp01(effectiveRemaining))
	if burnable <= smartRoutingTinyRemainingCutoff {
		return 0
	}

	remainingTime := w.ResetsAt.Sub(now)
	duration := w.Duration
	if duration <= 0 {
		duration = 5 * time.Hour
	}

	// Half-life controls imminence decay: shorter remaining time -> closer to 1.0.
	halfLife := 90 * time.Minute
	switch w.Scope {
	case "model":
		if duration > 24*time.Hour {
			halfLife = 24 * time.Hour
		} else {
			halfLife = 2 * time.Hour
		}
	case "long":
		if duration >= 20*24*time.Hour {
			halfLife = 72 * time.Hour
		} else {
			halfLife = 24 * time.Hour
		}
	default:
		if duration >= 20*time.Hour {
			halfLife = 6 * time.Hour
		}
	}

	imminence := 1.0 / (1.0 + remainingTime.Seconds()/halfLife.Seconds())

	// Required burn ratio: remaining burnable fraction divided by remaining window time fraction.
	timeFrac := clamp01(remainingTime.Seconds() / duration.Seconds())
	if timeFrac < 0.02 {
		timeFrac = 0.02
	}
	burnRatio := burnable / timeFrac
	pressure := 1.0 - math.Exp(-1.5*burnRatio)

	urgency := 0.55*imminence + 0.45*pressure

	// Bottleneck headroom guard: when effective remaining is nearly exhausted (<5%, e.g.
	// 5h has 80% left but 7d only has 2% left), dampen urgency so healthier expiring
	// accounts get drained first.
	if effectiveRemaining < smartRoutingHeadroomGuardFloor {
		urgency *= math.Sqrt(clamp01(effectiveRemaining / smartRoutingHeadroomGuardFloor))
	}

	// Model-specific quotas can only be burned by matching model traffic, so prioritize
	// salvaging them when a matching request arrives.
	if w.Scope == "model" {
		urgency = clamp01(urgency + smartRoutingModelScopeBonus)
	}
	return clamp01(urgency)
}

func formatSmartWindowReason(windowName string, remPct, effPct float64, resetIn time.Duration, wakeCold bool) string {
	label := windowName
	if label == "model" {
		label = "模型"
	}
	resetStr := formatSmartResetDuration(resetIn)
	suffix := "后刷新"
	if wakeCold {
		suffix = "后刷新·唤醒冷号"
	}
	if effPct+5 < remPct {
		return fmt.Sprintf("%s剩%.0f%%(瓶颈%.0f%%) / %s%s", label, remPct, effPct, resetStr, suffix)
	}
	return fmt.Sprintf("%s剩%.0f%% / %s%s", label, remPct, resetStr, suffix)
}

func formatSmartResetDuration(d time.Duration) string {
	if d <= 0 {
		return "0m"
	}
	if d < time.Minute {
		return "<1m"
	}
	totalMinutes := int(math.Round(d.Minutes()))
	if totalMinutes < 60 {
		return fmt.Sprintf("%dm", totalMinutes)
	}
	hours := totalMinutes / 60
	mins := totalMinutes % 60
	if hours < 24 {
		if mins == 0 {
			return fmt.Sprintf("%dh", hours)
		}
		return fmt.Sprintf("%dh%dm", hours, mins)
	}
	days := hours / 24
	remHours := hours % 24
	if remHours == 0 {
		return fmt.Sprintf("%dd", days)
	}
	return fmt.Sprintf("%dd%dh", days, remHours)
}

// extractSmartRoutingWindows extracts all normalized quota windows for an account
// across all supported platforms using only in-memory Account/Extra/cache snapshots.
func extractSmartRoutingWindows(
	acc *Account,
	requestedModel string,
	agUsage *UsageInfo,
	now time.Time,
) (windows []SmartQuotaWindow, hasShortWindowCapability bool, inherentPeriodic bool) {
	if acc == nil {
		return nil, false, false
	}

	mappedModel := strings.TrimSpace(requestedModel)
	if mappedModel != "" {
		if mapped, ok := acc.ResolveMappedModel(mappedModel); ok && strings.TrimSpace(mapped) != "" {
			mappedModel = strings.TrimSpace(mapped)
		}
	}

	// 1. Local account quota limits (daily / weekly / total USD)
	if acc.SupportsAccountQuota() {
		localSet := projectLocalModelQuota(acc, now)
		for _, w := range localSet.windows {
			if w.usedPercent == nil {
				continue
			}
			rem := clamp01(1.0 - *w.usedPercent/100.0)
			switch w.window {
			case "account_daily":
				windows = append(windows, SmartQuotaWindow{
					Scope:     "short",
					Name:      "日额度",
					Remaining: rem,
					ResetsAt:  futureTimePtr(w.resetsAt, now),
					Duration:  24 * time.Hour,
					Periodic:  true,
				})
				hasShortWindowCapability = true
			case "account_weekly":
				windows = append(windows, SmartQuotaWindow{
					Scope:     "long",
					Name:      "周额度",
					Remaining: rem,
					ResetsAt:  futureTimePtr(w.resetsAt, now),
					Duration:  7 * 24 * time.Hour,
					Periodic:  true,
				})
			case "account_total":
				windows = append(windows, SmartQuotaWindow{
					Scope:     "total",
					Name:      "总额度",
					Remaining: rem,
					ResetsAt:  nil,
					Duration:  0,
					Periodic:  false,
				})
			}
		}
	}

	// 2. Platform-specific native subscription/plan windows
	switch {
	case acc.Platform == PlatformAnthropic:
		if acc.IsAnthropicOAuthOrSetupToken() {
			inherentPeriodic = true
			hasShortWindowCapability = true
		}
		if len(acc.Extra) > 0 || acc.SessionWindowEnd != nil {
			// 5h session window
			reset5h := futureTimePtr(readModelQuotaTime(acc.Extra["passive_usage_5h_reset"]), now)
			if reset5h == nil {
				reset5h = futureTimePtr(acc.SessionWindowEnd, now)
			}
			if usedFrac, ok := cnParseF64(acc.Extra["session_window_utilization"]); ok && validModelQuotaNumber(usedFrac) {
				usedPct := usedFrac * 100
				if usedFrac > 1.0 && usedFrac <= 100.0 {
					// Defensive: tolerate percentage scale if ever stored as 0..100.
					usedPct = usedFrac
				}
				if reset5h != nil {
					windows = append(windows, SmartQuotaWindow{
						Scope:     "short",
						Name:      "5h",
						Remaining: clamp01(1.0 - usedPct/100.0),
						ResetsAt:  reset5h,
						Duration:  5 * time.Hour,
						Periodic:  true,
					})
				}
			} else if reset5h != nil {
				// Window is active (countdown ticking) even before utilization header arrived.
				windows = append(windows, SmartQuotaWindow{
					Scope:     "short",
					Name:      "5h",
					Remaining: 1.0,
					ResetsAt:  reset5h,
					Duration:  5 * time.Hour,
					Periodic:  true,
				})
			}

			// 7d shared window
			if usedFrac, ok := cnParseF64(acc.Extra["passive_usage_7d_utilization"]); ok && validModelQuotaNumber(usedFrac) {
				reset7d := futureTimePtr(readModelQuotaTime(acc.Extra["passive_usage_7d_reset"]), now)
				if reset7d != nil || acc.Extra["passive_usage_7d_reset"] == nil {
					usedPct := usedFrac * 100
					if usedFrac > 1.0 && usedFrac <= 100.0 {
						usedPct = usedFrac
					}
					windows = append(windows, SmartQuotaWindow{
						Scope:     "long",
						Name:      "7d",
						Remaining: clamp01(1.0 - usedPct/100.0),
						ResetsAt:  reset7d,
						Duration:  7 * 24 * time.Hour,
						Periodic:  true,
					})
				}
			}

			// 7d_oi model-specific window (Anthropic Fable/Opus models)
			if mappedModel != "" && isAnthropicFableModel(mappedModel) {
				if usedFrac, ok := cnParseF64(acc.Extra["passive_usage_7d_oi_utilization"]); ok && validModelQuotaNumber(usedFrac) {
					resetOI := futureTimePtr(readModelQuotaTime(acc.Extra["passive_usage_7d_oi_reset"]), now)
					if resetOI != nil || acc.Extra["passive_usage_7d_oi_reset"] == nil {
						usedPct := usedFrac * 100
						if usedFrac > 1.0 && usedFrac <= 100.0 {
							usedPct = usedFrac
						}
						windows = append(windows, SmartQuotaWindow{
							Scope:     "model",
							Name:      "7d_oi",
							Remaining: clamp01(1.0 - usedPct/100.0),
							ResetsAt:  resetOI,
							Duration:  7 * 24 * time.Hour,
							Periodic:  true,
						})
					}
				}
			}
		}

	case acc.IsOpenAIOAuthLike() || acc.IsShadow():
		inherentPeriodic = true
		hasShortWindowCapability = true
		if len(acc.Extra) > 0 || acc.SessionWindowEnd != nil {
			w5h, w7d := openAICanonicalQuotaWindows(acc.Extra, now)
			reset5h, ok5h := openAISchedulingResetWindowEnd(acc, now)
			if w5h.hasUsed && !w5h.reset {
				var r5 *time.Time
				if ok5h {
					t := reset5h
					r5 = &t
				}
				windows = append(windows, SmartQuotaWindow{
					Scope:     "short",
					Name:      "5h",
					Remaining: clamp01(1.0 - w5h.usedPercent/100.0),
					ResetsAt:  r5,
					Duration:  5 * time.Hour,
					Periodic:  true,
				})
			} else if ok5h && !w5h.reset {
				t := reset5h
				windows = append(windows, SmartQuotaWindow{
					Scope:     "short",
					Name:      "5h",
					Remaining: 1.0,
					ResetsAt:  &t,
					Duration:  5 * time.Hour,
					Periodic:  true,
				})
			}

			if w7d.hasUsed && !w7d.reset {
				var r7 *time.Time
				if end, ok := openAICodexWindowResetAt(acc.Extra, "7d"); ok && end.After(now) {
					t := end
					r7 = &t
				} else {
					r7 = futureTimePtr(readModelQuotaTime(acc.Extra["codex_7d_reset_at"]), now)
				}
				windows = append(windows, SmartQuotaWindow{
					Scope:     "long",
					Name:      "7d",
					Remaining: clamp01(1.0 - w7d.usedPercent/100.0),
					ResetsAt:  r7,
					Duration:  7 * 24 * time.Hour,
					Periodic:  true,
				})
			}
		}

	case acc.Platform == PlatformAntigravity:
		inherentPeriodic = true
		hasShortWindowCapability = true
		if agUsage != nil {
			if mappedModel != "" {
				norm := normalizeAntigravityModelName(mappedModel)
				if q := agUsage.AntigravityQuota[norm]; q != nil && q.Utilization >= 0 {
					resetAt := futureTimePtr(readModelQuotaTime(q.ResetTime), now)
					if resetAt != nil || q.ResetTime == "" {
						windows = append(windows, SmartQuotaWindow{
							Scope:     "model",
							Name:      "model",
							Remaining: clamp01(1.0 - float64(q.Utilization)/100.0),
							ResetsAt:  resetAt,
							Duration:  5 * time.Hour,
							Periodic:  true,
						})
					}
				}
			} else {
				// Admin preview (no specific requested model): summarize across all active Antigravity model/group quotas.
				for modelName, q := range agUsage.AntigravityQuota {
					if q == nil || q.Utilization < 0 {
						continue
					}
					resetAt := futureTimePtr(readModelQuotaTime(q.ResetTime), now)
					if resetAt == nil && q.ResetTime != "" {
						continue
					}
					windows = append(windows, SmartQuotaWindow{
						Scope:     "model",
						Name:      modelName,
						Remaining: clamp01(1.0 - float64(q.Utilization)/100.0),
						ResetsAt:  resetAt,
						Duration:  5 * time.Hour,
						Periodic:  true,
					})
				}
			}
			// Include 5h/weekly Antigravity quota groups when available.
			for _, g := range agUsage.AntigravityQuotaGroups {
				if g == nil {
					continue
				}
				for _, gw := range g.Windows {
					if gw == nil || gw.Utilization < 0 {
						continue
					}
					resetAt := futureTimePtr(gw.ResetsAt, now)
					if resetAt == nil && gw.ResetsAt != nil {
						continue
					}
					scope := "short"
					dur := 5 * time.Hour
					name := "5h"
					if strings.EqualFold(gw.Window, "weekly") || strings.EqualFold(gw.Window, "7d") {
						scope = "long"
						dur = 7 * 24 * time.Hour
						name = "7d"
					}
					windows = append(windows, SmartQuotaWindow{
						Scope:     scope,
						Name:      name,
						Remaining: clamp01(1.0 - float64(gw.Utilization)/100.0),
						ResetsAt:  resetAt,
						Duration:  dur,
						Periodic:  true,
					})
				}
			}
		} else if reset5h := futureTimePtr(acc.SessionWindowEnd, now); reset5h != nil {
			windows = append(windows, SmartQuotaWindow{
				Scope:     "short",
				Name:      "5h",
				Remaining: 1.0,
				ResetsAt:  reset5h,
				Duration:  5 * time.Hour,
				Periodic:  true,
			})
		}

	case acc.Platform == PlatformGemini:
		if acc.Type == AccountTypeOAuth {
			inherentPeriodic = true
			hasShortWindowCapability = true
			if reset5h := futureTimePtr(acc.SessionWindowEnd, now); reset5h != nil {
				windows = append(windows, SmartQuotaWindow{
					Scope:     "short",
					Name:      "5h",
					Remaining: 1.0,
					ResetsAt:  reset5h,
					Duration:  5 * time.Hour,
					Periodic:  true,
				})
			}
		}

	case acc.Platform == PlatformGrok:
		if acc.IsGrokOAuth() {
			inherentPeriodic = true
			hasShortWindowCapability = true
		}
		addedGrokModel := false
		if snapshot, err := grokQuotaSnapshotFromExtra(acc.Extra); err == nil && snapshot != nil {
			modelMatches := mappedModel == "" || snapshot.Model == xai.ResolveGrokTextResponsesModelID(mappedModel)
			if modelMatches {
				for _, ev := range []struct {
					name string
					w    *xai.QuotaWindow
				}{
					{"requests", snapshot.Requests},
					{"tokens", snapshot.Tokens},
				} {
					if ev.w == nil || ev.w.Limit == nil || ev.w.Remaining == nil || *ev.w.Limit <= 0 || *ev.w.Remaining < 0 {
						continue
					}
					reset := readModelQuotaTime(ev.w.ResetAt)
					if ev.w.ResetUnix != nil && *ev.w.ResetUnix > 0 {
						t := time.Unix(*ev.w.ResetUnix, 0)
						reset = &t
					}
					reset = futureTimePtr(reset, now)
					if reset == nil && (ev.w.ResetAt != "" || (ev.w.ResetUnix != nil && *ev.w.ResetUnix > 0)) {
						continue
					}
					windows = append(windows, SmartQuotaWindow{
						Scope:     "model",
						Name:      "grok_" + ev.name,
						Remaining: clamp01(float64(*ev.w.Remaining) / float64(*ev.w.Limit)),
						ResetsAt:  reset,
						Duration:  24 * time.Hour,
						Periodic:  true,
					})
					addedGrokModel = true
				}
			}
		}
		if !addedGrokModel && len(acc.Extra) > 0 {
			if used, ok := cnParseF64(acc.Extra["grok_sched_utilization"]); ok && validModelQuotaNumber(used) {
				reset := futureTimePtr(parseSchedulingResetAt(acc.Extra["grok_sched_reset_at"]), now)
				if reset != nil {
					windows = append(windows, SmartQuotaWindow{
						Scope:     "short",
						Name:      "grok",
						Remaining: clamp01(1.0 - used/100.0),
						ResetsAt:  reset,
						Duration:  24 * time.Hour,
						Periodic:  true,
					})
				}
			}
		}

	case acc.Platform == PlatformOllamaCloud:
		if acc.GetOllamaCloudAccountMode() == AccountModeOllamaLegacy {
			inherentPeriodic = true
			hasShortWindowCapability = true
			if snapshot := decodeOllamaCloudUsageSnapshot(acc.Extra); snapshot != nil && snapshot.Status == OllamaCloudUsageStatusOK && snapshot.Data != nil {
				if w := snapshot.Data.FiveHour; w != nil {
					if reset := futureTimePtr(w.ResetAt, now); reset != nil {
						windows = append(windows, SmartQuotaWindow{
							Scope:     "short",
							Name:      "5h",
							Remaining: clamp01(1.0 - w.UsedPercent/100.0),
							ResetsAt:  reset,
							Duration:  5 * time.Hour,
							Periodic:  true,
						})
					}
				}
				if w := snapshot.Data.SevenDay; w != nil {
					if reset := futureTimePtr(w.ResetAt, now); reset != nil {
						windows = append(windows, SmartQuotaWindow{
							Scope:     "long",
							Name:      "7d",
							Remaining: clamp01(1.0 - w.UsedPercent/100.0),
							ResetsAt:  reset,
							Duration:  7 * 24 * time.Hour,
							Periodic:  true,
						})
					}
				}
			}
		}

	case acc.Platform == PlatformKimi || acc.Platform == PlatformZhipu ||
		acc.Platform == PlatformMiniMax || acc.Platform == PlatformOpenCodeGo ||
		acc.Platform == PlatformCommandCode || acc.Platform == PlatformCline:
		cnSet := projectLegacyCNModelQuota(acc)
		for _, w := range cnSet.windows {
			if w.usedPercent == nil {
				continue
			}
			switch w.window {
			case "5h":
				inherentPeriodic = true
				hasShortWindowCapability = true
			case "weekly", "monthly":
				inherentPeriodic = true
			}
			reset := futureTimePtr(w.resetsAt, now)
			if reset == nil && w.resetsAt != nil {
				continue // already expired/reset -> treated as cold fresh window
			}
			rem := clamp01(1.0 - *w.usedPercent/100.0)
			switch w.window {
			case "5h":
				windows = append(windows, SmartQuotaWindow{
					Scope:     "short",
					Name:      "5h",
					Remaining: rem,
					ResetsAt:  reset,
					Duration:  5 * time.Hour,
					Periodic:  true,
				})
			case "weekly":
				windows = append(windows, SmartQuotaWindow{
					Scope:     "long",
					Name:      "weekly",
					Remaining: rem,
					ResetsAt:  reset,
					Duration:  7 * 24 * time.Hour,
					Periodic:  true,
				})
			case "monthly":
				windows = append(windows, SmartQuotaWindow{
					Scope:     "long",
					Name:      "monthly",
					Remaining: rem,
					ResetsAt:  reset,
					Duration:  30 * 24 * time.Hour,
					Periodic:  true,
				})
			}
		}
	}

	return windows, hasShortWindowCapability, inherentPeriodic
}

func futureTimePtr(t *time.Time, now time.Time) *time.Time {
	if t == nil || t.IsZero() || !t.After(now) {
		return nil
	}
	cp := *t
	return &cp
}

func smartScoreBucket(score float64) int64 {
	return int64(math.Round(score * smartRoutingScoreTieBucketScale))
}

// OrderAccountWithLoadBySmartRouting orders available load-aware accounts using
// smart quota-exhaustion routing while preserving anti-thundering-herd tie shuffling.
func OrderAccountWithLoadBySmartRouting(
	available []accountWithLoad,
	requestedModel string,
	mode string,
	cfg SmartRoutingConfig,
	agReader AntigravityCachedQuotaReader,
	preferOAuth bool,
	now time.Time,
) []accountWithLoad {
	if len(available) <= 1 {
		return append([]accountWithLoad(nil), available...)
	}
	accounts := make([]*Account, 0, len(available))
	loadMap := make(map[int64]*AccountLoadInfo, len(available))
	for _, item := range available {
		accounts = append(accounts, item.account)
		loadMap[item.account.ID] = item.loadInfo
	}
	scores := EvaluateSmartRoutingCandidates(accounts, loadMap, requestedModel, mode, cfg, agReader, now)

	ordered := append([]accountWithLoad(nil), available...)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if mode == RoutingStrategySmartWithinPriority && a.account.Priority != b.account.Priority {
			return a.account.Priority < b.account.Priority
		}
		sa, sb := scores[a.account.ID], scores[b.account.ID]
		ba, bb := smartScoreBucket(sa.Score), smartScoreBucket(sb.Score)
		if ba != bb {
			return ba > bb
		}
		if a.loadInfo.LoadRate != b.loadInfo.LoadRate {
			return a.loadInfo.LoadRate < b.loadInfo.LoadRate
		}
		return compareAccountsLRU(a.account, b.account, preferOAuth)
	})

	// Shuffle within identical (priority-if-tiered, scoreBucket, loadRate, lastUsedAt) groups
	// so concurrent requests reading the same snapshot spread cleanly across tied accounts.
	i := 0
	for i < len(ordered) {
		j := i + 1
		for j < len(ordered) && sameSmartLoadTieGroup(ordered[i], ordered[j], scores, mode) {
			j++
		}
		if j-i > 1 {
			mathrand.Shuffle(j-i, func(x, y int) {
				ordered[i+x], ordered[i+y] = ordered[i+y], ordered[i+x]
			})
		}
		i = j
	}
	return ordered
}

// OrderAccountsBySmartRouting orders accounts without loadMap (used by Gemini and fallback paths).
func OrderAccountsBySmartRouting(
	accounts []*Account,
	requestedModel string,
	mode string,
	cfg SmartRoutingConfig,
	agReader AntigravityCachedQuotaReader,
	preferOAuth bool,
	now time.Time,
) []*Account {
	if len(accounts) <= 1 {
		return append([]*Account(nil), accounts...)
	}
	scores := EvaluateSmartRoutingCandidates(accounts, nil, requestedModel, mode, cfg, agReader, now)
	ordered := append([]*Account(nil), accounts...)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if mode == RoutingStrategySmartWithinPriority && a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		sa, sb := scores[a.ID], scores[b.ID]
		ba, bb := smartScoreBucket(sa.Score), smartScoreBucket(sb.Score)
		if ba != bb {
			return ba > bb
		}
		return compareAccountsLRU(a, b, preferOAuth)
	})
	return ordered
}

func sameSmartLoadTieGroup(a, b accountWithLoad, scores map[int64]SmartRoutingAccountScore, mode string) bool {
	if mode == RoutingStrategySmartWithinPriority && a.account.Priority != b.account.Priority {
		return false
	}
	if smartScoreBucket(scores[a.account.ID].Score) != smartScoreBucket(scores[b.account.ID].Score) {
		return false
	}
	if a.loadInfo.LoadRate != b.loadInfo.LoadRate {
		return false
	}
	return sameLastUsedAt(a.account.LastUsedAt, b.account.LastUsedAt)
}

func compareAccountsLRU(a, b *Account, preferOAuth bool) bool {
	switch {
	case a.LastUsedAt == nil && b.LastUsedAt != nil:
		return true
	case a.LastUsedAt != nil && b.LastUsedAt == nil:
		return false
	case a.LastUsedAt == nil && b.LastUsedAt == nil:
		if preferOAuth && a.Type != b.Type {
			return a.Type == AccountTypeOAuth
		}
		return false
	default:
		return a.LastUsedAt.Before(*b.LastUsedAt)
	}
}
