// 职责: 验证启动恢复策略、事务失败恢复及 server/desktop 的统一生命周期接线。
// 关联文件:
//
//	internal/server/biz/request_sweep.go
//	internal/server/biz/fx_module.go
//	cmd/axonhub/main.go
//	cmd/axonhub-desktop/main.go
package biz

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/objects"
)

type recoveryFixture struct {
	client    *ent.Client
	svc       *RequestService
	ctx       context.Context
	projectID int
	dsn       string
}

func newRecoveryFixture(t *testing.T) recoveryFixture {
	t.Helper()
	dsn := fmt.Sprintf("file:recovery-%s?mode=memory&cache=shared&_fk=1", strings.ReplaceAll(t.Name(), "/", "-"))
	client := enttest.NewEntClient(t, "sqlite3", dsn)
	t.Cleanup(func() { _ = client.Close() })
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	project := client.Project.Create().SetName("recovery-test").SaveX(ctx)
	return recoveryFixture{client, &RequestService{AbstractService: &AbstractService{db: client}}, ctx, project.ID, dsn}
}

func (f recoveryFixture) record(t *testing.T, status request.Status, age time.Duration) (*ent.Request, *ent.RequestExecution) {
	t.Helper()
	created := time.Now().UTC().Add(-age)
	req := f.client.Request.Create().SetProjectID(f.projectID).SetModelID("m1").
		SetFormat("openai/chat_completions").SetStream(true).SetStatus(status).
		SetRequestBody(objects.JSONRawMessage(`{"model":"m1"}`)).
		SetResponseBody(objects.JSONRawMessage(`{"saved":"response"}`)).SetCreatedAt(created).SaveX(f.ctx)
	exec := f.client.RequestExecution.Create().SetProjectID(f.projectID).SetRequestID(req.ID).
		SetModelID("m1").SetStatus(requestexecution.Status(status)).
		SetRequestBody(objects.JSONRawMessage(`{"model":"m1"}`)).SetCreatedAt(created).SaveX(f.ctx)
	return req, exec
}

func TestRequestService_RecoveryConservativeSharedDatabase(t *testing.T) {
	f := newRecoveryFixture(t)
	// A separate Ent client/connection represents the other live instance. Its
	// fresh processing/pending rows must survive another instance's startup.
	other := enttest.NewEntClient(t, "sqlite3", f.dsn)
	defer other.Close()
	otherCtx := authz.WithTestBypass(ent.NewContext(context.Background(), other))
	producer := f
	producer.client, producer.ctx = other, otherCtx
	for _, tc := range []struct {
		status request.Status
		age    time.Duration
		want   request.Status
	}{
		{request.StatusProcessing, time.Minute, request.StatusProcessing},
		{request.StatusPending, time.Minute, request.StatusPending},
		{request.StatusPending, 2 * time.Hour, request.StatusPending},
		{request.StatusProcessing, 2 * time.Hour, request.StatusCanceled},
		{request.StatusCompleted, 2 * time.Hour, request.StatusCompleted},
	} {
		t.Run(string(tc.status)+tc.age.String(), func(t *testing.T) {
			req, exec := producer.record(t, tc.status, tc.age)
			require.NoError(t, f.svc.RecoverRequestsOnStartup(context.Background(), RequestRecoveryConfig{}))
			got := other.Request.GetX(otherCtx, req.ID)
			require.Equal(t, tc.want, got.Status)
			require.JSONEq(t, string(req.ResponseBody), string(got.ResponseBody))
			require.Equal(t, requestexecution.Status(tc.want), other.RequestExecution.GetX(otherCtx, exec.ID).Status)
		})
	}
}

