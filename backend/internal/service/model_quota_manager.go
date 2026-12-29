package service

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
)

type modelQuotaAggregateOptions struct {
	unobserved           string
	routingStrategy      string
	smartRoutingCfg      SmartRoutingConfig
	concurrencyEvaluated bool
	targetPlatform       string
	requestedModel       string
}

type modelQuotaCandidateEval struct {
	candidate          *modelQuotaCandidate
	status             string
	recovery           *time.Time
	reasons            []string
	observed           bool
	isPeriodic         bool
	isColdWindow       bool
	confirmedOverage   bool
	confirmedNoOverage bool
	possibleOverage    bool
	softExhausted      bool
	effectiveRemaining float64 // [0,1], -1 when unobserved
	smartScore         SmartRoutingAccountScore
	hasSmartScore      bool
	oldestObserved     *time.Time
	newestObserved     *time.Time
}

type modelQuotaAGMapReader map[int64]*UsageInfo

func (r modelQuotaAGMapReader) PeekCachedAntigravityUsage(accountID int64) *UsageInfo {
	if r == nil {
		return nil
	}
	return r[accountID]
}

// aggregateModelQuotaEnriched builds the full v1-compatible + manager-enriched model quota view.
func aggregateModelQuotaEnriched(candidates []modelQuotaCandidate, opts modelQuotaAggregateOptions, ids modelQuotaPoolIDs, now time.Time) ModelQuotaModel {
	model := ModelQuotaModel{
		Status:         modelQuotaBlocked,
		AccountsTotal:  len(candidates),
		Windows:        []ModelQuotaWindow{},
		ProviderFamily: modelQuotaProviderFamily(candidates, opts.targetPlatform),
	}
	if opts.unobserved != "" {
		model.Status = modelQuotaUnknown
		model.Reasons = append(model.Reasons, opts.unobserved)
	}
	if len(candidates) == 0 {
		model.Reasons = uniqueModelQuotaStrings(model.Reasons)
		model.DispatchHint = buildUnavailableDispatchHint(model.Status, model.Reasons, nil)
		return model
	}

	evals := make([]modelQuotaCandidateEval, len(candidates))
	availableAccounts := make([]*Account, 0, len(candidates))
	availableLoads := make(map[int64]*AccountLoadInfo, len(candidates))
	agReader := make(modelQuotaAGMapReader)
	breakdown := &ModelQuotaAccountsBreakdown{}

	for i := range candidates {
		c := &candidates[i]
		status, recovery, reasons := modelQuotaCandidateStatus(*c, now)
		model.Reasons = append(model.Reasons, reasons...)

		isPeriodic, isCold, confOverage, confNoOverage, possOverage := inspectModelQuotaBillingMeta(c, now)
		observed, oldestObs, newestObs, effRem := inspectModelQuotaCandidateWindows(c.constraints.windows, now)

		ev := modelQuotaCandidateEval{
			candidate:          c,
			status:             status,
			recovery:           recovery,
			reasons:            reasons,
			observed:           observed,
			isPeriodic:         isPeriodic,
			isColdWindow:       isCold,
			confirmedOverage:   confOverage,
			confirmedNoOverage: confNoOverage,
			possibleOverage:    possOverage,
			effectiveRemaining: effRem,
			oldestObserved:     oldestObs,
			newestObserved:     newestObs,
		}

		if status == modelQuotaExhausted && c.cooldownUntil == nil && c.blockedReason == "" && (confOverage || possOverage) {
			ev.softExhausted = true
		}

		switch status {
		case modelQuotaAvailable:
			model.AccountsAvailable++
			breakdown.Available++
			if c.account != nil {
				availableAccounts = append(availableAccounts, c.account)
				if c.hasLoadInfo && c.loadInfo != nil {
					availableLoads[c.account.ID] = c.loadInfo
				}
				if c.agUsage != nil {
					agReader[c.account.ID] = c.agUsage
				}
			}
		case modelQuotaUnknown:
			breakdown.Unknown++
		case modelQuotaExhausted:
			switch {
			case c.cooldownUntil != nil:
				breakdown.RateLimited++
			case ev.softExhausted:
				breakdown.SoftExhausted++
			default:
				breakdown.Exhausted++
			}
		default: // blocked
			switch c.blockedReason {
			case "account_overloaded":
				breakdown.Overloaded++
			case "quota_policy_pause":
				breakdown.PolicyPaused++
			case "account_temporarily_unschedulable":
				breakdown.TempUnschedulable++
			default:
				if c.cooldownUntil != nil {
					breakdown.RateLimited++
				} else {
					breakdown.TempUnschedulable++
				}
			}
		}

		evals[i] = ev
	}

	// Evaluate barry.9 smart routing scores across available candidates (pure, zero network).
	strategy := NormalizeGlobalSmartRoutingMode(opts.routingStrategy)
	smartActive := IsSmartRoutingMode(strategy)
	if len(availableAccounts) > 0 {
		evalMode := strategy
		if !smartActive {
			// Still compute urgency/burn-opportunity signals for manager dispatch hints without
			// changing classic representative selection when routing mode is "priority".
			evalMode = RoutingStrategySmartWithinPriority
		}
		scores := EvaluateSmartRoutingCandidates(
			availableAccounts,
			availableLoads,
			opts.requestedModel,
			evalMode,
			opts.smartRoutingCfg,
			agReader,
			now,
		)
		for i := range evals {
			c := evals[i].candidate
			if evals[i].status == modelQuotaAvailable && c.account != nil {
				if sc, ok := scores[c.account.ID]; ok {
					evals[i].smartScore = sc
					evals[i].hasSmartScore = true
					if sc.IsColdDeferred {
						evals[i].isColdWindow = true
					}
				}
			}
		}
	}

	// Pick representative candidate: matches real barry.9 smart routing when enabled,
	// preserves exact classic headroom order when routing strategy is "priority".
	var selected *modelQuotaCandidateEval
	var selectedRecovery *time.Time
	selectedHeadroom := -1.0

	for i := range evals {
		ev := &evals[i]
		headroom := modelQuotaAvailableHeadroom(ev.candidate.constraints.windows, now)
		if shouldPreferModelQuotaRepresentative(ev, headroom, model.Status, selected, selectedRecovery, selectedHeadroom, smartActive, strategy) {
			model.Status = ev.status
			selected = ev
			selectedRecovery = ev.recovery
			selectedHeadroom = headroom
		}
	}

	if selected != nil {
		model.RecoversAt = modelQuotaDisplayTimePtr(selectedRecovery)
		seen := make(map[string]bool)
		for _, window := range selected.candidate.constraints.windows {
			if window.usedPercent == nil || !modelQuotaWindowCurrent(window, now) || seen[window.identity] {
				continue
			}
			seen[window.identity] = true
			model.Windows = append(model.Windows, ModelQuotaWindow{
				Window:      window.window,
				UsedPercent: *window.usedPercent,
				Pool:        ids.id(window.identity),
				ResetsAt:    modelQuotaDisplayTimePtr(window.resetsAt),
				ObservedAt:  modelQuotaDisplayTimePtr(window.observedAt),
			})
		}
	}

	model.Reasons = uniqueModelQuotaStrings(model.Reasons)
	model.AccountsBreakdown = breakdown
	model.BillingPosture = buildModelQuotaBillingPosture(evals)
	model.Concurrency = buildModelQuotaConcurrency(evals, opts.concurrencyEvaluated)
	model.PoolSummary = buildModelQuotaPoolSummary(evals, now)
	model.Evidence = buildModelQuotaEvidence(evals, model.BillingPosture, now)
	model.DispatchHint = buildModelQuotaDispatchHint(model.Status, model.Reasons, evals, selected, model.BillingPosture, model.Concurrency, model.PoolSummary, now)
	return model
}

