// 职责: 通过真实备份恢复验证统一模型缓存的 reasoning 提交、回滚及重试行为。
// 关联文件:
//
//	internal/server/backup/restore.go
//	internal/server/biz/model_cache.go
//	internal/server/biz/model.go
//
// 注意事项: 预热正负缓存后恢复；仅注入测试写入失败，不访问外部数据库或凭证。
package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/model"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
)

func TestBackupService_Restore_ModelReasoningCache(t *testing.T) {
	for _, failMidway := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollback=%t", failMidway), func(t *testing.T) {
			client, backupService, ctx := setupBackupTest(t)
			defer client.Close()
			row := client.Model.Create().SetModelID("restore-model").SetName("restore-model").
				SetDeveloper("test").SetIcon("test").SetGroup("test").
				SetSettings(&objects.ModelSettings{}).
				SetModelCard(&objects.ModelCard{ReasoningEfforts: []string{"low"}}).
				SetStatus(model.StatusEnabled).SaveX(ctx)
			cache := biz.NewModelCacheService(biz.ModelCacheServiceParams{Ent: client})
			defer cache.Stop()
			models := biz.NewModelService(biz.ModelServiceParams{Ent: client, ModelCache: cache})
			// These exact IDs must remain positive/negative until commit.
			before, err := models.GetModelReasoningEfforts(ctx, "restore-model-high", "restore-model")
			require.NoError(t, err)
			require.Equal(t, []string{"low"}, before["restore-model"])
			require.NotContains(t, before, "restore-model-high")

			failure := errors.New("injected second model restore failure")
			sawFirstWrite := false
			client.Model.Use(func(next ent.Mutator) ent.Mutator {
				return ent.MutateFunc(func(mutationCtx context.Context, mutation ent.Mutation) (ent.Value, error) {
					m, ok := mutation.(*ent.ModelMutation)
					if !ok {
						return next.Mutate(mutationCtx, mutation)
					}
					if key, ok := m.ModelID(); ok && key == "restore-fail" && failMidway {
						return nil, failure
					}
					value, err := next.Mutate(mutationCtx, mutation)
					if err != nil {
						return value, err
					}
					if id, ok := m.ID(); ok && id == row.ID && m.Op().Is(ent.OpUpdateOne) {
						sawFirstWrite = true
						// The real restore has written through tx.Client(), but
						// the shared reader must still observe the pre-commit card.
						during, readErr := models.GetModelReasoningEfforts(ctx, "restore-model")
						if readErr != nil {
							return nil, readErr
						}
						if levels := during["restore-model"]; len(levels) != 1 || levels[0] != "low" {
							return nil, errors.New("uncommitted restore changed shared reasoning levels")
						}
					}
					return value, nil
				})
			})

			// Construct an independent backup value; do not mutate a cached entity.
			updated := *row
			updated.ModelCard = &objects.ModelCard{ReasoningEfforts: []string{"high"}}
			data := BackupData{Version: BackupVersion, Models: []*BackupModel{{Model: updated}}}
			if failMidway {
				broken := updated
				broken.ID = 0
				broken.ModelID = "restore-fail"
				broken.Name = "restore-fail"
				data.Models = append(data.Models, &BackupModel{Model: broken})
			}
			restore := func(data BackupData) error {
				encoded, err := json.Marshal(data)
				if err != nil {
					return err
				}
				return backupService.Restore(ctx, bytes.NewReader(encoded), RestoreOptions{
					IncludeModels: true, ModelConflictStrategy: ConflictStrategyOverwrite,
				})
			}
			err = restore(data)
			if failMidway {
				require.ErrorIs(t, err, failure)
			} else {
				require.NoError(t, err)
			}
			require.True(t, sawFirstWrite, "the failure must occur after the first actual transactional write")
			want := "high"
			if failMidway {
				want = "low"
			}
			persisted := client.Model.GetX(ctx, row.ID)
			require.Equal(t, []string{want}, persisted.ModelCard.ReasoningEfforts)
			after, err := models.GetModelReasoningEfforts(ctx, "restore-model-high", "restore-model")
			require.NoError(t, err)
			require.Equal(t, []string{want}, after["restore-model"])
			require.NotContains(t, after, "restore-model-high")

			if failMidway {
				data.Models = data.Models[:1]
				require.NoError(t, restore(data), "a rollback must not poison the next valid restoration")
				retried, err := models.GetModelReasoningEfforts(ctx, "restore-model-high", "restore-model")
				require.NoError(t, err)
				require.Equal(t, []string{"high"}, retried["restore-model"])
			}
		})
	}
}
