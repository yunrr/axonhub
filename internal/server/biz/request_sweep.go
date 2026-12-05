// 职责: 统一启动请求恢复入口，按显式配置选择保守或单实例即时策略。
// 关联文件:
//
//	internal/server/biz/fx_module.go
//	internal/server/biz/request.go
//	conf/conf.go
//
// 注意事项:
//
//	即时模式要求管理员确认数据库仅由一个实例使用；不能从数据库类型推断拓扑。
package biz

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/fx"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/ent/requestexecution"
	"github.com/looplj/axonhub/internal/log"
)

const (
	RequestRecoveryConservative            = "conservative"
	RequestRecoverySingleInstanceImmediate = "single_instance_immediate"
	maxProcessingDuration                  = time.Hour
)

// RequestRecoveryConfig is a startup-only policy. Immediate mode is an explicit
// operator assertion that no other process uses this database.
type RequestRecoveryConfig struct {
	Mode string `conf:"mode" yaml:"mode" json:"mode"`
}

func (c RequestRecoveryConfig) Validate() error {
	switch c.Mode {
	case "", RequestRecoveryConservative, RequestRecoverySingleInstanceImmediate:
		return nil
	default:
		return fmt.Errorf("request_recovery.mode must be conservative or single_instance_immediate")
	}
}

// registerRequestRecovery is the sole recovery lifecycle registration, shared by
// server and desktop through biz.Module. Failure prevents accepting new requests.
func registerRequestRecovery(lc fx.Lifecycle, svc *RequestService, cfg RequestRecoveryConfig) {
	lc.Append(fx.Hook{OnStart: func(ctx context.Context) error {
		return svc.RecoverRequestsOnStartup(ctx, cfg)
	}})
}

// RecoverRequestsOnStartup is the single business entry for startup recovery.
// A zero config preserves upstream's age-based processing-only behavior.
func (s *RequestService) RecoverRequestsOnStartup(ctx context.Context, cfg RequestRecoveryConfig) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	return authz.RunWithSystemBypassVoid(ctx, "startup-request-recovery", func(ctx context.Context) error {
		if cfg.Mode == RequestRecoverySingleInstanceImmediate {
			return s.RunInTransaction(ctx, s.recoverInterruptedRequestsInTx)
		}
		return s.recoverAgedProcessing(ctx)
	})
}

// recoverAgedProcessing keeps the upstream one-hour threshold and independent
// updates: both tables are attempted, and all failures reach the lifecycle caller.
func (s *RequestService) recoverAgedProcessing(ctx context.Context) error {
	cutoff := time.Now().UTC().Add(-maxProcessingDuration)
	requests, requestErr := s.entFromContext(ctx).Request.Update().
		Where(request.StatusEQ(request.StatusProcessing), request.CreatedAtLT(cutoff)).
		SetStatus(request.StatusCanceled).Save(ctx)
	executions, executionErr := s.entFromContext(ctx).RequestExecution.Update().
		Where(requestexecution.StatusEQ(requestexecution.StatusProcessing), requestexecution.CreatedAtLT(cutoff)).
		SetStatus(requestexecution.StatusCanceled).Save(ctx)
	var errs []error
	if requestErr != nil {
		errs = append(errs, fmt.Errorf("failed to cancel stale requests: %w", requestErr))
	}
	if executionErr != nil {
		errs = append(errs, fmt.Errorf("failed to cancel stale executions: %w", executionErr))
	}
	if len(errs) > 0 {
		return fmt.Errorf("startup request recovery failed: %w", errors.Join(errs...))
	}
	if requests > 0 || executions > 0 {
		log.Info(ctx, "canceled stale processing records", log.Int("requests", requests), log.Int("executions", executions), log.Duration("maxAge", maxProcessingDuration))
	}
	return nil
}

// recoverInterruptedRequestsInTx terminates all previous-process in-flight rows.
// It is reachable only through the explicit single-instance policy, before the
// listener starts; terminal rows and stored request/response payloads stay intact.
func (s *RequestService) recoverInterruptedRequestsInTx(ctx context.Context) error {
	db := s.entFromContext(ctx)
	requests, err := db.Request.Update().
		Where(request.StatusIn(request.StatusPending, request.StatusProcessing)).
		SetStatus(request.StatusFailed).Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to fail interrupted requests: %w", err)
	}
	executions, err := db.RequestExecution.Update().
		Where(requestexecution.StatusIn(requestexecution.StatusPending, requestexecution.StatusProcessing)).
		SetStatus(requestexecution.StatusFailed).
		SetErrorMessage("interrupted by server restart").Save(ctx)
	if err != nil {
		return fmt.Errorf("failed to fail interrupted request executions: %w", err)
	}
	if requests > 0 || executions > 0 {
		log.Warn(ctx, "failed in-flight records left by a previous run", log.Int("requests", requests), log.Int("executions", executions))
	}
	return nil
}
