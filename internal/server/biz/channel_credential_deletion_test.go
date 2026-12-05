// 职责: 验证公开删除入口按配置首个真实引用保护凭证并保留完整认证绑定。
// 关联文件:
//
//	internal/server/biz/channel_apikey.go
//	internal/objects/channel.go
//
// 注意事项:
//
//	未知引用不能合成凭证；全部认证材料均为合成夹具，不访问外部供应商。
package biz

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
)

func TestCredentialDeletion_ConfiguredFirstPublic(t *testing.T) {
	expires := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	oauth := &objects.OAuthCredentials{
		ClientID: "synthetic-client", AccessToken: "synthetic-token", RefreshToken: "synthetic-refresh",
		IDToken: "synthetic-id", ExpiresAt: expires, TokenType: "Bearer", Scopes: []string{"synthetic-scope"},
	}
	firstOAuth := objects.NamedOAuthCredentials{ID: "oauth-first", Name: "first account", ProjectID: "first-project", Credentials: oauth}
	secondOAuth := objects.NamedOAuthCredentials{ID: "oauth-second", Name: "second account", ProjectID: "second-project", Credentials: &objects.OAuthCredentials{AccessToken: "second-token", RefreshToken: "second-refresh", ExpiresAt: expires}}
	firstVertex := objects.VertexAPIKey{APIKey: "vertex-first", ProjectID: "first-key-project", Region: "us-central1"}
	secondVertex := objects.VertexAPIKey{APIKey: "vertex-second", ProjectID: "second-key-project", Region: "global"}
	firstAccount := objects.GCPCredential{ProjectID: "first-account-project", Region: "global", JSONData: `{"client_email":"first@example.invalid","private_key_id":"first-signing-key","private_key":"synthetic-first"}`}
	secondAccount := objects.GCPCredential{ProjectID: "second-account-project", Region: "us-central1", JSONData: `{"client_email":"second@example.invalid","private_key_id":"second-signing-key","private_key":"synthetic-second"}`}
	legacyJSON := `{"access_token":"legacy-token","refresh_token":"legacy-refresh","id_token":"legacy-id","expires_at":"2030-01-02T03:04:05Z"}`

	for _, tc := range []struct {
		name        string
		credentials objects.ChannelCredentials
		preserved   objects.ChannelCredentials
	}{
		{"plain", objects.ChannelCredentials{APIKeys: []string{"key-first", "key-second"}}, objects.ChannelCredentials{APIKeys: []string{"key-first"}}},
		{"single_plain", objects.ChannelCredentials{APIKeys: []string{"key-first"}}, objects.ChannelCredentials{APIKeys: []string{"key-first"}}},
		{"single_field", objects.ChannelCredentials{APIKey: "legacy-first"}, objects.ChannelCredentials{APIKey: "legacy-first"}},
		{"named_oauth", objects.ChannelCredentials{OAuths: []objects.NamedOAuthCredentials{firstOAuth, secondOAuth}}, objects.ChannelCredentials{OAuths: []objects.NamedOAuthCredentials{firstOAuth}}},
		{"single_named_oauth", objects.ChannelCredentials{OAuths: []objects.NamedOAuthCredentials{firstOAuth}}, objects.ChannelCredentials{OAuths: []objects.NamedOAuthCredentials{firstOAuth}}},
		{"named_with_legacy_oauth", objects.ChannelCredentials{OAuths: []objects.NamedOAuthCredentials{firstOAuth, secondOAuth}, OAuth: oauth, APIKey: legacyJSON}, objects.ChannelCredentials{OAuths: []objects.NamedOAuthCredentials{firstOAuth}}},
		{"legacy_oauth_object", objects.ChannelCredentials{OAuth: oauth}, objects.ChannelCredentials{OAuth: oauth}},
		{"legacy_oauth_json", objects.ChannelCredentials{APIKey: legacyJSON}, objects.ChannelCredentials{APIKey: legacyJSON}},
		{"vertex_triples", objects.ChannelCredentials{VertexAPIKeys: []objects.VertexAPIKey{firstVertex, secondVertex}}, objects.ChannelCredentials{VertexAPIKeys: []objects.VertexAPIKey{firstVertex}}},
		{"service_accounts", objects.ChannelCredentials{VertexServiceAccounts: []objects.GCPCredential{firstAccount, secondAccount}}, objects.ChannelCredentials{VertexServiceAccounts: []objects.GCPCredential{firstAccount}}},
		{"single_service_account", objects.ChannelCredentials{VertexServiceAccounts: []objects.GCPCredential{firstAccount}}, objects.ChannelCredentials{VertexServiceAccounts: []objects.GCPCredential{firstAccount}}},
		{"mixed_plain_vertex_accounts", objects.ChannelCredentials{APIKeys: []string{"key-first"}, VertexAPIKeys: []objects.VertexAPIKey{firstVertex}, VertexServiceAccounts: []objects.GCPCredential{firstAccount}}, objects.ChannelCredentials{APIKeys: []string{"key-first"}}},
		{"mixed_legacy_plain_vertex_accounts", objects.ChannelCredentials{APIKey: "legacy-first", APIKeys: []string{"key-second"}, VertexAPIKeys: []objects.VertexAPIKey{firstVertex}, VertexServiceAccounts: []objects.GCPCredential{firstAccount}}, objects.ChannelCredentials{APIKey: "legacy-first"}},
		{"mixed_vertex_accounts", objects.ChannelCredentials{VertexAPIKeys: []objects.VertexAPIKey{firstVertex}, VertexServiceAccounts: []objects.GCPCredential{firstAccount}}, objects.ChannelCredentials{VertexAPIKeys: []objects.VertexAPIKey{firstVertex}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, request := range []string{"forward", "reverse", "unknown_and_duplicates", "unknown_only", "empty"} {
				t.Run(request, func(t *testing.T) {
					svc, client := setupTestChannelService(t)
					defer client.Close()
					ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
					refs := tc.credentials.GetAllCredentialRefs()
					require.NotEmpty(t, refs)
					require.Equal(t, []string{refs[0]}, tc.preserved.GetAllCredentialRefs(), "fixture fixes configured-first expectation")
					keys := slices.Clone(refs)
					switch request {
					case "reverse":
						slices.Reverse(keys)
					case "unknown_and_duplicates":
						slices.Reverse(keys)
						keys = append([]string{"unknown-requested"}, keys...)
						keys = append(keys, refs[0], "unknown-requested")
					case "unknown_only":
						keys = []string{"unknown-requested", "unknown-requested"}
					case "empty":
						keys = nil
					}
					disabled := []objects.DisabledAPIKey{{Key: "unrequested-record", ErrorCode: 429, Reason: "preserve unrelated bookkeeping"}, {Key: "unknown-requested", ErrorCode: 401}}
					for _, ref := range refs {
						disabled = append(disabled, objects.DisabledAPIKey{Key: ref, ErrorCode: 401, Reason: "synthetic disabled"})
					}
					ch, err := client.Channel.Create().SetName(tc.name).SetType(channel.TypeGeminiVertex).
						SetCredentials(tc.credentials).SetSupportedModels([]string{"test-model"}).SetDefaultTestModel("test-model").
						SetStatus(channel.StatusDisabled).SetAutoDisabledAt(time.Now().UTC()).SetAutoDisableExpiresAt(expires).
						SetErrorMessage(allKeysDisabledErrorPrefix + ": synthetic").SetDisabledAPIKeys(disabled).Save(ctx)
					require.NoError(t, err)
					beforeJSON, err := json.Marshal(ch.Credentials)
					require.NoError(t, err)

					result, err := svc.DeleteDisabledAPIKeys(ctx, ch.ID, keys)

					require.NoError(t, err)
					require.True(t, result.Success)
					stored, err := client.Channel.Get(ctx, ch.ID)
					require.NoError(t, err)
					want := tc.preserved
					if request == "unknown_only" || request == "empty" {
						want = tc.credentials
						if request == "unknown_only" && len(want.OAuths) > 0 {
							// Existing named-OAuth deletion canonicalizes dead legacy mirrors.
							want.OAuth = nil
							want.APIKey = ""
						}
						require.Empty(t, result.Message)
						require.Equal(t, channel.StatusDisabled, stored.Status)
						require.Equal(t, ch.AutoDisabledAt, stored.AutoDisabledAt)
						require.Equal(t, ch.AutoDisableExpiresAt, stored.AutoDisableExpiresAt)
						require.Equal(t, ch.ErrorMessage, stored.ErrorMessage)
					} else {
						require.Equal(t, []string{refs[0]}, stored.Credentials.GetEnabledCredentialRefs(stored.DisabledAPIKeys))
						require.Equal(t, "ONE_KEY_PRESERVED", result.Message)
						require.Equal(t, channel.StatusEnabled, stored.Status)
						require.Nil(t, stored.AutoDisabledAt)
						require.Nil(t, stored.AutoDisableExpiresAt)
						require.Empty(t, stored.ErrorMessage)
					}
					wantJSON, err := json.Marshal(want)
					require.NoError(t, err)
					storedJSON, err := json.Marshal(stored.Credentials)
					require.NoError(t, err)
					require.JSONEq(t, string(wantJSON), string(storedJSON), "complete credential objects and source layout must survive")
					wantDisabled := lo.Filter(disabled, func(d objects.DisabledAPIKey, _ int) bool { return !lo.Contains(keys, d.Key) })
					require.Equal(t, wantDisabled, stored.DisabledAPIKeys, "disable records follow original request, including the preserved ref")
					afterJSON, err := json.Marshal(ch.Credentials)
					require.NoError(t, err)
					require.Equal(t, string(beforeJSON), string(afterJSON), "caller snapshot remains unchanged")
				})
			}
		})
	}
}

func TestCredentialDeletion_EmptyConfigDoesNotSynthesizeUnknown(t *testing.T) {
	svc, client := setupTestChannelService(t)
	defer client.Close()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	ch, err := client.Channel.Create().SetName("empty credentials").SetType(channel.TypeOpenai).
		SetCredentials(objects.ChannelCredentials{}).SetSupportedModels([]string{"test-model"}).SetDefaultTestModel("test-model").
		SetDisabledAPIKeys([]objects.DisabledAPIKey{{Key: "unknown"}}).Save(ctx)
	require.NoError(t, err)
	result, err := svc.DeleteDisabledAPIKeys(ctx, ch.ID, []string{"unknown"})
	require.NoError(t, err)
	require.True(t, result.Success)
	require.Empty(t, result.Message)
	stored, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	require.Equal(t, objects.ChannelCredentials{}, stored.Credentials)
	require.Empty(t, stored.DisabledAPIKeys)
}