func TestRequestService_RecoveryInvalidModeAndCanceledContext(t *testing.T) {
	f := newRecoveryFixture(t)
	req, exec := f.record(t, request.StatusProcessing, 2*time.Hour)
	require.ErrorContains(t, f.svc.RecoverRequestsOnStartup(context.Background(), RequestRecoveryConfig{Mode: "typo"}), "request_recovery.mode")
	for _, mode := range []string{RequestRecoveryConservative, RequestRecoverySingleInstanceImmediate} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		require.ErrorIs(t, f.svc.RecoverRequestsOnStartup(ctx, RequestRecoveryConfig{Mode: mode}), context.Canceled)
	}
	require.Equal(t, request.StatusProcessing, f.client.Request.GetX(f.ctx, req.ID).Status)
	require.Equal(t, requestexecution.StatusProcessing, f.client.RequestExecution.GetX(f.ctx, exec.ID).Status)
}

func TestRequestService_RecoveryNoRows(t *testing.T) {
	for _, mode := range []string{RequestRecoveryConservative, RequestRecoverySingleInstanceImmediate} {
		t.Run(mode, func(t *testing.T) {
			f := newRecoveryFixture(t)
			require.NoError(t, f.svc.RecoverRequestsOnStartup(context.Background(), RequestRecoveryConfig{Mode: mode}))
		})
	}
}

func TestRequestService_RecoveryImmediateRollbackAndRetry(t *testing.T) {
	f := newRecoveryFixture(t)
	pending, pendingExec := f.record(t, request.StatusPending, 0)
	processing, processingExec := f.record(t, request.StatusProcessing, 0)
	finished, finishedExec := f.record(t, request.StatusCompleted, 0)
	injected := errors.New("execution recovery rejected")
	fail := true
	f.client.RequestExecution.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			if fail {
				return nil, injected
			}
			return next.Mutate(ctx, mutation)
		})
	})
	cfg := RequestRecoveryConfig{Mode: RequestRecoverySingleInstanceImmediate}
	require.ErrorIs(t, f.svc.RecoverRequestsOnStartup(context.Background(), cfg), injected)
	for _, req := range []*ent.Request{pending, processing, finished} {
		require.Equal(t, req.Status, f.client.Request.GetX(f.ctx, req.ID).Status, "request update must roll back")
	}
	for _, exec := range []*ent.RequestExecution{pendingExec, processingExec, finishedExec} {
		require.Equal(t, exec.Status, f.client.RequestExecution.GetX(f.ctx, exec.ID).Status)
	}
	fail = false
	require.NoError(t, f.svc.RecoverRequestsOnStartup(context.Background(), cfg))
	for _, req := range []*ent.Request{pending, processing} {
		got := f.client.Request.GetX(f.ctx, req.ID)
		require.Equal(t, request.StatusFailed, got.Status, "terminal request can stop live polling")
		require.Equal(t, req.RequestBody, got.RequestBody)
		require.Equal(t, req.ResponseBody, got.ResponseBody)
	}
	for _, exec := range []*ent.RequestExecution{pendingExec, processingExec} {
		got := f.client.RequestExecution.GetX(f.ctx, exec.ID)
		require.Equal(t, requestexecution.StatusFailed, got.Status)
		require.Equal(t, "interrupted by server restart", got.ErrorMessage)
	}
	require.Equal(t, request.StatusCompleted, f.client.Request.GetX(f.ctx, finished.ID).Status)
	require.Equal(t, requestexecution.StatusCompleted, f.client.RequestExecution.GetX(f.ctx, finishedExec.ID).Status)
	require.NoError(t, f.svc.RecoverRequestsOnStartup(context.Background(), cfg), "retry is idempotent")
}

func TestRequestService_RecoveryConservativeAggregatesErrors(t *testing.T) {
	f := newRecoveryFixture(t)
	req, exec := f.record(t, request.StatusProcessing, 2*time.Hour)
	requestErr, executionErr := errors.New("request update rejected"), errors.New("execution update rejected")
	fail := true
	f.client.Request.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			if fail {
				return nil, requestErr
			}
			return next.Mutate(ctx, mutation)
		})
	})
	f.client.RequestExecution.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			if fail {
				return nil, executionErr
			}
			return next.Mutate(ctx, mutation)
		})
	})
	err := f.svc.RecoverRequestsOnStartup(context.Background(), RequestRecoveryConfig{})
	require.ErrorIs(t, err, requestErr)
	require.ErrorIs(t, err, executionErr)
	fail = false
	require.NoError(t, f.svc.RecoverRequestsOnStartup(context.Background(), RequestRecoveryConfig{}))
	require.Equal(t, request.StatusCanceled, f.client.Request.GetX(f.ctx, req.ID).Status)
	require.Equal(t, requestexecution.StatusCanceled, f.client.RequestExecution.GetX(f.ctx, exec.ID).Status)
}

