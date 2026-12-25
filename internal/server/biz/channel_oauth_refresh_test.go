// 职责: 验证 OAuth 条目刷新竞争、回滚、私有快照和旧 provider 退出。
// 关联文件:
//
//	internal/server/biz/channel_oauth_refresh.go
//	internal/server/biz/channel_internal.go
//	internal/server/biz/channel_oauth_provider.go
//	internal/server/biz/channel_llm.go
//
// 遵循的 Rules:
//
//	.agents/rules/go-general.md
//	.agents/rules/biz-services.md
//
// 注意事项:
//
//	通过 Ent hook 固定读后写前交错和相同时间戳，不依赖 sleep 或放宽断言。
package biz

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/oauth"
	"github.com/looplj/axonhub/llm/transformer/openai/codex"
)

func oauthRefreshTestToken(value string) *oauth.OAuthCredentials {
	return &oauth.OAuthCredentials{
		AccessToken: value, RefreshToken: value + "-refresh",
		ExpiresAt: time.Now().Add(time.Hour).UTC(), Scopes: []string{"test-scope"},
	}
}

func newOAuthRefreshTestChannel(t *testing.T, named bool) (*ChannelService, *ent.Client, context.Context, *ent.Channel) {
	t.Helper()
	db := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), db))
	creds := objects.ChannelCredentials{OAuth: oauthRefreshTestToken("initial-a")}
	if named {
		creds = objects.ChannelCredentials{OAuths: []objects.NamedOAuthCredentials{
			{ID: "entry-a", Name: "Account A", ProjectID: "project-a", Credentials: oauthRefreshTestToken("initial-a")},
			{ID: "entry-b", Name: "Account B", ProjectID: "project-b", Credentials: oauthRefreshTestToken("initial-b")},
		}}
	}
	created := db.Channel.Create().SetName("refresh-test").SetType(channel.TypeCodex).
		SetBaseURL("https://example.invalid").SetDefaultTestModel("test").SetSupportedModels([]string{"test"}).
		SetCredentials(creds).SaveX(ctx)
	svc := NewChannelServiceForTest(db)
	t.Cleanup(func() { svc.Stop(); _ = db.Close() })
	return svc, db, ctx, created
}

// interleaveOAuthRefresh runs a second real mutation after the refresh read and
// before its guarded SQL write. Reentrant mutations bypass only this test hook.
func interleaveOAuthRefresh(db *ent.Client, action func(context.Context) error) *atomic.Bool {
	fired := &atomic.Bool{}
	db.Channel.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			if _, ok := mutation.Field(channel.FieldCredentials); ok && fired.CompareAndSwap(false, true) {
				if err := action(ctx); err != nil {
					return nil, err
				}
			}
			return next.Mutate(ctx, mutation)
		})
	})
	return fired
}

