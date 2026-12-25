package gql

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/99designs/gqlgen/client"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xerrors"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/gemini/vertex"
)

func TestNormalizeFetchModelsProxy(t *testing.T) {
	proxy, err := normalizeFetchModelsProxy(nil)
	require.NoError(t, err)
	require.Nil(t, proxy)

	for _, tc := range []struct {
		input    string
		expected httpclient.ProxyType
	}{
		{"disabled", httpclient.ProxyTypeDisabled},
		{"DISABLED", httpclient.ProxyTypeDisabled},
		{"Disabled", httpclient.ProxyTypeDisabled},
		{"environment", httpclient.ProxyTypeEnvironment},
		{"ENVIRONMENT", httpclient.ProxyTypeEnvironment},
		{" url ", httpclient.ProxyTypeURL},
		{"URL", httpclient.ProxyTypeURL},
	} {
		t.Run(tc.input, func(t *testing.T) {
			original := &httpclient.ProxyConfig{
				Type:                   httpclient.ProxyType(tc.input),
				URL:                    "http://proxy.example.test:8080",
				Username:               "user",
				Password:               "pass",
				DisableConnectionReuse: true,
			}
			normalized, err := normalizeFetchModelsProxy(original)
			require.NoError(t, err)
			require.Equal(t, tc.expected, normalized.Type)
			require.Equal(t, original.URL, normalized.URL)
			require.Equal(t, original.Username, normalized.Username)
			require.Equal(t, original.Password, normalized.Password)
			require.Equal(t, original.DisableConnectionReuse, normalized.DisableConnectionReuse)
			require.Equal(t, httpclient.ProxyType(tc.input), original.Type, "must not mutate the caller's config")
		})
	}

	for _, invalid := range []string{"", "proxy", "socks5", "direct"} {
		t.Run("invalid "+invalid, func(t *testing.T) {
			normalized, err := normalizeFetchModelsProxy(&httpclient.ProxyConfig{Type: httpclient.ProxyType(invalid)})
			require.Nil(t, normalized)
			var coded *xerrors.CodedError
			require.ErrorAs(t, err, &coded)
			require.Equal(t, xerrors.ErrCodeInvalidInput, coded.Code)
		})
	}
}

