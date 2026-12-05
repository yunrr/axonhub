// 职责: 验证真实供应商 checker 经 OAuth 账户聚合、持久化与路由缓存的完整额度语义。
// 关联文件:
//
//	internal/server/biz/provider_quota.go
//	internal/server/biz/provider_quota_oauth.go
//	internal/server/biz/provider_quota/types.go
//	internal/server/biz/provider_quota/model_filter.go
//
// 注意事项: 响应夹具仅经本地假 transport 返回；不访问真实供应商、不复制解析器。
package biz

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/providerquotastatus"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz/provider_quota"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/antigravity"
	"github.com/looplj/axonhub/llm/transformer/xai/subscription"
)

type oauthProviderAccountFixture struct {
	body    string
	monthly string
	status  string
	limits  map[string]float64
}

// These are upstream response shapes from the provider checker tests, not
// pre-parsed QuotaData. Each case must cross its production CheckQuota method.
func TestOAuthQuota_RealProviderCheckerRoundTrips(t *testing.T) {
	const codexSpent = `{"rate_limit":{"allowed":false,"primary_window":{"used_percent":100,"limit_window_seconds":18000,"reset_at":4102444800},"secondary_window":{"used_percent":25,"limit_window_seconds":604800,"reset_at":4103049600}}}`
	const codexOpen = `{"rate_limit":{"allowed":true,"primary_window":{"used_percent":25,"limit_window_seconds":18000,"reset_at":4102444800},"secondary_window":{"used_percent":50,"limit_window_seconds":604800,"reset_at":4103049600}}}`
	const claudeSpent = `{"five_hour":{"utilization":100,"resets_at":"2099-01-01T00:00:00Z"},"seven_day":{"utilization":25,"resets_at":"2099-01-08T00:00:00Z"}}`
	const claudeOpen = `{"five_hour":{"utilization":20,"resets_at":"2099-01-01T00:00:00Z"},"seven_day":{"utilization":30,"resets_at":"2099-01-08T00:00:00Z"}}`
	const copilotOpen = `{"copilot_plan":"individual","quota_reset_date_utc":"2099-02-01T00:00:00Z","limited_user_quotas":{"premium_interactions":8},"monthly_quotas":{"premium_interactions":10},"quota_snapshots":{"chat":{"percent_remaining":75}}}`
	const agWeeklySpent = `{"response":{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","remainingFraction":0.9,"resetTime":"2099-01-01T05:00:00Z"},{"bucketId":"gemini-weekly","remainingFraction":0,"resetTime":"2099-01-08T00:00:00Z"}]},{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-5h","remainingFraction":0.8,"resetTime":"2099-01-01T05:00:00Z"},{"bucketId":"3p-weekly","remainingFraction":0.7,"resetTime":"2099-01-08T00:00:00Z"}]}]}}`
	const agSessionSpent = `{"response":{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","remainingFraction":0,"resetTime":"2099-01-01T05:00:00Z"},{"bucketId":"gemini-weekly","remainingFraction":0.8,"resetTime":"2099-01-08T00:00:00Z"}]},{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-5h","remainingFraction":0.8,"resetTime":"2099-01-01T05:00:00Z"},{"bucketId":"3p-weekly","remainingFraction":0.7,"resetTime":"2099-01-08T00:00:00Z"}]}]}}`
	const agOpen = `{"response":{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","remainingFraction":0.9,"resetTime":"2099-01-01T05:00:00Z"},{"bucketId":"gemini-weekly","remainingFraction":0.8,"resetTime":"2099-01-08T00:00:00Z"}]},{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-5h","remainingFraction":0.8,"resetTime":"2099-01-01T05:00:00Z"},{"bucketId":"3p-weekly","remainingFraction":0.7,"resetTime":"2099-01-08T00:00:00Z"}]}]}}`

	for _, fixture := range []struct {
		name       string
		kind       channel.Type
		provider   string
		checker    func(*httpclient.HttpClient) provider_quota.QuotaChecker
		accounts   []oauthProviderAccountFixture
		status     string
		routing    provider_quota.RoutingState
		modelRoute map[string]provider_quota.RoutingState
	}{
		{
			name: "codex independent accounts keep both measured windows", kind: channel.TypeCodex, provider: "codex",
			checker: func(c *httpclient.HttpClient) provider_quota.QuotaChecker {
				return provider_quota.NewCodexQuotaChecker(c)
			},
			accounts: []oauthProviderAccountFixture{
				{body: codexSpent, status: "exhausted", limits: map[string]float64{"5h": 1, "7d": 0.25}},
				{body: codexOpen, status: "available", limits: map[string]float64{"5h": 0.25, "7d": 0.5}},
			}, status: "available", routing: provider_quota.RoutingOpen,
		},
		{
			name: "codex provider denial survives low measured usage", kind: channel.TypeCodex, provider: "codex",
			checker: func(c *httpclient.HttpClient) provider_quota.QuotaChecker {
				return provider_quota.NewCodexQuotaChecker(c)
			},
			accounts: []oauthProviderAccountFixture{{body: `{"rate_limit":{"allowed":false,"primary_window":{"used_percent":25,"limit_window_seconds":18000},"secondary_window":{"used_percent":50,"limit_window_seconds":604800}}}`, status: "exhausted", limits: map[string]float64{"5h": 0.25, "7d": 0.5}}},
			status:   "exhausted", routing: provider_quota.RoutingExhausted,
		},
		{
			name: "codex status only does not invent a measured window", kind: channel.TypeCodex, provider: "codex",
			checker: func(c *httpclient.HttpClient) provider_quota.QuotaChecker {
				return provider_quota.NewCodexQuotaChecker(c)
			},
			accounts: []oauthProviderAccountFixture{{body: `{"plan_type":"plus","rate_limit":{"allowed":true}}`, status: "available"}},
			status:   "available", routing: provider_quota.RoutingOpen,
		},
		{
			name: "claude official usage keeps five hour and weekly values", kind: channel.TypeClaudecode, provider: "claudecode",
			checker: func(c *httpclient.HttpClient) provider_quota.QuotaChecker {
				return provider_quota.NewClaudeCodeQuotaChecker(c)
			},
			accounts: []oauthProviderAccountFixture{
				{body: claudeSpent, status: "exhausted", limits: map[string]float64{"5h": 1, "7d": 0.25}},
				{body: claudeOpen, status: "available", limits: map[string]float64{"5h": 0.2, "7d": 0.3}},
			}, status: "available", routing: provider_quota.RoutingOpen,
		},
		{
			name: "xai weekly and calendar monthly remain distinct", kind: channel.TypeXaiSubscription, provider: "xai_subscription",
			checker: func(c *httpclient.HttpClient) provider_quota.QuotaChecker {
				return provider_quota.NewXAISubscriptionQuotaChecker(c)
			},
			accounts: []oauthProviderAccountFixture{
				{body: `{"config":{"currentPeriod":{"end":"2099-01-08T00:00:00Z"},"creditUsagePercent":100}}`, monthly: `{"config":{"monthlyLimit":{"val":10000},"used":{"val":2500},"billingPeriodEnd":"2099-02-01T00:00:00Z"}}`, status: "exhausted", limits: map[string]float64{"weekly": 1, "monthly": 0.25}},
				{body: `{"config":{"currentPeriod":{"end":"2099-01-08T00:00:00Z"},"creditUsagePercent":25}}`, monthly: `{"config":{"monthlyLimit":{"val":10000},"used":{"val":5000},"billingPeriodEnd":"2099-02-01T00:00:00Z"}}`, status: "available", limits: map[string]float64{"weekly": 0.25, "monthly": 0.5}},
			}, status: "available", routing: provider_quota.RoutingOpen,
		},
		{
			name: "xai monthly exhaustion cannot borrow its weekly balance", kind: channel.TypeXaiSubscription, provider: "xai_subscription",
			checker: func(c *httpclient.HttpClient) provider_quota.QuotaChecker {
				return provider_quota.NewXAISubscriptionQuotaChecker(c)
			},
			accounts: []oauthProviderAccountFixture{{body: `{"config":{"currentPeriod":{"end":"2099-01-08T00:00:00Z"},"creditUsagePercent":25}}`, monthly: `{"config":{"monthlyLimit":{"val":10000},"used":{"val":10000},"billingPeriodEnd":"2099-02-01T00:00:00Z"}}`, status: "exhausted", limits: map[string]float64{"weekly": 0.25, "monthly": 1}}},
			status:   "exhausted", routing: provider_quota.RoutingExhausted,
		},
		{
			name: "copilot monthly remaining and snapshots keep their own identities", kind: channel.TypeGithubCopilot, provider: "github_copilot",
			checker: func(c *httpclient.HttpClient) provider_quota.QuotaChecker {
				return provider_quota.NewGithubCopilotQuotaChecker(c)
			},
			accounts: []oauthProviderAccountFixture{
				{body: `{"quota_reset_date_utc":"2099-02-01T00:00:00Z","limited_user_quotas":{"premium_interactions":0},"monthly_quotas":{"premium_interactions":10}}`, status: "exhausted", limits: map[string]float64{"premium_interactions": 1}},
				{body: copilotOpen, status: "available", limits: map[string]float64{"premium_interactions": 0.2, "chat": 0.25}},
			}, status: "available", routing: provider_quota.RoutingOpen,
		},
		{
			name: "copilot unlimited is status only even with zero percent remaining", kind: channel.TypeGithubCopilot, provider: "github_copilot",
			checker: func(c *httpclient.HttpClient) provider_quota.QuotaChecker {
				return provider_quota.NewGithubCopilotQuotaChecker(c)
			},
			accounts: []oauthProviderAccountFixture{{body: `{"copilot_plan":"individual","quota_snapshots":{"chat":{"unlimited":true,"percent_remaining":0}}}`, status: "available"}},
			status:   "available", routing: provider_quota.RoutingOpen,
		},
		{
			name: "antigravity different exhausted windows cannot combine across accounts", kind: channel.TypeAntigravity, provider: "antigravity",
			checker: func(c *httpclient.HttpClient) provider_quota.QuotaChecker {
				return provider_quota.NewAntigravityQuotaChecker(c)
			},
			accounts: []oauthProviderAccountFixture{
				{body: agWeeklySpent, status: "available", limits: map[string]float64{"gemini_5h": 0.1, "gemini_7d": 1, "claude_gpt_5h": 0.2, "claude_gpt_7d": 0.3}},
				{body: agSessionSpent, status: "available", limits: map[string]float64{"gemini_5h": 1, "gemini_7d": 0.2, "claude_gpt_5h": 0.2, "claude_gpt_7d": 0.3}},
			}, status: "available", routing: provider_quota.RoutingOpen,
			modelRoute: map[string]provider_quota.RoutingState{"gemini-3-pro": provider_quota.RoutingExhausted, "claude-sonnet-4-5": provider_quota.RoutingOpen},
		},
		{
			name: "antigravity one complete model pool account remains routable", kind: channel.TypeAntigravity, provider: "antigravity",
			checker: func(c *httpclient.HttpClient) provider_quota.QuotaChecker {
				return provider_quota.NewAntigravityQuotaChecker(c)
			},
			accounts: []oauthProviderAccountFixture{
				{body: agWeeklySpent, status: "available", limits: map[string]float64{"gemini_5h": 0.1, "gemini_7d": 1, "claude_gpt_5h": 0.2, "claude_gpt_7d": 0.3}},
				{body: agOpen, status: "available", limits: map[string]float64{"gemini_5h": 0.1, "gemini_7d": 0.2, "claude_gpt_5h": 0.2, "claude_gpt_7d": 0.3}},
			}, status: "available", routing: provider_quota.RoutingOpen,
			modelRoute: map[string]provider_quota.RoutingState{"gemini-3-pro": provider_quota.RoutingOpen, "claude-sonnet-4-5": provider_quota.RoutingOpen},
		},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			env := setupQuotaKeyTestEnv(t)
			entries := make([]objects.NamedOAuthCredentials, len(fixture.accounts))
			tokenIndexes := make(map[string]int, len(entries))
			for i := range entries {
				token := fmt.Sprintf("fixture-secret-token-%d", i)
				if fixture.kind == channel.TypeCodex {
					jwtToken := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": fmt.Sprintf("fixture-account-%d", i)}})
					var err error
					token, err = jwtToken.SignedString(jwt.UnsafeAllowNoneSignatureType)
					require.NoError(t, err)
				}
				entries[i] = objects.NamedOAuthCredentials{ID: fmt.Sprintf("fixture-sub-%d", i), Name: fmt.Sprintf("Fixture %d", i), ProjectID: fmt.Sprintf("fixture-project-%d", i), Credentials: &objects.OAuthCredentials{AccessToken: token}}
				tokenIndexes[token] = i
			}
			var callsMu sync.Mutex
			calls := make(map[string]int)
			client := httpclient.NewHttpClientWithClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				prefix := "Bearer "
				if fixture.kind == channel.TypeGithubCopilot {
					prefix = "token "
				}
				auth := req.Header.Get("Authorization")
				index, ok := tokenIndexes[strings.TrimPrefix(auth, prefix)]
				if !ok || !strings.HasPrefix(auth, prefix) {
					return nil, fmt.Errorf("unexpected fixture authentication")
				}
				account := fixture.accounts[index]
				body := account.body
				endpoint := req.URL.String()
				switch fixture.kind {
				case channel.TypeCodex:
					if req.Method != http.MethodGet {
						return nil, fmt.Errorf("unexpected Codex fixture method")
					}
					switch endpoint {
					case "https://chatgpt.com/backend-api/wham/usage":
					case "https://chatgpt.com/backend-api/wham/rate-limit-reset-credits":
						if req.Header.Get("ChatGPT-Account-Id") != fmt.Sprintf("fixture-account-%d", index) {
							return nil, fmt.Errorf("Codex reset account does not match the selected token")
						}
						body = `{"credits":[],"available_count":0}`
					default:
						return nil, fmt.Errorf("unexpected Codex fixture endpoint")
					}
				case channel.TypeClaudecode:
					if req.Method != http.MethodGet || endpoint != "https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1" {
						return nil, fmt.Errorf("unexpected Claude fixture endpoint")
					}
				case channel.TypeXaiSubscription:
					if req.Method != http.MethodGet {
						return nil, fmt.Errorf("unexpected xAI fixture method")
					}
					switch endpoint {
					case subscription.BillingWeeklyURL:
					case subscription.BillingMonthlyURL:
						body = account.monthly
					default:
						return nil, fmt.Errorf("unexpected xAI fixture endpoint")
					}
				case channel.TypeGithubCopilot:
					if req.Method != http.MethodGet || endpoint != "https://api.github.com/copilot_internal/user" {
						return nil, fmt.Errorf("unexpected Copilot fixture endpoint")
					}
				case channel.TypeAntigravity:
					if req.Method != http.MethodPost || endpoint != antigravity.EndpointProd+"/v1internal:retrieveUserQuotaSummary" {
						return nil, fmt.Errorf("unexpected Antigravity fixture endpoint")
					}
					var payload map[string]any
					if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
						return nil, err
					}
					if payload["project"] != entries[index].ProjectID {
						return nil, fmt.Errorf("Antigravity project does not match the selected token")
					}
				}
				callsMu.Lock()
				calls[fmt.Sprintf("%d %s", index, endpoint)]++
				callsMu.Unlock()
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})})
			checker := fixture.checker(client)
			env.quota.checkers[fixture.provider] = checker
			ch, err := env.client.Channel.Create().SetName("Real OAuth provider fixture").SetType(fixture.kind).
				SetStatus(channel.StatusEnabled).SetCredentials(objects.ChannelCredentials{OAuths: entries}).
				SetSupportedModels([]string{"test-model"}).SetDefaultTestModel("test-model").Save(env.ctx)
			require.NoError(t, err)
			data, err := env.quota.checkQuotaData(env.ctx, ch, fixture.provider, checker, time.Now())
			require.NoError(t, err)
			require.Equal(t, fixture.status, data.Status)
			require.Len(t, data.APIKeyQuotas, len(entries))
			for i, expected := range fixture.accounts {
				account := data.APIKeyQuotas[i]
				require.Empty(t, account.Key)
				require.Equal(t, entries[i].ID, account.CredentialReference())
				require.Equal(t, expected.status, account.Data.Status)
				require.Empty(t, account.ErrorCode)
				assertOAuthProviderFixtureLimits(t, fixture.provider, expected.limits, account.Data.Limits)
			}

			env.poll(t)
			stored := reloadOAuthQuotaChannel(t, env, ch.ID).Edges.ProviderQuotaStatus
			require.NotNil(t, stored)
			require.Equal(t, providerquotastatus.Status(fixture.status), stored.Status)
			require.Equal(t, provider_quota.IsReadyStatus(fixture.status), stored.Ready)
			require.Equal(t, float64(1), stored.QuotaData["_quota_accounts_version"])
			encoded, err := json.Marshal(stored.QuotaData)
			require.NoError(t, err)
			for _, entry := range entries {
				require.NotContains(t, string(encoded), entry.Credentials.AccessToken)
			}
			var decoded map[string]any
			require.NoError(t, json.Unmarshal(encoded, &decoded))
			rows := decoded["_subscriptions"].([]any)
			require.Len(t, rows, len(fixture.accounts))
			for i, expected := range fixture.accounts {
				row := rows[i].(map[string]any)
				require.Equal(t, entries[i].ID, row["id"])
				require.Equal(t, expected.status, row["status"])
				require.Equal(t, data.APIKeyQuotas[i].Ref, row["ref"])
				accountData := row["quotaData"].(map[string]any)
				assertOAuthProviderFixtureLimits(t, fixture.provider, expected.limits, extractLimitsFromQuotaData(accountData))
			}
			cached := env.quota.GetQuotaStatus(env.ctx, ch.ID)
			require.NotNil(t, cached)
			require.Equal(t, extractLimitsFromQuotaData(decoded), cached.Limits, "saved cache and JSON payload carry the same routing projection")
			env.quota.quotaCache.Delete(ch.ID)
			env.quota.loadQuotaCache(env.ctx)
			reloaded := env.quota.GetQuotaStatus(env.ctx, ch.ID)
			require.Equal(t, cached, reloaded, "a database/cache reload preserves every routing field")
			state, _ := provider_quota.EvaluateQuotaRouting(reloaded.Limits, reloaded.Status.String(), provider_quota.QuotaLimitTypeToken, time.Now())
			require.Equal(t, fixture.routing, state)
			for model, expected := range fixture.modelRoute {
				limits := provider_quota.FilterLimitsForModel(reloaded.Limits, model)
				require.Len(t, limits, 2*len(entries), "each selected pool keeps both windows of every account")
				state, _ := provider_quota.EvaluateQuotaRouting(limits, reloaded.Status.String(), provider_quota.QuotaLimitTypeToken, time.Now())
				require.Equal(t, expected, state, "model %s", model)
			}
			callsMu.Lock()
			defer callsMu.Unlock()
			endpointsPerAccount := 1
			if fixture.kind == channel.TypeCodex || fixture.kind == channel.TypeXaiSubscription {
				endpointsPerAccount = 2
			}
			require.Len(t, calls, endpointsPerAccount*len(entries))
			for endpoint, count := range calls {
				require.Equal(t, 2, count, "direct checker aggregation and persisted service poll both reach %s", endpoint)
			}
		})
	}
}