func TestOAuthRefresh_NamedConcurrentEdits(t *testing.T) {
	for _, scenario := range []string{"rename", "other-entry", "replace", "delete", "replace-id", "project", "type", "api-key", "legacy-layout"} {
		t.Run(scenario, func(t *testing.T) {
			svc, db, ctx, source := newOAuthRefreshTestChannel(t, true)
			callback := svc.onOAuthEntryRefreshed(source, "entry-a")
			initial := oauthRefreshSnapshot(source)
			admin := oauthRefreshSnapshot(source).Credentials
			switch scenario {
			case "rename":
				admin.OAuths[0].Name = "Renamed Account"
				admin.ManagementAPIKey = "synthetic-management-key"
			case "other-entry":
				admin.OAuths[1].Credentials = oauthRefreshTestToken("admin-b")
			case "replace":
				admin.OAuths[0].Credentials = oauthRefreshTestToken("admin-a")
			case "delete":
				admin.OAuths = admin.OAuths[1:]
			case "replace-id":
				admin.OAuths[0].ID = "replacement-a"
			case "project":
				admin.OAuths[0].ProjectID = "replacement-project"
			case "api-key":
				admin = objects.ChannelCredentials{APIKey: "synthetic-admin-key"}
			case "legacy-layout":
				admin = objects.ChannelCredentials{OAuth: oauthRefreshTestToken("admin-legacy")}
			}
			fired := interleaveOAuthRefresh(db, func(hookCtx context.Context) error {
				update := db.Channel.UpdateOneID(source.ID).SetCredentials(admin).
					SetName("admin-name").SetUpdatedAt(source.UpdatedAt)
				if scenario == "type" {
					update.SetType(channel.TypeClaudecode)
				}
				_, err := update.Save(hookCtx)
				return err
			})
			err := callback(ctx, oauthRefreshTestToken("rotated-a"))
			require.True(t, fired.Load(), "must exercise a write racing the refresh read")
			stored := db.Channel.GetX(ctx, source.ID)
			require.Equal(t, "admin-name", stored.Name)
			require.Equal(t, initial.Credentials, source.Credentials, "callback mutated the serving snapshot")
			if scenario == "rename" || scenario == "other-entry" {
				require.NoError(t, err)
				require.Equal(t, "rotated-a", stored.Credentials.OAuths[0].Credentials.AccessToken)
				require.Equal(t, admin.OAuths[0].Name, stored.Credentials.OAuths[0].Name)
				require.Equal(t, admin.OAuths[1], stored.Credentials.OAuths[1])
				require.Equal(t, admin.ManagementAPIKey, stored.Credentials.ManagementAPIKey)
				require.NoError(t, callback(ctx, oauthRefreshTestToken("next-a")))
				require.Equal(t, "next-a", db.Channel.GetX(ctx, source.ID).Credentials.OAuths[0].Credentials.AccessToken)
				return
			}
			var conflict *oauth.CredentialConflictError
			require.ErrorAs(t, err, &conflict)
			require.Equal(t, admin, stored.Credentials, "old provider overwrote the administrator")
			if scenario == "replace" {
				require.Equal(t, "admin-a", conflict.Credentials.AccessToken)
				require.NoError(t, callback(ctx, oauthRefreshTestToken("winner-next")))
				require.Equal(t, "winner-next", db.Channel.GetX(ctx, source.ID).Credentials.OAuths[0].Credentials.AccessToken)
			} else {
				require.Nil(t, conflict.Credentials, "old token/project binding must retire")
				err = callback(ctx, oauthRefreshTestToken("must-not-resurrect"))
				require.ErrorAs(t, err, &conflict)
				require.Nil(t, conflict.Credentials)
				require.Equal(t, admin, db.Channel.GetX(ctx, source.ID).Credentials)
			}
		})
	}
}

func TestOAuthRefresh_CompetingProviders(t *testing.T) {
	for _, sameEntry := range []bool{false, true} {
		t.Run(fmt.Sprintf("same-entry=%t", sameEntry), func(t *testing.T) {
			svc, db, ctx, source := newOAuthRefreshTestChannel(t, true)
			first := svc.onOAuthEntryRefreshed(source, "entry-a")
			secondRef := "entry-b"
			if sameEntry {
				secondRef = "entry-a"
			}
			second := svc.onOAuthEntryRefreshed(source, secondRef)
			interleaveOAuthRefresh(db, func(hookCtx context.Context) error {
				return second(hookCtx, oauthRefreshTestToken("second-winner"))
			})
			err := first(ctx, oauthRefreshTestToken("first-result"))
			stored := db.Channel.GetX(ctx, source.ID)
			if sameEntry {
				var conflict *oauth.CredentialConflictError
				require.ErrorAs(t, err, &conflict)
				require.Equal(t, "second-winner", conflict.Credentials.AccessToken)
				require.Equal(t, "second-winner", stored.Credentials.OAuths[0].Credentials.AccessToken)
			} else {
				require.NoError(t, err)
				require.Equal(t, "first-result", stored.Credentials.OAuths[0].Credentials.AccessToken)
				require.Equal(t, "second-winner", stored.Credentials.OAuths[1].Credentials.AccessToken)
			}
			require.NoError(t, first(ctx, oauthRefreshTestToken("first-next")))
			err = second(ctx, oauthRefreshTestToken("second-next"))
			if sameEntry {
				var conflict *oauth.CredentialConflictError
				require.ErrorAs(t, err, &conflict)
				require.Equal(t, "first-next", conflict.Credentials.AccessToken)
				require.NoError(t, second(ctx, oauthRefreshTestToken("second-after-reconcile")))
				require.Equal(t, "second-after-reconcile", db.Channel.GetX(ctx, source.ID).Credentials.OAuths[0].Credentials.AccessToken)
				return
			}
			require.NoError(t, err)
			stored = db.Channel.GetX(ctx, source.ID)
			require.Equal(t, "first-next", stored.Credentials.OAuths[0].Credentials.AccessToken)
			require.Equal(t, "second-next", stored.Credentials.OAuths[1].Credentials.AccessToken)
		})
	}
}