func TestRequestService_RecoveryLifecycleBeforeListenerAndErrors(t *testing.T) {
	for _, mode := range []string{RequestRecoveryConservative, RequestRecoverySingleInstanceImmediate} {
		for _, failed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/failure=%t", mode, failed), func(t *testing.T) {
				f := newRecoveryFixture(t)
				req, _ := f.record(t, request.StatusProcessing, 2*time.Hour)
				injected := errors.New("startup recovery rejected")
				updates := 0
				f.client.Request.Use(func(next ent.Mutator) ent.Mutator {
					return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
						updates++
						if failed {
							return nil, injected
						}
						return next.Mutate(ctx, mutation)
					})
				})
				listening := false
				app := fx.New(fx.NopLogger, fx.Supply(f.svc, RequestRecoveryConfig{Mode: mode}),
					fx.Invoke(registerRequestRecovery),
					fx.Invoke(func(lc fx.Lifecycle) {
						lc.Append(fx.Hook{OnStart: func(context.Context) error {
							listening = true
							want := request.StatusCanceled
							if mode == RequestRecoverySingleInstanceImmediate {
								want = request.StatusFailed
							}
							require.Equal(t, want, f.client.Request.GetX(f.ctx, req.ID).Status)
							return nil
						}})
					}))
				err := app.Start(context.Background())
				if failed {
					require.ErrorIs(t, err, injected)
					require.False(t, listening)
				} else {
					require.NoError(t, err)
					require.True(t, listening)
				}
				require.Equal(t, 1, updates, "one startup recovery")
				require.NoError(t, app.Stop(context.Background()))
			})
		}
	}
}

func TestRequestService_RecoveryStartupWiring(t *testing.T) {
	// Inspect the real entry points and the shared module chain without starting
	// a service, production DB, scheduler or GUI. The lifecycle behavior above
	// runs the exact function referenced by the shared FX module.
	root := filepath.Join("..", "..", "..")
	for _, path := range []string{"cmd/axonhub/main.go", "cmd/axonhub-desktop/main.go"} {
		t.Run(path, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, path), nil, 0)
			require.NoError(t, err)
			confModule, serverRun := false, false
			ast.Inspect(file, func(node ast.Node) bool {
				if selector, ok := node.(*ast.SelectorExpr); ok {
					if pkg, ok := selector.X.(*ast.Ident); ok {
						confModule = confModule || (pkg.Name == "conf" && selector.Sel.Name == "Module")
						serverRun = serverRun || (pkg.Name == "server" && selector.Sel.Name == "Run")
					}
					require.NotContains(t, []string{"SweepStaleRequests", "ClearStaleProcessingOnStartup", "RecoverRequestsOnStartup"}, selector.Sel.Name)
				}
				return true
			})
			require.True(t, confModule)
			require.True(t, serverRun)
		})
	}
	for _, tc := range []struct{ path, pkg, name string }{
		{"internal/server/server.go", "biz", "Module"},
		{"internal/server/biz/fx_module.go", "", "registerRequestRecovery"},
	} {
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, tc.path), nil, 0)
		require.NoError(t, err)
		count := 0
		ast.Inspect(file, func(node ast.Node) bool {
			if tc.pkg == "" {
				if id, ok := node.(*ast.Ident); ok && id.Name == tc.name {
					count++
				}
			} else if selector, ok := node.(*ast.SelectorExpr); ok {
				if pkg, ok := selector.X.(*ast.Ident); ok && pkg.Name == tc.pkg && selector.Sel.Name == tc.name {
					count++
				}
			}
			return true
		})
		require.Equal(t, 1, count, tc.path)
	}
}