func assertOAuthProviderFixtureLimits(t *testing.T, provider string, expected map[string]float64, limits []provider_quota.QuotaLimitStatus) {
	t.Helper()
	require.Len(t, limits, len(expected))
	for _, limit := range limits {
		ratio, exists := expected[limit.Window]
		require.True(t, exists, "unexpected %s window %s", provider, limit.Window)
		require.InDelta(t, ratio, limit.UsageRatio, 1e-9)
		if provider == "github_copilot" {
			require.Nil(t, limit.PeriodStart, "Copilot does not report a fixed monthly duration")
			require.NotNil(t, limit.NextResetAt)
		}
		if provider == "xai_subscription" && limit.Window == "monthly" {
			require.Equal(t, time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC), *limit.PeriodStart)
			require.Equal(t, time.Date(2099, 2, 1, 0, 0, 0, 0, time.UTC), *limit.NextResetAt)
		}
		if provider == "antigravity" {
			require.NotEmpty(t, limit.AvailabilityGroup, "pool groups survive account adaptation and JSON")
			require.NotNil(t, limit.PeriodStart)
			require.NotNil(t, limit.NextResetAt)
			duration := 5 * time.Hour
			if strings.HasSuffix(limit.Window, "_7d") {
				duration = 7 * 24 * time.Hour
			}
			require.Equal(t, duration, limit.NextResetAt.Sub(*limit.PeriodStart))
		}
	}
}
