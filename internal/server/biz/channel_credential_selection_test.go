// 职责: 验证 API key 与 OAuth 共用六策略、快照归属、空集失败闭合及真实认证材料隔离。
// 关联文件:
//
//	internal/server/biz/channel_credential_selection.go
//	internal/server/biz/channel_apikey_strategies.go
//	internal/server/biz/channel_apikey_state.go
//	internal/server/biz/channel_oauth_provider.go
//	internal/server/biz/channel_metrics.go
//
// 注意事项:
//
//	全部 token、账户和端点均为合成夹具，不向真实供应商发送请求。
package biz

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/oauth"
)

var credentialSelectionPolicies = []string{
	objects.APIKeyStrategySticky, objects.APIKeyStrategyRandom,
	objects.APIKeyStrategyRoundRobin, objects.APIKeyStrategyRoundRobinSuccess,
	objects.APIKeyStrategyPriority, objects.APIKeyStrategyFixed,
}

func credentialSelectionCredentials(kind string, refs ...string) objects.ChannelCredentials {
	if kind == "key" {
		return objects.ChannelCredentials{APIKeys: refs}
	}
	creds := objects.ChannelCredentials{}
	for _, ref := range refs {
		creds.OAuths = append(creds.OAuths, objects.NamedOAuthCredentials{
			ID: ref, Name: "synthetic account", ProjectID: "project-" + ref,
			Credentials: &oauth.OAuthCredentials{AccessToken: "token-" + ref, RefreshToken: "refresh-" + ref, ExpiresAt: time.Now().Add(time.Hour)},
		})
	}
	return creds
}

func credentialSelectionSnapshot(svc *ChannelService, creds objects.ChannelCredentials, strategy string, disabled ...string) *Channel {
	entity := &ent.Channel{ID: 73, Name: "selection-fixture", Type: channel.TypeCodex, Credentials: creds, Status: channel.StatusEnabled}
	if !creds.IsOAuth() {
		entity.Type = channel.TypeOpenai
	}
	for _, ref := range disabled {
		entity.DisabledAPIKeys = append(entity.DisabledAPIKeys, objects.DisabledAPIKey{Key: ref})
	}
	ch := withStrategy(buildChannel(entity, nil), strategy, 2)
	ch.apiKeyState = svc.apiKeySelectionStateFor(ch)
	svc.publishAPIKeySelectionSnapshot(ch)
	return ch
}

func credentialSelectionOAuth(t *testing.T, ch *Channel) *RotatingOAuthTokenProvider {
	t.Helper()
	provider, err := newRotatingOAuthTokenProvider(ch, ch.Credentials.GetAllOAuthCredentials(), ch.Name,
		func(entry *objects.NamedOAuthCredentials) (oauth.TokenGetter, AutoRefresher, error) {
			return oauth.NewStaticTokenProvider(entry.Credentials), nil, nil
		})
	require.NoError(t, err)
	return provider
}

func credentialSelectionGet(t *testing.T, ch *Channel, ctx context.Context) string {
	t.Helper()
	ctx = contexts.EnsureContainer(ctx)
	if ch.Credentials.IsOAuth() {
		creds, err := credentialSelectionOAuth(t, ch).Get(ctx)
		require.NoError(t, err)
		ref, ok := contexts.GetChannelAPIKey(ctx)
		require.True(t, ok)
		require.Equal(t, "token-"+ref, creds.AccessToken)
		return ref
	}
	provider, err := getAPIKeyProvider(ch)
	require.NoError(t, err)
	ref := provider.Get(ctx)
	attributed, ok := contexts.GetChannelAPIKey(ctx)
	require.True(t, ok)
	require.Equal(t, ref, attributed)
	return ref
}