func shouldPreferModelQuotaRepresentative(
	cand *modelQuotaCandidateEval,
	candHeadroom float64,
	curStatus string,
	selected *modelQuotaCandidateEval,
	selectedRecovery *time.Time,
	selectedHeadroom float64,
	smartActive bool,
	strategy string,
) bool {
	if modelQuotaStatusPriority(cand.status) > modelQuotaStatusPriority(curStatus) {
		return true
	}
	if cand.status != curStatus {
		return false
	}
	if selected == nil {
		return true
	}
	if cand.status != modelQuotaAvailable {
		return cand.recovery != nil && (selectedRecovery == nil || cand.recovery.Before(*selectedRecovery))
	}
	if smartActive && cand.hasSmartScore && selected.hasSmartScore && cand.candidate.account != nil && selected.candidate.account != nil {
		if strategy == RoutingStrategySmartWithinPriority && cand.candidate.account.Priority != selected.candidate.account.Priority {
			return cand.candidate.account.Priority < selected.candidate.account.Priority
		}
		cb, sb := smartScoreBucket(cand.smartScore.Score), smartScoreBucket(selected.smartScore.Score)
		if cb != sb {
			return cb > sb
		}
		if cand.smartScore.Score != selected.smartScore.Score {
			return cand.smartScore.Score > selected.smartScore.Score
		}
	}
	return candHeadroom > selectedHeadroom
}