func TestOAuthRefresh_LegacyTimestampCollision(t *testing.T) {
	for _, layout := range []string{"oauth", "json", "api-key", "deleted-channel", "named-layout"} {
		t.Run(layout, func(t *testing.T) {
			svc, db, ctx, source := newOAuthRefreshTestChannel(t, false)
			callback := svc.onTokenRefreshed(source)
			winner := oauthRefreshTestToken("admin-winner")
			admin := objects.ChannelCredentials{OAuth: winner}
			switch layout {
			case "json":
				encoded, err := winner.ToJSON()
				require.NoError(t, err)
				admin = objects.ChannelCredentials{APIKey: encoded}
			case "api-key":
				admin = objects.ChannelCredentials{APIKey: "synthetic-admin-key"}
			case "named-layout":
				admin = objects.ChannelCredentials{OAuths: []objects.NamedOAuthCredentials{{ID: objects.OAuthCredentialRef, Credentials: winner}}}
			}
			if layout == "deleted-channel" {
				require.NoError(t, db.Channel.DeleteOneID(source.ID).Exec(ctx))
			} else {
				saved := db.Channel.UpdateOneID(source.ID).SetUpdatedAt(source.UpdatedAt).SetCredentials(admin).SaveX(ctx)
				require.True(t, source.UpdatedAt.Equal(saved.UpdatedAt), "reproduce an equal-version credential replacement")
			}
			err := callback(ctx, oauthRefreshTestToken("loser"))
			var conflict *oauth.CredentialConflictError
			require.ErrorAs(t, err, &conflict)
			if layout == "oauth" || layout == "json" {
				require.Equal(t, winner.AccessToken, conflict.Credentials.AccessToken)
				require.NoError(t, callback(ctx, oauthRefreshTestToken("next")))
				stored := db.Channel.GetX(ctx, source.ID)
				require.Equal(t, "next", stored.Credentials.OAuth.AccessToken)
				decoded, err := oauth.ParseCredentialsJSON(stored.Credentials.APIKey)
				require.NoError(t, err)
				require.Equal(t, "next-refresh", decoded.RefreshToken)
			} else {
				require.Nil(t, conflict.Credentials)
				if layout != "deleted-channel" {
					require.Equal(t, admin, db.Channel.GetX(ctx, source.ID).Credentials)
				}
			}
			require.Equal(t, "initial-a", source.Credentials.OAuth.AccessToken)
		})
	}
}

