// 职责: 锁定无 Key 渠道的判定边界，覆盖页面保存的空 GCP 对象与其它认证方式的失败闭合。
// 关联文件:
//   internal/server/biz/channel_llm.go
//   internal/server/biz/channel.go
//   internal/objects/channel.go
// 遵循的 Rules:
//   .agents/rules/go-general.md
//   .agents/rules/biz-services.md
// 注意事项:
//   普通渠道在页面保存时会把 gcp 写成 {region:"",projectID:"",jsonData:""}；
//   该空对象必须与 nil GCP 同样视为无 GCP 凭证，否则历史渠道会以 "no enabled api key configured" 失败。
//   非空或部分填充的 GCP、Azure、OAuth、已配置或已禁用的 API Key 都必须继续 fail closed。
package biz

import (
	"context"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

// emptyGCPCredential mirrors the shape the channel form persists for an
// ordinary channel: a GCP object whose fields are all empty strings.
func emptyGCPCredential() *objects.GCPCredential {
	return &objects.GCPCredential{Region: "", ProjectID: "", JSONData: ""}
}

// keylessSnapshot builds a channel the same way the service does, so the
// precomputed caches isKeylessChannel depends on are populated.
func keylessSnapshot(credentials objects.ChannelCredentials, disabled ...objects.DisabledAPIKey) *Channel {
	return buildChannel(&ent.Channel{Credentials: credentials, DisabledAPIKeys: disabled}, nil)
}

// TestIsKeylessChannel_EmptyGCPObjectIsNoCredential is the regression for the
// stored empty GCP object. It also locks the boundaries that must keep failing
// closed: real or partial GCP, Azure, OAuth, configured keys and disabled keys.
func TestIsKeylessChannel_EmptyGCPObjectIsNoCredential(t *testing.T) {
	t.Run("nil GCP stays keyless", func(t *testing.T) {
		require.True(t, isKeylessChannel(keylessSnapshot(objects.ChannelCredentials{})))
	})

	t.Run("all-empty GCP object is keyless", func(t *testing.T) {
		credentials := objects.ChannelCredentials{GCP: emptyGCPCredential()}
		require.True(t, isKeylessChannel(keylessSnapshot(credentials)))
	})

	t.Run("whitespace-only GCP fields are keyless", func(t *testing.T) {
		credentials := objects.ChannelCredentials{GCP: &objects.GCPCredential{
			Region:    " ",
			ProjectID: "\t",
			JSONData:  "  \n",
		}}
		require.True(t, isKeylessChannel(keylessSnapshot(credentials)))
	})

	t.Run("every non-empty GCP field keeps credentials", func(t *testing.T) {
		for name, credential := range map[string]*objects.GCPCredential{
			"region only":     {Region: "us-central1"},
			"project only":    {ProjectID: "target-project"},
			"json data only":  {JSONData: `{"client_email":"synthetic@example.invalid"}`},
			"all fields":      {Region: "global", ProjectID: "target-project", JSONData: "{}"},
			"padded project":  {ProjectID: " target-project "},
			"padded jsonData": {JSONData: " {} "},
		} {
			t.Run(name, func(t *testing.T) {
				require.False(t, isKeylessChannel(keylessSnapshot(objects.ChannelCredentials{GCP: credential})))
			})
		}
	})

	t.Run("Azure credential keeps failing closed", func(t *testing.T) {
		credentials := objects.ChannelCredentials{Azure: &objects.AzureCredential{APIVersion: "2024-10-21"}}
		require.False(t, isKeylessChannel(keylessSnapshot(credentials)))
	})

	t.Run("Azure plus empty GCP keeps failing closed", func(t *testing.T) {
		credentials := objects.ChannelCredentials{
			Azure: &objects.AzureCredential{APIVersion: "2024-10-21"},
			GCP:   emptyGCPCredential(),
		}
		require.False(t, isKeylessChannel(keylessSnapshot(credentials)))
	})

	t.Run("OAuth credential keeps failing closed", func(t *testing.T) {
		credentials := objects.ChannelCredentials{OAuth: &objects.OAuthCredentials{AccessToken: "synthetic-access-token"}}
		require.False(t, isKeylessChannel(keylessSnapshot(credentials)))
	})

	t.Run("refresh-token-only OAuth keeps failing closed", func(t *testing.T) {
		// IsOAuth only recognises an access token, so a partially written OAuth
		// object whose exchange never completed would otherwise look like a
		// keyless channel. Every combination below must stay non-keyless: the
		// credentials exist, they are just incomplete.
		oauthCredentials := map[string]*objects.OAuthCredentials{
			"refresh token only":       {RefreshToken: "synthetic-refresh-token"},
			"client id and refresh":    {ClientID: "synthetic-client", RefreshToken: "synthetic-refresh-token"},
			"id token only":            {IDToken: "synthetic-id-token"},
			"token type only":          {TokenType: "Bearer"},
			"completely empty object":  {},
			"whitespace access token":  {AccessToken: " ", RefreshToken: "synthetic-refresh-token"},
			"id and refresh token set": {IDToken: "synthetic-id-token", RefreshToken: "synthetic-refresh-token"},
		}
		gcpObjects := map[string]*objects.GCPCredential{
			"nil GCP":          nil,
			"empty GCP object": emptyGCPCredential(),
			"blank GCP fields": {Region: " ", ProjectID: "", JSONData: "\t"},
		}

		for oauthName, oauth := range oauthCredentials {
			for gcpName, gcp := range gcpObjects {
				t.Run(oauthName+"/"+gcpName, func(t *testing.T) {
					credentials := objects.ChannelCredentials{OAuth: oauth, GCP: gcp}
					require.False(t, isKeylessChannel(keylessSnapshot(credentials)),
						"an existing OAuth object must never authorise an anonymous request")
				})
			}
		}
	})

	t.Run("named OAuth entries keep failing closed", func(t *testing.T) {
		credentials := objects.ChannelCredentials{
			OAuths: []objects.NamedOAuthCredentials{{
				ID:          objects.OAuthCredentialRef,
				Credentials: &objects.OAuthCredentials{RefreshToken: "synthetic-refresh-token"},
			}},
			GCP: emptyGCPCredential(),
		}
		require.False(t, isKeylessChannel(keylessSnapshot(credentials)))
	})

	t.Run("configured API key keeps credentials", func(t *testing.T) {
		require.False(t, isKeylessChannel(keylessSnapshot(objects.ChannelCredentials{APIKey: "synthetic-key"})))
		require.False(t, isKeylessChannel(keylessSnapshot(objects.ChannelCredentials{APIKeys: []string{"synthetic-key"}})))
	})

	t.Run("disabled API key is not keyless", func(t *testing.T) {
		credentials := objects.ChannelCredentials{APIKeys: []string{"synthetic-key"}}
		disabled := []objects.DisabledAPIKey{{Key: "synthetic-key"}}
		ch := keylessSnapshot(credentials, disabled...)
		require.Empty(t, ch.cachedEnabledAPIKeys, "precondition: the only key is disabled")
		require.False(t, isKeylessChannel(ch), "a disabled key must not turn the channel into an unauthenticated one")
	})
}

// TestEmptyGCPChannelLoadsWithoutAuthorization reaches the real GetChannel path
// for the channel types that accept an unauthenticated upstream, so the stored
// empty GCP object cannot make them fail with "no enabled api key configured".
func TestEmptyGCPChannelLoadsWithoutAuthorization(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := authz.WithTestBypass(context.Background())
	channelSvc := NewChannelServiceForTest(client)

	cases := map[string]*objects.GCPCredential{
		"nil GCP":             nil,
		"empty GCP object":    emptyGCPCredential(),
		"blank GCP fields":    {Region: " ", ProjectID: "", JSONData: "\t"},
		"whitespace GCP data": {Region: "", ProjectID: " ", JSONData: "   "},
	}

	for _, typ := range []channel.Type{channel.TypeOpenai, channel.TypeCodex, channel.TypeClaudecode} {
		for name, gcp := range cases {
			t.Run(typ.String()+"/"+name, func(t *testing.T) {
				entChannel := client.Channel.Create().
					SetName("Keyless " + typ.String() + " " + name).
					SetType(typ).
					SetBaseURL("https://relay.example/v1").
					SetCredentials(objects.ChannelCredentials{GCP: gcp}).
					SetSupportedModels([]string{"relay-model"}).
					SetDefaultTestModel("relay-model").
					SaveX(ctx)

				loaded, err := channelSvc.GetChannel(ctx, entChannel.ID)
				require.NoError(t, err)
				require.NotNil(t, loaded.Outbound)

				request, err := loaded.Outbound.TransformRequest(ctx, &llm.Request{
					Model: "relay-model",
					Messages: []llm.Message{{
						Role:    "user",
						Content: llm.MessageContent{Content: lo.ToPtr("ping")},
					}},
				})
				require.NoError(t, err)

				finalized, err := httpclient.FinalizeAuthHeaders(request)
				require.NoError(t, err)
				require.Empty(t, finalized.Headers.Get("Authorization"))
			})
		}
	}
}

// TestKeyedChannelStillSendsAuthorization guards the other side of the change:
// a channel that does hold a key keeps authenticating with it.
func TestKeyedChannelStillSendsAuthorization(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx := authz.WithTestBypass(context.Background())
	channelSvc := NewChannelServiceForTest(client)

	entChannel := client.Channel.Create().
		SetName("Keyed OpenAI Channel").
		SetType(channel.TypeOpenai).
		SetBaseURL("https://api.example.invalid/v1").
		SetCredentials(objects.ChannelCredentials{APIKey: "synthetic-key"}).
		SetSupportedModels([]string{"keyed-model"}).
		SetDefaultTestModel("keyed-model").
		SaveX(ctx)

	loaded, err := channelSvc.GetChannel(ctx, entChannel.ID)
	require.NoError(t, err)

	request, err := loaded.Outbound.TransformRequest(ctx, &llm.Request{
		Model: "keyed-model",
		Messages: []llm.Message{{
			Role:    "user",
			Content: llm.MessageContent{Content: lo.ToPtr("ping")},
		}},
	})
	require.NoError(t, err)

	finalized, err := httpclient.FinalizeAuthHeaders(request)
	require.NoError(t, err)
	require.Equal(t, "Bearer synthetic-key", finalized.Headers.Get("Authorization"))
}

// TestPartialOAuthCredentialFailsClosed is the OAUTH-PARTIAL regression: an
// OAuth object that carries only a refresh token is not "valid" by IsOAuth's
// definition, but it is still a credential. Combined with the stored empty GCP
// object it must not be treated as a keyless channel, and neither credential
// provider may hand out an anonymous one.
func TestPartialOAuthCredentialFailsClosed(t *testing.T) {
	partialOAuth := &objects.OAuthCredentials{RefreshToken: "synthetic-refresh-token"}

	t.Run("getAPIKeyProvider refuses an anonymous provider", func(t *testing.T) {
		for gcpName, gcp := range map[string]*objects.GCPCredential{
			"nil GCP":          nil,
			"empty GCP object": emptyGCPCredential(),
			"blank GCP fields": {Region: " ", ProjectID: "", JSONData: "\t"},
		} {
			t.Run(gcpName, func(t *testing.T) {
				ch := keylessSnapshot(objects.ChannelCredentials{OAuth: partialOAuth, GCP: gcp})
				provider, err := getAPIKeyProvider(ch)
				require.Error(t, err, "a partial OAuth credential must not yield an empty static provider")
				require.Nil(t, provider)
			})
		}
	})

	t.Run("getOAuthTokenProvider refuses an anonymous provider", func(t *testing.T) {
		for gcpName, gcp := range map[string]*objects.GCPCredential{
			"nil GCP":          nil,
			"empty GCP object": emptyGCPCredential(),
			"blank GCP fields": {Region: " ", ProjectID: "", JSONData: "\t"},
		} {
			t.Run(gcpName, func(t *testing.T) {
				ch := keylessSnapshot(objects.ChannelCredentials{OAuth: partialOAuth, GCP: gcp})
				tokens, err := getOAuthTokenProvider(ch)
				require.Error(t, err, "a partial OAuth credential must not become empty OAuth credentials")
				require.Nil(t, tokens)
			})
		}
	})

	t.Run("Codex and Claude Code GetChannel fail closed", func(t *testing.T) {
		client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
		defer client.Close()

		ctx := authz.WithTestBypass(context.Background())
		channelSvc := NewChannelServiceForTest(client)

		for _, typ := range []channel.Type{channel.TypeCodex, channel.TypeClaudecode} {
			for gcpName, gcp := range map[string]*objects.GCPCredential{
				"nil GCP":          nil,
				"empty GCP object": emptyGCPCredential(),
				"blank GCP fields": {Region: " ", ProjectID: "", JSONData: "\t"},
			} {
				t.Run(typ.String()+"/"+gcpName, func(t *testing.T) {
					entChannel := client.Channel.Create().
						SetName("Partial OAuth " + typ.String() + " " + gcpName).
						SetType(typ).
						SetBaseURL("https://relay.example/v1").
						SetCredentials(objects.ChannelCredentials{
							OAuth: &objects.OAuthCredentials{RefreshToken: "synthetic-refresh-token"},
							GCP:   gcp,
						}).
						SetSupportedModels([]string{"relay-model"}).
						SetDefaultTestModel("relay-model").
						SaveX(ctx)

					loaded, err := channelSvc.GetChannel(ctx, entChannel.ID)
					require.Error(t, err, "a partial OAuth channel must not build with anonymous credentials")
					require.Nil(t, loaded)
				})
			}
		}
	})
}
