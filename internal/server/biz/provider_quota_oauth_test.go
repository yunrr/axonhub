// 职责: 验证 OAuth 账户额度、路由、禁用恢复、重置目标与旧快照兼容。
// 关联文件:
//
//	internal/server/biz/provider_quota_oauth.go
//	internal/server/biz/provider_quota.go
//	internal/server/biz/channel_apikey_quota.go
//
// 注意事项: 仅使用内存 SQLite 和本地 checker/transport，不调用真实供应商。
package biz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/providerquotastatus"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz/provider_quota"
	"github.com/looplj/axonhub/llm/httpclient"
)

func oauthQuotaFixture(statuses ...string) (*ent.Channel, []quotaSubscriptionCheck) {
	ch := &ent.Channel{ID: 42, Type: channel.TypeCodex}
	checks := make([]quotaSubscriptionCheck, 0, len(statuses))
	for i, status := range statuses {
		entry := objects.NamedOAuthCredentials{ID: fmt.Sprintf("sub-%d", i), Name: "same name", Credentials: &objects.OAuthCredentials{AccessToken: fmt.Sprintf("secret-token-%d", i)}}
		ch.Credentials.OAuths = append(ch.Credentials.OAuths, entry)
		usage := 0.1
		if status == "exhausted" {
			usage = 1
		}
		check := quotaSubscriptionCheck{Entry: entry, Data: provider_quota.QuotaData{
			Status: status, ProviderType: "codex", Ready: provider_quota.IsReadyStatus(status),
			Limits: []provider_quota.QuotaLimitStatus{provider_quota.NewTokenLimitStatus(status, usage, nil).WithWindow("5h", 0)},
		}}
		if status == "failure" {
			check.Err = fmt.Errorf("request failed for secret-token-%d", i)
		}
		checks = append(checks, check)
	}
	return ch, checks
}

func TestOAuthQuota_AccountRoutingMatrix(t *testing.T) {
	for _, tt := range []struct {
		name     string
		statuses []string
		disabled []int
		status   string
		state    provider_quota.RoutingState
	}{
		{"available and exhausted", []string{"available", "exhausted"}, nil, "available", provider_quota.RoutingOpen},
		{"disabled available and enabled exhausted", []string{"available", "exhausted"}, []int{0}, "exhausted", provider_quota.RoutingExhausted},
		{"unknown and exhausted", []string{"unknown", "exhausted"}, nil, "unknown", provider_quota.RoutingUnknown},
		{"failure and exhausted", []string{"failure", "exhausted"}, nil, "unknown", provider_quota.RoutingUnknown},
		{"all disabled", []string{"available", "available"}, []int{0, 1}, "exhausted", provider_quota.RoutingExhausted},
		{"all failed", []string{"failure", "failure"}, nil, "unknown", provider_quota.RoutingUnknown},
		{"single disabled", []string{"available"}, []int{0}, "exhausted", provider_quota.RoutingExhausted},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ch, checks := oauthQuotaFixture(tt.statuses...)
			for _, index := range tt.disabled {
				ch.DisabledAPIKeys = append(ch.DisabledAPIKeys, objects.DisabledAPIKey{Key: checks[index].Entry.ID, DisabledAt: time.Now()})
			}
			svc := &ProviderQuotaService{}
			data := svc.aggregateOAuthQuotaData(ch, "codex", checks, time.Now())
			require.Equal(t, tt.status, data.Status)
			state, _ := provider_quota.EvaluateQuotaRouting(data.Limits, data.Status, provider_quota.QuotaLimitTypeToken, time.Now())
			require.Equal(t, tt.state, state)
			status, ready := provider_quota.EffectiveStatus(data.Limits, providerquotastatus.Status(data.Status), data.Ready, provider_quota.QuotaLimitTypeToken)
			require.Equal(t, tt.status, status.String())
			require.Equal(t, provider_quota.IsReadyStatus(tt.status), ready)
			for _, account := range data.APIKeyQuotas {
				require.Empty(t, account.Key)
				require.NotEqual(t, account.CredentialRef, account.Ref)
				require.Equal(t, account.SubscriptionID, account.CredentialReference())
			}
			encoded, err := json.Marshal(svc.mergeLimitsIntoQuotaData(data))
			require.NoError(t, err)
			require.NotContains(t, string(encoded), "secret-token")
		})
	}
}

