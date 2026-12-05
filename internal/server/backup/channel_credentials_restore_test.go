// 职责: 校验存储为 keyless 与多命名 OAuth 的渠道经真实 Backup/Restore 往返后凭证语义不变。
// 关联文件:
//
//	internal/server/backup/backup_ops.go
//	internal/server/backup/restore.go
//	internal/server/backup/types.go
//	internal/objects/channel.go
//
// 遵循的 Rules:
//
//	.agents/rules/biz-services.md
//	.agents/rules/go-general.md
//
// 注意事项:
//
//	只走真实 BackupService.Backup/Restore，不手搓 BackupData 绕过生产序列化。
//	keyless 渠道恢复后仍无任何凭证；多命名 OAuth 的 ID/Name/ProjectID/token 逐项保留，
//	不能被恢复改成匿名渠道。
//	凭证全部为合成占位符，仅落在 SQLite 内存库，不写真实库或外部存储。

package backup

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

// syntheticOAuth 返回一条合成 OAuth 凭证，token 均为占位符。
func syntheticOAuth(accessToken, refreshToken string) *objects.OAuthCredentials {
	return &objects.OAuthCredentials{
		ClientID:     "synthetic-client-id",
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		Scopes:       []string{"synthetic-scope"},
		ExpiresAt:    time.Date(2031, 1, 2, 3, 4, 5, 0, time.UTC),
	}
}

// newCredentialRestoreService 在独立 SQLite 内存库上装配真实 BackupService。
// 不能复用 setupBackupTest：它使用固定的共享内存 DSN，同进程第二次调用会得到
// 同一数据库，roundtrip 就失去“恢复到另一份库”的意义。
func newCredentialRestoreService(t *testing.T) (*ent.Client, *BackupService, context.Context) {
	t.Helper()

	client := enttest.NewEntClient(t, "sqlite3", "file:"+t.Name()+"-restore?mode=memory&_fk=1")
	t.Cleanup(func() { _ = client.Close() })

	service := NewBackupService(BackupServiceParams{
		Ent:           client,
		SystemService: biz.NewSystemService(biz.SystemServiceParams{Ent: client}),
	})

	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	owner := client.User.Create().
		SetEmail("restore-owner@example.invalid").
		SetPassword("synthetic-password").
		SetIsOwner(true).
		SaveX(ctx)
	ctx = contexts.WithUser(ctx, owner)

	return client, service, ctx
}

// TestBackupRestorePreservesKeylessChannelCredentials 证明 keyless 渠道经真实
// Backup/Restore 往返后仍然没有任何凭证，而不是被恢复成别的认证形态。
func TestBackupRestorePreservesKeylessChannelCredentials(t *testing.T) {
	sourceClient, sourceService, sourceCtx := setupBackupTest(t)
	defer sourceClient.Close()

	created := sourceClient.Channel.Create().
		SetName("keyless-upstream").
		SetType(channel.TypeOpenai).
		SetBaseURL("https://example.invalid/v1").
		SetStatus(channel.StatusEnabled).
		SetCredentials(objects.ChannelCredentials{}).
		SetSupportedModels([]string{"synthetic-model"}).
		SetDefaultTestModel("synthetic-model").
		SaveX(sourceCtx)

	require.False(t, created.Credentials.IsOAuth(), "precondition: no OAuth credential")
	require.Empty(t, created.Credentials.GetAllAPIKeys(), "precondition: no API key")

	data, err := sourceService.Backup(sourceCtx, BackupOptions{IncludeChannels: true})
	require.NoError(t, err)

	restoreClient, restoreService, restoreCtx := newCredentialRestoreService(t)

	require.NoError(t, restoreService.Restore(restoreCtx, bytes.NewReader(data), RestoreOptions{
		IncludeChannels:         true,
		ChannelConflictStrategy: ConflictStrategyOverwrite,
	}))

	restored, err := restoreClient.Channel.Query().Where(channel.Name(created.Name)).Only(restoreCtx)
	require.NoError(t, err)

	require.Equal(t, created.Name, restored.Name)
	require.Equal(t, channel.TypeOpenai, restored.Type)
	require.False(t, restored.Credentials.IsOAuth(), "restore must not invent an OAuth credential")
	require.Nil(t, restored.Credentials.OAuth, "restore must not fabricate a legacy OAuth object")
	require.Empty(t, restored.Credentials.OAuths, "restore must not fabricate named OAuth entries")
	require.Empty(t, restored.Credentials.GetAllAPIKeys(), "restore must not fabricate an API key")
	require.Empty(t, restored.Credentials.ManagementAPIKey, "restore must not fabricate a management key")
}

