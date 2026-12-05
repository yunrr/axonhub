// 职责: 验证实时成功反馈仅推进原本仍在服务的凭证快照。
// 关联文件:
//
//	internal/server/biz/realtime_credentials.go
//	internal/server/biz/channel_apikey_state.go
//	internal/server/biz/channel_credential_selection.go
package biz

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
)

func TestRealtimeCredentialSuccess_RejectsOldUnknownAndForcedSnapshots(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()
	svc := newTestChannelService(client)
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	entity := createTestChannelWithAPIKeys(t, client, ctx, "realtime-feedback", []string{"a", "b"})
	old := withStrategy(buildChannel(entity, nil), objects.APIKeyStrategyRoundRobinSuccess, 2)
	old.apiKeyState = svc.apiKeySelectionStateFor(old)
	svc.publishAPIKeySelectionSnapshot(old)
	svc.SetEnabledChannelsForTest([]*Channel{old})
	require.Equal(t, "a", credentialSelectionGet(t, old, t.Context()))
	current := withStrategy(buildChannel(entity, nil), objects.APIKeyStrategyRoundRobinSuccess, 2)
	current.apiKeyState = svc.apiKeySelectionStateFor(current)
	svc.publishAPIKeySelectionSnapshot(current)
	svc.SetEnabledChannelsForTest([]*Channel{current})
	svc.apiKeyErrorCounts = map[int]map[string]map[int]int{current.ID: {"a": {0: 2}}}
	st := current.apiKeyState
	svc.RecordRealtimeCredentialSuccess(current.ID, "a")
	svc.RecordRealtimeCredentialSuccess(current.ID, "a", nil)
	svc.RecordRealtimeCredentialSuccess(current.ID, "a", old)
	require.Zero(t, st.rrSuccessCount)
	require.Equal(t, 2, svc.apiKeyErrorCounts[current.ID]["a"][0])
	svc.RecordRealtimeCredentialSuccess(current.ID, "a", current)
	require.Equal(t, 1, st.rrSuccessCount)
	require.Empty(t, svc.apiKeyErrorCounts[current.ID])
	svc.RecordRealtimeCredentialSuccess(current.ID, "a", current)
	require.Equal(t, "b", st.rrSuccessCursor)
	current.apiKeyOverride = "b"
	svc.RecordRealtimeCredentialSuccess(current.ID, "b", current)
	require.Zero(t, st.rrSuccessCount)
	require.Equal(t, "b", st.rrSuccessCursor)
}
