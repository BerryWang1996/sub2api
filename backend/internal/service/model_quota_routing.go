package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const (
	modelQuotaMaxModels       = 200
	modelQuotaMaxAccounts     = 500
	modelQuotaMaxCombinations = 2000
	modelQuotaMaxBytes        = 1 << 20
)

var (
	ErrModelQuotaResultTooLarge = infraerrors.ServiceUnavailable("quota_result_too_large", "Model quota result exceeds the response limit")
	ErrModelQuotaCatalogBudget  = infraerrors.ServiceUnavailable("catalog_budget_exceeded", "Model quota catalog exceeds the configuration limit")
	ErrModelQuotaFieldConflict  = infraerrors.ServiceUnavailable("quota_catalog_field_conflict", "Model quota would overwrite model catalog metadata")
)

var modelQuotaEndpoints = []string{CompositeRouteEndpointMessages, CompositeRouteEndpointChatCompletions, CompositeRouteEndpointResponses, CompositeRouteEndpointGemini}

// Canonical preference order when selecting a primary view under endpoint=all.
var modelQuotaEndpointPreference = []string{CompositeRouteEndpointMessages, CompositeRouteEndpointResponses, CompositeRouteEndpointChatCompletions, CompositeRouteEndpointGemini}

type modelQuotaPlannedRoute struct {
	endpoint           string
	decision           *CompositeRouteDecision
	candidates         []modelQuotaCandidate
	reason             string
	readFailed         bool
	effectiveStrategy  string
	supportedEndpoints []string
	endpointRoutes     []*modelQuotaPlannedRoute
}

// GetModelsWithQuota summarizes configured routes and their most useful candidate.
func (s *GatewayService) GetModelsWithQuota(ctx context.Context, key *APIKey, subscription *UserSubscription, endpoint string) (*ModelQuotaResponse, error) {
	if s == nil || key == nil || key.Group == nil || key.GroupID == nil || key.Group.ID != *key.GroupID || key.Group.ID <= 0 || !key.Group.IsActive() {
		return nil, errors.New("model quota requires an authorized source group")
	}
	if key.Group.AIRouting || key.Group.Platform == PlatformOpenAI && key.Group.CodexModelsManifestConfig.Enabled {
		return nil, errors.New("model quota does not support the group's model catalog")
	}
	if endpoint == "" {
		endpoint = CompositeRouteEndpointMessages
	}
	if endpoint != ModelQuotaEndpointAll && !slices.Contains(modelQuotaEndpoints, endpoint) {
		return nil, errors.New("model quota endpoint is invalid")
	}
	reader, ok := s.accountRepo.(ModelQuotaRoutingReader)
	if !ok {
		return nil, errors.New("model quota configuration reader is unavailable")
	}
	inventory, err := reader.ReadModelQuotaCatalog(ctx, key.Group.ID, key.Group.Platform == PlatformComposite)
	if err != nil {
		return nil, err
	}
	entries, err := modelQuotaCatalog(key.Group, inventory)
	if err != nil {
		return nil, err
	}
	planned, groupIDs, pinIDs, platforms := planModelQuotaRoutes(key.Group, inventory, entries, endpoint)
	now := time.Now()
	admission, platformConstraints := s.billingCacheService.ReadModelQuotaBilling(ctx, key, subscription, platforms, now)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	smartCfg := DefaultSmartRoutingConfig()
	if s.settingService != nil {
		smartCfg = s.settingService.GetSmartRoutingConfig(ctx)
	} else if s.rateLimitService != nil {
		smartCfg = s.rateLimitService.GetSmartRoutingConfig(ctx)
	}
	groupStrategy := ResolveEffectiveRoutingStrategy(key.Group, smartCfg)
	concurrencyEvaluated := s.populateModelQuotaRoutes(ctx, reader, key, groupIDs, pinIDs, platformConstraints, planned, smartCfg, now)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if concurrencyEvaluated {
		removeModelQuotaUnevaluated(&admission, "concurrency")
	}
	return renderModelQuotaResponse(entries, planned, admission, endpoint, groupStrategy, smartCfg, concurrencyEvaluated, now)
}

