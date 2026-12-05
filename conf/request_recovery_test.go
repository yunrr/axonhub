// 职责: 验证启动恢复配置的默认值、显式选择、环境变量和无效模式拒绝。
// 关联文件:
//
//	conf/conf.go
//	internal/server/biz/request_sweep.go
package conf

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/server/biz"
)

func TestRequestRecoveryConfig(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		want    string
		invalid bool
	}{
		{"default", "", biz.RequestRecoveryConservative, false},
		{"shared-postgres-default", "db:\n  dialect: postgres\n  dsn: placeholder\n", biz.RequestRecoveryConservative, false},
		{"explicit-conservative", "request_recovery:\n  mode: conservative\n", biz.RequestRecoveryConservative, false},
		{"explicit-immediate", "request_recovery:\n  mode: single_instance_immediate\n", biz.RequestRecoverySingleInstanceImmediate, false},
		{"typo", "request_recovery:\n  mode: single_instance\n", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _, err := loadConfig(writeTestConfig(t, tc.body))
			if tc.invalid {
				require.ErrorContains(t, err, "request_recovery.mode")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.RequestRecovery.Mode)
		})
	}
}

func TestRequestRecoveryConfigEnvironment(t *testing.T) {
	t.Setenv("AXONHUB_REQUEST_RECOVERY_MODE", biz.RequestRecoverySingleInstanceImmediate)
	cfg, _, err := loadConfig(writeTestConfig(t, ""))
	require.NoError(t, err)
	require.Equal(t, biz.RequestRecoverySingleInstanceImmediate, cfg.RequestRecovery.Mode)
	t.Setenv("AXONHUB_REQUEST_RECOVERY_MODE", "invalid")
	_, _, err = loadConfig(writeTestConfig(t, ""))
	require.ErrorContains(t, err, "request_recovery.mode")
}
