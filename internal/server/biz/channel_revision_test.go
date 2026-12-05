// 职责: 验证 Channel 行版本的原子性、服务端所有权、事务及旧 SQLite schema 升级。
// 关联文件:
//
//	internal/ent/schema/schematype/channel_revision.go
//	internal/ent/schema/channel.go
//	internal/server/biz/channel_scheduled_disable_test.go
//
// 遵循的 Rules:
//
//	.agents/rules/ent-graphql.md
//
// 注意事项:
//
//	raw SQL 仅用于隔离内存测试库的历史/异常数据夹具；不证明 PostgreSQL 或 MySQL 实际执行。
package biz

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	entschema "entgo.io/ent/dialect/sql/schema"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/migrate"
	"github.com/looplj/axonhub/internal/ent/schema/schematype"
	"github.com/looplj/axonhub/internal/objects"
)

// Two independent clients and a raw fixture connection share only this test's DB.
func channelRevisionClients(t *testing.T) (*ent.Client, *ent.Client, *sql.DB, context.Context) {
	t.Helper()
	dsn := fmt.Sprintf("file:revision-%x?mode=memory&cache=shared&_fk=0", sha256.Sum256([]byte(t.Name())))
	first := enttest.NewEntClient(t, "sqlite3", dsn)
	second := enttest.NewEntClient(t, "sqlite3", dsn)
	raw, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	raw.SetMaxOpenConns(1)
	t.Cleanup(func() {
		require.NoError(t, raw.Close())
		require.NoError(t, second.Close())
		require.NoError(t, first.Close())
	})
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), first))
	return first, second, raw, ctx
}

func TestChannelRevisionCreateAndUpdates(t *testing.T) {
	first, second, _, ctx := channelRevisionClients(t)
	create := first.Channel.Create().SetName("owned").SetType(channel.TypeOpenai).
		SetBaseURL("https://example.test").SetCredentials(objects.ChannelCredentials{}).
		SetSupportedModels([]string{"test"}).SetDefaultTestModel("test").SetRevision(55)
	require.NoError(t, create.Mutation().AddField("revision", int64(90)))
	ch, err := create.Save(ctx)
	require.NoError(t, err)
	require.Zero(t, ch.Revision)

	// Same-value edits, empty saves, explicit set, add, and set+add all count once.
	for _, edit := range []func(*ent.ChannelUpdateOne){
		func(u *ent.ChannelUpdateOne) { u.SetName(ch.Name) },
		func(u *ent.ChannelUpdateOne) {},
		func(u *ent.ChannelUpdateOne) { u.SetRevision(0) },
		func(u *ent.ChannelUpdateOne) { u.AddRevision(1000) },
		func(u *ent.ChannelUpdateOne) { u.SetRevision(-10).AddRevision(2000) },
	} {
		before := first.Channel.GetX(ctx, ch.ID)
		u := second.Channel.UpdateOneID(ch.ID)
		edit(u)
		after, err := u.Save(ctx)
		require.NoError(t, err)
		require.Equal(t, before.Revision+1, after.Revision)
		require.Equal(t, after.Revision, first.Channel.GetX(ctx, ch.ID).Revision)
	}

	other := createTestChannelWithAPIKeys(t, first, ctx, "different-version", nil)
	require.Zero(t, other.Revision)
	before := first.Channel.GetX(ctx, ch.ID)
	count, err := second.Channel.Update().Where(channel.IDIn(ch.ID, other.ID)).
		SetRevision(77).AddRevision(99).SetRemark("bulk").Save(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	require.Equal(t, before.Revision+1, first.Channel.GetX(ctx, ch.ID).Revision)
	require.Equal(t, int64(1), first.Channel.GetX(ctx, other.ID).Revision)

	// Ordinary CreateBulk also runs the schema hooks per row.
	builders := []*ent.ChannelCreate{
		first.Channel.Create().SetName("bulk-create-a").SetType(channel.TypeOpenai).SetBaseURL("https://example.test").SetCredentials(objects.ChannelCredentials{}).SetSupportedModels(nil).SetDefaultTestModel("test").SetRevision(3),
		first.Channel.Create().SetName("bulk-create-b").SetType(channel.TypeOpenai).SetBaseURL("https://example.test").SetCredentials(objects.ChannelCredentials{}).SetSupportedModels(nil).SetDefaultTestModel("test").SetRevision(4),
	}
	created, err := first.Channel.CreateBulk(builders...).Save(ctx)
	require.NoError(t, err)
	for _, row := range created {
		require.Zero(t, row.Revision)
	}

	encoded, err := json.Marshal(first.Channel.GetX(ctx, ch.ID))
	require.NoError(t, err)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(encoded, &payload))
	require.NotContains(t, payload, "revision")
	require.NotContains(t, payload, "Revision")
}

