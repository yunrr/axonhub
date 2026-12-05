// 职责: 将当前渠道快照的凭证适配为既有选择策略使用的内部引用，并核对反馈归属。
// 关联文件:
//
//	internal/server/biz/channel_apikey_strategies.go
//	internal/server/biz/channel_apikey_state.go
//	internal/server/biz/channel_oauth_provider.go
//	internal/server/biz/channel_llm.go
//	internal/server/biz/channel_metrics.go
//
// 注意事项:
//
//	引用只用于选择和状态归属；OAuth 认证必须由同代 provider 的 getter 解析。
package biz

import (
	"slices"

	"github.com/looplj/axonhub/internal/ent/channel"
)

// allCredentialRefs never reads the newer snapshot held by selection state.
func allCredentialRefs(ch *Channel) []string {
	if ch.cachedCredentialRefs != nil {
		return ch.cachedCredentialRefs
	}
	if ch.Type == channel.TypeAntigravity {
		entries := antigravityCredentialEntries(ch.Channel)
		refs := make([]string, 0, len(entries))
		for _, entry := range entries {
			refs = append(refs, entry.ID)
		}
		return refs
	}
	if ch.Credentials.IsOAuth() || ch.Type == channel.TypeGeminiVertex {
		return ch.Credentials.GetAllCredentialRefs()
	}
	return ch.Credentials.GetAllAPIKeys()
}

func enabledCredentialRefs(ch *Channel) []string {
	all := allCredentialRefs(ch)
	enabled := make([]string, 0, len(all))
	for _, ref := range all {
		if _, disabled := ch.cachedDisabledKeySet[ref]; !disabled {
			enabled = append(enabled, ref)
		}
	}
	return enabled
}

// currentCredentialFeedback deliberately rejects missing identity. Legacy
// hand-written performance records still contribute metrics, not credential
// successes/failures. An explicit credential test never mutates serving state.
func (svc *ChannelService) currentCredentialFeedback(perf *PerformanceRecord) bool {
	ch := perf.CredentialSnapshot
	if ch == nil || ch.ID != perf.ChannelID || ch.apiKeyOverride != "" {
		return false
	}
	if svc.GetEnabledChannel(ch.ID) != ch {
		return false
	}
	return perf.APIKey == "" || slices.Contains(selectableKeys(ch), perf.APIKey)
}
