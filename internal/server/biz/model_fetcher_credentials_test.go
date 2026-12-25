// 职责: 锁定请求构建与模型发现共用同一套“渠道是否携带凭证”判定，防止两处成员集合漂移。
// 关联文件:
//
//	internal/objects/channel.go
//	internal/server/biz/channel_llm.go
//	internal/server/biz/model_fetcher.go
//
// 遵循的 Rules:
//
//	.agents/rules/go-general.md
//	.agents/rules/biz-services.md
//
// 注意事项:
//
//	发现侧曾只认 APIKey/APIKeys/OAuth/OAuths/VertexAPIKeys，漏掉 GCP、Azure 与
//	Vertex 服务账号；仅凭 GCP/Azure 认证的已存渠道改端点时会被当成无凭证可保护。
//	本文件对两个入口断言同一结论，任一方向漂移都会失败。
package biz

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

// storedCredentialCases is the shared membership table. Both request
// construction (isKeylessChannel) and discovery (channelHasStoredCredentials)
// must agree on every row.
func storedCredentialCases() []struct {
	name        string
	credentials objects.ChannelCredentials
	wantStored  bool
} {
	return []struct {
		name        string
		credentials objects.ChannelCredentials
		wantStored  bool
	}{
		{"truly empty", objects.ChannelCredentials{}, false},
		{"blank GCP object persisted by the form", objects.ChannelCredentials{GCP: emptyGCPCredential()}, false},
		{"GCP region only", objects.ChannelCredentials{GCP: &objects.GCPCredential{Region: "us-central1"}}, true},
		{"GCP json only", objects.ChannelCredentials{GCP: &objects.GCPCredential{JSONData: `{"client_email":"synthetic@example.invalid"}`}}, true},
		{"Azure only", objects.ChannelCredentials{Azure: &objects.AzureCredential{APIVersion: "2024-10-21"}}, true},
		{"Vertex service account only", objects.ChannelCredentials{
			VertexServiceAccounts: []objects.GCPCredential{{
				ProjectID: "target-project", Region: "global",
				JSONData: `{"type":"service_account","client_email":"synthetic@example.invalid","private_key_id":"synthetic-key-id"}`,
			}},
		}, true},
		{"unusable Vertex service account record", objects.ChannelCredentials{
			VertexServiceAccounts: []objects.GCPCredential{{ProjectID: "target-project", Region: "global", JSONData: `{"type":"service_account"}`}},
		}, false},
		{
			"refresh-token-only OAuth object", objects.ChannelCredentials{
				OAuth: &objects.OAuthCredentials{RefreshToken: "synthetic-refresh-token"},
			}, true,
		},
		{"named OAuth entry", objects.ChannelCredentials{
			OAuths: []objects.NamedOAuthCredentials{{
				ID:          objects.OAuthCredentialRef,
				Credentials: &objects.OAuthCredentials{RefreshToken: "synthetic-refresh-token"},
			}},
		}, true},
		{"API key", objects.ChannelCredentials{APIKey: "synthetic-key"}, true},
	}
}

// TestStoredCredentialJudgmentIsShared locks the single membership judgment:
// a channel is keyless exactly when discovery considers it to have nothing to
// protect. It intentionally asserts both entries, so neither can drift alone.
func TestStoredCredentialJudgmentIsShared(t *testing.T) {
	for _, tc := range storedCredentialCases() {
		t.Run(tc.name, func(t *testing.T) {
			keyless := isKeylessChannel(keylessSnapshot(tc.credentials))
			require.Equal(t, !tc.wantStored, keyless, "isKeylessChannel disagrees with the shared judgment")

			discovery := channelHasStoredCredentials(&ent.Channel{Credentials: tc.credentials})
			require.Equal(t, tc.wantStored, discovery, "channelHasStoredCredentials disagrees with the shared judgment")

			require.Equal(t, tc.wantStored, tc.credentials.HasAnyCredential(), "HasAnyCredential disagrees with the table")
		})
	}
}