func TestOAuthRefresh_PrivateSnapshotOnFailure(t *testing.T) {
	svc, db, ctx, source := newOAuthRefreshTestChannel(t, true)
	callback := svc.onOAuthEntryRefreshed(source, "entry-a")
	initial := oauthRefreshSnapshot(source)
	injected := errors.New("synthetic persistence failure")
	interleaveOAuthRefresh(db, func(context.Context) error { return injected })
	refreshed := oauthRefreshTestToken("rotated")
	require.ErrorIs(t, callback(ctx, refreshed), injected)
	require.Equal(t, initial.Credentials, source.Credentials)
	require.Equal(t, initial.Credentials, db.Channel.GetX(ctx, source.ID).Credentials)
	// The callback already owns a copy, so even mutation of the caller's entry
	// and scopes cannot change the identity against which it persists.
	source.Credentials.OAuths[0].Credentials.AccessToken = "caller-mutated"
	source.Credentials.OAuths[0].Credentials.Scopes[0] = "caller-scope"
	require.NoError(t, callback(ctx, refreshed))
	refreshed.Scopes[0] = "caller-refreshed-scope"
	require.NoError(t, callback(ctx, oauthRefreshTestToken("next")))
	stored := db.Channel.GetX(ctx, source.ID)
	require.Equal(t, "next", stored.Credentials.OAuths[0].Credentials.AccessToken)
	require.Equal(t, "initial-b", stored.Credentials.OAuths[1].Credentials.AccessToken)
	require.Equal(t, []string{"test-scope"}, stored.Credentials.OAuths[0].Credentials.Scopes)
}

func TestOAuthRefresh_TransactionSnapshot(t *testing.T) {
	for _, named := range []bool{false, true} {
		for _, commit := range []bool{false, true} {
			t.Run(fmt.Sprintf("named=%t/commit=%t", named, commit), func(t *testing.T) {
				svc, db, ctx, source := newOAuthRefreshTestChannel(t, named)
				callback := svc.onTokenRefreshed(source)
				ref := objects.OAuthCredentialRef
				if named {
					ref = "entry-a"
					callback = svc.onOAuthEntryRefreshed(source, ref)
				}
				tx, err := db.Tx(ctx)
				require.NoError(t, err)
				txCtx := ent.NewContext(ent.NewTxContext(ctx, tx), tx.Client())
				require.NoError(t, callback(txCtx, oauthRefreshTestToken("in-transaction")))
				inTx := tx.Channel.GetX(txCtx, source.ID)
				require.Equal(t, "in-transaction", oauthRefreshEntry(inTx, ref).Credentials.AccessToken)
				if commit {
					require.NoError(t, tx.Commit())
				} else {
					require.NoError(t, tx.Rollback())
				}
				stored := db.Channel.GetX(ctx, source.ID)
				want := "initial-a"
				if commit {
					want = "in-transaction"
				}
				require.Equal(t, want, oauthRefreshEntry(stored, ref).Credentials.AccessToken)
				require.NoError(t, callback(ctx, oauthRefreshTestToken("after-transaction")), "private snapshot published a rollback or missed the commit")
				require.Equal(t, "after-transaction", oauthRefreshEntry(db.Channel.GetX(ctx, source.ID), ref).Credentials.AccessToken)
				require.Equal(t, "initial-a", oauthRefreshEntry(source, ref).Credentials.AccessToken)
			})
		}
	}
}

func TestOAuthRefresh_ConcurrentLegacyCallbackPersistsNext(t *testing.T) {
	svc, db, ctx, source := newOAuthRefreshTestChannel(t, false)
	callback := svc.onTokenRefreshed(source)
	done := make(chan error, 2)
	start := make(chan struct{})
	for _, value := range []string{"concurrent-one", "concurrent-two"} {
		go func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					t.Errorf("refresh callback panicked: %v", recovered)
					done <- fmt.Errorf("refresh callback panic: %v", recovered)
				}
			}()
			<-start
			done <- callback(ctx, oauthRefreshTestToken(value))
		}()
	}
	close(start)
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	require.NoError(t, callback(ctx, oauthRefreshTestToken("subsequent")))
	require.Equal(t, "subsequent", db.Channel.GetX(ctx, source.ID).Credentials.OAuth.AccessToken)
	require.Equal(t, "initial-a", source.Credentials.OAuth.AccessToken)
}

type oauthRefreshLifecycleProbe struct {
	started chan struct{}
	stopped chan struct{}
}

func (p *oauthRefreshLifecycleProbe) StartAutoRefresh(context.Context, oauth.AutoRefreshOptions) {
	close(p.started)
}

func (p *oauthRefreshLifecycleProbe) StopAutoRefresh() { close(p.stopped) }