func inspectModelQuotaBillingMeta(c *modelQuotaCandidate, now time.Time) (isPeriodic, isCold, confOverage, confNoOverage, possOverage bool) {
	if c == nil || c.account == nil {
		return false, false, false, false, false
	}
	acc := c.account
	windows, hasShortCap, inherentPeriodic := extractSmartRoutingWindows(acc, c.upstreamModel, c.agUsage, now)
	isPeriodic = inherentPeriodic
	hasActiveShort := false
	for _, w := range windows {
		if w.Periodic {
			isPeriodic = true
		}
		if w.Scope == "short" && w.ResetsAt != nil && w.ResetsAt.After(now) {
			hasActiveShort = true
		}
	}
	if hasShortCap && !hasActiveShort {
		isCold = true
	}

	switch {
	case acc.IsOpenAIOAuthLike() || acc.IsShadow():
		credits, hasSnapshot := readOpenAICreditsSnapshotFromExtra(acc.Extra)
		switch {
		case hasSnapshot && credits != nil && (credits.HasCredits || credits.Unlimited):
			confOverage = true
		case hasSnapshot:
			confNoOverage = true
		default:
			possOverage = true
		}
	case acc.Platform == PlatformAntigravity:
		if acc.IsOveragesEnabled() {
			confOverage = true
		} else {
			confNoOverage = true
		}
	case isPeriodic:
		confNoOverage = true
	}
	return isPeriodic, isCold, confOverage, confNoOverage, possOverage
}

func readOpenAICreditsSnapshotFromExtra(extra map[string]any) (*OpenAICredits, bool) {
	if len(extra) == 0 {
		return nil, false
	}
	raw, exists := extra[openaiQuotaCreditsKey]
	if !exists || raw == nil {
		return nil, false
	}
	switch typed := raw.(type) {
	case openAICreditsSnapshot:
		return typed.Credits, true
	case *openAICreditsSnapshot:
		if typed == nil {
			return nil, false
		}
		return typed.Credits, true
	case map[string]any:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return nil, false
		}
		var snap openAICreditsSnapshot
		if err := json.Unmarshal(encoded, &snap); err != nil {
			return nil, false
		}
		return snap.Credits, true
	case json.RawMessage:
		var snap openAICreditsSnapshot
		if err := json.Unmarshal(typed, &snap); err != nil {
			return nil, false
		}
		return snap.Credits, true
	case []byte:
		var snap openAICreditsSnapshot
		if err := json.Unmarshal(typed, &snap); err != nil {
			return nil, false
		}
		return snap.Credits, true
	case string:
		var snap openAICreditsSnapshot
		if err := json.Unmarshal([]byte(typed), &snap); err != nil {
			return nil, false
		}
		return snap.Credits, true
	default:
		return nil, false
	}
}

func inspectModelQuotaCandidateWindows(windows []modelQuotaConstraint, now time.Time) (observed bool, oldestObs, newestObs *time.Time, effRemaining float64) {
	effRemaining = -1.0
	for _, w := range windows {
		if !modelQuotaWindowCurrent(w, now) || w.usedPercent == nil {
			continue
		}
		observed = true
		rem := clamp01(1.0 - *w.usedPercent/100.0)
		if effRemaining < 0 || rem < effRemaining {
			effRemaining = rem
		}
		if w.observedAt != nil && !w.observedAt.IsZero() {
			t := *w.observedAt
			if oldestObs == nil || t.Before(*oldestObs) {
				cp := t
				oldestObs = &cp
			}
			if newestObs == nil || t.After(*newestObs) {
				cp := t
				newestObs = &cp
			}
		}
	}
	return observed, oldestObs, newestObs, effRemaining
}

