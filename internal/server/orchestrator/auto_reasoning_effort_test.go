package orchestrator

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/intercept"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
)

func TestSplitAutoReasoningEffortModel(t *testing.T) {
	tests := []struct {
		name           string
		model          string
		wantBaseModel  string
		wantEffort     string
		wantNormalized bool
	}{
		{
			name:           "supports xhigh",
			model:          "gpt-5.4-xhigh",
			wantBaseModel:  "gpt-5.4",
			wantEffort:     "xhigh",
			wantNormalized: true,
		},
		{
			name:           "supports max",
			model:          "gpt-5.4-max",
			wantBaseModel:  "gpt-5.4",
			wantEffort:     "max",
			wantNormalized: true,
		},
		{
			name:           "supports none",
			model:          "gpt-5.4-none",
			wantBaseModel:  "gpt-5.4",
			wantEffort:     "none",
			wantNormalized: true,
		},
		{
			name:           "supports minimal",
			model:          "gpt-5.4-minimal",
			wantBaseModel:  "gpt-5.4",
			wantEffort:     "minimal",
			wantNormalized: true,
		},
		{
			name:           "keeps qwen max model unchanged",
			model:          "qwen3.7-max",
			wantNormalized: false,
		},
		{
			name:           "keeps unknown suffix unchanged",
			model:          "gpt-5.4-ultra",
			wantNormalized: false,
		},
		{
			name:           "keeps model without suffix unchanged",
			model:          "gpt-5.4",
			wantNormalized: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseModel, effort, ok := splitAutoReasoningEffortModel(tt.model)
			assert.Equal(t, tt.wantNormalized, ok)
			assert.Equal(t, tt.wantBaseModel, baseModel)
			assert.Equal(t, tt.wantEffort, effort)
		})
	}
}