func TestCredentialSelection_SixPoliciesManySingleRestored(t *testing.T) {
	for _, kind := range []string{"key", "oauth"} {
		for _, strategy := range credentialSelectionPolicies {
			t.Run(kind+"/"+strategy, func(t *testing.T) {
				client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
				defer client.Close()
				svc := newTestChannelService(client)
				defer func() { svc.enabledChannelsCache.Stop() }()
				creds := credentialSelectionCredentials(kind, "a", "b", "c")
				first := credentialSelectionSnapshot(svc, creds, strategy)
				svc.SetEnabledChannelsForTest([]*Channel{first})
				ctx := contexts.WithTrace(contexts.EnsureContainer(t.Context()), &ent.Trace{TraceID: "selection-session"})
				selected := credentialSelectionGet(t, first, ctx)
				require.Contains(t, []string{"a", "b", "c"}, selected)
				if strategy == objects.APIKeyStrategyPriority || strategy == objects.APIKeyStrategyFixed ||
					strategy == objects.APIKeyStrategyRoundRobin || strategy == objects.APIKeyStrategyRoundRobinSuccess {
					require.Equal(t, "a", selected)
				}
				single := credentialSelectionSnapshot(svc, creds, strategy, "a", "c")
				svc.SetEnabledChannelsForTest([]*Channel{single})
				require.Equal(t, "b", credentialSelectionGet(t, single, ctx))
				if strategy == objects.APIKeyStrategyRoundRobinSuccess {
					svc.onAPIKeySuccess(single.ID, "b", single)
				}
				restored := credentialSelectionSnapshot(svc, creds, strategy)
				svc.SetEnabledChannelsForTest([]*Channel{restored})
				if first.apiKeyState != nil {
					require.Same(t, first.apiKeyState, restored.apiKeyState)
				}
				after := credentialSelectionGet(t, restored, ctx)
				switch strategy {
				case objects.APIKeyStrategyPriority:
					require.Equal(t, "a", after)
				case objects.APIKeyStrategyRandom:
					require.Contains(t, []string{"a", "b", "c"}, after)
				default:
					require.Equal(t, "b", after)
				}
				if strategy == objects.APIKeyStrategyRoundRobinSuccess {
					svc.onAPIKeySuccess(restored.ID, "b", restored)
					require.Equal(t, "c", credentialSelectionGet(t, restored, ctx))
				}
			})
		}
	}
}

func TestCredentialSelection_EmptyAndExplicitOverride(t *testing.T) {
	for _, kind := range []string{"key", "oauth"} {
		for _, strategy := range credentialSelectionPolicies {
			t.Run(kind+"/"+strategy, func(t *testing.T) {
				svc := &ChannelService{}
				ch := credentialSelectionSnapshot(svc, credentialSelectionCredentials(kind, "a", "b"), strategy, "a", "b")
				ctx := contexts.EnsureContainer(t.Context())
				require.Empty(t, newMultiKeyProvider(ch).Get(ctx))
				if kind == "key" {
					_, err := getAPIKeyProvider(ch)
					require.Error(t, err)
					ch.apiKeyOverride = "b"
					require.Equal(t, "b", credentialSelectionGet(t, ch, ctx))
				} else {
					builds := 0
					build := func(entry *objects.NamedOAuthCredentials) (oauth.TokenGetter, AutoRefresher, error) {
						builds++
						return oauth.NewStaticTokenProvider(entry.Credentials), nil, nil
					}
					_, err := newRotatingOAuthTokenProvider(ch, ch.Credentials.OAuths, ch.Name, build)
					require.Error(t, err)
					require.Zero(t, builds, "all-disabled requests must not build or refresh credentials")
					ch.apiKeyOverride = "b"
					provider, err := newRotatingOAuthTokenProvider(ch, ch.Credentials.OAuths, ch.Name, build)
					require.NoError(t, err)
					require.Equal(t, 1, builds)
					token, err := provider.GetToken(ctx)
					require.NoError(t, err)
					require.Equal(t, "token-b", token)
					ch.apiKeyOverride = "unconfigured-private-ref"
					_, err = newRotatingOAuthTokenProvider(ch, ch.Credentials.OAuths, ch.Name, build)
					require.Error(t, err)
					require.NotContains(t, err.Error(), ch.apiKeyOverride)
					_, err = getAPIKeyProvider(ch)
					require.Error(t, err, "an OAuth test ref cannot become API key authentication")
				}
			})
		}
	}
}