func planModelQuotaRoutes(group *Group, inventory ModelQuotaCatalogInventory, entries []modelQuotaCatalogEntry, endpoint string) ([]modelQuotaPlannedRoute, []int64, []int64, []string) {
	planned := make([]modelQuotaPlannedRoute, len(entries))
	groups := make(map[int64]bool)
	pins := make(map[int64]bool)
	platforms := make(map[string]bool)
	var groupIDs, pinIDs []int64
	var quotaPlatforms []string

	recordDecision := func(d *CompositeRouteDecision) {
		if d == nil {
			return
		}
		groupID := group.ID
		if d.TargetGroupID != nil {
			groupID = *d.TargetGroupID
		}
		if d.TargetAccountID != nil {
			if id := *d.TargetAccountID; !pins[id] {
				pins[id] = true
				pinIDs = append(pinIDs, id)
			}
		} else if !groups[groupID] {
			groups[groupID] = true
			groupIDs = append(groupIDs, groupID)
		}
		if !platforms[d.TargetPlatform] {
			platforms[d.TargetPlatform] = true
			quotaPlatforms = append(quotaPlatforms, d.TargetPlatform)
		}
	}

	for i, entry := range entries {
		if i >= modelQuotaMaxModels {
			planned[i] = modelQuotaPlannedRoute{endpoint: endpoint, reason: "quota_budget_exceeded", readFailed: true}
			continue
		}
		// Compute supported endpoints across all 4 concrete endpoints (pure in-memory).
		supported := make([]string, 0, len(modelQuotaEndpoints))
		byEndpoint := make(map[string]modelQuotaPlannedRoute, len(modelQuotaEndpoints))
		for _, ep := range modelQuotaEndpoints {
			r := planModelQuotaRoute(group, inventory, entry.id, ep)
			r.endpoint = ep
			byEndpoint[ep] = r
			if r.decision != nil {
				supported = append(supported, ep)
			}
		}

		if endpoint == ModelQuotaEndpointAll {
			root := modelQuotaPlannedRoute{
				endpoint:           ModelQuotaEndpointAll,
				supportedEndpoints: supported,
			}
			if len(supported) == 0 {
				root.reason = "model_not_supported_on_endpoint"
				// Preserve non-default reasons (e.g. no_model_route, invalid_route_destination) when present.
				if msgRoute, ok := byEndpoint[CompositeRouteEndpointMessages]; ok && msgRoute.reason != "" {
					root.reason = msgRoute.reason
					root.readFailed = msgRoute.readFailed
				}
				planned[i] = root
				continue
			}
			for _, ep := range modelQuotaEndpointPreference {
				child, ok := byEndpoint[ep]
				if !ok || child.decision == nil {
					continue
				}
				childCopy := child
				root.endpointRoutes = append(root.endpointRoutes, &childCopy)
				recordDecision(childCopy.decision)
			}
			planned[i] = root
			continue
		}

		route := byEndpoint[endpoint]
		route.supportedEndpoints = supported
		planned[i] = route
		recordDecision(route.decision)
	}
	return planned, groupIDs, pinIDs, quotaPlatforms
}