func TestAutoReasoningEffortMiddleware_OnInboundLlmRequest(t *testing.T) {
	type testModel struct {
		modelID string
		efforts []string
	}

	tests := []struct {
		name           string
		settings       biz.SystemModelSettings
		models         []testModel
		withoutService bool
		request        *llm.Request
		wantModel      string
		wantEffort     string
		wantErr        string
	}{
		{
			name: "disabled setting leaves request unchanged",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: false,
			},
			models:  []testModel{{modelID: "gpt-5.4", efforts: []string{"low", "high", "xhigh"}}},
			request: &llm.Request{Model: "gpt-5.4-xhigh"},

			wantModel:  "gpt-5.4-xhigh",
			wantEffort: "",
		},
		{
			name: "applies level declared by the model card",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			models:  []testModel{{modelID: "gpt-5.4", efforts: []string{"low", "high", "xhigh"}}},
			request: &llm.Request{Model: "gpt-5.4-xhigh"},

			wantModel:  "gpt-5.4",
			wantEffort: "xhigh",
		},
		{
			name: "applies none declared by the model card",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			models:  []testModel{{modelID: "gpt-5.4", efforts: []string{"none", "low", "high"}}},
			request: &llm.Request{Model: "gpt-5.4-none"},

			wantModel:  "gpt-5.4",
			wantEffort: "none",
		},
		{
			name: "matches declared level case-insensitively",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			models:  []testModel{{modelID: "gpt-5.4", efforts: []string{"Low", "High"}}},
			request: &llm.Request{Model: "gpt-5.4-HIGH"},

			wantModel:  "gpt-5.4",
			wantEffort: "high",
		},
		{
			name: "rejects level the model card does not declare",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			models:  []testModel{{modelID: "gpt-5.4", efforts: []string{"low", "medium", "high"}}},
			request: &llm.Request{Model: "gpt-5.4-minimal"},

			wantErr: `model "gpt-5.4" does not support reasoning effort "minimal" (supported: low, medium, high)`,
		},
		{
			name: "accepts every unified level when the model card declares none",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			models:  []testModel{{modelID: "gpt-5.4"}},
			request: &llm.Request{Model: "gpt-5.4-none"},

			wantModel:  "gpt-5.4",
			wantEffort: "none",
		},
		{
			name: "accepts unified levels when the base model is not configured",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			request: &llm.Request{Model: "gpt-5.4-minimal"},

			wantModel:  "gpt-5.4",
			wantEffort: "minimal",
		},
		{
			name: "keeps an exact model library entry unchanged",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			models: []testModel{
				{modelID: "gpt-5.4", efforts: []string{"low", "high"}},
				{modelID: "gpt-5.4-high", efforts: []string{"low", "high"}},
			},
			request: &llm.Request{Model: "gpt-5.4-high"},

			wantModel:  "gpt-5.4-high",
			wantEffort: "",
		},
		{
			name: "keeps qwen max model unchanged",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			models:  []testModel{{modelID: "qwen3.7", efforts: []string{"max"}}},
			request: &llm.Request{Model: "qwen3.7-max"},

			wantModel:  "qwen3.7-max",
			wantEffort: "",
		},
		{
			name: "suffix reasoning effort overrides explicit request value",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			models: []testModel{{modelID: "gpt-5.4", efforts: []string{"low", "high", "xhigh"}}},
			request: &llm.Request{
				Model:           "gpt-5.4-xhigh",
				ReasoningEffort: "high",
			},

			wantModel:  "gpt-5.4",
			wantEffort: "xhigh",
		},
		{
			name: "unsupported suffix is ignored",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			models:  []testModel{{modelID: "gpt-5.4", efforts: []string{"low", "high"}}},
			request: &llm.Request{Model: "gpt-5.4-ultra"},

			wantModel:  "gpt-5.4-ultra",
			wantEffort: "",
		},
		{
			name: "works without a model service",
			settings: biz.SystemModelSettings{
				AutoReasoningEffort: true,
			},
			withoutService: true,
			request:        &llm.Request{Model: "gpt-5.4-none"},

			wantModel:  "gpt-5.4",
			wantEffort: "none",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := authz.WithTestBypass(context.Background())

			client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
			defer client.Close()

			ctx = ent.NewContext(ctx, client)
			_, _, systemService, _ := setupTestServices(t, client)

			for _, m := range tt.models {
				client.Model.Create().
					SetModelID(m.modelID).
					SetName(m.modelID).
					SetDeveloper("test").
					SetIcon("test").
					SetGroup("test").
					SetSettings(&objects.ModelSettings{}).
					SetModelCard(&objects.ModelCard{ReasoningEfforts: m.efforts}).
					SetStatus("enabled").
					SaveX(ctx)
			}

			var modelService *biz.ModelService
			if !tt.withoutService {
				cache := biz.NewModelCacheService(biz.ModelCacheServiceParams{Ent: client})
				defer cache.Stop()
				modelService = biz.NewModelService(biz.ModelServiceParams{
					Ent:           client,
					ModelCache:    cache,
					SystemService: systemService,
				})
			}

			middleware := applyAutoReasoningEffort(&RequestSettings{ModelSettings: tt.settings}, modelService)
			result, err := middleware.OnInboundLlmRequest(ctx, tt.request)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)

				return
			}

			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, tt.wantModel, result.Model)
			assert.Equal(t, tt.wantEffort, result.ReasoningEffort)
		})
	}
}

