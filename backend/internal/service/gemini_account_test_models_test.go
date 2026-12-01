package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/geminicli"
	"github.com/stretchr/testify/require"
)

func TestGeminiAPIKeyTestModelsPaginatesWithSelectedKey(t *testing.T) {
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		vertexModelsJSONResponse(200, `{"models":[
			{"name":"models/flash","supportedGenerationMethods":["generateContent"],"displayName":"Flash"},
			{"name":"models/embed","supportedGenerationMethods":["embedContent"]},
			{"name":"models/unsafe/path","supportedGenerationMethods":["generateContent"]}
		],"nextPageToken":"next/+"}`),
		vertexModelsJSONResponse(200, `{"models":[
			{"name":"models/flash","supportedGenerationMethods":["generateContent"],"displayName":"Flash"},
			{"name":"models/new","supportedGenerationMethods":["streamGenerateContent"]},
			{"name":"models/no-methods"}
		]}`),
		vertexModelsJSONResponse(200, `{"models":[{"name":"models/other","supportedGenerationMethods":["generateContent"]}]}`),
	}}
	svc := &AccountTestService{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}
	account := &Account{ID: 11, Platform: PlatformGemini, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"api_key": "key-one", "base_url": "https://example.com/gemini/v1beta",
	}}
	rows, err := svc.FetchGeminiAPIKeyTestModels(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, []geminicli.Model{
		{ID: "flash", Type: "model", DisplayName: "Flash (flash)"},
		{ID: "new", Type: "model", DisplayName: "new"},
	}, rows)
	require.Len(t, upstream.requests, 2)
	for _, req := range upstream.requests {
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, "example.com", req.URL.Host)
		require.Equal(t, "/gemini/v1beta/models", req.URL.Path)
		require.Equal(t, "key-one", req.Header.Get("x-goog-api-key"))
		require.NotContains(t, req.URL.String(), "key-one")
	}
	require.Empty(t, upstream.requests[0].URL.Query().Get("pageToken"))
	require.Equal(t, "next/+", upstream.requests[1].URL.Query().Get("pageToken"))
	testRequest, err := svc.buildGeminiAPIKeyRequest(context.Background(), account, rows[0].ID, nil)
	require.NoError(t, err)
	require.Equal(t, upstream.requests[0].URL.Path+"/flash:streamGenerateContent", testRequest.URL.Path)
	require.Equal(t, "key-one", testRequest.Header.Get("x-goog-api-key"))

	other := &Account{ID: 12, Platform: PlatformGemini, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "key-two"}}
	rows, err = svc.FetchGeminiAPIKeyTestModels(context.Background(), other)
	require.NoError(t, err)
	require.Equal(t, []geminicli.Model{{ID: "other", Type: "model", DisplayName: "other"}}, rows)
	require.Equal(t, "key-two", upstream.lastReq.Header.Get("x-goog-api-key"))
	require.Equal(t, "generativelanguage.googleapis.com", upstream.lastReq.URL.Host)
}

func TestGeminiAPIKeyTestModelsIncompleteCatalog(t *testing.T) {
	const first = `{"models":[{"name":"models/partial","supportedGenerationMethods":["generateContent"]}],"nextPageToken":"second"}`
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{"denied", 403, "private upstream details"},
		{"malformed", 200, "not JSON"},
		{"null page", 200, "null"},
		{"error envelope", 200, `{"error":{"message":"private upstream details"}}`},
		{"repeated token", 200, first},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				vertexModelsJSONResponse(200, first), vertexModelsJSONResponse(tc.code, tc.body),
			}}
			svc := &AccountTestService{httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}
			account := &Account{Platform: PlatformGemini, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "key-one"}}
			rows, err := svc.FetchGeminiAPIKeyTestModels(context.Background(), account)
			require.Error(t, err)
			require.Nil(t, rows)
		})
	}
}

func TestGeminiAPIKeyTestModelsRespectAliases(t *testing.T) {
	account := &Account{Platform: PlatformGemini, Type: AccountTypeAPIKey, Credentials: map[string]any{
		"model_mapping": map[string]any{"work": "gemini-new", "old": "missing", "gemini-*": "gemini-new"},
	}}
	catalog := map[string]string{"gemini-new": "New", "gemini-lite": "Lite", "unmapped": ""}
	rows := geminiTestModelChoices(account, catalog)
	require.Equal(t, []geminicli.Model{
		{ID: "gemini-lite", Type: "model", DisplayName: "New (gemini-lite)"},
		{ID: "gemini-new", Type: "model", DisplayName: "New (gemini-new)"},
		{ID: "work", Type: "model", DisplayName: "New (work)"},
	}, rows)
	for _, row := range rows {
		require.Equal(t, "gemini-new", account.GetMappedModel(row.ID))
	}
}