func renderModelQuotaResponse(
	entries []modelQuotaCatalogEntry,
	planned []modelQuotaPlannedRoute,
	admission ModelQuotaKeyAdmission,
	endpoint string,
	groupStrategy string,
	smartCfg SmartRoutingConfig,
	concurrencyEvaluated bool,
	now time.Time,
) (*ModelQuotaResponse, error) {
	response := &ModelQuotaResponse{
		Object: "list",
		Data:   make([]map[string]json.RawMessage, 0, len(entries)),
		Quota: ModelQuotaEnvelope{
			SchemaVersion:   modelQuotaSchemaVersion,
			SchemaRevision:  modelQuotaSchemaRevision,
			Endpoint:        endpoint,
			QueriedAt:       modelQuotaDisplayTime(now),
			RoutingStrategy: groupStrategy,
			KeyAdmission:    admission,
		},
	}
	ids := make(modelQuotaPoolIDs)
	poolRegistry := newModelQuotaPoolRegistry()
	quotaBytes := 0
	for i, entry := range entries {
		route := planned[i]
		var model ModelQuotaModel

		if endpoint == ModelQuotaEndpointAll && len(route.endpointRoutes) > 0 {
			endpointsSummary := make(map[string]ModelQuotaEndpointSummary, len(route.endpointRoutes))
			var bestModel *ModelQuotaModel
			bestPriority := -1
			bestAvail := -1

			for _, child := range route.endpointRoutes {
				childModel := evaluateRenderedRoute(entry.id, *child, groupStrategy, smartCfg, concurrencyEvaluated, ids, poolRegistry, now)
				rec := ""
				if childModel.DispatchHint != nil {
					rec = childModel.DispatchHint.Recommendation
				}
				endpointsSummary[child.endpoint] = ModelQuotaEndpointSummary{
					Status:            childModel.Status,
					AccountsAvailable: childModel.AccountsAvailable,
					AccountsTotal:     childModel.AccountsTotal,
					SharedPoolID:      childModel.SharedPoolID,
					Recommendation:    rec,
				}
				p := modelQuotaStatusPriority(childModel.Status)
				if bestModel == nil || p > bestPriority || (p == bestPriority && childModel.AccountsAvailable > bestAvail) {
					cp := childModel
					bestModel = &cp
					bestPriority = p
					bestAvail = childModel.AccountsAvailable
				}
			}
			model = *bestModel
			model.SupportedEndpoints = route.supportedEndpoints
			model.Endpoints = endpointsSummary
		} else {
			model = evaluateRenderedRoute(entry.id, route, groupStrategy, smartCfg, concurrencyEvaluated, ids, poolRegistry, now)
			model.SupportedEndpoints = route.supportedEndpoints
		}

		encoded, err := json.Marshal(model)
		if err != nil {
			return nil, err
		}
		quotaBytes += len(encoded)
		if quotaBytes > modelQuotaMaxBytes {
			return nil, ErrModelQuotaResultTooLarge
		}
		entry.row[modelQuotaOutputField] = encoded
		response.Data = append(response.Data, entry.row)
	}

	if pools := poolRegistry.overviews(ids, now); len(pools) > 0 {
		encodedPools, err := json.Marshal(pools)
		if err != nil {
			return nil, err
		}
		quotaBytes += len(encodedPools)
		if quotaBytes > modelQuotaMaxBytes {
			return nil, ErrModelQuotaResultTooLarge
		}
		response.Quota.Pools = pools
	}
	return response, nil
}

func evaluateRenderedRoute(
	modelID string,
	route modelQuotaPlannedRoute,
	fallbackStrategy string,
	smartCfg SmartRoutingConfig,
	concurrencyEvaluated bool,
	ids modelQuotaPoolIDs,
	poolRegistry *modelQuotaPoolRegistry,
	now time.Time,
) ModelQuotaModel {
	unknown := ""
	if route.readFailed {
		unknown = route.reason
	}
	strategy := route.effectiveStrategy
	if strategy == "" {
		strategy = fallbackStrategy
	}
	targetPlatform := ""
	if route.decision != nil {
		targetPlatform = route.decision.TargetPlatform
	}
	opts := modelQuotaAggregateOptions{
		unobserved:           unknown,
		routingStrategy:      strategy,
		smartRoutingCfg:      smartCfg,
		concurrencyEvaluated: concurrencyEvaluated,
		targetPlatform:       targetPlatform,
		requestedModel:       modelID,
	}
	model := aggregateModelQuotaEnriched(route.candidates, opts, ids, now)
	if route.reason != "" && !route.readFailed {
		model.Reasons = uniqueModelQuotaStrings(append(model.Reasons, route.reason))
		if model.Status != modelQuotaAvailable {
			model.DispatchHint = buildUnavailableDispatchHint(model.Status, model.Reasons, model.BillingPosture)
		}
	}
	if poolID := poolRegistry.register(modelID, route.candidates, opts, now); poolID != "" {
		model.SharedPoolID = poolID
	}
	return model
}