func TestAutoReasoningEffortMiddleware_ReusesMissingCompleteName(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:reasoning-missing-complete?mode=memory&cache=shared&_fk=0")
	defer client.Close()
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	client.Model.Create().SetModelID("gpt-5.4").SetName("GPT-5.4").
		SetDeveloper("test").SetIcon("test").SetGroup("test").
		SetSettings(&objects.ModelSettings{}).
		SetModelCard(&objects.ModelCard{ReasoningEfforts: []string{"high"}}).
		SetStatus("enabled").SaveX(ctx)
	cache := biz.NewModelCacheService(biz.ModelCacheServiceParams{Ent: client})
	defer cache.Stop()
	service := biz.NewModelService(biz.ModelServiceParams{Ent: client, ModelCache: cache})
	middleware := applyAutoReasoningEffort(&RequestSettings{
		ModelSettings: biz.SystemModelSettings{AutoReasoningEffort: true},
	}, service)
	var reads atomic.Int32
	client.Model.Intercept(intercept.Func(func(context.Context, intercept.Query) error {
		reads.Add(1)
		return nil
	}))
	// The base model is preloaded; only the missing full name needs one lookup.
	first, err := middleware.OnInboundLlmRequest(ctx, &llm.Request{Model: "gpt-5.4-high"})
	require.NoError(t, err)
	require.Equal(t, "gpt-5.4", first.Model)
	require.Equal(t, "high", first.ReasoningEffort)
	require.EqualValues(t, 1, reads.Load())
	reads.Store(0)
	for range 5 {
		next, err := middleware.OnInboundLlmRequest(ctx, &llm.Request{Model: "gpt-5.4-high"})
		require.NoError(t, err)
		require.Equal(t, "gpt-5.4", next.Model)
		require.Equal(t, "high", next.ReasoningEffort)
	}
	require.Zero(t, reads.Load(), "repeated reasoning suffix requests must reuse the negative full name")
}

// A backup-style direct update must change the accepted suffix immediately,
// even when routing has already cached the full model card.
func TestAutoReasoningEffortMiddleware_ModelCardMutation(t *testing.T) {
	ctx := authz.WithTestBypass(context.Background())

	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	defer client.Close()

	ctx = ent.NewContext(ctx, client)
	_, _, systemService, _ := setupTestServices(t, client)

	modelRow := client.Model.Create().
		SetModelID("gpt-5.4").
		SetName("GPT-5.4").
		SetDeveloper("test").
		SetIcon("test").
		SetGroup("test").
		SetSettings(&objects.ModelSettings{}).
		SetModelCard(&objects.ModelCard{ReasoningEfforts: []string{"low", "high"}}).
		SetStatus("enabled").
		SaveX(ctx)

	cache := biz.NewModelCacheService(biz.ModelCacheServiceParams{Ent: client})
	defer cache.Stop()
	modelService := biz.NewModelService(biz.ModelServiceParams{
		Ent:           client,
		ModelCache:    cache,
		SystemService: systemService,
	})

	middleware := applyAutoReasoningEffort(&RequestSettings{
		ModelSettings: biz.SystemModelSettings{AutoReasoningEffort: true},
	}, modelService)

	// Warm the cache: "minimal" is rejected by the declared levels.
	_, err := middleware.OnInboundLlmRequest(ctx, &llm.Request{Model: "gpt-5.4-minimal"})
	require.Error(t, err)

	// The unified Model mutation hook covers direct writes such as restoration.
	client.Model.UpdateOneID(modelRow.ID).
		SetModelCard(&objects.ModelCard{ReasoningEfforts: []string{"minimal"}}).
		SaveX(ctx)

	normalized, err := middleware.OnInboundLlmRequest(ctx, &llm.Request{Model: "gpt-5.4-minimal"})
	require.NoError(t, err)
	assert.Equal(t, "gpt-5.4", normalized.Model)
	assert.Equal(t, "minimal", normalized.ReasoningEffort)

	// ModelService mutations use the same invalidation path.
	_, err = modelService.UpdateModel(ctx, modelRow.ID, &ent.UpdateModelInput{
		ModelCard: &objects.ModelCard{ReasoningEfforts: []string{"high"}},
	})
	require.NoError(t, err)

	_, err = middleware.OnInboundLlmRequest(ctx, &llm.Request{Model: "gpt-5.4-minimal"})
	require.Error(t, err, "updated levels must reject the removed effort")
	normalized, err = middleware.OnInboundLlmRequest(ctx, &llm.Request{Model: "gpt-5.4-high"})
	require.NoError(t, err)
	assert.Equal(t, "gpt-5.4", normalized.Model)
	assert.Equal(t, "high", normalized.ReasoningEffort)
}