func buildModelQuotaBillingPosture(evals []modelQuotaCandidateEval) *ModelQuotaBillingPosture {
	if len(evals) == 0 {
		return nil
	}
	var hasPeriodic, hasPayg, hasConfirmedOverage, hasPossibleOverage, hasAnyAccount bool
	for _, ev := range evals {
		if ev.candidate == nil || ev.candidate.account == nil {
			continue
		}
		hasAnyAccount = true
		if ev.isPeriodic {
			hasPeriodic = true
		} else {
			hasPayg = true
		}
		if ev.confirmedOverage {
			hasConfirmedOverage = true
		}
		if ev.possibleOverage {
			hasPossibleOverage = true
		}
	}
	if !hasAnyAccount {
		return nil
	}

	mode := modelQuotaBillingModeUnknown
	switch {
	case hasPeriodic && hasPayg:
		mode = modelQuotaBillingModeHybrid
	case hasPeriodic:
		mode = modelQuotaBillingModePeriodic
	case hasPayg:
		mode = modelQuotaBillingModePayg
	}

	exhaustionBehavior := modelQuotaExhaustionHard
	switch {
	case mode == modelQuotaBillingModePayg:
		exhaustionBehavior = modelQuotaExhaustionNone
	case hasPayg || hasConfirmedOverage:
		exhaustionBehavior = modelQuotaExhaustionSoftOverage
	case hasPossibleOverage:
		exhaustionBehavior = modelQuotaExhaustionSoftPossible
	default:
		exhaustionBehavior = modelQuotaExhaustionHard
	}

	return &ModelQuotaBillingPosture{
		Mode:               mode,
		ExhaustionBehavior: exhaustionBehavior,
		HasPeriodic:        hasPeriodic,
		HasPaygFallback:    hasPayg,
		HasOverageCredits:  hasConfirmedOverage,
	}
}

func buildModelQuotaConcurrency(evals []modelQuotaCandidateEval, evaluated bool) *ModelQuotaConcurrency {
	if !evaluated {
		return nil
	}
	out := &ModelQuotaConcurrency{}
	availableCount := 0
	for _, ev := range evals {
		if ev.status != modelQuotaAvailable || ev.candidate == nil || ev.candidate.account == nil {
			continue
		}
		availableCount++
		acc := ev.candidate.account
		inUse, waiting := 0, 0
		if ev.candidate.loadInfo != nil {
			inUse = max(0, ev.candidate.loadInfo.CurrentConcurrency)
			waiting = max(0, ev.candidate.loadInfo.WaitingCount)
		}
		out.InUse += inUse
		out.Waiting += waiting
		if acc.Concurrency <= 0 {
			out.Unlimited = true
			out.AccountsWithFreeSlot++
			continue
		}
		out.Limit += acc.Concurrency
		free := max(0, acc.Concurrency-inUse)
		out.Available += free
		if free > 0 {
			out.AccountsWithFreeSlot++
		}
	}
	if availableCount > 0 && !out.Unlimited && out.Available == 0 {
		out.Saturated = true
	}
	return out
}