func TestOAuthQuota_WindowsPressureExpiryAndBalances(t *testing.T) {
	svc := &ProviderQuotaService{}
	ch, checks := oauthQuotaFixture("exhausted", "available")
	now := time.Now()
	start, reset := now.Add(-time.Hour), now.Add(3*time.Hour)
	checks[1].Data.Limits[0].PeriodStart = &start
	checks[1].Data.Limits[0].NextResetAt = &reset
	checks[1].Data.Limits[0].UsageRatio = 0.6
	data := svc.aggregateOAuthQuotaData(ch, "codex", checks, now)
	state, reason := provider_quota.EvaluateQuotaRouting(data.Limits, data.Status, provider_quota.QuotaLimitTypeToken, now)
	require.Equal(t, provider_quota.RoutingStickyOnly, state)
	require.Equal(t, "window_pressure", reason)
	checks[1].Data.Limits[0].UsageRatio = 0.1
	data = svc.aggregateOAuthQuotaData(ch, "codex", checks, now)
	state, _ = provider_quota.EvaluateQuotaRouting(data.Limits, data.Status, provider_quota.QuotaLimitTypeToken, now)
	require.Equal(t, provider_quota.RoutingOpen, state)

	checks[1].Data.Limits = append(checks[1].Data.Limits, provider_quota.NewTokenLimitStatus("exhausted", 1, nil).WithWindow("7d", 0))
	data = svc.aggregateOAuthQuotaData(ch, "codex", checks, now)
	require.Equal(t, "exhausted", data.Status, "windows within one account are ANDed")
	checks[1].Data.Limits = checks[1].Data.Limits[:1]
	past := now.Add(-time.Hour)
	checks[1].Data.Limits[0].NextResetAt = &past
	checks[1].Data.Limits[0].UsageRatio = 0.9
	data = svc.aggregateOAuthQuotaData(ch, "codex", checks, now)
	state, _ = provider_quota.EvaluateQuotaRouting(data.Limits, data.Status, provider_quota.QuotaLimitTypeToken, now)
	require.Equal(t, provider_quota.RoutingOpen, state, "an elapsed window cannot create artificial pressure")
	require.Nil(t, data.Limits[1].PeriodStart)
	require.Nil(t, data.Limits[1].NextResetAt)

	checks[1].Data.Limits[0].Status, checks[1].Data.Limits[0].UsageRatio = "exhausted", 1
	checks[1].Data.Limits = append(checks[1].Data.Limits, provider_quota.NewTokenLimitStatus("available", 0.2, nil).WithWindow(provider_quota.QuotaWindowPayAsYouGo, 0))
	checks[1].Data.Balances = []provider_quota.QuotaBalance{{Currency: "USD", Total: 3.5}}
	data = svc.aggregateOAuthQuotaData(ch, "claudecode", checks, now)
	state, reason = provider_quota.EvaluateQuotaRouting(data.Limits, data.Status, provider_quota.QuotaLimitTypeToken, now)
	require.Equal(t, provider_quota.RoutingStickyOnly, state)
	require.Equal(t, "window_exhausted_balance_fallback", reason)
	require.Len(t, data.Balances, 1)
	require.Equal(t, 3.5, data.Balances[0].Total)
	require.Nil(t, data.Limits[2].PeriodStart)
	require.Nil(t, data.Limits[2].NextResetAt)
}

func TestOAuthQuota_PeriodCostsOnlyBelongToASingleAccount(t *testing.T) {
	svc := &ProviderQuotaService{}
	ch, checks := oauthQuotaFixture("available", "available")
	cost, total := 3.5, 35.0
	for i := range checks {
		checks[i].Data.Limits[0].PeriodCost = &cost
		checks[i].Data.Limits[0].PeriodQuota = &total
	}
	single := svc.aggregateOAuthQuotaData(ch, "codex", checks[:1], time.Now())
	require.Equal(t, cost, *single.Limits[0].PeriodCost)
	require.Equal(t, total, *single.Limits[0].PeriodQuota)
	multiple := svc.aggregateOAuthQuotaData(ch, "codex", checks, time.Now())
	for _, limit := range multiple.Limits {
		require.Nil(t, limit.PeriodCost, "channel spend must not be attributed to each account")
		require.Nil(t, limit.PeriodQuota)
	}
	for _, account := range multiple.APIKeyQuotas {
		require.Equal(t, cost, *account.Data.Limits[0].PeriodCost, "account observations keep provider-reported money")
	}
}

