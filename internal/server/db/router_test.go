// 职责: 验证读副本查询失败时路由器会回退到主库。
// 关联文件:
//
//	internal/server/db/router.go
package db

import (
	"context"
	"errors"
	"testing"

	"entgo.io/ent/dialect"
)

type stubDriver struct {
	queryErr   error
	queryCalls int
}

func (d *stubDriver) Dialect() string { return dialect.SQLite }

func (d *stubDriver) Exec(context.Context, string, any, any) error { return nil }

func (d *stubDriver) Query(context.Context, string, any, any) error {
	d.queryCalls++
	return d.queryErr
}

func (d *stubDriver) Tx(context.Context) (dialect.Tx, error) { return nil, nil }

func (d *stubDriver) Close() error { return nil }

func TestQueryWithReplicaFallback(t *testing.T) {
	t.Run("uses master when replica query fails", func(t *testing.T) {
		replica := &stubDriver{queryErr: errors.New("replica unavailable")}
		master := &stubDriver{}

		err := queryWithReplicaFallback(context.Background(), "SELECT 1", nil, nil, replica, master)
		if err != nil {
			t.Fatalf("queryWithReplicaFallback() error = %v", err)
		}
		if replica.queryCalls != 1 || master.queryCalls != 1 {
			t.Fatalf("query calls = replica:%d master:%d, want replica:1 master:1", replica.queryCalls, master.queryCalls)
		}
	})

	t.Run("preserves master error when both queries fail", func(t *testing.T) {
		replicaErr := errors.New("replica unavailable")
		masterErr := errors.New("master unavailable")
		replica := &stubDriver{queryErr: replicaErr}
		master := &stubDriver{queryErr: masterErr}

		err := queryWithReplicaFallback(context.Background(), "SELECT 1", nil, nil, replica, master)
		if !errors.Is(err, masterErr) {
			t.Fatalf("queryWithReplicaFallback() error = %v, want master error %v", err, masterErr)
		}
		if replica.queryCalls != 1 || master.queryCalls != 1 {
			t.Fatalf("query calls = replica:%d master:%d, want replica:1 master:1", replica.queryCalls, master.queryCalls)
		}
	})
}