func buildModelQuotaPoolSummary(evals []modelQuotaCandidateEval, now time.Time) *ModelQuotaPoolSummary {
	if len(evals) == 0 {
		return nil
	}
	summary := &ModelQuotaPoolSummary{}

	type rangeAcc struct {
		name      string
		count     int
		minUsed   float64
		maxUsed   float64
		sumUsed   float64
		earliest  *time.Time
		latest    *time.Time
		seenOrder int
	}
	rangesByName := make(map[string]*rangeAcc)
	rangeOrder := 0

	var recoveryTimes []time.Time

	for _, ev := range evals {
		if ev.status != modelQuotaAvailable {
			if ev.recovery != nil && ev.recovery.After(now) {
				recoveryTimes = append(recoveryTimes, *ev.recovery)
			}
			continue
		}

		if ev.observed && ev.effectiveRemaining >= 0 {
			summary.ObservedAccounts++
			summary.RemainingCapacityEquiv += ev.effectiveRemaining
		} else {
			summary.UnobservedAccounts++
			summary.RemainingCapacityEquiv += 1.0
		}
		if ev.isColdWindow {
			summary.ColdWindowAccounts++
		}

		seenWindowOnAccount := make(map[string]bool)
		for _, w := range ev.candidate.constraints.windows {
			if w.usedPercent == nil || !modelQuotaWindowCurrent(w, now) || seenWindowOnAccount[w.window] {
				continue
			}
			seenWindowOnAccount[w.window] = true
			used := math.Max(0, math.Min(100, *w.usedPercent))
			agg, ok := rangesByName[w.window]
			if !ok {
				rangeOrder++
				agg = &rangeAcc{
					name:      w.window,
					minUsed:   used,
					maxUsed:   used,
					seenOrder: rangeOrder,
				}
				rangesByName[w.window] = agg
			}
			agg.count++
			agg.sumUsed += used
			if used < agg.minUsed {
				agg.minUsed = used
			}
			if used > agg.maxUsed {
				agg.maxUsed = used
			}
			if w.resetsAt != nil && w.resetsAt.After(now) {
				if agg.earliest == nil || w.resetsAt.Before(*agg.earliest) {
					cp := *w.resetsAt
					agg.earliest = &cp
				}
				if agg.latest == nil || w.resetsAt.After(*agg.latest) {
					cp := *w.resetsAt
					agg.latest = &cp
				}
			}
		}
	}

	summary.RemainingCapacityEquiv = math.Round(summary.RemainingCapacityEquiv*100) / 100

	if len(recoveryTimes) > 0 {
		sort.Slice(recoveryTimes, func(i, j int) bool { return recoveryTimes[i].Before(recoveryTimes[j]) })
		earliest := recoveryTimes[0]
		summary.NextAccountRecoversAt = modelQuotaDisplayTimePtr(&earliest)
		windowEnd := earliest.Add(5 * time.Minute)
		for _, rt := range recoveryTimes {
			if !rt.After(windowEnd) {
				summary.NextRecoveringAccounts++
			}
		}
	}

	if len(rangesByName) > 0 {
		list := make([]*rangeAcc, 0, len(rangesByName))
		for _, agg := range rangesByName {
			list = append(list, agg)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].seenOrder < list[j].seenOrder })
		summary.WindowRanges = make([]ModelQuotaWindowRange, 0, len(list))
		for _, agg := range list {
			summary.WindowRanges = append(summary.WindowRanges, ModelQuotaWindowRange{
				Window:           agg.name,
				AccountsObserved: agg.count,
				MinUsedPercent:   math.Round(agg.minUsed*10) / 10,
				MaxUsedPercent:   math.Round(agg.maxUsed*10) / 10,
				AvgUsedPercent:   math.Round((agg.sumUsed/float64(agg.count))*10) / 10,
				EarliestResetsAt: modelQuotaDisplayTimePtr(agg.earliest),
				LatestResetsAt:   modelQuotaDisplayTimePtr(agg.latest),
			})
		}
	}
	return summary
}

func buildModelQuotaEvidence(evals []modelQuotaCandidateEval, posture *ModelQuotaBillingPosture, now time.Time) *ModelQuotaEvidence {
	var oldest, newest *time.Time
	hasObserved := false
	for _, ev := range evals {
		if ev.status != modelQuotaAvailable && len(evals) > 1 {
			continue
		}
		if ev.oldestObserved != nil {
			hasObserved = true
			if oldest == nil || ev.oldestObserved.Before(*oldest) {
				cp := *ev.oldestObserved
				oldest = &cp
			}
		}
		if ev.newestObserved != nil {
			hasObserved = true
			if newest == nil || ev.newestObserved.After(*newest) {
				cp := *ev.newestObserved
				newest = &cp
			}
		}
	}
	if !hasObserved {
		// Fall back to all candidates if available accounts had no observations.
		for _, ev := range evals {
			if ev.oldestObserved != nil {
				hasObserved = true
				if oldest == nil || ev.oldestObserved.Before(*oldest) {
					cp := *ev.oldestObserved
					oldest = &cp
				}
			}
			if ev.newestObserved != nil {
				hasObserved = true
				if newest == nil || ev.newestObserved.After(*newest) {
					cp := *ev.newestObserved
					newest = &cp
				}
			}
		}
	}
	if !hasObserved {
		return nil
	}
	out := &ModelQuotaEvidence{
		OldestObservedAt: modelQuotaDisplayTimePtr(oldest),
		NewestObservedAt: modelQuotaDisplayTimePtr(newest),
	}
	if newest != nil {
		age := int64(now.Sub(*newest).Seconds())
		if age < 0 {
			age = 0
		}
		out.AgeSeconds = &age
		isPaygOnly := posture != nil && posture.Mode == modelQuotaBillingModePayg
		if !isPaygOnly && time.Duration(age)*time.Second >= modelQuotaStaleThreshold {
			out.Stale = true
		}
	}
	return out
}