func TestCredentialSelection_LegacyOAuthAndAuthenticationBoundary(t *testing.T) {
	for _, strategy := range credentialSelectionPolicies {
		t.Run(strategy, func(t *testing.T) {
			svc := &ChannelService{}
			legacy := objects.ChannelCredentials{OAuth: &oauth.OAuthCredentials{AccessToken: "legacy-token"}}
			ch := credentialSelectionSnapshot(svc, legacy, strategy)
			ctx := contexts.EnsureContainer(t.Context())
			provider := credentialSelectionOAuth(t, ch)
			creds, err := provider.Get(ctx)
			require.NoError(t, err)
			require.Equal(t, "legacy-token", creds.AccessToken)
			ref, ok := contexts.GetChannelAPIKey(ctx)
			require.True(t, ok)
			require.Equal(t, objects.OAuthCredentialRef, ref)
			_, err = getAPIKeyProvider(ch)
			require.Error(t, err)
			disabled := credentialSelectionSnapshot(svc, legacy, strategy, objects.OAuthCredentialRef)
			_, err = newRotatingOAuthTokenProvider(disabled, disabled.Credentials.GetAllOAuthCredentials(), disabled.Name, nil)
			require.Error(t, err)
		})
	}
	for _, creds := range []objects.ChannelCredentials{
		{OAuth: &oauth.OAuthCredentials{RefreshToken: "partial-refresh"}},
		{Azure: &objects.AzureCredential{APIVersion: "synthetic-version"}},
		{GCP: &objects.GCPCredential{ProjectID: "partial-project"}},
	} {
		ch := buildChannel(&ent.Channel{Credentials: creds}, nil)
		_, err := getAPIKeyProvider(ch)
		require.Error(t, err)
	}
	ch := buildChannel(&ent.Channel{Credentials: objects.ChannelCredentials{}}, nil)
	provider, err := getAPIKeyProvider(ch)
	require.NoError(t, err)
	require.Empty(t, provider.Get(t.Context()), "truly empty anonymous credentials remain supported")
}

func TestCredentialSelection_StaleProviderDoesNotWriteCurrentState(t *testing.T) {
	for _, strategy := range []string{objects.APIKeyStrategySticky, objects.APIKeyStrategyRoundRobin, objects.APIKeyStrategyRoundRobinSuccess, objects.APIKeyStrategyFixed} {
		t.Run(strategy, func(t *testing.T) {
			client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
			defer client.Close()
			svc := newTestChannelService(client)
			defer func() { svc.enabledChannelsCache.Stop() }()
			old := credentialSelectionSnapshot(svc, credentialSelectionCredentials("oauth", "old-a", "old-b"), strategy)
			svc.SetEnabledChannelsForTest([]*Channel{old})
			oldProvider := credentialSelectionOAuth(t, old)
			current := credentialSelectionSnapshot(svc, credentialSelectionCredentials("oauth", "new-a", "new-b"), strategy)
			svc.SetEnabledChannelsForTest([]*Channel{current})
			ctx := contexts.WithTrace(contexts.EnsureContainer(t.Context()), &ent.Trace{TraceID: "stale-session"})
			credentialSelectionGet(t, current, ctx)
			st := current.apiKeyState
			counter, fixed, cursor, count := st.rrCounter, st.fixedCursorKey, st.rrSuccessCursor, st.rrSuccessCount
			var sticky string
			if st.stickyCache != nil {
				sticky, _ = st.stickyCache.Peek("stale-session")
			}
			creds, err := oldProvider.Get(ctx)
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(creds.AccessToken, "token-old-"))
			require.Equal(t, counter, st.rrCounter)
			require.Equal(t, fixed, st.fixedCursorKey)
			require.Equal(t, cursor, st.rrSuccessCursor)
			require.Equal(t, count, st.rrSuccessCount)
			if st.stickyCache != nil {
				after, _ := st.stickyCache.Peek("stale-session")
				require.Equal(t, sticky, after)
			}
			svc.onAPIKeySuccess(old.ID, cursor, old)
			require.Equal(t, count, st.rrSuccessCount)
			require.Equal(t, cursor, st.rrSuccessCursor)
		})
	}
}