func TestOAuthRefresh_CacheSwapStopsOldProviderAndGuardsFinalWrite(t *testing.T) {
	svc, db, ctx, source := newOAuthRefreshTestChannel(t, true)
	callback := svc.onOAuthEntryRefreshed(source, "entry-a")
	oldProbe := &oauthRefreshLifecycleProbe{started: make(chan struct{}), stopped: make(chan struct{})}
	newProbe := &oauthRefreshLifecycleProbe{started: make(chan struct{}), stopped: make(chan struct{})}
	oldChannel := &Channel{Channel: source}
	svc.setupAutoRefresh(oldChannel, oldProbe, oauth.AutoRefreshOptions{})
	oldChannel.startTokenProvider()
	admin := oauthRefreshSnapshot(source).Credentials
	admin.OAuths = admin.OAuths[1:]
	updated := db.Channel.UpdateOneID(source.ID).SetCredentials(admin).SaveX(ctx)
	newChannel := &Channel{Channel: updated}
	svc.setupAutoRefresh(newChannel, newProbe, oauth.AutoRefreshOptions{})
	svc.onEnabledChannelsSwap([]*Channel{oldChannel}, []*Channel{newChannel})
	<-newProbe.started
	<-oldProbe.stopped
	var conflict *oauth.CredentialConflictError
	require.ErrorAs(t, callback(ctx, oauthRefreshTestToken("late-result")), &conflict)
	require.Nil(t, conflict.Credentials)
	require.Equal(t, admin, db.Channel.GetX(ctx, source.ID).Credentials)
	newChannel.stopTokenProvider()
}

func TestOAuthRefresh_AntigravityPersistenceKeepsBinding(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(fmt.Sprintf("named=%t", named), func(t *testing.T) {
			svc, db, ctx, source := newOAuthRefreshTestChannel(t, named)
			update := db.Channel.UpdateOneID(source.ID).SetType(channel.TypeAntigravity)
			if !named {
				creds := source.Credentials
				creds.APIKey = "initial-a-refresh|project-a"
				update.SetCredentials(creds)
			}
			source = update.SaveX(ctx)
			ref := objects.OAuthCredentialRef
			if named {
				ref = "entry-a"
			}
			refreshed := oauthRefreshTestToken("antigravity-next")
			require.NoError(t, svc.onOAuthEntryRefreshed(source, ref)(ctx, refreshed))
			stored := db.Channel.GetX(ctx, source.ID)
			entries := antigravityCredentialEntries(stored)
			require.Equal(t, refreshed.AccessToken, entries[0].Credentials.AccessToken)
			require.True(t, refreshed.ExpiresAt.Equal(entries[0].Credentials.ExpiresAt))
			require.Equal(t, "project-a", entries[0].ProjectID)
			if named {
				require.Equal(t, "initial-b", entries[1].Credentials.AccessToken)
				require.Equal(t, "project-b", entries[1].ProjectID)
			} else {
				require.Equal(t, "antigravity-next-refresh|project-a", stored.Credentials.APIKey)
			}
		})
	}
}

