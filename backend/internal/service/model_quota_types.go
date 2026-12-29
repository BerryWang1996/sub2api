package service

import (
	"encoding/json"
	"time"
)

const (
	modelQuotaSchemaVersion  = 1
	modelQuotaSchemaRevision = 2
	modelQuotaOutputField    = "sub2api_quota"

	// ModelQuotaEndpointAll requests a unified cross-endpoint quota view.
	ModelQuotaEndpointAll = "all"

	modelQuotaAvailable  = "available"
	modelQuotaExhausted  = "exhausted"
	modelQuotaBlocked    = "blocked"
	modelQuotaUnknown    = "unknown"
	modelQuotaNotBlocked = "not_blocked_by_observed_limits"

	modelQuotaBillingModePeriodic = "periodic"
	modelQuotaBillingModePayg     = "payg"
	modelQuotaBillingModeHybrid   = "hybrid"
	modelQuotaBillingModeUnknown  = "unknown"

	modelQuotaExhaustionHard         = "hard"
	modelQuotaExhaustionSoftOverage  = "soft_overage"
	modelQuotaExhaustionSoftPossible = "soft_possible"
	modelQuotaExhaustionNone         = "none"

	modelQuotaRecommendPreferDrain = "prefer_drain"
	modelQuotaRecommendNormal      = "normal"
	modelQuotaRecommendConserve    = "conserve"
	modelQuotaRecommendTight       = "tight"
	modelQuotaRecommendAvoid       = "avoid"

	modelQuotaStaleThreshold = 2 * time.Hour
)

type ModelQuotaResponse struct {
	Object string                       `json:"object"`
	Data   []map[string]json.RawMessage `json:"data"`
	Quota  ModelQuotaEnvelope           `json:"sub2api_quota"`
}

type ModelQuotaEnvelope struct {
	SchemaVersion   int                      `json:"schema_version"`
	SchemaRevision  int                      `json:"schema_revision,omitempty"`
	Endpoint        string                   `json:"endpoint"`
	QueriedAt       time.Time                `json:"queried_at"`
	RoutingStrategy string                   `json:"routing_strategy,omitempty"`
	KeyAdmission    ModelQuotaKeyAdmission   `json:"key_admission"`
	Pools           []ModelQuotaPoolOverview `json:"pools,omitempty"`
}

type ModelQuotaModel struct {
	Status             string                               `json:"status"`
	RecoversAt         *time.Time                           `json:"recovers_at"`
	AccountsAvailable  int                                  `json:"accounts_available"`
	AccountsTotal      int                                  `json:"accounts_total"`
	Windows            []ModelQuotaWindow                   `json:"windows"`
	Reasons            []string                             `json:"reasons,omitempty"`
	SharedPoolID       string                               `json:"shared_pool_id,omitempty"`
	ProviderFamily     string                               `json:"provider_family,omitempty"`
	SupportedEndpoints []string                             `json:"supported_endpoints,omitempty"`
	AccountsBreakdown  *ModelQuotaAccountsBreakdown         `json:"accounts_breakdown,omitempty"`
	Concurrency        *ModelQuotaConcurrency               `json:"concurrency,omitempty"`
	PoolSummary        *ModelQuotaPoolSummary               `json:"pool_summary,omitempty"`
	BillingPosture     *ModelQuotaBillingPosture            `json:"billing_posture,omitempty"`
	DispatchHint       *ModelQuotaDispatchHint              `json:"dispatch_hint,omitempty"`
	Evidence           *ModelQuotaEvidence                  `json:"evidence,omitempty"`
	Endpoints          map[string]ModelQuotaEndpointSummary `json:"endpoints,omitempty"`
}

type ModelQuotaAccountsBreakdown struct {
	Available         int `json:"available"`
	RateLimited       int `json:"rate_limited"`
	Exhausted         int `json:"exhausted"`
	SoftExhausted     int `json:"soft_exhausted"`
	Overloaded        int `json:"overloaded"`
	PolicyPaused      int `json:"policy_paused"`
	TempUnschedulable int `json:"temp_unschedulable"`
	Unknown           int `json:"unknown"`
}

type ModelQuotaConcurrency struct {
	InUse                int  `json:"in_use"`
	Limit                int  `json:"limit"`
	Available            int  `json:"available"`
	Waiting              int  `json:"waiting,omitempty"`
	AccountsWithFreeSlot int  `json:"accounts_with_free_slot"`
	Unlimited            bool `json:"unlimited,omitempty"`
	Saturated            bool `json:"saturated"`
}

type ModelQuotaWindowRange struct {
	Window           string     `json:"window"`
	AccountsObserved int        `json:"accounts_observed"`
	MinUsedPercent   float64    `json:"min_used_percent"`
	MaxUsedPercent   float64    `json:"max_used_percent"`
	AvgUsedPercent   float64    `json:"avg_used_percent"`
	EarliestResetsAt *time.Time `json:"earliest_resets_at,omitempty"`
	LatestResetsAt   *time.Time `json:"latest_resets_at,omitempty"`
}

type ModelQuotaPoolSummary struct {
	RemainingCapacityEquiv float64                 `json:"remaining_capacity_equiv"`
	ObservedAccounts       int                     `json:"observed_accounts"`
	UnobservedAccounts     int                     `json:"unobserved_accounts"`
	ColdWindowAccounts     int                     `json:"cold_window_accounts"`
	NextAccountRecoversAt  *time.Time              `json:"next_account_recovers_at,omitempty"`
	NextRecoveringAccounts int                     `json:"next_recovering_accounts,omitempty"`
	WindowRanges           []ModelQuotaWindowRange `json:"window_ranges,omitempty"`
}