func buildUnavailableDispatchHint(status string, reasons []string, posture *ModelQuotaBillingPosture) *ModelQuotaDispatchHint {
	if status == modelQuotaExhausted && posture != nil &&
		(posture.ExhaustionBehavior == modelQuotaExhaustionSoftOverage || posture.ExhaustionBehavior == modelQuotaExhaustionSoftPossible) {
		return &ModelQuotaDispatchHint{
			Recommendation: modelQuotaRecommendConserve,
			Urgency:        0,
			ReasonCode:     "soft_overage_available",
		}
	}
	reason := "unavailable"
	switch status {
	case modelQuotaUnknown:
		reason = "unknown"
	case modelQuotaExhausted:
		reason = "exhausted"
		for _, r := range reasons {
			if r == "account_rate_limited" {
				reason = "rate_limited_recovering"
				break
			}
		}
	default:
		reason = "blocked"
		for _, r := range reasons {
			switch r {
			case "account_overloaded", "quota_policy_pause", "no_eligible_configured_account", "model_not_supported_on_endpoint":
				reason = r
			}
		}
	}
	return &ModelQuotaDispatchHint{
		Recommendation: modelQuotaRecommendAvoid,
		Urgency:        0,
		ReasonCode:     reason,
	}
}

func buildModelQuotaDispatchHint(
	status string,
	reasons []string,
	evals []modelQuotaCandidateEval,
	selected *modelQuotaCandidateEval,
	posture *ModelQuotaBillingPosture,
	concurrency *ModelQuotaConcurrency,
	poolSummary *ModelQuotaPoolSummary,
	now time.Time,
) *ModelQuotaDispatchHint {
	if status != modelQuotaAvailable {
		return buildUnavailableDispatchHint(status, reasons, posture)
	}

	// Find the highest-urgency active periodic burn opportunity across available accounts.
	var bestUrgent *modelQuotaCandidateEval
	allColdOrPayg := true
	allPayg := true
	for i := range evals {
		ev := &evals[i]
		if ev.status != modelQuotaAvailable {
			continue
		}
		if ev.isPeriodic {
			allPayg = false
			if !ev.isColdWindow {
				allColdOrPayg = false
			}
		}
		if ev.hasSmartScore && ev.isPeriodic && !ev.smartScore.IsColdDeferred &&
			ev.smartScore.WinningWindow != "" && ev.smartScore.WinningResetInSeconds > 0 {
			if bestUrgent == nil || ev.smartScore.Urgency > bestUrgent.smartScore.Urgency {
				bestUrgent = ev
			}
		}
	}

	urgency := 0.0
	if bestUrgent != nil {
		urgency = bestUrgent.smartScore.Urgency
	} else if selected != nil && selected.hasSmartScore {
		urgency = selected.smartScore.Urgency
	}

	if concurrency != nil && concurrency.Saturated {
		return &ModelQuotaDispatchHint{
			Recommendation: modelQuotaRecommendTight,
			Urgency:        urgency,
			ReasonCode:     "concurrency_saturated",
		}
	}

	if bestUrgent != nil && bestUrgent.smartScore.Urgency >= 0.60 && bestUrgent.smartScore.EffectiveRemainingPct >= 10 {
		resetsMin := int((bestUrgent.smartScore.WinningResetInSeconds + 59) / 60)
		reasonCode := bestUrgent.smartScore.ReasonCode
		if reasonCode == "" {
			reasonCode = "expiring_soon"
		}
		burnableRem := bestUrgent.smartScore.WinningRemainingPct
		if bestUrgent.smartScore.EffectiveRemainingPct >= 0 && bestUrgent.smartScore.EffectiveRemainingPct < burnableRem {
			burnableRem = bestUrgent.smartScore.EffectiveRemainingPct
		}
		return &ModelQuotaDispatchHint{
			Recommendation: modelQuotaRecommendPreferDrain,
			Urgency:        bestUrgent.smartScore.Urgency,
			ReasonCode:     reasonCode,
			BurnOpportunity: &ModelQuotaBurnOpportunity{
				Window:           bestUrgent.smartScore.WinningWindow,
				RemainingPercent: burnableRem,
				ResetsInMinutes:  resetsMin,
			},
		}
	}

	// Tight utilization check: observed accounts have very little remaining headroom.
	if poolSummary != nil && poolSummary.ObservedAccounts > 0 && poolSummary.UnobservedAccounts == 0 && poolSummary.RemainingCapacityEquiv <= 0.15 {
		return &ModelQuotaDispatchHint{
			Recommendation: modelQuotaRecommendTight,
			Urgency:        urgency,
			ReasonCode:     "high_utilization",
		}
	}
	if concurrency != nil && !concurrency.Unlimited && concurrency.Available <= 1 && concurrency.InUse > 0 {
		return &ModelQuotaDispatchHint{
			Recommendation: modelQuotaRecommendTight,
			Urgency:        urgency,
			ReasonCode:     "low_concurrency",
		}
	}

	if allPayg && posture != nil && posture.Mode == modelQuotaBillingModePayg {
		return &ModelQuotaDispatchHint{
			Recommendation: modelQuotaRecommendConserve,
			Urgency:        urgency,
			ReasonCode:     "payg_only",
		}
	}
	if allColdOrPayg && poolSummary != nil && poolSummary.ColdWindowAccounts > 0 {
		return &ModelQuotaDispatchHint{
			Recommendation: modelQuotaRecommendConserve,
			Urgency:        urgency,
			ReasonCode:     "cold_window_only",
		}
	}

	_ = now
	return &ModelQuotaDispatchHint{
		Recommendation: modelQuotaRecommendNormal,
		Urgency:        urgency,
		ReasonCode:     "healthy",
	}
}