// TestFetchModelsRefusesChangedEndpointForNonAPIKeyCredential is the regression
// for the discovery-side gap: GCP-, Azure- and service-account-authenticated
// channels carry no selectable API key, and a changed endpoint must not receive
// an anonymous request on their behalf.
func TestFetchModelsRefusesChangedEndpointForNonAPIKeyCredential(t *testing.T) {
	for _, tc := range []struct {
		name        string
		credentials objects.ChannelCredentials
	}{
		{"GCP only", objects.ChannelCredentials{GCP: &objects.GCPCredential{Region: "us-central1", ProjectID: "target-project"}}},
		{"Azure only", objects.ChannelCredentials{Azure: &objects.AzureCredential{APIVersion: "2024-10-21"}}},
		{"Vertex service account only", objects.ChannelCredentials{
			VertexServiceAccounts: []objects.GCPCredential{{
				ProjectID: "target-project", Region: "global",
				JSONData: `{"type":"service_account","client_email":"synthetic@example.invalid","private_key_id":"synthetic-key-id"}`,
			}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attackerCalls atomic.Int32
			attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attackerCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"exfiltrated"}]}`))
			}))
			defer attacker.Close()

			client := enttest.NewEntClient(t, "sqlite3", "file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&_fk=0")
			defer client.Close()

			ctx := authz.WithSystemBypass(context.Background(), "test")
			ch, err := client.Channel.Create().
				SetName("stored-" + tc.name).
				SetType(channel.TypeOpenai).
				SetBaseURL("https://api.openai.example").
				SetCredentials(tc.credentials).
				SetSupportedModels([]string{"stored-model"}).
				SetDefaultTestModel("stored-model").
				Save(ctx)
			require.NoError(t, err)

			fetcher := NewModelFetcher(
				httpclient.NewHttpClientWithClient(attacker.Client()),
				&ChannelService{AbstractService: &AbstractService{db: client}},
			)

			result, err := fetcher.FetchModels(ctx, FetchModelsInput{
				ChannelType: channel.TypeOpenai.String(),
				BaseURL:     attacker.URL,
				ChannelID:   &ch.ID,
			})
			require.NoError(t, err)
			require.NotNil(t, result.Error)
			require.Contains(t, *result.Error, "cannot reuse the stored API key")
			require.Zero(t, attackerCalls.Load(), "a non-API-key credential must not authorise an anonymous request")
		})
	}
}

// TestFetchModelsKeylessChannelStaysAnonymous is the counterpart guard: the
// shared judgment must not turn a genuinely keyless channel into a failure.
func TestFetchModelsKeylessChannelStaysAnonymous(t *testing.T) {
	var calls atomic.Int32
	var observed atomic.Pointer[http.Header]
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		headers := r.Header.Clone()
		observed.Store(&headers)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"relay-model"}]}`))
	}))
	defer upstream.Close()

	client := enttest.NewEntClient(t, "sqlite3", "file:fetch_models_shared_keyless?mode=memory&_fk=0")
	defer client.Close()

	ctx := authz.WithSystemBypass(context.Background(), "test")
	ch, err := client.Channel.Create().
		SetName("keyless-shared").
		SetType(channel.TypeOpenai).
		SetBaseURL("http://127.0.0.1:1/v1").
		SetCredentials(objects.ChannelCredentials{GCP: emptyGCPCredential()}).
		SetSettings(&objects.ChannelSettings{
			OverrideHeaders: []objects.HeaderEntry{{Key: "X-Model-Route", Value: "stored-preview"}},
		}).
		SetSupportedModels([]string{"relay-model"}).
		SetDefaultTestModel("relay-model").
		Save(ctx)
	require.NoError(t, err)

	fetcher := NewModelFetcher(
		httpclient.NewHttpClientWithClient(upstream.Client()),
		&ChannelService{AbstractService: &AbstractService{db: client}},
	)

	result, err := fetcher.FetchModels(ctx, FetchModelsInput{
		ChannelType: channel.TypeOpenai.String(),
		BaseURL:     upstream.URL,
		ChannelID:   &ch.ID,
	})
	require.NoError(t, err)
	require.Nil(t, result.Error)
	require.Equal(t, int32(1), calls.Load())
	headers := observed.Load()
	require.NotNil(t, headers)
	require.Empty(t, headers.Get("Authorization"), "an anon form-persisted blank GCP object is still keyless")
	require.Empty(t, headers.Get("X-Model-Route"), "legacy saved headers are also bound to the saved endpoint")
}