type ModelQuotaBillingPosture struct {
	Mode               string `json:"mode"`
	ExhaustionBehavior string `json:"exhaustion_behavior"`
	HasPeriodic        bool   `json:"has_periodic"`
	HasPaygFallback    bool   `json:"has_payg_fallback"`
	HasOverageCredits  bool   `json:"has_overage_credits"`
}

type ModelQuotaBurnOpportunity struct {
	Window           string  `json:"window"`
	RemainingPercent float64 `json:"remaining_percent"`
	ResetsInMinutes  int     `json:"resets_in_minutes"`
}

type ModelQuotaDispatchHint struct {
	Recommendation  string                     `json:"recommendation"`
	Urgency         float64                    `json:"urgency"`
	ReasonCode      string                     `json:"reason_code"`
	BurnOpportunity *ModelQuotaBurnOpportunity `json:"burn_opportunity,omitempty"`
}

type ModelQuotaEvidence struct {
	OldestObservedAt *time.Time `json:"oldest_observed_at,omitempty"`
	NewestObservedAt *time.Time `json:"newest_observed_at,omitempty"`
	AgeSeconds       *int64     `json:"age_seconds,omitempty"`
	Stale            bool       `json:"stale"`
}

type ModelQuotaEndpointSummary struct {
	Status            string `json:"status"`
	AccountsAvailable int    `json:"accounts_available"`
	AccountsTotal     int    `json:"accounts_total"`
	SharedPoolID      string `json:"shared_pool_id,omitempty"`
	Recommendation    string `json:"recommendation,omitempty"`
}

type ModelQuotaPoolOverview struct {
	PoolID            string                       `json:"pool_id"`
	ProviderFamily    string                       `json:"provider_family"`
	Models            []string                     `json:"models"`
	Status            string                       `json:"status"`
	RecoversAt        *time.Time                   `json:"recovers_at,omitempty"`
	AccountsAvailable int                          `json:"accounts_available"`
	AccountsTotal     int                          `json:"accounts_total"`
	AccountsBreakdown *ModelQuotaAccountsBreakdown `json:"accounts_breakdown,omitempty"`
	Concurrency       *ModelQuotaConcurrency       `json:"concurrency,omitempty"`
	PoolSummary       *ModelQuotaPoolSummary       `json:"pool_summary,omitempty"`
	BillingPosture    *ModelQuotaBillingPosture    `json:"billing_posture,omitempty"`
	DispatchHint      *ModelQuotaDispatchHint      `json:"dispatch_hint,omitempty"`
	Evidence          *ModelQuotaEvidence          `json:"evidence,omitempty"`
}

type ModelQuotaWindow struct {
	Window      string     `json:"window"`
	UsedPercent float64    `json:"used_percent"`
	Pool        string     `json:"pool"`
	ResetsAt    *time.Time `json:"resets_at"`
	ObservedAt  *time.Time `json:"observed_at"`
}

type ModelQuotaAdmissionWindow struct {
	Window      string     `json:"window"`
	UsedPercent float64    `json:"used_percent"`
	ResetsAt    *time.Time `json:"resets_at,omitempty"`
}

type ModelQuotaKeyAdmission struct {
	Status        string                      `json:"status"`
	Reasons       []string                    `json:"reasons"`
	Unevaluated   []string                    `json:"unevaluated"`
	NotApplicable []string                    `json:"not_applicable,omitempty"`
	Recovery      *ModelQuotaRecovery         `json:"recovery"`
	UsageWindows  []ModelQuotaAdmissionWindow `json:"usage_windows,omitempty"`
}

type ModelQuotaRecovery struct {
	At          time.Time `json:"at"`
	InMinutes   int       `json:"in_minutes"`
	Conditional bool      `json:"conditional"`
}

type modelQuotaConstraint struct {
	identity    string
	window      string
	usedPercent *float64
	observedAt  *time.Time
	resetsAt    *time.Time
	exhausted   bool
	reason      string
}

type modelQuotaConstraintSet struct {
	windows  []modelQuotaConstraint
	reasons  []string
	complete bool
}

func (s *modelQuotaConstraintSet) merge(other modelQuotaConstraintSet) {
	s.windows = append(s.windows, other.windows...)
	s.reasons = append(s.reasons, other.reasons...)
	s.complete = s.complete && other.complete
}

type modelQuotaCandidate struct {
	account        *Account
	targetPlatform string
	upstreamModel  string
	constraints    modelQuotaConstraintSet
	cooldownUntil  *time.Time
	blockedReason  string
	blockedUntil   *time.Time
	agUsage        *UsageInfo
	loadInfo       *AccountLoadInfo
	hasLoadInfo    bool
}

var modelQuotaDisplayZone = time.FixedZone("UTC+08:00", 8*60*60)

func modelQuotaDisplayTime(t time.Time) time.Time {
	return t.In(modelQuotaDisplayZone)
}

func modelQuotaDisplayTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	formatted := modelQuotaDisplayTime(*t)
	return &formatted
}

func timePtrIfSet(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func newModelQuotaRecovery(now, at time.Time) *ModelQuotaRecovery {
	if !at.After(now) {
		return nil
	}
	diff := at.Sub(now)
	minutes := int(diff / time.Minute)
	if diff%time.Minute != 0 {
		minutes++
	}
	return &ModelQuotaRecovery{At: modelQuotaDisplayTime(at), InMinutes: minutes, Conditional: true}
}