func modelQuotaProviderFamily(candidates []modelQuotaCandidate, fallbackPlatform string) string {
	platforms := make(map[string]bool)
	for _, c := range candidates {
		p := c.targetPlatform
		if c.account != nil {
			if c.account.IsBedrock() {
				p = "bedrock"
			} else if c.account.Platform != "" {
				p = c.account.Platform
			}
		}
		if fam := normalizeProviderFamily(p); fam != "" {
			platforms[fam] = true
		}
	}
	if len(platforms) == 0 {
		return normalizeProviderFamily(fallbackPlatform)
	}
	if len(platforms) == 1 {
		for fam := range platforms {
			return fam
		}
	}
	return "mixed"
}

func normalizeProviderFamily(platform string) string {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case PlatformAnthropic:
		return PlatformAnthropic
	case PlatformOpenAI:
		return PlatformOpenAI
	case PlatformGemini:
		return PlatformGemini
	case PlatformAntigravity:
		return PlatformAntigravity
	case PlatformGrok:
		return PlatformGrok
	case "bedrock":
		return "bedrock"
	case PlatformOllamaCloud:
		return PlatformOllamaCloud
	case PlatformKimi, PlatformZhipu, PlatformMiniMax, PlatformOpenCodeGo, PlatformCommandCode, PlatformCline:
		return "cn_coding"
	default:
		return ""
	}
}

// modelQuotaSharedPoolFingerprint builds a deterministic, internal-only pool key
// so models sharing the same backing accounts/quota scope receive the same anonymous pool_id.
func modelQuotaSharedPoolFingerprint(candidates []modelQuotaCandidate, fallbackPlatform string) string {
	if len(candidates) == 0 {
		return ""
	}
	accIDs := make([]int64, 0, len(candidates))
	seen := make(map[int64]bool, len(candidates))
	allAG := true
	allGrok := true
	agScope := ""
	grokScope := ""
	for _, c := range candidates {
		if c.account == nil {
			continue
		}
		if !seen[c.account.ID] {
			seen[c.account.ID] = true
			accIDs = append(accIDs, c.account.ID)
		}
		if c.account.Platform != PlatformAntigravity {
			allAG = false
		} else if agScope == "" && c.upstreamModel != "" {
			agScope = normalizeAntigravityModelName(c.upstreamModel)
		}
		if c.account.Platform != PlatformGrok {
			allGrok = false
		} else if grokScope == "" && c.upstreamModel != "" {
			grokScope = xai.ResolveGrokTextResponsesModelID(c.upstreamModel)
		}
	}
	if len(accIDs) == 0 {
		return ""
	}
	sort.Slice(accIDs, func(i, j int) bool { return accIDs[i] < accIDs[j] })
	var sb strings.Builder
	sb.WriteString(modelQuotaProviderFamily(candidates, fallbackPlatform))
	sb.WriteByte('|')
	for i, id := range accIDs {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(strconv.FormatInt(id, 10))
	}
	if allAG && agScope != "" {
		sb.WriteString("|ag:")
		sb.WriteString(agScope)
	} else if allGrok && grokScope != "" {
		sb.WriteString("|grok:")
		sb.WriteString(grokScope)
	}
	return sb.String()
}

type modelQuotaPoolBucket struct {
	poolID           string
	providerFamily   string
	models           []string
	modelSet         map[string]bool
	candidatesByID   map[int64]modelQuotaCandidate
	candidateOrder   []int64
	routingStrategy  string
	smartRoutingCfg  SmartRoutingConfig
	concurrencyValid bool
	targetPlatform   string
	requestedModel   string
}