func TestCredentialSelection_FeedbackGenerationAndMissingIdentity(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()
	svc := newTestChannelService(client)
	dbctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	entity := createTestChannelWithAPIKeys(t, client, dbctx, "feedback-generation", []string{"a", "b"})
	entity = entity.Update().SetType(channel.TypeCodex).SetCredentials(credentialSelectionCredentials("oauth", "a", "b")).SaveX(dbctx)
	old := withStrategy(buildChannel(entity, nil), objects.APIKeyStrategyRoundRobinSuccess, 2)
	old.apiKeyState = svc.apiKeySelectionStateFor(old)
	svc.publishAPIKeySelectionSnapshot(old)
	svc.SetEnabledChannelsForTest([]*Channel{old})
	ctx := contexts.EnsureContainer(t.Context())
	require.Equal(t, "a", credentialSelectionGet(t, old, ctx))
	creds := credentialSelectionCredentials("oauth", "a", "b")
	creds.OAuths[0].Credentials.AccessToken = "replacement-token"
	entity = entity.Update().SetCredentials(creds).SetBaseURL("https://replacement.invalid").SaveX(dbctx)
	current := withStrategy(buildChannel(entity, nil), objects.APIKeyStrategyRoundRobinSuccess, 2)
	current.apiKeyState = svc.apiKeySelectionStateFor(current)
	svc.publishAPIKeySelectionSnapshot(current)
	svc.SetEnabledChannelsForTest([]*Channel{current})
	st := current.apiKeyState
	rule := objects.APIKeyAutoDisableRule{StatusCodes: []int{401}, Times: 3, Action: objects.APIKeyAutoDisableActionPermanent}
	ruleKey := apiKeyRuleCounterKey("a", autoDisableScopeGlobal, 0, rule)
	svc.apiKeyErrorCounts = map[int]map[string]map[int]int{current.ID: {ruleKey: {0: 2}}}
	for _, snapshot := range []*Channel{nil, old} {
		svc.RecordPerformance(ctx, &PerformanceRecord{ChannelID: current.ID, APIKey: "a", CredentialSnapshot: snapshot, Success: true, RequestCompleted: true, EndTime: time.Now()})
		require.Zero(t, st.rrSuccessCount)
		require.Equal(t, "a", st.rrSuccessCursor)
		require.Equal(t, 2, svc.apiKeyErrorCounts[current.ID][ruleKey][0])
	}
	// Metrics remain observable even though credential mutation was rejected.
	metrics, err := svc.GetChannelMetrics(ctx, current.ID)
	require.NoError(t, err)
	require.EqualValues(t, 2, metrics.SuccessCount)
	svc.RecordPerformance(ctx, &PerformanceRecord{ChannelID: current.ID, APIKey: "a", CredentialSnapshot: current, Success: true, RequestCompleted: true, EndTime: time.Now()})
	require.Equal(t, 1, st.rrSuccessCount)
	require.Empty(t, svc.apiKeyErrorCounts[current.ID])
	svc.RecordPerformance(ctx, &PerformanceRecord{ChannelID: current.ID, APIKey: "a", CredentialSnapshot: current, Success: true, RequestCompleted: true, EndTime: time.Now()})
	require.Equal(t, "b", st.rrSuccessCursor)
	// A deleted channel and an explicit test snapshot cannot write serving state.
	svc.SetEnabledChannelsForTest(nil)
	svc.RecordPerformance(ctx, &PerformanceRecord{ChannelID: current.ID, APIKey: "b", CredentialSnapshot: current, Success: true, RequestCompleted: true, EndTime: time.Now()})
	require.Equal(t, "b", st.rrSuccessCursor)
	encoded, err := json.Marshal(&PerformanceRecord{CredentialSnapshot: current})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "replacement-token")
	require.NotContains(t, string(encoded), "replacement.invalid")
}