func TestOAuthQuota_ProviderWindowsAndModelPools(t *testing.T) {
	for _, provider := range []string{"codex", "claudecode", "xai_subscription", "github_copilot", "antigravity"} {
		t.Run(provider, func(t *testing.T) {
			ch, checks := oauthQuotaFixture("available", "available")
			for i := range checks {
				checks[i].Data.Limits = []provider_quota.QuotaLimitStatus{
					provider_quota.NewTokenLimitStatus("available", 0.2, nil).WithWindow("5h", 0),
					provider_quota.NewTokenLimitStatus("available", 0.3, nil).WithWindow("7d", 0),
				}
				if provider == "antigravity" {
					checks[i].Data.Limits[0].Window = "gemini_5h"
					checks[i].Data.Limits[0].AvailabilityGroup = "antigravity_pool:gemini"
					checks[i].Data.Limits[1].Window = "claude_gpt_7d"
					checks[i].Data.Limits[1].AvailabilityGroup = "antigravity_pool:claude_gpt"
				}
			}
			svc := &ProviderQuotaService{}
			data := svc.aggregateOAuthQuotaData(ch, provider, checks, time.Now())
			require.Len(t, data.Limits, 4, "same names never merge independent accounts or windows")
			if provider == "antigravity" {
				checks[0].Data.Limits[1].Status, checks[0].Data.Limits[1].UsageRatio = "exhausted", 1
				checks[1].Data.Limits[1].Status, checks[1].Data.Limits[1].UsageRatio = "exhausted", 1
				data = svc.aggregateOAuthQuotaData(ch, provider, checks, time.Now())
				for model, expected := range map[string]provider_quota.RoutingState{"gemini-3-pro": provider_quota.RoutingOpen, "claude-sonnet": provider_quota.RoutingExhausted} {
					filtered := provider_quota.FilterLimitsForModel(data.Limits, model)
					require.Len(t, filtered, 2)
					state, _ := provider_quota.EvaluateQuotaRouting(filtered, data.Status, provider_quota.QuotaLimitTypeToken, time.Now())
					require.Equal(t, expected, state)
				}
				checks[1].Data.Limits[1].Status, checks[1].Data.Limits[1].UsageRatio = "available", 0.2
				data = svc.aggregateOAuthQuotaData(ch, provider, checks, time.Now())
				state, _ := provider_quota.EvaluateQuotaRouting(provider_quota.FilterLimitsForModel(data.Limits, "claude-sonnet"), data.Status, provider_quota.QuotaLimitTypeToken, time.Now())
				require.Equal(t, provider_quota.RoutingOpen, state, "the second account can serve the same pool")
			}
		})
	}
}

// oauthObservationChecker records the actual entry handed to each production
// service boundary. It models independent observations and selected reset grants.
type oauthObservationChecker struct {
	mu         sync.Mutex
	statuses   map[string]string
	resetToken string
	resetID    string
	listTokens []string
}

func (c *oauthObservationChecker) SupportsChannel(*ent.Channel) bool { return true }
func (c *oauthObservationChecker) CheckQuota(_ context.Context, ch *ent.Channel) (provider_quota.QuotaData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch.Credentials.OAuth == nil {
		return provider_quota.QuotaData{}, errors.New("missing selected OAuth")
	}
	status := c.statuses[ch.Credentials.OAuth.AccessToken]
	if status == "failure" {
		return provider_quota.QuotaData{}, errors.New("upstream unavailable")
	}
	usage := 0.1
	if status == "exhausted" {
		usage = 1
	}
	return provider_quota.QuotaData{Status: status, ProviderType: "codex", Ready: provider_quota.IsReadyStatus(status), Limits: []provider_quota.QuotaLimitStatus{provider_quota.NewTokenLimitStatus(status, usage, nil).WithWindow("5h", 0)}}, nil
}
func (c *oauthObservationChecker) ListResets(_ context.Context, ch *ent.Channel) (provider_quota.ResetList, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch.Credentials.OAuth == nil {
		return provider_quota.ResetList{}, errors.New("missing selected OAuth")
	}
	c.listTokens = append(c.listTokens, ch.Credentials.OAuth.AccessToken)
	return provider_quota.ResetList{Supported: true, Resets: []provider_quota.Reset{{ID: "credit-2", Status: "available"}}}, nil
}
func (c *oauthObservationChecker) Reset(ctx context.Context, ch *ent.Channel) error {
	return c.ResetSelected(ctx, ch, "")
}
func (c *oauthObservationChecker) ResetSelected(_ context.Context, ch *ent.Channel, resetID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch.Credentials.OAuth == nil {
		return errors.New("missing selected OAuth")
	}
	c.resetToken, c.resetID = ch.Credentials.OAuth.AccessToken, resetID
	return nil
}

func createOAuthQuotaChannel(t *testing.T, env *quotaKeyTestEnv, count int) *ent.Channel {
	t.Helper()
	ch, _ := oauthQuotaFixture(make([]string, count)...)
	stored, err := env.client.Channel.Create().SetName("OAuth quota fixture").SetType(channel.TypeCodex).SetStatus(channel.StatusEnabled).
		SetCredentials(ch.Credentials).SetSupportedModels([]string{"test-model"}).SetDefaultTestModel("test-model").Save(env.ctx)
	require.NoError(t, err)
	return stored
}

func reloadOAuthQuotaChannel(t *testing.T, env *quotaKeyTestEnv, id int) *ent.Channel {
	t.Helper()
	ch, err := env.client.Channel.Query().Where(channel.IDEQ(id)).WithProviderQuotaStatus().Only(env.ctx)
	require.NoError(t, err)
	return ch
}

