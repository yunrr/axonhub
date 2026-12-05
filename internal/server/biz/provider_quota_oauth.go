// 职责: 将 OAuth 订阅检查适配为既有额度账户观察，并从账户结果派生兼容订阅载荷。
// 关联文件:
//
//	internal/server/biz/provider_quota.go
//	internal/server/biz/channel_apikey_quota.go
//	internal/server/biz/provider_quota/types.go
//	internal/server/biz/provider_quota/apikey_quota.go
//
// 注意事项:
//
//	OAuth 原始 Key 始终为空；内部禁用引用、公开观察哈希与订阅目标分别保存。
//	_subscriptions 仅为账户结果的兼容展示，不独立计算服务容量。
package biz

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz/provider_quota"
)

func hasQuotaAccountEnvelope(data map[string]any) bool {
	switch version := data["_quota_accounts_version"].(type) {
	case int:
		return version == 1
	case float64:
		return version == 1
	default:
		return false
	}
}

// quotaRoutingDataUntrusted survives removal of stale account display rows.
// A failed poll can preserve provenance, but cannot certify legacy capacity.
func quotaRoutingDataUntrusted(data map[string]any) bool {
	if data["_quota_accounts_untrusted"] == true {
		return true
	}
	_, subscriptions := data["_subscriptions"]
	return subscriptions && !hasQuotaAccountEnvelope(data)
}

func (svc *ProviderQuotaService) mergeQuotaAccountRows(data map[string]any, accounts []provider_quota.APIKeyQuota) {
	if accounts == nil {
		return
	}
	if len(accounts) > 0 && accounts[0].CredentialType == "oauth" {
		derived := svc.withOAuthSubscriptionData(provider_quota.QuotaData{APIKeyQuotas: accounts})
		if rows, ok := derived.RawData["_subscriptions"]; ok {
			data["_subscriptions"] = rows
		}
		delete(data, "_api_key_quotas")
		return
	}
	if rows := encodeAPIKeyQuotas(accounts); len(rows) > 0 {
		data["_api_key_quotas"] = rows
	} else {
		delete(data, "_api_key_quotas")
		delete(data, "_subscriptions")
	}
}

func quotaOAuthEntries(ch *ent.Channel) []objects.NamedOAuthCredentials {
	if ch.Type == channel.TypeAntigravity {
		return antigravityCredentialEntries(ch)
	}
	return ch.Credentials.GetAllOAuthCredentials()
}

func quotaCredentialRefs(ch *ent.Channel) []string {
	if entries := quotaOAuthEntries(ch); len(entries) > 0 {
		refs := make([]string, 0, len(entries))
		for _, entry := range entries {
			refs = append(refs, entry.ID)
		}
		return refs
	}
	return ch.Credentials.GetAllCredentialRefs()
}

func (svc *ProviderQuotaService) aggregateOAuthQuotaData(ch *ent.Channel, providerType string, checks []quotaSubscriptionCheck, now time.Time) provider_quota.QuotaData {
	accounts := make([]provider_quota.APIKeyQuota, 0, len(checks))
	for i, check := range checks {
		digest := sha256.Sum256([]byte(check.Entry.ID))
		account := provider_quota.APIKeyQuota{
			CredentialRef: check.Entry.ID, CredentialType: "oauth",
			SubscriptionID: check.Entry.ID, Name: check.Entry.Name,
			Ref: hex.EncodeToString(digest[:]), Index: i + 1,
			Data: provider_quota.NormalizeQuotaData(check.Data),
		}
		account.Data.APIKeyQuotas = nil
		if state, _ := provider_quota.EvaluateQuotaRouting(account.Data.Limits, account.Data.Status, provider_quota.QuotaLimitTypeToken, now); state == provider_quota.RoutingExhausted {
			account.Data.Status, account.Data.Ready = "exhausted", false
		}
		if check.Err != nil {
			account.ErrorCode = provider_quota.APIKeyQuotaErrorCheckFailed
			account.Data = provider_quota.QuotaData{Status: "unknown", ProviderType: providerType}
		}
		accounts = append(accounts, account)
	}
	accounts = refreshAPIKeyQuotaOwnership(ch, accounts)
	return svc.withOAuthSubscriptionData(provider_quota.AggregateAPIKeyQuotas(providerType, accounts, now))
}

// withOAuthSubscriptionData derives only display/reset metadata. Capacity and
// routing limits always come from AggregateAPIKeyQuotas and its account rows.
func (svc *ProviderQuotaService) withOAuthSubscriptionData(data provider_quota.QuotaData) provider_quota.QuotaData {
	accounts := data.APIKeyQuotas
	if len(accounts) == 0 || accounts[0].CredentialType != "oauth" {
		return data
	}
	var representative *provider_quota.APIKeyQuota
	available := 0
	allFailed := true
	for i := range accounts {
		account := &accounts[i]
		if account.ErrorCode == "" {
			allFailed = false
		}
		if !account.Disabled && provider_quota.IsReadyStatus(account.Data.Status) {
			available++
			if representative == nil || representative.Disabled || !representative.Data.Ready {
				representative = account
			}
		}
		if representative == nil {
			representative = account
		}
	}
	data.RawData = lo.Assign(map[string]any{}, representative.Data.RawData)
	data.RawData["_quota_accounts_version"] = 1
	// A legacy single credential keeps its existing provider display shape.
	if len(accounts) > 1 || accounts[0].SubscriptionID != objects.OAuthCredentialRef {
		rows := make([]map[string]any, 0, len(accounts))
		for _, account := range accounts {
			row := map[string]any{
				"id": account.SubscriptionID, "ref": account.Ref, "name": account.Name,
				"status": account.Data.Status, "ready": account.Data.Ready,
				"disabled": account.Disabled, "quotaDisabled": account.QuotaDisabled,
				"quotaData": svc.mergeLimitsIntoQuotaData(account.Data),
			}
			if account.ErrorCode != "" {
				row["errorCode"] = account.ErrorCode
			}
			if account.Data.NextResetAt != nil {
				row["nextResetAt"] = account.Data.NextResetAt.Format(time.RFC3339)
			}
			rows = append(rows, row)
		}
		data.RawData["_subscriptions"] = rows
		data.RawData["subscription_count"] = len(rows)
		data.RawData["available_subscription_count"] = available
	}
	if allFailed {
		data.RawData["error"] = "all OAuth subscriptions quota checks failed"
	}
	if len(accounts) == 1 {
		data.Resets = accounts[0].Data.Resets
	} else {
		resets := &provider_quota.ResetList{}
		for _, account := range accounts {
			if account.Data.Resets != nil && account.Data.Resets.Supported {
				resets.Supported = true
			}
		}
		data.Resets = resets
	}
	return data
}