func TestCredentialSelection_AntigravityPairsAndLegacyRef(t *testing.T) {
	svc := &ChannelService{}
	entity := &ent.Channel{ID: 74, Type: channel.TypeAntigravity, Credentials: credentialSelectionCredentials("oauth", "a", "b")}
	ch := withStrategy(buildChannel(entity, nil), objects.APIKeyStrategyRoundRobin)
	ch.apiKeyState = svc.apiKeySelectionStateFor(ch)
	svc.publishAPIKeySelectionSnapshot(ch)
	provider := credentialSelectionOAuth(t, ch)
	ctx := contexts.EnsureContainer(t.Context())
	for _, ref := range []string{"a", "b", "a"} {
		creds, project, err := provider.GetForRequest(ctx)
		require.NoError(t, err)
		require.Equal(t, "token-"+ref, creds.AccessToken)
		require.Equal(t, "project-"+ref, project)
	}
	legacy := &ent.Channel{Type: channel.TypeAntigravity, Credentials: objects.ChannelCredentials{APIKey: "synthetic-refresh|synthetic-project"}}
	legacySnapshot := buildChannel(legacy, nil)
	require.Equal(t, []string{objects.OAuthCredentialRef}, selectableKeys(legacySnapshot))
	legacy.DisabledAPIKeys = []objects.DisabledAPIKey{{Key: objects.OAuthCredentialRef}}
	require.Empty(t, selectableKeys(buildChannel(legacy, nil)))
}

