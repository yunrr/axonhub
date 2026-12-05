// 职责: 为 Channel 普通 Ent mutation 提供服务端所有、数据库原子递增的行版本。
// 关联文件:
//
//	internal/ent/schema/channel.go
//	internal/server/biz/channel_scheduled_disable.go
//	internal/ent/schema/schematype/soft_delete.go
//
// 遵循的 Rules:
//
//	.agents/rules/ent-graphql.md
//
// 注意事项:
//
//	版本不依赖时间戳；软删除转为 Update 后才递增，耗尽或异常负值拒绝更新。
//	仅保证普通 Ent mutation；upsert、外部 SQL 和旧二进制写入不经过此更新钩子。
package schematype

import (
	"context"
	"fmt"
	"math"

	"entgo.io/contrib/entgql"
	"entgo.io/ent"
	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/mixin"
)

// ChannelRevisionMixin keeps the internal edit generation local to Channel.
// Generic mutation methods avoid coupling the schema hook to generated builders.
type ChannelRevisionMixin struct {
	mixin.Schema
}

func (ChannelRevisionMixin) Fields() []ent.Field {
	return []ent.Field{
		field.Int64("revision").Default(0).StructTag(`json:"-"`).
			Annotations(entgql.Skip(entgql.SkipAll)),
	}
}

func (ChannelRevisionMixin) Hooks() []ent.Hook {
	return []ent.Hook{func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if !m.Op().Is(ent.OpCreate | ent.OpUpdate | ent.OpUpdateOne) {
				return next.Mutate(ctx, m)
			}
			// ResetField clears both the caller's set and add operations.
			if err := m.ResetField("revision"); err != nil {
				return nil, fmt.Errorf("reset channel revision: %w", err)
			}
			if m.Op().Is(ent.OpCreate) {
				if err := m.SetField("revision", int64(0)); err != nil {
					return nil, fmt.Errorf("initialize channel revision: %w", err)
				}
			} else {
				mx, ok := m.(interface{ WhereP(...func(*sql.Selector)) })
				if !ok {
					return nil, fmt.Errorf("channel revision requires storage predicates: %T", m)
				}
				mx.WhereP(sql.FieldGTE("revision", int64(0)), sql.FieldLT("revision", int64(math.MaxInt64)))
				if err := m.AddField("revision", int64(1)); err != nil {
					return nil, fmt.Errorf("advance channel revision: %w", err)
				}
			}
			return next.Mutate(ctx, m)
		})
	}}
}