func TestOAuthQuota_ServiceOwnershipRecoveryAndIgnore(t *testing.T) {
	env := setupQuotaKeyTestEnv(t)
	ch := createOAuthQuotaChannel(t, env, 2)
	checker := &oauthObservationChecker{statuses: map[string]string{"secret-token-0": "exhausted", "secret-token-1": "available"}}
	env.quota.checkers["codex"] = checker
	env.poll(t)
	ch = reloadOAuthQuotaChannel(t, env, ch.ID)
	require.Equal(t, []string{"sub-0"}, quotaOwnedKeys(ch))
	require.Equal(t, []string{"sub-1"}, ch.Credentials.GetEnabledCredentialRefs(ch.DisabledAPIKeys))
	rows := ch.Edges.ProviderQuotaStatus.QuotaData["_subscriptions"].([]any)
	require.True(t, rows[0].(map[string]any)["disabled"].(bool), "derived rows reflect reconciled ownership")
	require.NotContains(t, fmt.Sprint(ch.Edges.ProviderQuotaStatus.QuotaData), "secret-token")

	require.NoError(t, env.channels.DisableAPIKey(env.ctx, ch.ID, "sub-1", 401, "manual"))
	checker.statuses["secret-token-0"] = "available"
	env.poll(t)
	ch = reloadOAuthQuotaChannel(t, env, ch.ID)
	require.Empty(t, quotaOwnedKeys(ch))
	require.Len(t, ch.DisabledAPIKeys, 1)
	require.False(t, ch.DisabledAPIKeys[0].QuotaDisabled)
	require.Equal(t, channel.StatusEnabled, ch.Status)

	checker.statuses["secret-token-0"] = "exhausted"
	env.poll(t)
	ch = reloadOAuthQuotaChannel(t, env, ch.ID)
	require.Equal(t, channel.StatusDisabled, ch.Status)
	require.True(t, isQuotaPollableChannel(ch))
	checker.statuses["secret-token-0"] = "failure"
	env.poll(t)
	ch = reloadOAuthQuotaChannel(t, env, ch.ID)
	require.Equal(t, []string{"sub-0"}, quotaOwnedKeys(ch), "failure is not recovery")

	_, err := env.client.Channel.UpdateOneID(ch.ID).SetSettings(&objects.ChannelSettings{QuotaRoutingMode: objects.QuotaRoutingModeIgnoreQuota}).Save(env.ctx)
	require.NoError(t, err)
	env.poll(t)
	ch = reloadOAuthQuotaChannel(t, env, ch.ID)
	require.Empty(t, quotaOwnedKeys(ch), "IGNORE_QUOTA releases only its own records")
	require.Equal(t, "sub-1", ch.DisabledAPIKeys[0].Key)
	require.False(t, ch.DisabledAPIKeys[0].QuotaDisabled)
	require.Equal(t, channel.StatusEnabled, ch.Status)
}

func TestOAuthQuota_SingleNamedResetListAndSelectedCredit(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			env := setupQuotaKeyTestEnv(t)
			ch := createOAuthQuotaChannel(t, env, count)
			checker := &oauthObservationChecker{statuses: map[string]string{"secret-token-0": "available", "secret-token-1": "available"}}
			env.quota.checkers["codex"] = checker
			selected := fmt.Sprintf("sub-%d", count-1)
			_, err := env.quota.ListResets(env.ctx, ch.ID, "missing")
			require.ErrorContains(t, err, "not found")
			require.Empty(t, checker.listTokens)
			require.Error(t, env.quota.ResetChannelQuotaNow(env.ctx, ch.ID, QuotaResetTarget{SubscriptionID: "missing", ResetID: "credit-2"}))
			require.Empty(t, checker.resetToken)
			resets, err := env.quota.ListResets(env.ctx, ch.ID, selected)
			require.NoError(t, err)
			require.Equal(t, "credit-2", resets.Resets[0].ID)
			require.NoError(t, env.quota.ResetChannelQuotaNow(env.ctx, ch.ID, QuotaResetTarget{SubscriptionID: selected, ResetID: "credit-2"}))
			require.Equal(t, fmt.Sprintf("secret-token-%d", count-1), checker.resetToken)
			require.Equal(t, "credit-2", checker.resetID)
			fresh := reloadOAuthQuotaChannel(t, env, ch.ID)
			require.NotNil(t, fresh.Edges.ProviderQuotaStatus)
			rows := fresh.Edges.ProviderQuotaStatus.QuotaData["_subscriptions"].([]any)
			require.Len(t, rows, count)
			for _, raw := range rows {
				row := raw.(map[string]any)
				nested := row["quotaData"].(map[string]any)
				resets := nested["_resets"].(map[string]any)
				grants := resets["resets"].([]any)
				require.Equal(t, "credit-2", grants[0].(map[string]any)["id"], "each subscription preserves its own reset credit")
			}
		})
	}
}