// TestBackupRestorePreservesNamedOAuthChannelCredentials 证明多命名 OAuth 渠道经
// 真实 Backup/Restore 往返后 entry ID/Name/ProjectID/token 逐项保留。
func TestBackupRestorePreservesNamedOAuthChannelCredentials(t *testing.T) {
	sourceClient, sourceService, sourceCtx := setupBackupTest(t)
	defer sourceClient.Close()

	entries := []objects.NamedOAuthCredentials{
		{
			ID:          "entry-alpha",
			Name:        "alpha@example.invalid",
			ProjectID:   "synthetic-project-alpha",
			Credentials: syntheticOAuth("synthetic-access-alpha", "synthetic-refresh-alpha"),
		},
		{
			ID:          "entry-beta",
			Name:        "beta@example.invalid",
			ProjectID:   "synthetic-project-beta",
			Credentials: syntheticOAuth("synthetic-access-beta", "synthetic-refresh-beta"),
		},
	}

	created := sourceClient.Channel.Create().
		SetName("named-oauth-upstream").
		SetType(channel.TypeCodex).
		SetBaseURL("https://example.invalid/v1").
		SetStatus(channel.StatusEnabled).
		SetCredentials(objects.ChannelCredentials{OAuths: entries}).
		SetSupportedModels([]string{"synthetic-model"}).
		SetDefaultTestModel("synthetic-model").
		SaveX(sourceCtx)

	require.True(t, created.Credentials.IsOAuth(), "precondition: named OAuth counts as OAuth")

	data, err := sourceService.Backup(sourceCtx, BackupOptions{IncludeChannels: true})
	require.NoError(t, err)

	restoreClient, restoreService, restoreCtx := newCredentialRestoreService(t)

	require.NoError(t, restoreService.Restore(restoreCtx, bytes.NewReader(data), RestoreOptions{
		IncludeChannels:         true,
		ChannelConflictStrategy: ConflictStrategyOverwrite,
	}))

	restored, err := restoreClient.Channel.Query().Where(channel.Name(created.Name)).Only(restoreCtx)
	require.NoError(t, err)

	require.Equal(t, channel.TypeCodex, restored.Type)
	require.True(t, restored.Credentials.IsOAuth(), "restored channel must stay an OAuth channel")
	require.Len(t, restored.Credentials.OAuths, len(entries))

	for i, want := range entries {
		got := restored.Credentials.OAuths[i]
		require.Equal(t, want.ID, got.ID, "entry ID must be preserved")
		require.Equal(t, want.Name, got.Name, "entry Name must be preserved")
		require.Equal(t, want.ProjectID, got.ProjectID, "entry ProjectID must be preserved")
		require.NotNil(t, got.Credentials, "entry credentials must be preserved")
		require.Equal(t, want.Credentials.AccessToken, got.Credentials.AccessToken)
		require.Equal(t, want.Credentials.RefreshToken, got.Credentials.RefreshToken)
		require.Equal(t, want.Credentials.ClientID, got.Credentials.ClientID)
		require.Equal(t, want.Credentials.TokenType, got.Credentials.TokenType)
		require.Equal(t, want.Credentials.Scopes, got.Credentials.Scopes)
		require.True(t, want.Credentials.ExpiresAt.Equal(got.Credentials.ExpiresAt),
			"token expiry must survive the round-trip")
	}

	// 条目仍可被解析为具名 OAuth 凭证，而不是退化成匿名渠道。
	resolved := restored.Credentials.GetAllOAuthCredentials()
	require.Len(t, resolved, len(entries), "named OAuth entries must remain resolvable after restore")
	for i, want := range entries {
		require.Equal(t, want.ID, resolved[i].ID)
		require.NotEmpty(t, resolved[i].Credentials.AccessToken,
			"a restored entry must still carry a usable access token")
	}
}