func TestChannelRevisionTransactionsAndSoftDelete(t *testing.T) {
	first, second, _, ctx := channelRevisionClients(t)
	ch := createTestChannelWithAPIKeys(t, first, ctx, "transaction", nil)
	tx, err := first.Tx(ctx)
	require.NoError(t, err)
	updated, err := tx.Channel.UpdateOneID(ch.ID).SetRemark("committed").Save(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), updated.Revision)
	require.NoError(t, tx.Commit())
	require.Equal(t, int64(1), second.Channel.GetX(ctx, ch.ID).Revision)

	tx, err = second.Tx(ctx)
	require.NoError(t, err)
	count, err := tx.Channel.Update().Where(channel.IDEQ(ch.ID)).SetRemark("rolled back").Save(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Equal(t, int64(2), tx.Channel.GetX(ctx, ch.ID).Revision)
	require.NoError(t, tx.Rollback())
	stored := first.Channel.GetX(ctx, ch.ID)
	require.Equal(t, int64(1), stored.Revision)
	require.Equal(t, "committed", *stored.Remark)

	require.NoError(t, second.Channel.DeleteOneID(ch.ID).Exec(ctx))
	_, err = first.Channel.Get(ctx, ch.ID)
	require.True(t, ent.IsNotFound(err))
	deleted := first.Channel.GetX(schematype.SkipSoftDelete(ctx), ch.ID)
	require.NotZero(t, deleted.DeletedAt)
	require.Equal(t, stored.Revision+1, deleted.Revision, "soft-delete re-entry must increment exactly once")
	other := createTestChannelWithAPIKeys(t, first, ctx, "bulk-delete", nil)
	count, err = second.Channel.Delete().Where(channel.IDEQ(other.ID)).Exec(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Equal(t, int64(1), first.Channel.GetX(schematype.SkipSoftDelete(ctx), other.ID).Revision)
}

func TestChannelRevisionRejectedWritesDoNotPersist(t *testing.T) {
	first, second, _, ctx := channelRevisionClients(t)
	ch := createTestChannelWithAPIKeys(t, first, ctx, "unchanged", nil)
	other := createTestChannelWithAPIKeys(t, first, ctx, "unique-conflict", nil)

	count, err := second.Channel.Update().Where(channel.IDEQ(-1)).SetRemark("no-match").Save(ctx)
	require.NoError(t, err)
	require.Zero(t, count)
	_, err = second.Channel.UpdateOneID(ch.ID).Where(channel.RevisionEQ(99)).SetRemark("stale").Save(ctx)
	require.True(t, ent.IsNotFound(err))
	_, err = second.Channel.UpdateOneID(ch.ID).SetStatus(channel.Status("invalid")).Save(ctx)
	require.Error(t, err, "builder validation must fail")
	_, err = second.Channel.UpdateOneID(ch.ID).SetName(other.Name).Save(ctx)
	require.True(t, ent.IsConstraintError(err), "SQL unique constraint must fail")
	_, err = second.Channel.Update().Where(channel.IDIn(ch.ID, other.ID)).SetName("same-name").Save(ctx)
	require.True(t, ent.IsConstraintError(err), "whole SQL statement must roll back")
	for _, original := range []*ent.Channel{ch, other} {
		stored := first.Channel.GetX(ctx, original.ID)
		require.Equal(t, original.Revision, stored.Revision)
		require.Equal(t, original.Name, stored.Name)
		require.Nil(t, stored.Remark)
	}
}

func TestChannelRevisionExhaustionFailsClosed(t *testing.T) {
	first, second, raw, ctx := channelRevisionClients(t)
	ch := createTestChannelWithAPIKeys(t, first, ctx, "exhausted", nil)
	_, err := raw.ExecContext(ctx, "UPDATE channels SET revision = ? WHERE id = ?", int64(math.MaxInt64-1), ch.ID)
	require.NoError(t, err)
	last, err := second.Channel.UpdateOneID(ch.ID).SetRemark("last valid edit").Save(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), last.Revision)
	_, err = first.Channel.UpdateOneID(ch.ID).SetRevision(0).AddRevision(-100).SetRemark("must not persist").Save(ctx)
	require.True(t, ent.IsNotFound(err))
	count, err := second.Channel.Update().Where(channel.IDEQ(ch.ID)).SetRemark("must not persist").Save(ctx)
	require.NoError(t, err)
	require.Zero(t, count)
	stored := first.Channel.GetX(ctx, ch.ID)
	require.Equal(t, last.Revision, stored.Revision)
	require.Equal(t, last.Remark, stored.Remark)

	// Corrupt legacy values also fail closed, rather than wrapping or repairing silently.
	_, err = raw.ExecContext(ctx, "UPDATE channels SET revision = -1 WHERE id = ?", ch.ID)
	require.NoError(t, err)
	_, err = second.Channel.UpdateOneID(ch.ID).SetRemark("negative overwrite").Save(ctx)
	require.True(t, ent.IsNotFound(err))
	healthy := createTestChannelWithAPIKeys(t, first, ctx, "healthy", nil)
	count, err = first.Channel.Update().SetRemark("healthy only").Save(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Equal(t, int64(1), second.Channel.GetX(ctx, healthy.ID).Revision)
	stored = second.Channel.GetX(ctx, ch.ID)
	require.Equal(t, int64(-1), stored.Revision)
	require.Equal(t, last.Remark, stored.Remark)
}

func TestChannelRevisionSQLiteUpgrade(t *testing.T) {
	// Build the real previous schema by removing only the newly added column.
	raw, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	raw.SetMaxOpenConns(1)
	client := ent.NewClient(ent.Driver(entsql.OpenDB("sqlite3", raw)))
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	ctx := authz.WithTestBypass(ent.NewContext(t.Context(), client))
	tables, err := entschema.CopyTables(migrate.Tables)
	require.NoError(t, err)
	for _, table := range tables {
		if table.Name == channel.Table {
			var columns []*entschema.Column
			for _, column := range table.Columns {
				if column.Name != channel.FieldRevision {
					columns = append(columns, column)
				}
			}
			table.Columns = columns
		}
	}
	require.NoError(t, migrate.Create(ctx, client.Schema, tables, migrate.WithForeignKeys(false)))
	// An actual old row is inserted without ever passing the new mutation hook.
	credentialsJSON, err := json.Marshal(objects.ChannelCredentials{APIKeys: []string{"synthetic-fixture"}})
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `INSERT INTO channels (id, name, type, base_url, credentials, supported_models, default_test_model, remark) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		37, "legacy-row", "openai", "https://example.test", credentialsJSON, []byte(`["legacy-model"]`), "legacy-model", "preserved")
	require.NoError(t, err)
	var absent int
	require.NoError(t, raw.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('channels') WHERE name = 'revision'`).Scan(&absent))
	require.Zero(t, absent)
	require.NoError(t, client.Schema.Create(ctx, migrate.WithForeignKeys(false)))
	var storedCredentials []byte
	require.NoError(t, raw.QueryRowContext(ctx, `SELECT credentials FROM channels WHERE id = 37`).Scan(&storedCredentials))
	require.Equal(t, credentialsJSON, storedCredentials, "upgrade must preserve the original stored bytes")
	legacy := client.Channel.GetX(ctx, 37)
	require.Zero(t, legacy.Revision)
	require.Equal(t, "legacy-row", legacy.Name)
	require.Equal(t, "preserved", *legacy.Remark)
	require.Equal(t, []string{"legacy-model"}, legacy.SupportedModels)
	require.Equal(t, []string{"synthetic-fixture"}, legacy.Credentials.APIKeys)
	var defaultValue string
	var notNull int
	require.NoError(t, raw.QueryRowContext(ctx, `SELECT dflt_value, "notnull" FROM pragma_table_info('channels') WHERE name = 'revision'`).Scan(&defaultValue, &notNull))
	require.Equal(t, "0", defaultValue)
	require.Equal(t, 1, notNull)
	updated, err := client.Channel.UpdateOneID(legacy.ID).SetRemark("after-upgrade").Save(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), updated.Revision)
	require.NoError(t, client.Schema.Create(ctx, migrate.WithForeignKeys(false)))
	require.Equal(t, int64(1), client.Channel.GetX(ctx, legacy.ID).Revision)
}