func TestOAuthQuota_AntigravitySelectedProjectTokenPairs(t *testing.T) {
	ch, _ := oauthQuotaFixture("available", "available")
	ch.Type = channel.TypeAntigravity
	for i := range ch.Credentials.OAuths {
		ch.Credentials.OAuths[i].ProjectID = fmt.Sprintf("project-%d", i)
	}
	require.True(t, hasCredentialsForProvider(ch), "OAuths-only Antigravity is collectable")
	var mu sync.Mutex
	pairs := map[string]string{}
	client := httpclient.NewHttpClientWithClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			return nil, err
		}
		mu.Lock()
		pairs[request.Header.Get("Authorization")] = fmt.Sprint(body["project"])
		mu.Unlock()
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"groups":[{"name":"gemini","buckets":[{"bucketId":"gemini-session","window":"5h","remainingFraction":0.6}]}]}`))}, nil
	})})
	svc := &ProviderQuotaService{}
	data, err := svc.checkQuotaData(t.Context(), ch, "antigravity", provider_quota.NewAntigravityQuotaChecker(client), time.Now())
	require.NoError(t, err)
	require.Equal(t, map[string]string{"Bearer secret-token-0": "project-0", "Bearer secret-token-1": "project-1"}, pairs)
	require.Len(t, data.APIKeyQuotas, 2)
	require.Len(t, data.Limits, 2)
	require.Equal(t, "project-0", ch.Credentials.OAuths[0].ProjectID, "the shared channel snapshot is unchanged")
}

func TestOAuthQuota_ManualChannelOwnershipAndStaleToken(t *testing.T) {
	env := setupQuotaKeyTestEnv(t)
	ch := createOAuthQuotaChannel(t, env, 1)
	_, checks := oauthQuotaFixture("exhausted")
	data := env.quota.aggregateOAuthQuotaData(ch, "codex", checks, time.Now())
	ch, err := env.client.Channel.UpdateOneID(ch.ID).SetStatus(channel.StatusDisabled).SetErrorMessage("manual downtime").Save(env.ctx)
	require.NoError(t, err)
	ch, err = env.channels.ReconcileQuotaKeys(env.ctx, ch, data.APIKeyQuotas)
	require.NoError(t, err)
	require.Equal(t, channel.StatusDisabled, ch.Status)
	require.Nil(t, ch.AutoDisabledAt)
	data.APIKeyQuotas[0].Data.Status, data.APIKeyQuotas[0].Data.Ready = "available", true
	ch, err = env.channels.ReconcileQuotaKeys(env.ctx, ch, data.APIKeyQuotas)
	require.NoError(t, err)
	require.Empty(t, quotaOwnedKeys(ch))
	require.Equal(t, channel.StatusDisabled, ch.Status)
	require.Equal(t, "manual downtime", *ch.ErrorMessage)

	credentials := ch.Credentials
	credentials.OAuths = append([]objects.NamedOAuthCredentials(nil), credentials.OAuths...)
	credentials.OAuths[0].Credentials = &objects.OAuthCredentials{AccessToken: "replacement-token"}
	_, err = env.client.Channel.UpdateOneID(ch.ID).SetCredentials(credentials).Save(env.ctx)
	require.NoError(t, err)
	_, err = env.channels.ReconcileQuotaKeys(env.ctx, ch, data.APIKeyQuotas)
	require.ErrorIs(t, err, errQuotaKeySnapshotStale)
	require.False(t, quotaKeyIdentityUnchanged(ch, reloadOAuthQuotaChannel(t, env, ch.ID)), "same ref with replaced token is a different observation identity")
}

func TestOAuthQuota_AllFailuresKeepRowsAndBackoff(t *testing.T) {
	env := setupQuotaKeyTestEnv(t)
	ch := createOAuthQuotaChannel(t, env, 2)
	checker := &oauthObservationChecker{statuses: map[string]string{"secret-token-0": "failure", "secret-token-1": "failure"}}
	env.quota.checkers["codex"] = checker
	env.poll(t)
	ch = reloadOAuthQuotaChannel(t, env, ch.ID)
	stored := ch.Edges.ProviderQuotaStatus
	require.Equal(t, providerquotastatus.StatusUnknown, stored.Status)
	require.Len(t, stored.QuotaData["_subscriptions"], 2)
	require.True(t, stored.NextCheckAt.After(time.Now()))
	require.Empty(t, ch.DisabledAPIKeys, "check errors never create exhaustion disables")
	require.NotContains(t, fmt.Sprint(stored.QuotaData), "secret-token")
	checker.statuses["secret-token-1"] = "available"
	env.poll(t)
	ch = reloadOAuthQuotaChannel(t, env, ch.ID)
	require.Equal(t, providerquotastatus.StatusAvailable, ch.Edges.ProviderQuotaStatus.Status)
	require.NotContains(t, ch.Edges.ProviderQuotaStatus.QuotaData, "error_count")
}

func TestOAuthQuota_CacheRoundTripLegacyGuardAndStableIdentity(t *testing.T) {
	svc := &ProviderQuotaService{}
	ch, checks := oauthQuotaFixture("available", "exhausted")
	data := svc.aggregateOAuthQuotaData(ch, "codex", checks, time.Now())
	payload := svc.mergeLimitsIntoQuotaData(data)
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, data.Limits, extractQuotaCacheLimits(decoded))
	delete(decoded, "_quota_accounts_version")
	require.Empty(t, extractQuotaCacheLimits(decoded), "old representative limits must not become routing limits")
	oldRef := data.APIKeyQuotas[0].Ref
	checks[0].Entry.Credentials = &objects.OAuthCredentials{AccessToken: "replacement-token"}
	data = svc.aggregateOAuthQuotaData(ch, "codex", checks, time.Now())
	require.Equal(t, oldRef, data.APIKeyQuotas[0].Ref)

	env := setupQuotaKeyTestEnv(t)
	stored := createOAuthQuotaChannel(t, env, 2)
	_, err = env.client.ProviderQuotaStatus.Create().SetChannelID(stored.ID).SetProviderType(providerquotastatus.ProviderTypeCodex).
		SetStatus(providerquotastatus.StatusAvailable).SetReady(true).SetNextCheckAt(time.Now()).SetQuotaData(decoded).Save(env.ctx)
	require.NoError(t, err)
	env.quota.loadQuotaCache(env.ctx)
	require.Nil(t, env.quota.GetQuotaStatus(env.ctx, stored.ID), "legacy capacity requires a new observation, while the stored UI payload remains readable")
	_, err = env.client.ProviderQuotaStatus.Update().SetQuotaData(payload).Save(env.ctx)
	require.NoError(t, err)
	env.quota.loadQuotaCache(env.ctx)
	cached := env.quota.GetQuotaStatus(env.ctx, stored.ID)
	require.NotNil(t, cached)
	require.Equal(t, extractQuotaCacheLimits(payload), cached.Limits, "the fresh envelope survives database JSON and service cache loading")
	state, _ := provider_quota.EvaluateQuotaRouting(cached.Limits, cached.Status.String(), provider_quota.QuotaLimitTypeToken, time.Now())
	require.Equal(t, provider_quota.RoutingOpen, state)
}

func TestOAuthQuota_LegacyExhaustedFailureTrustBoundary(t *testing.T) {
	for _, tt := range []struct {
		name    string
		version any
		trusted bool
	}{
		{name: "legacy without version"},
		{name: "legacy with invalid version", version: "1"},
		{name: "trusted exhausted keeps its last observation", version: 1, trusted: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := setupQuotaKeyTestEnv(t)
			ch := createOAuthQuotaChannel(t, env, 2)
			fixture, checks := oauthQuotaFixture("exhausted", "exhausted")
			data := env.quota.aggregateOAuthQuotaData(fixture, "codex", checks, time.Now())
			payload := env.quota.mergeLimitsIntoQuotaData(data)
			delete(payload, "_quota_accounts_version")
			if tt.version != nil {
				payload["_quota_accounts_version"] = tt.version
			}
			payload["display_marker"] = "preserved legacy display"
			_, err := env.client.ProviderQuotaStatus.Create().SetChannelID(ch.ID).
				SetProviderType(providerquotastatus.ProviderTypeCodex).
				SetStatus(providerquotastatus.StatusExhausted).SetReady(false).
				SetNextCheckAt(time.Now()).SetQuotaData(payload).Save(env.ctx)
			require.NoError(t, err)
			env.quota.loadQuotaCache(env.ctx)
			if tt.trusted {
				require.NotNil(t, env.quota.GetQuotaStatus(env.ctx, ch.ID))
			} else {
				require.Nil(t, env.quota.GetQuotaStatus(env.ctx, ch.ID))
			}

			checker := &oauthObservationChecker{statuses: map[string]string{"secret-token-0": "failure", "secret-token-1": "failure"}}
			env.quota.checkers["codex"] = checker
			var previousNextCheck time.Time
			for failure := 1; failure <= 2; failure++ {
				env.poll(t)
				stored := reloadOAuthQuotaChannel(t, env, ch.ID).Edges.ProviderQuotaStatus
				require.Equal(t, providerquotastatus.StatusExhausted, stored.Status, "the persisted display survives a transient poll failure")
				require.False(t, stored.Ready)
				require.Equal(t, "preserved legacy display", stored.QuotaData["display_marker"])
				require.NotEmpty(t, stored.QuotaData["error_code"])
				require.EqualValues(t, failure, stored.QuotaData["error_count"])
				require.True(t, stored.NextCheckAt.After(time.Now()))
				require.True(t, stored.NextCheckAt.After(previousNextCheck))
				previousNextCheck = stored.NextCheckAt
				require.Equal(t, tt.trusted, hasQuotaAccountEnvelope(stored.QuotaData), "failure rows cannot certify old capacity")
				rows := stored.QuotaData["_subscriptions"].([]any)
				require.Len(t, rows, 2)
				for _, raw := range rows {
					row := raw.(map[string]any)
					require.Equal(t, "unknown", row["status"])
					require.Equal(t, provider_quota.APIKeyQuotaErrorCheckFailed, row["errorCode"])
				}
				cached := env.quota.GetQuotaStatus(env.ctx, ch.ID)
				if tt.trusted {
					require.NotNil(t, cached)
					state, _ := provider_quota.EvaluateQuotaRouting(cached.Limits, cached.Status.String(), provider_quota.QuotaLimitTypeToken, time.Now())
					require.Equal(t, provider_quota.RoutingExhausted, state, "a trusted exhausted observation remains authoritative during a transient failure")
				} else {
					require.Nil(t, cached, "a failed poll must not reintroduce legacy exhausted capacity rejected at startup")
				}
			}

			checker.statuses["secret-token-0"] = "available"
			checker.statuses["secret-token-1"] = "exhausted"
			env.poll(t)
			stored := reloadOAuthQuotaChannel(t, env, ch.ID).Edges.ProviderQuotaStatus
			require.Equal(t, providerquotastatus.StatusAvailable, stored.Status)
			require.True(t, hasQuotaAccountEnvelope(stored.QuotaData))
			require.NotContains(t, stored.QuotaData, "error_count")
			cached := env.quota.GetQuotaStatus(env.ctx, ch.ID)
			require.NotNil(t, cached)
			state, _ := provider_quota.EvaluateQuotaRouting(cached.Limits, cached.Status.String(), provider_quota.QuotaLimitTypeToken, time.Now())
			require.Equal(t, provider_quota.RoutingOpen, state, "a fresh successful poll restores routing")
		})
	}
}

// oauthBlockedFailureChecker exposes a barrier for each selected account so the
// test can replace credentials only after all old requests are in flight.
type oauthBlockedFailureChecker struct {
	entered chan string
	release <-chan struct{}
}

func (c *oauthBlockedFailureChecker) SupportsChannel(*ent.Channel) bool { return true }
func (c *oauthBlockedFailureChecker) CheckQuota(ctx context.Context, ch *ent.Channel) (provider_quota.QuotaData, error) {
	if ch.Credentials.OAuth == nil {
		return provider_quota.QuotaData{}, errors.New("missing selected OAuth")
	}
	select {
	case c.entered <- ch.Credentials.OAuth.AccessToken:
	case <-ctx.Done():
		return provider_quota.QuotaData{}, ctx.Err()
	}
	select {
	case <-c.release:
		return provider_quota.QuotaData{}, errors.New("upstream unavailable")
	case <-ctx.Done():
		return provider_quota.QuotaData{}, ctx.Err()
	}
}

func TestOAuthQuota_LegacyIdentityChangeKeepsUntrustedProvenance(t *testing.T) {
	for _, tt := range []struct {
		name    string
		version any
		trusted bool
		replace bool
	}{
		{name: "legacy without version and replaced tokens", replace: true},
		{name: "legacy invalid version and replaced tokens", version: "1", replace: true},
		{name: "trusted exhausted survives unchanged identity transport failure", version: 1, trusted: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := setupQuotaKeyTestEnv(t)
			ch := createOAuthQuotaChannel(t, env, 2)
			fixture, checks := oauthQuotaFixture("exhausted", "exhausted")
			data := env.quota.aggregateOAuthQuotaData(fixture, "codex", checks, time.Now())
			payload := env.quota.mergeLimitsIntoQuotaData(data)
			delete(payload, "_quota_accounts_version")
			if tt.version != nil {
				payload["_quota_accounts_version"] = tt.version
			}
			payload["display_marker"] = "legacy display survives row cleanup"
			_, err := env.client.ProviderQuotaStatus.Create().SetChannelID(ch.ID).
				SetProviderType(providerquotastatus.ProviderTypeCodex).
				SetStatus(providerquotastatus.StatusExhausted).SetReady(false).
				SetNextCheckAt(time.Now()).SetQuotaData(payload).Save(env.ctx)
			require.NoError(t, err)
			env.quota.loadQuotaCache(env.ctx)
			if tt.trusted {
				require.NotNil(t, env.quota.GetQuotaStatus(env.ctx, ch.ID))
			} else {
				require.Nil(t, env.quota.GetQuotaStatus(env.ctx, ch.ID))
			}

			release := make(chan struct{})
			blocked := &oauthBlockedFailureChecker{entered: make(chan string, 2), release: release}
			env.quota.checkers["codex"] = blocked
			pollContext, cancelPoll := context.WithTimeout(env.ctx, 10*time.Second)
			var releaseOnce sync.Once
			releasePoll := func() { releaseOnce.Do(func() { close(release) }) }
			pollDone := make(chan struct{})
			go func() {
				defer close(pollDone)
				defer func() {
					if recovered := recover(); recovered != nil {
						t.Errorf("blocked quota poll panicked: %v", recovered)
					}
				}()
				env.quota.mu.Lock()
				defer env.quota.mu.Unlock()
				env.quota.runQuotaCheck(pollContext, true)
			}()
			t.Cleanup(func() {
				releasePoll()
				cancelPoll()
				<-pollDone
			})
			var selectedTokens []string
			for range 2 {
				select {
				case token := <-blocked.entered:
					selectedTokens = append(selectedTokens, token)
				case <-pollContext.Done():
					t.Fatal("old-account quota requests did not reach the barrier")
				}
			}
			require.ElementsMatch(t, []string{"secret-token-0", "secret-token-1"}, selectedTokens)
			credentials := ch.Credentials
			if tt.replace {
				credentials.OAuths = append([]objects.NamedOAuthCredentials(nil), credentials.OAuths...)
				for i := range credentials.OAuths {
					credentials.OAuths[i].Credentials = &objects.OAuthCredentials{AccessToken: fmt.Sprintf("replacement-token-%d", i)}
				}
				current, err := env.client.Channel.UpdateOneID(ch.ID).SetCredentials(credentials).Save(env.ctx)
				require.NoError(t, err)
				require.False(t, quotaKeyIdentityUnchanged(ch, current), "replace tokens while both old checker calls remain blocked")
			}
			releasePoll()
			select {
			case <-pollDone:
			case <-pollContext.Done():
				t.Fatal("released quota poll did not complete")
			}
			cancelPoll()

			// These checks are deliberately non-fatal so the pre-fix run observes
			// both the immediate cache leak and the independent database reload.
			assertRoutingTrust := func(svc *ProviderQuotaService, label string) {
				cached := svc.GetQuotaStatus(env.ctx, ch.ID)
				if !tt.trusted {
					assert.Nil(t, cached, "%s: row removal cannot make old capacity trustworthy", label)
					return
				}
				if assert.NotNil(t, cached, label) {
					state, _ := provider_quota.EvaluateQuotaRouting(cached.Limits, cached.Status.String(), provider_quota.QuotaLimitTypeToken, time.Now())
					assert.Equal(t, provider_quota.RoutingExhausted, state, label)
				}
			}
			var previousNextCheck time.Time
			for failure := 1; failure <= 2; failure++ {
				stored := reloadOAuthQuotaChannel(t, env, ch.ID).Edges.ProviderQuotaStatus
				require.Equal(t, providerquotastatus.StatusExhausted, stored.Status)
				require.False(t, stored.Ready)
				require.Equal(t, "legacy display survives row cleanup", stored.QuotaData["display_marker"])
				require.EqualValues(t, failure, stored.QuotaData["error_count"])
				require.NotEmpty(t, stored.QuotaData["error_code"])
				require.Equal(t, tt.trusted, hasQuotaAccountEnvelope(stored.QuotaData), "failed observations never certify old capacity")
				require.True(t, stored.NextCheckAt.After(time.Now()))
				require.True(t, stored.NextCheckAt.After(previousNextCheck))
				previousNextCheck = stored.NextCheckAt
				if tt.replace && failure == 1 {
					require.NotContains(t, stored.QuotaData, "_subscriptions", "stale credential rows must be removed after identity replacement")
					require.NotContains(t, stored.QuotaData, "_api_key_quotas")
				} else {
					rows := stored.QuotaData["_subscriptions"].([]any)
					require.Len(t, rows, 2)
					for _, raw := range rows {
						row := raw.(map[string]any)
						require.Equal(t, "unknown", row["status"])
						require.Equal(t, provider_quota.APIKeyQuotaErrorCheckFailed, row["errorCode"])
					}
				}
				assertRoutingTrust(env.quota, fmt.Sprintf("failure %d immediate cache", failure))
				reloaded := &ProviderQuotaService{AbstractService: env.quota.AbstractService, SystemService: env.quota.SystemService}
				reloaded.loadQuotaCache(env.ctx)
				assertRoutingTrust(reloaded, fmt.Sprintf("failure %d persisted reload", failure))
				if failure == 1 {
					statuses := make(map[string]string, 2)
					for _, entry := range credentials.OAuths {
						statuses[entry.Credentials.AccessToken] = "failure"
					}
					env.quota.checkers["codex"] = &oauthObservationChecker{statuses: statuses}
					env.poll(t)
				}
			}

			statuses := make(map[string]string, 2)
			for _, entry := range credentials.OAuths {
				statuses[entry.Credentials.AccessToken] = "available"
			}
			env.quota.checkers["codex"] = &oauthObservationChecker{statuses: statuses}
			env.poll(t)
			stored := reloadOAuthQuotaChannel(t, env, ch.ID).Edges.ProviderQuotaStatus
			require.Equal(t, providerquotastatus.StatusAvailable, stored.Status)
			require.True(t, hasQuotaAccountEnvelope(stored.QuotaData))
			require.NotContains(t, stored.QuotaData, "error_count")
			cached := env.quota.GetQuotaStatus(env.ctx, ch.ID)
			require.NotNil(t, cached)
			state, _ := provider_quota.EvaluateQuotaRouting(cached.Limits, cached.Status.String(), provider_quota.QuotaLimitTypeToken, time.Now())
			require.Equal(t, provider_quota.RoutingOpen, state)
			reloaded := &ProviderQuotaService{AbstractService: env.quota.AbstractService, SystemService: env.quota.SystemService}
			reloaded.loadQuotaCache(env.ctx)
			require.Equal(t, cached, reloaded.GetQuotaStatus(env.ctx, ch.ID), "a successful observation restores trusted routing after restart")
		})
	}
}