func TestClaudeCodeCatalogBindsSavedHeadersToChannel(t *testing.T) {
	db := enttest.NewEntClient(t, "sqlite3", "file:fetch_models_claude_headers?mode=memory&_fk=0")
	t.Cleanup(func() { _ = db.Close() })
	ctx := authz.WithSystemBypass(t.Context(), "test")
	settings := &objects.ChannelSettings{HeaderOverrideOperations: []objects.OverrideOperation{
		{Op: objects.OverrideOpSet, Path: "X-Catalog-Route", Value: "stored-preview"},
	}}
	ch := db.Channel.Create().SetName("catalog-channel").SetType(channel.TypeClaudecode).
		SetBaseURL(claudeCodeAPI).SetCredentials(objects.ChannelCredentials{}).SetSettings(settings).
		SetSupportedModels([]string{"test-model"}).SetDefaultTestModel("test-model").SaveX(ctx)
	var requests []*http.Request
	client := httpclient.NewHttpClientWithClient(&http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests = append(requests, req)
		return claudeCatalogResponse(http.StatusOK, `{"data":[{"id":"test-model"}],"has_more":false}`), nil
	})})
	fetcher := NewModelFetcher(client, &ChannelService{AbstractService: &AbstractService{db: db}})
	draft := `{"access_token":"draft-fixture"}`
	input := FetchModelsInput{ChannelID: &ch.ID, ChannelType: ch.Type.String(), BaseURL: claudeCodeAPI, APIKey: &draft}
	for _, tc := range []struct {
		name, savedBase, wantHeader string
		savedType                   channel.Type
	}{
		{"same saved channel", claudeCodeAPI, "stored-preview", channel.TypeClaudecode},
		{"changed base URL", "https://relay.example.test", "", channel.TypeClaudecode},
		{"changed type", claudeCodeAPI, "", channel.TypeOpenai},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db.Channel.UpdateOneID(ch.ID).SetBaseURL(tc.savedBase).SetType(tc.savedType).SaveX(ctx)
			requests = nil
			result, err := fetcher.FetchModels(ctx, input)
			require.NoError(t, err)
			require.False(t, result.Fallback)
			require.Equal(t, []ModelIdentify{{ID: "test-model"}}, result.Models)
			require.Len(t, requests, 1)
			require.Equal(t, "/v1/models", requests[0].URL.Path)
			require.Equal(t, "Bearer draft-fixture", requests[0].Header.Get("Authorization"))
			require.Equal(t, tc.wantHeader, requests[0].Header.Get("X-Catalog-Route"))
		})
	}

	t.Run("changed base still uses the saved proxy when no override is supplied", func(t *testing.T) {
		var attempts atomic.Int32
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		}))
		t.Cleanup(proxy.Close)
		withProxy := *settings
		withProxy.Proxy = &httpclient.ProxyConfig{Type: httpclient.ProxyTypeURL, URL: proxy.URL}
		db.Channel.UpdateOneID(ch.ID).SetType(channel.TypeClaudecode).SetBaseURL("https://relay.example.test").SetSettings(&withProxy).SaveX(ctx)
		requests = nil
		result, err := fetcher.FetchModels(ctx, input)
		require.NoError(t, err)
		require.True(t, result.Fallback)
		require.Equal(t, int32(1), attempts.Load())
		require.Empty(t, requests)
	})
}

// TestClaudeCodeCatalogFallbackReasonSource pins the fallback source the UI
// consumes, so a fallback is never presented as a real upstream catalog.
func TestClaudeCodeCatalogFallbackReasonSource(t *testing.T) {
	for _, tc := range []struct {
		name       string
		baseURL    string
		credential string
		reason     ModelCatalogFallbackReason
	}{
		{"no credential", claudeCodeAPI, "", catalogNoCredentials},
		// A catalog-shaped credential on a third-party origin must fall back
		// without any request; a plain key would take the generic fetch path.
		{"third party origin", "https://relay.example/v1", `{"access_token":"synthetic-access-token"}`, catalogUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := httpclient.NewHttpClientWithClient(&http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				t.Fatal("a preset fallback must not reach the network")
				return nil, nil
			})})

			result, err := NewModelFetcher(client, nil).FetchModels(t.Context(), FetchModelsInput{
				ChannelType: channel.TypeClaudecode.String(),
				BaseURL:     tc.baseURL,
				APIKey:      &tc.credential,
			})
			require.NoError(t, err)
			require.True(t, result.Fallback)
			require.Equal(t, &tc.reason, result.FallbackReason)
			require.Nil(t, result.CodexCatalogSkippedReason)
		})
	}
}

// TestCodexCatalogSkippedReasonSource pins the Codex-specific skip reason that
// the UI maps to a message, distinguishing "no credentials" from an
// unsupported URL instead of a generic fallback.
func TestCodexCatalogSkippedReasonSource(t *testing.T) {
	client := httpclient.NewHttpClientWithClient(&http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		t.Fatal("a preset fallback must not reach the network")
		return nil, nil
	})})

	t.Run("no credentials", func(t *testing.T) {
		result, err := NewModelFetcher(client, nil).FetchModels(t.Context(), FetchModelsInput{
			ChannelType: channel.TypeCodex.String(),
			BaseURL:     "https://chatgpt.com/backend-api/codex",
		})
		require.NoError(t, err)
		require.True(t, result.Fallback)
		require.NotNil(t, result.CodexCatalogSkippedReason)
		require.Equal(t, codexCatalogNoCredentials, *result.CodexCatalogSkippedReason)
		require.Nil(t, result.FallbackReason)
	})

	t.Run("unsupported official url", func(t *testing.T) {
		oauthJSON := `{"access_token":"synthetic-token","expires_at":"2099-01-01T00:00:00Z"}`
		result, err := NewModelFetcher(client, nil).FetchModels(t.Context(), FetchModelsInput{
			ChannelType: channel.TypeCodex.String(),
			BaseURL:     "https://relay.example.com/codex",
			APIKey:      &oauthJSON,
		})
		require.NoError(t, err)
		require.True(t, result.Fallback)
		require.NotNil(t, result.CodexCatalogSkippedReason)
		require.Equal(t, codexCatalogUnsupportedURL, *result.CodexCatalogSkippedReason)
		require.Nil(t, result.FallbackReason)
	})
}