type modelQuotaPoolRegistry struct {
	byFingerprint map[string]*modelQuotaPoolBucket
	order         []*modelQuotaPoolBucket
}

func newModelQuotaPoolRegistry() *modelQuotaPoolRegistry {
	return &modelQuotaPoolRegistry{
		byFingerprint: make(map[string]*modelQuotaPoolBucket),
	}
}

func (r *modelQuotaPoolRegistry) register(
	modelID string,
	candidates []modelQuotaCandidate,
	opts modelQuotaAggregateOptions,
	now time.Time,
) string {
	fp := modelQuotaSharedPoolFingerprint(candidates, opts.targetPlatform)
	if fp == "" {
		return ""
	}
	bucket, ok := r.byFingerprint[fp]
	if !ok {
		poolID := fmt.Sprintf("pool_%d", len(r.order)+1)
		bucket = &modelQuotaPoolBucket{
			poolID:           poolID,
			providerFamily:   modelQuotaProviderFamily(candidates, opts.targetPlatform),
			modelSet:         make(map[string]bool),
			candidatesByID:   make(map[int64]modelQuotaCandidate),
			routingStrategy:  opts.routingStrategy,
			smartRoutingCfg:  opts.smartRoutingCfg,
			concurrencyValid: opts.concurrencyEvaluated,
			targetPlatform:   opts.targetPlatform,
			requestedModel:   opts.requestedModel,
		}
		r.byFingerprint[fp] = bucket
		r.order = append(r.order, bucket)
	}
	if modelID != "" && !bucket.modelSet[modelID] {
		bucket.modelSet[modelID] = true
		bucket.models = append(bucket.models, modelID)
	}
	for _, c := range candidates {
		if c.account == nil {
			continue
		}
		existing, exists := bucket.candidatesByID[c.account.ID]
		if !exists {
			bucket.candidateOrder = append(bucket.candidateOrder, c.account.ID)
			bucket.candidatesByID[c.account.ID] = c
			continue
		}
		// Keep the higher-availability candidate snapshot when one model in the shared
		// pool has a model-specific limit while sibling models remain schedulable.
		curStatus, _, _ := modelQuotaCandidateStatus(existing, now)
		newStatus, _, _ := modelQuotaCandidateStatus(c, now)
		if modelQuotaStatusPriority(newStatus) > modelQuotaStatusPriority(curStatus) {
			bucket.candidatesByID[c.account.ID] = c
		}
	}
	return bucket.poolID
}

func (r *modelQuotaPoolRegistry) overviews(ids modelQuotaPoolIDs, now time.Time) []ModelQuotaPoolOverview {
	if len(r.order) == 0 {
		return nil
	}
	out := make([]ModelQuotaPoolOverview, 0, len(r.order))
	for _, bucket := range r.order {
		cands := make([]modelQuotaCandidate, 0, len(bucket.candidateOrder))
		for _, id := range bucket.candidateOrder {
			cands = append(cands, bucket.candidatesByID[id])
		}
		agg := aggregateModelQuotaEnriched(cands, modelQuotaAggregateOptions{
			routingStrategy:      bucket.routingStrategy,
			smartRoutingCfg:      bucket.smartRoutingCfg,
			concurrencyEvaluated: bucket.concurrencyValid,
			targetPlatform:       bucket.targetPlatform,
			requestedModel:       bucket.requestedModel,
		}, ids, now)
		out = append(out, ModelQuotaPoolOverview{
			PoolID:            bucket.poolID,
			ProviderFamily:    bucket.providerFamily,
			Models:            bucket.models,
			Status:            agg.Status,
			RecoversAt:        agg.RecoversAt,
			AccountsAvailable: agg.AccountsAvailable,
			AccountsTotal:     agg.AccountsTotal,
			AccountsBreakdown: agg.AccountsBreakdown,
			Concurrency:       agg.Concurrency,
			PoolSummary:       agg.PoolSummary,
			BillingPosture:    agg.BillingPosture,
			DispatchHint:      agg.DispatchHint,
			Evidence:          agg.Evidence,
		})
	}
	return out
}

func removeModelQuotaUnevaluated(admission *ModelQuotaKeyAdmission, target string) {
	if admission == nil || len(admission.Unevaluated) == 0 {
		return
	}
	filtered := make([]string, 0, len(admission.Unevaluated))
	for _, item := range admission.Unevaluated {
		if item != target {
			filtered = append(filtered, item)
		}
	}
	admission.Unevaluated = filtered
}