func TestCredentialSelection_DisableReenableAndScheduledRecovery(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()
	ctx := contexts.EnsureContainer(authz.WithTestBypass(ent.NewContext(t.Context(), client)))
	svc := newReloadableChannelService(t, client)
	entity, err := client.Channel.Create().SetName("named-disable-recovery").SetType(channel.TypeCodex).
		SetBaseURL("https://synthetic.invalid/backend-api/codex").
		SetCredentials(credentialSelectionCredentials("oauth", "a", "b")).
		SetSupportedModels([]string{"gpt-test"}).SetDefaultTestModel("gpt-test").SetStatus(channel.StatusEnabled).
		SetPolicies(objects.ChannelPolicies{APIKeyAutoDisableMode: objects.APIKeyAutoDisableModeCustom,
			APIKeyAutoDisableRules: []objects.APIKeyAutoDisableRule{{StatusCodes: []int{401}, Times: 1, Action: objects.APIKeyAutoDisableActionPermanent}}}).Save(ctx)
	require.NoError(t, err)
	require.NoError(t, svc.ReloadEnabledChannelsCache(ctx))
	first := svc.GetEnabledChannel(entity.ID)
	require.NotNil(t, first)
	provider := credentialSelectionOAuth(t, first)
	_, err = provider.Get(ctx)
	require.NoError(t, err)
	ref, ok := contexts.GetChannelAPIKey(ctx)
	require.True(t, ok)
	svc.RecordPerformance(ctx, &PerformanceRecord{ChannelID: first.ID, APIKey: ref, CredentialSnapshot: first,
		ResponseStatusCode: 401, RequestCompleted: true, EndTime: time.Now()})
	stored, err := client.Channel.Get(ctx, entity.ID)
	require.NoError(t, err)
	require.Len(t, stored.DisabledAPIKeys, 1)
	require.Equal(t, ref, stored.DisabledAPIKeys[0].Key)
	other := "a"
	if ref == other {
		other = "b"
	}
	require.NoError(t, svc.DisableAPIKey(ctx, entity.ID, other, 401, "synthetic manual disable"))
	stored, err = client.Channel.Get(ctx, entity.ID)
	require.NoError(t, err)
	require.Equal(t, channel.StatusDisabled, stored.Status)
	// Re-enabling only the channel cannot re-enable its subscriptions.
	stored, err = client.Channel.UpdateOneID(entity.ID).SetStatus(channel.StatusEnabled).Save(ctx)
	require.NoError(t, err)
	_, err = svc.buildChannelWithTransformer(stored)
	require.Error(t, err)
	forced, err := svc.buildChannelWithTransformer(stored, other)
	require.NoError(t, err)
	request := &llm.Request{Model: "gpt-test", Messages: []llm.Message{{Role: "user", Content: llm.MessageContent{Content: new("hello")}}}}
	raw, err := forced.Outbound.TransformRequest(ctx, request)
	require.NoError(t, err)
	require.Equal(t, "token-"+other, raw.Auth.APIKey)
	// Expired scheduled disable restores only its own entry; manual stays disabled.
	past := time.Now().Add(-time.Minute)
	stored, err = client.Channel.UpdateOneID(entity.ID).SetDisabledAPIKeys([]objects.DisabledAPIKey{
		{Key: ref, ExpiresAt: &past}, {Key: other},
	}).Save(ctx)
	require.NoError(t, err)
	svc.cleanupExpiredDisabledAPIKeys(ctx)
	stored, err = client.Channel.Get(ctx, entity.ID)
	require.NoError(t, err)
	require.Len(t, stored.DisabledAPIKeys, 1)
	require.Equal(t, other, stored.DisabledAPIKeys[0].Key)
	recovered, err := svc.buildChannelWithTransformer(stored)
	require.NoError(t, err)
	raw, err = recovered.Outbound.TransformRequest(ctx, request)
	require.NoError(t, err)
	require.Equal(t, "token-"+ref, raw.Auth.APIKey)
}

func TestCredentialSelection_RealOAuthOutboundKeepsEndpointTokenGeneration(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()
	svc := newReloadableChannelService(t, client)
	entity := &ent.Channel{ID: 75, Name: "real-outbound", Type: channel.TypeCodex, BaseURL: "https://old.invalid/backend-api/codex", Credentials: credentialSelectionCredentials("oauth", "private-entry-ref")}
	old, err := svc.buildChannelWithTransformer(entity)
	require.NoError(t, err)
	svc.publishAPIKeySelectionSnapshot(old)
	copyEntity := *entity
	copyEntity.BaseURL = "https://new.invalid/backend-api/codex"
	copyEntity.Credentials = credentialSelectionCredentials("oauth", "private-entry-ref")
	copyEntity.Credentials.OAuths[0].Credentials.AccessToken = "new-generation-token"
	current, err := svc.buildChannelWithTransformer(&copyEntity)
	require.NoError(t, err)
	svc.publishAPIKeySelectionSnapshot(current)
	request := &llm.Request{Model: "gpt-test", Messages: []llm.Message{{Role: "user", Content: llm.MessageContent{Content: new("hello")}}}}
	ctx := contexts.EnsureContainer(t.Context())
	for _, tc := range []struct {
		ch              *Channel
		endpoint, token string
	}{
		{old, "old.invalid", "token-private-entry-ref"},
		{current, "new.invalid", "new-generation-token"},
		{old, "old.invalid", "token-private-entry-ref"},
	} {
		raw, err := tc.ch.Outbound.TransformRequest(ctx, request)
		require.NoError(t, err)
		require.Contains(t, raw.URL, tc.endpoint)
		require.NotNil(t, raw.Auth)
		require.Equal(t, tc.token, raw.Auth.APIKey)
		require.NotContains(t, string(raw.Body), "private-entry-ref")
		require.NotContains(t, raw.URL, "private-entry-ref")
	}
}