func TestOAuthRefresh_NamedProviderReconcilesAndPersistsNext(t *testing.T) {
	svc, db, ctx, source := newOAuthRefreshTestChannel(t, true)
	callback := svc.onOAuthEntryRefreshed(source, "entry-a")
	admin := oauthRefreshSnapshot(source).Credentials
	admin.OAuths[0].Credentials = oauthRefreshTestToken("admin")
	db.Channel.UpdateOneID(source.ID).SetUpdatedAt(source.UpdatedAt).SetCredentials(admin).SaveX(ctx)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Form.Get("refresh_token") {
		case "initial-a-refresh":
			_, _ = w.Write([]byte(`{"access_token":"loser","refresh_token":"loser-refresh","expires_in":3600}`))
		case "admin-refresh":
			_, _ = w.Write([]byte(`{"access_token":"next","refresh_token":"next-refresh","expires_in":3600}`))
		default:
			t.Error("provider followed a losing refresh chain")
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer upstream.Close()
	provider := oauth.NewTokenProvider(oauth.TokenProviderParams{
		Credentials: copyOAuthRefreshCredentials(source.Credentials.OAuths[0].Credentials),
		HTTPClient:  httpclient.NewHttpClientWithClient(upstream.Client()),
		OAuthUrls:   oauth.OAuthUrls{TokenUrl: upstream.URL}, OnRefreshed: callback,
	})
	got, err := provider.EnsureFresh(ctx, 2*time.Hour)
	require.NoError(t, err)
	require.Equal(t, "admin", got.AccessToken)
	got, err = provider.EnsureFresh(ctx, 2*time.Hour)
	require.NoError(t, err)
	require.Equal(t, "next", got.AccessToken)
	require.Equal(t, int32(2), calls.Load())
	stored := db.Channel.GetX(ctx, source.ID)
	require.Equal(t, "next-refresh", stored.Credentials.OAuths[0].Credentials.RefreshToken)
	require.Equal(t, "initial-b", stored.Credentials.OAuths[1].Credentials.AccessToken)
	require.Equal(t, "initial-a", source.Credentials.OAuths[0].Credentials.AccessToken)
}

func TestOAuthRefresh_ExpiredOutboundKeepsEndpointBinding(t *testing.T) {
	for _, named := range []bool{false, true} {
		for _, binding := range []string{"base", "endpoint-base", "endpoint-path", "same-binding", "equivalent-endpoint"} {
			t.Run(fmt.Sprintf("named=%t/%s", named, binding), func(t *testing.T) {
				svc, db, ctx, source := newOAuthRefreshTestChannel(t, named)
				creds := oauthRefreshSnapshot(source).Credentials
				if named {
					creds.OAuths = creds.OAuths[:1]
					creds.OAuths[0].Credentials.ExpiresAt = time.Now().Add(-time.Hour)
				} else {
					creds.OAuth.ExpiresAt = time.Now().Add(-time.Hour)
				}
				source = db.Channel.UpdateOneID(source.ID).SetCredentials(creds).
					SetEndpoints([]objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIResponse.String(), Path: "/old-response"}}).SaveX(ctx)
				initial := oauthRefreshSnapshot(source)
				admin := oauthRefreshSnapshot(source).Credentials
				if named {
					admin.OAuths[0].Credentials = oauthRefreshTestToken("admin-winner")
				} else {
					admin.OAuth = oauthRefreshTestToken("admin-winner")
				}
				var calls atomic.Int32
				mutationResult := make(chan error, 1)
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					update := db.Channel.UpdateOneID(source.ID).SetCredentials(admin).SetUpdatedAt(source.UpdatedAt)
					switch binding {
					case "base":
						update.SetBaseURL("https://replacement.invalid")
					case "endpoint-base":
						update.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIResponse.String(), BaseURL: "https://replacement.invalid", Path: "/old-response"}})
					case "endpoint-path":
						update.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIResponse.String(), Path: "/replacement-response"}})
					case "equivalent-endpoint":
						update.SetEndpoints([]objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIResponse.String(), BaseURL: source.BaseURL, Path: "/old-response", Transport: objects.ChannelEndpointTransportHTTP}})
					}
					_, err := update.Save(ctx)
					mutationResult <- err
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"refresh-loser","refresh_token":"refresh-loser-next","expires_in":3600}`))
				}))
				defer upstream.Close()
				tokens, err := svc.assembleOAuthTokenProvider(source, buildChannel(source, nil), func(entry *objects.NamedOAuthCredentials, onRefreshed func(context.Context, *oauth.OAuthCredentials) error) (oauth.TokenGetter, AutoRefresher, error) {
					provider := oauth.NewTokenProvider(oauth.TokenProviderParams{Credentials: entry.Credentials, HTTPClient: httpclient.NewHttpClientWithClient(upstream.Client()), OAuthUrls: oauth.OAuthUrls{TokenUrl: upstream.URL}, OnRefreshed: onRefreshed})
					return provider, provider, nil
				})
				require.NoError(t, err)
				outbound, err := codex.NewOutboundTransformer(codex.Params{TokenProvider: tokens, BaseURL: source.BaseURL, EndpointPath: "/old-response", Transport: "http"})
				require.NoError(t, err)
				request := &llm.Request{Model: "test", Messages: []llm.Message{{Role: "user", Content: llm.MessageContent{Content: new("hello")}}}}
				raw, err := outbound.TransformRequest(contexts.EnsureContainer(ctx), request)
				require.NoError(t, <-mutationResult)
				require.Equal(t, int32(1), calls.Load(), "must exercise an actual expired-token refresh")
				if binding == "same-binding" || binding == "equivalent-endpoint" {
					require.NoError(t, err)
					require.Contains(t, raw.URL, "example.invalid")
					require.Equal(t, "admin-winner", raw.Auth.APIKey)
				} else {
					require.Error(t, err, "old outbound must retire rather than adopt a token for the replacement endpoint")
					_, err = outbound.TransformRequest(contexts.EnsureContainer(ctx), request)
					require.Error(t, err)
					require.Equal(t, int32(1), calls.Load(), "retired provider must not refresh again")
				}
				require.Equal(t, admin, db.Channel.GetX(ctx, source.ID).Credentials)
				require.Equal(t, initial.Credentials, source.Credentials)
				require.Equal(t, initial.Endpoints, source.Endpoints)
			})
		}
	}
}

func TestOAuthRefresh_EndpointFinalCASAndPrivateCopy(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(fmt.Sprintf("named=%t", named), func(t *testing.T) {
			svc, db, ctx, source := newOAuthRefreshTestChannel(t, named)
			timeout := int64(10000)
			source = db.Channel.UpdateOneID(source.ID).SetEndpoints([]objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIResponse.String(), Path: "/original", HandshakeTimeoutMs: &timeout}}).SaveX(ctx)
			copy := oauthRefreshSnapshot(source)
			copy.Endpoints[0].Path = "/private"
			*copy.Endpoints[0].HandshakeTimeoutMs = 20000
			require.Equal(t, "/original", source.Endpoints[0].Path)
			require.Equal(t, int64(10000), *source.Endpoints[0].HandshakeTimeoutMs)
			callback := svc.onTokenRefreshed(source)
			if named {
				callback = svc.onOAuthEntryRefreshed(source, "entry-a")
			}
			fired := interleaveOAuthRefresh(db, func(hookCtx context.Context) error {
				_, err := db.Channel.UpdateOneID(source.ID).SetEndpoints([]objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIResponse.String(), Path: "/replacement"}}).SetUpdatedAt(source.UpdatedAt).Save(hookCtx)
				return err
			})
			var conflict *oauth.CredentialConflictError
			require.ErrorAs(t, callback(ctx, oauthRefreshTestToken("must-not-save")), &conflict)
			require.True(t, fired.Load())
			require.Nil(t, conflict.Credentials)
			require.Equal(t, source.Credentials, db.Channel.GetX(ctx, source.ID).Credentials)
		})
	}
}

func TestOAuthRefresh_BuilderOwnsCredentialPointers(t *testing.T) {
	_, _, _, source := newOAuthRefreshTestChannel(t, true)
	initial := oauthRefreshSnapshot(source)
	_, err := newRotatingOAuthTokenProvider(buildChannel(source, nil), source.Credentials.OAuths, source.Name,
		func(entry *objects.NamedOAuthCredentials) (oauth.TokenGetter, AutoRefresher, error) {
			entry.Credentials.AccessToken = "builder-private"
			entry.Credentials.Scopes[0] = "builder-private-scope"
			return oauth.NewTokenProvider(oauth.TokenProviderParams{Credentials: entry.Credentials}), nil, nil
		})
	require.NoError(t, err)
	require.Equal(t, initial.Credentials, source.Credentials)
}

func TestOAuthRefresh_StoredRowCASConditions(t *testing.T) {
	for _, storageKind := range []string{"blob", "text"} {
		t.Run(storageKind, func(t *testing.T) {
			svc, db, ctx, source := newOAuthRefreshTestChannel(t, false)
			if storageKind == "text" {
				_, err := db.Channel.UpdateOneID(source.ID).Modify(func(u *sql.UpdateBuilder) {
					u.Set(channel.FieldCredentials, sql.Expr("CAST(credentials AS TEXT)"))
				}).Save(ctx)
				require.NoError(t, err)
			}
			var rows []struct {
				Type        channel.Type `json:"type"`
				UpdatedAt   time.Time    `json:"updated_at"`
				Credentials string       `json:"credentials"`
			}
			require.NoError(t, db.Channel.Query().Where(channel.IDEQ(source.ID)).
				Select(channel.FieldType, channel.FieldUpdatedAt, channel.FieldCredentials).Scan(ctx, &rows))
			require.Len(t, rows, 1)
			row := rows[0]
			entity := db.Channel.GetX(ctx, source.ID)
			checks := []struct {
				name      string
				predicate func(*sql.Selector)
				want      bool
			}{
				{"type", channel.TypeEQ(row.Type), true},
				{"scan-time", channel.UpdatedAtEQ(row.UpdatedAt), true},
				{"entity-time", channel.UpdatedAtEQ(entity.UpdatedAt), true},
				{"json-string", func(s *sql.Selector) { s.Where(sql.EQ(s.C(channel.FieldCredentials), row.Credentials)) }, storageKind == "text"},
				{"json-bytes", func(s *sql.Selector) { s.Where(sql.EQ(s.C(channel.FieldCredentials), []byte(row.Credentials))) }, storageKind == "blob"},
				{"production-json", oauthRefreshRowPredicate(row.Credentials), true},
				{"different-json", oauthRefreshRowPredicate(row.Credentials + " "), false},
			}
			for _, check := range checks {
				matched, err := db.Channel.Query().Where(channel.IDEQ(source.ID), check.predicate).Exist(ctx)
				require.NoError(t, err)
				t.Logf("condition=%s matched=%t", check.name, matched)
				require.Equal(t, check.want, matched, check.name)
			}
			require.True(t, row.UpdatedAt.Equal(entity.UpdatedAt))
			var storage []struct {
				Kind string `json:"kind"`
			}
			require.NoError(t, db.Channel.Query().Where(channel.IDEQ(source.ID)).Modify(func(s *sql.Selector) {
				s.Select("typeof(credentials) AS kind")
			}).Scan(ctx, &storage))
			require.Len(t, storage, 1)
			require.Equal(t, storageKind, storage[0].Kind)
			callback := svc.onTokenRefreshed(source)
			require.NoError(t, callback(ctx, oauthRefreshTestToken("stored-next")))
			require.NoError(t, callback(ctx, oauthRefreshTestToken("stored-subsequent")))
			require.Equal(t, "stored-subsequent", db.Channel.GetX(ctx, source.ID).Credentials.OAuth.AccessToken)
		})
	}
}

func TestOAuthRefresh_RowPredicateDialects(t *testing.T) {
	for _, name := range []string{dialect.SQLite, dialect.Postgres, dialect.MySQL} {
		t.Run(name, func(t *testing.T) {
			raw := `{"oauths":[{"id":"entry-a"}]}`
			selector := sql.Dialect(name).Select(channel.FieldID).From(sql.Table(channel.Table))
			oauthRefreshRowPredicate(raw)(selector)
			query, args := selector.Query()
			require.Equal(t, []any{raw}, args)
			require.Contains(t, query, channel.FieldCredentials)
			switch name {
			case dialect.Postgres:
				require.Contains(t, query, "$1::jsonb")
			case dialect.MySQL:
				require.Contains(t, query, "CAST(? AS JSON)")
			default:
				require.Contains(t, query, " AS TEXT)")
				require.True(t, strings.HasSuffix(query, " = ?"), query)
			}
		})
	}
}
