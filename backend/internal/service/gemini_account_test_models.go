package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/gemini"
	"github.com/Wei-Shaw/sub2api/internal/pkg/geminicli"
)

// FetchGeminiAPIKeyTestModels reads the account's catalog without issuing a generation request.
func (s *AccountTestService) FetchGeminiAPIKeyTestModels(ctx context.Context, account *Account) ([]geminicli.Model, error) {
	if s == nil || s.httpUpstream == nil || account == nil || !account.IsGemini() || account.Type != AccountTypeAPIKey {
		return nil, errors.New("Gemini API key model discovery is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := s.buildGeminiUpstreamModelsRequest(ctx, account)
	if err != nil {
		return nil, err
	}
	query := req.URL.Query()
	query.Set("pageSize", "1000")
	catalog := make(map[string]string)
	seenTokens := make(map[string]bool)
	const maxPages = 20
	for range maxPages {
		pageReq := req.Clone(ctx)
		pageReq.URL.RawQuery = query.Encode()
		body, err := s.readUpstreamModelsResponse(pageReq, account)
		if err != nil {
			return nil, err
		}
		var page *struct {
			Models        []gemini.Model  `json:"models"`
			NextPageToken string          `json:"nextPageToken"`
			Error         json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(body, &page); err != nil || page == nil || len(page.Error) > 0 {
			return nil, errors.New("invalid Gemini model list response")
		}
		for _, model := range page.Models {
			id, ok := strings.CutPrefix(model.Name, "models/")
			if !ok || !isSafeUpstreamPathSegment(id) {
				continue
			}
			if slices.Contains(model.SupportedGenerationMethods, "generateContent") || slices.Contains(model.SupportedGenerationMethods, "streamGenerateContent") {
				catalog[id] = model.DisplayName
			}
		}
		if page.NextPageToken == "" {
			return geminiTestModelChoices(account, catalog), nil
		}
		if seenTokens[page.NextPageToken] {
			return nil, errors.New("repeated Gemini model list page token")
		}
		seenTokens[page.NextPageToken] = true
		query.Set("pageToken", page.NextPageToken)
	}
	return nil, errors.New("Gemini model list page limit exceeded")
}

func geminiTestModelChoices(account *Account, catalog map[string]string) []geminicli.Model {
	mapping := account.GetModelMapping()
	// Exact aliases can be absent from the catalog. Wildcards can only be offered
	// as concrete request IDs, resolved the same way as the test itself.
	candidates := make(map[string]bool, len(catalog)+len(mapping))
	for id := range catalog {
		candidates[id] = true
	}
	for alias := range mapping {
		if alias != "" && !strings.Contains(alias, "*") {
			candidates[alias] = true
		}
	}
	result := make([]geminicli.Model, 0, len(candidates))
	for id := range candidates {
		target, matched := account.ResolveMappedModel(id)
		label, exists := catalog[target]
		if !exists || (len(mapping) > 0 && !matched) {
			continue
		}
		if label == "" {
			label = target
		}
		if label != id {
			label += " (" + id + ")"
		}
		result = append(result, geminicli.Model{ID: id, Type: "model", DisplayName: label})
	}
	slices.SortFunc(result, func(a, b geminicli.Model) int { return strings.Compare(a.ID, b.ID) })
	return result
}