func TestFetchModelsGraphQLProxyTypes(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })

	newModelsServer := func(modelID string) (*httptest.Server, *atomic.Int32) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"` + modelID + `"}]}`))
		}))
		t.Cleanup(srv.Close)
		return srv, &calls
	}

	target, targetCalls := newModelsServer("direct")
	savedProxy, savedProxyCalls := newModelsServer("saved-proxy")

	setupCtx := authz.WithTestBypass(t.Context())
	ch := db.Channel.Create().
		SetName("graphql-proxy-preview").
		SetType(channel.TypeOpenai).
		SetBaseURL(target.URL).
		SetCredentials(objects.ChannelCredentials{APIKey: "saved"}).
		SetSettings(&objects.ChannelSettings{Proxy: &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: savedProxy.URL}}).
		SetSupportedModels([]string{"test"}).
		SetDefaultTestModel("test").
		SaveX(setupCtx)
	channels := biz.NewChannelServiceForTest(db)
	t.Cleanup(channels.Stop)

	srv := NewGraphqlHandlers(Dependencies{
		Ent:            db,
		ChannelService: channels,
		HttpClient:     httpclient.NewHttpClient(),
	})
	api := client.New(srv.Graphql, func(r *client.Request) {
		r.HTTP = r.HTTP.WithContext(authz.WithTestBypass(r.HTTP.Context()))
	})

	const query = `query FetchModels($input: FetchModelsInput!) {
		fetchModels(input: $input) { models { id } error }
	}`
	type response struct {
		FetchModels struct {
			Models []struct {
				ID string `json:"id"`
			} `json:"models"`
			Error *string `json:"error"`
		} `json:"fetchModels"`
	}
	fetch := func(t *testing.T, input map[string]any) response {
		t.Helper()
		var resp response
		require.NoError(t, api.Post(query, &resp, client.Var("input", input)))
		require.Nil(t, resp.FetchModels.Error)
		require.Len(t, resp.FetchModels.Models, 1)
		return resp
	}

	channelGUID := "gid://axonhub/Channel/" + strconv.Itoa(ch.ID)

	for _, proxyType := range []string{"URL", "url", "Url"} {
		t.Run("explicit "+proxyType, func(t *testing.T) {
			proxySrv, proxyCalls := newModelsServer("proxied")
			targetBefore, savedBefore := targetCalls.Load(), savedProxyCalls.Load()

			resp := fetch(t, map[string]any{
				"proxy":       map[string]any{"type": proxyType, "url": proxySrv.URL},
				"channelType": "openai",
				"baseURL":     target.URL,
				"apiKey":      "draft",
			})
			require.Equal(t, "proxied", resp.FetchModels.Models[0].ID)
			require.Equal(t, int32(1), proxyCalls.Load())
			require.Equal(t, targetBefore, targetCalls.Load())
			require.Equal(t, savedBefore, savedProxyCalls.Load())
		})
	}

	for _, proxyType := range []string{"DISABLED", "disabled", "Disabled"} {
		t.Run("explicit "+proxyType, func(t *testing.T) {
			targetBefore, savedBefore := targetCalls.Load(), savedProxyCalls.Load()

			resp := fetch(t, map[string]any{
				"proxy":       map[string]any{"type": proxyType},
				"channelType": "openai",
				"baseURL":     target.URL,
				"apiKey":      "draft",
				"channelID":   channelGUID,
			})
			require.Equal(t, "direct", resp.FetchModels.Models[0].ID)
			require.Equal(t, targetBefore+1, targetCalls.Load())
			require.Equal(t, savedBefore, savedProxyCalls.Load())
		})
	}

	for _, proxyType := range []string{"ENVIRONMENT", "environment", "Environment"} {
		t.Run("explicit "+proxyType, func(t *testing.T) {
			targetBefore, savedBefore := targetCalls.Load(), savedProxyCalls.Load()

			resp := fetch(t, map[string]any{
				"proxy":       map[string]any{"type": proxyType},
				"channelType": "openai",
				"baseURL":     target.URL,
				"apiKey":      "draft",
				"channelID":   channelGUID,
			})
			require.Equal(t, "direct", resp.FetchModels.Models[0].ID)
			require.Equal(t, targetBefore+1, targetCalls.Load())
			require.Equal(t, savedBefore, savedProxyCalls.Load())
		})
	}

	t.Run("omitted proxy falls back to saved channel proxy", func(t *testing.T) {
		targetBefore, savedBefore := targetCalls.Load(), savedProxyCalls.Load()

		resp := fetch(t, map[string]any{
			"channelType": "openai",
			"baseURL":     target.URL,
			"channelID":   channelGUID,
		})
		require.Equal(t, "saved-proxy", resp.FetchModels.Models[0].ID)
		require.Equal(t, targetBefore, targetCalls.Load())
		require.Equal(t, savedBefore+1, savedProxyCalls.Load())
	})

	t.Run("unknown enum is rejected before the resolver", func(t *testing.T) {
		targetBefore, savedBefore := targetCalls.Load(), savedProxyCalls.Load()

		var resp response
		err := api.Post(query, &resp, client.Var("input", map[string]any{
			"proxy":       map[string]any{"type": "PROXY"},
			"channelType": "openai",
			"baseURL":     target.URL,
			"apiKey":      "draft",
		}))
		require.Error(t, err)
		require.Contains(t, err.Error(), "ProxyType")
		require.Equal(t, targetBefore, targetCalls.Load())
		require.Equal(t, savedBefore, savedProxyCalls.Load())
	})
}

func TestFetchModelsProxyWithDraftRequiresScopeForStoredMaterial(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:fetch_models_proxy_auth?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	channels := biz.NewChannelServiceForTest(db)
	t.Cleanup(channels.Stop)
	// Keep Vertex on the channel-bound fetch path instead of returning the public catalog.
	var catalogCalls atomic.Int32
	direct := httpclient.NewHttpClientWithClient(&http.Client{Transport: pluginRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.String() != vertex.ProviderConfURL {
			t.Error("only the Vertex public catalog should use the direct client")
		}
		catalogCalls.Add(1)
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	})})
	resolver := &queryResolver{&Resolver{modelFetcher: biz.NewModelFetcher(direct, channels)}}

	var calls, connectCalls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method == http.MethodConnect {
			connectCalls.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"preview-model"}]}`))
	}))
	t.Cleanup(proxy.Close)

	setupCtx := authz.WithTestBypass(t.Context())
	newChannel := func(name string, typ channel.Type, creds objects.ChannelCredentials, settings *objects.ChannelSettings) *ent.Channel {
		create := db.Channel.Create().SetName(name).SetType(typ).SetBaseURL("http://models.example.test").
			SetCredentials(creds).SetSupportedModels([]string{"test-model"}).SetDefaultTestModel("test-model")
		if settings != nil {
			create.SetSettings(settings)
		}
		return create.SaveX(setupCtx)
	}
	const (
		draft          = "draft-fixture"
		storedOAuthKey = "saved-oauth-refresh"
		storedLegacy   = "saved-legacy-refresh|saved-project"
		storedJSON     = `{"access_token":"draft-access","refresh_token":"draft-refresh","project_id":"draft-project"}`
	)
	openai := newChannel("openai", channel.TypeOpenai, objects.ChannelCredentials{}, &objects.ChannelSettings{
		HeaderOverrideOperations: []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: "X-Model-Route", Value: "stored-preview"}},
	})
	vertex := newChannel("vertex", channel.TypeGeminiVertex, objects.ChannelCredentials{VertexAPIKeys: []objects.VertexAPIKey{
		{APIKey: draft, ProjectID: "fixture-project", Region: "global"},
	}}, nil)
	antigravityOAuth := newChannel("antigravity-oauth", channel.TypeAntigravity, objects.ChannelCredentials{
		APIKey: storedOAuthKey,
		OAuth: &objects.OAuthCredentials{
			AccessToken: "saved-access", RefreshToken: storedOAuthKey, ExpiresAt: time.Now().Add(time.Hour).UTC(),
		},
	}, nil)
	antigravityLegacy := newChannel("antigravity-legacy", channel.TypeAntigravity, objects.ChannelCredentials{APIKey: storedLegacy}, nil)
	antigravityJSON := newChannel("antigravity-json", channel.TypeAntigravity, objects.ChannelCredentials{APIKey: storedJSON}, nil)

	grants := []string{string(scopes.ScopeReadChannels), string(scopes.ScopeWriteChannels)}
	keyCtx := contexts.WithAPIKey(authz.NewAPIKeyContext(t.Context(), 1, 1), &ent.APIKey{
		ID: 1, ProjectID: 1, Type: apikey.TypeServiceAccount, Scopes: grants,
	})
	userCtx := contexts.WithUser(authz.NewUserContext(t.Context(), 1), &ent.User{ID: 1, Scopes: grants})
	require.NoError(t, authz.RequireScope(keyCtx, scopes.ScopeWriteChannels))
	require.False(t, authz.IsBypassActive(keyCtx))
	require.Error(t, authz.RequireSystemUserScope(keyCtx, scopes.ScopeWriteChannels))

	preview := func(ch *ent.Channel, key *string) biz.FetchModelsInput {
		return biz.FetchModelsInput{
			ChannelID: &ch.ID, ChannelType: ch.Type.String(), BaseURL: ch.BaseURL, APIKey: key,
			Proxy: &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: proxy.URL},
		}
	}
	for _, tc := range []struct {
		name string
		ch   *ent.Channel
		key  *string
	}{
		{"openai stored headers", openai, lo.ToPtr(draft)},
		{"vertex stored binding", vertex, lo.ToPtr(draft)},
		{"antigravity omitted key", antigravityOAuth, nil},
		{"antigravity stored OAuth", antigravityOAuth, lo.ToPtr(storedOAuthKey)},
		{"antigravity stored refresh writeback", antigravityLegacy, lo.ToPtr(storedLegacy)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := resolver.FetchModels(keyCtx, preview(tc.ch, tc.key))
			require.Nil(t, result)
			var coded *xerrors.CodedError
			require.ErrorAs(t, err, &coded)
			require.Equal(t, xerrors.ErrCodeForbidden, coded.Code)
			require.Zero(t, calls.Load())
		})
	}

	result, err := resolver.FetchModels(userCtx, preview(openai, lo.ToPtr(draft)))
	require.NoError(t, err)
	require.Nil(t, result.Error)
	require.Equal(t, []*biz.ModelIdentify{{ID: "preview-model"}}, result.Models)
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, int32(1), catalogCalls.Load(), "the Vertex negative case must exercise the stubbed public catalog")

	for _, tc := range []struct {
		name    string
		ch      *ent.Channel
		key     string
		baseURL string
		failure string
	}{
		{"antigravity independent legacy", antigravityOAuth, "draft-refresh|draft-project", "", "failed to resolve Antigravity OAuth token"},
		{"antigravity explicit JSON", antigravityJSON, storedJSON, "", "failed to fetch Antigravity model catalog"},
		{"antigravity changed endpoint", antigravityLegacy, storedLegacy, "https://changed.example.test", "failed to resolve Antigravity OAuth token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := preview(tc.ch, &tc.key)
			if tc.baseURL != "" {
				input.BaseURL = tc.baseURL
			}
			before := connectCalls.Load()
			result, err := resolver.FetchModels(keyCtx, input)
			require.NoError(t, err)
			require.NotNil(t, result.Error)
			require.Contains(t, *result.Error, tc.failure)
			require.Equal(t, before+1, connectCalls.Load(), "the draft must reach the supplied loopback proxy")
			stored := db.Channel.GetX(setupCtx, tc.ch.ID)
			require.Equal(t, tc.ch.Credentials, stored.Credentials)
		})
	}
}

func TestFetchModelsRejectsUnknownProxyType(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	channels := biz.NewChannelServiceForTest(db)
	t.Cleanup(channels.Stop)
	var calls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"data":[{"id":"direct"}]}`))
	}))
	defer target.Close()

	r := &queryResolver{&Resolver{modelFetcher: biz.NewModelFetcher(httpclient.NewHttpClient(), channels)}}
	result, err := r.FetchModels(authz.WithTestBypass(t.Context()), biz.FetchModelsInput{
		Proxy:       &httpclient.ProxyConfig{Type: "PROXY"},
		ChannelType: "openai",
		BaseURL:     target.URL,
		APIKey:      lo.ToPtr("draft"),
	})
	require.Nil(t, result)
	var coded *xerrors.CodedError
	require.ErrorAs(t, err, &coded)
	require.Equal(t, xerrors.ErrCodeInvalidInput, coded.Code)
	require.Zero(t, calls.Load())
}
