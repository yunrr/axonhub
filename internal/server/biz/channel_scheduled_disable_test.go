// 职责: 覆盖调度化停用的校验、cron 时刻解析与每分钟清扫任务的端到端行为。
// 关联文件:
//
//	internal/server/biz/channel_scheduled_disable.go
//	internal/server/biz/channel_auto_disable_test.go
//	internal/server/biz/channel_revision_test.go
//
// 注意事项:
//
//	清扫测试使用真实 cron 表达式计算期望值，避免硬编码与运行时刻相关的结果。

package biz

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"github.com/zhenzou/executors"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/events"
	"github.com/looplj/axonhub/internal/server/scheduler"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestNormalizeScheduledDisable(t *testing.T) {
	t.Run("nil policies", func(t *testing.T) {
		require.NoError(t, NormalizeScheduledDisable(nil))
	})

	t.Run("all-empty struct dropped to nil", func(t *testing.T) {
		policies := &objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{}}
		require.NoError(t, NormalizeScheduledDisable(policies))
		require.Nil(t, policies.ScheduledDisable)
	})

	t.Run("valid disable and reenable", func(t *testing.T) {
		policies := &objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{
			DisableCron:      " 0 22 * * * ",
			DisableTimezone:  " Asia/Shanghai ",
			ReenableCron:     "0 2 * * *",
			ReenableTimezone: "UTC",
		}}
		require.NoError(t, NormalizeScheduledDisable(policies))
		sd := policies.ScheduledDisable
		require.NotNil(t, sd)
		require.Equal(t, "0 22 * * *", sd.DisableCron)
		require.Equal(t, "Asia/Shanghai", sd.DisableTimezone)
		// A re-enable cron without an explicit mode is normalized to "cron".
		require.Equal(t, "cron", sd.ReenableMode)
		require.Equal(t, "0 2 * * *", sd.ReenableCron)
		require.Equal(t, "UTC", sd.ReenableTimezone)
	})

	t.Run("opposite mode clears reenable cron fields", func(t *testing.T) {
		policies := &objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{
			DisableCron:      "0 22 * * *",
			ReenableMode:     "opposite",
			ReenableCron:     "0 2 * * *",
			ReenableTimezone: "UTC",
		}}
		require.NoError(t, NormalizeScheduledDisable(policies))
		sd := policies.ScheduledDisable
		require.NotNil(t, sd)
		require.Equal(t, "opposite", sd.ReenableMode)
		require.Empty(t, sd.ReenableCron)
		require.Empty(t, sd.ReenableTimezone)
	})

	t.Run("cron mode without a cron is rejected", func(t *testing.T) {
		policies := &objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{
			DisableCron:  "0 22 * * *",
			ReenableMode: "cron",
		}}
		err := NormalizeScheduledDisable(policies)
		require.Error(t, err)
		require.Contains(t, err.Error(), "cron mode requires a cron expression")
	})

	t.Run("unsupported reenable mode is rejected", func(t *testing.T) {
		policies := &objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{
			DisableCron:  "0 22 * * *",
			ReenableMode: "sometimes",
		}}
		err := NormalizeScheduledDisable(policies)
		require.Error(t, err)
		require.Contains(t, err.Error(), "not supported")
	})

	t.Run("blank fields only are dropped to nil", func(t *testing.T) {
		policies := &objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{DisableCron: "   "}}
		require.NoError(t, NormalizeScheduledDisable(policies))
		require.Nil(t, policies.ScheduledDisable)
	})

	t.Run("missing disable cron with other fields set", func(t *testing.T) {
		policies := &objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{DisableTimezone: "UTC"}}
		err := NormalizeScheduledDisable(policies)
		require.Error(t, err)
		require.Contains(t, err.Error(), "requires a cron expression")
	})

	t.Run("invalid disable cron", func(t *testing.T) {
		policies := &objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{DisableCron: "not a cron"}}
		err := NormalizeScheduledDisable(policies)
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid cron")
	})

	t.Run("invalid reenable cron", func(t *testing.T) {
		policies := &objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{
			DisableCron:  "0 22 * * *",
			ReenableCron: "nope",
		}}
		err := NormalizeScheduledDisable(policies)
		require.Error(t, err)
		require.Contains(t, err.Error(), "re-enable has invalid cron")
	})

	t.Run("invalid disable timezone", func(t *testing.T) {
		policies := &objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{
			DisableCron:     "0 22 * * *",
			DisableTimezone: "No/Zone",
		}}
		err := NormalizeScheduledDisable(policies)
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid timezone")
	})

	t.Run("invalid reenable timezone", func(t *testing.T) {
		policies := &objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{
			DisableCron:      "0 22 * * *",
			ReenableCron:     "0 2 * * *",
			ReenableTimezone: "No/Zone",
		}}
		err := NormalizeScheduledDisable(policies)
		require.Error(t, err)
		require.Contains(t, err.Error(), "re-enable has invalid timezone")
	})
}

func TestNextScheduledCronOccurrence(t *testing.T) {
	// 2026-11-14T14:37:00Z, not on a minute boundary.
	now := time.Date(2026, time.November, 14, 14, 37, 0, 0, time.UTC)

	tests := []struct {
		name  string
		cron  string
		tz    string
		want  time.Time
		isErr bool
	}{
		{name: "hourly", cron: "0 * * * *", want: time.Date(2026, time.November, 14, 15, 0, 0, 0, time.UTC)},
		{name: "midnight UTC", cron: "0 0 * * *", want: time.Date(2026, time.November, 15, 0, 0, 0, 0, time.UTC)},
		{
			name: "midnight in Tokyo is earlier in UTC",
			cron: "0 0 * * *",
			tz:   "Asia/Tokyo",
			// 2026-11-14T14:37Z is 2026-11-14T23:37 JST, so next 00:00 JST is 15:00 UTC the same day.
			want: time.Date(2026, time.November, 14, 15, 0, 0, 0, time.UTC),
		},
		{name: "invalid cron", cron: "bad", isErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := nextScheduledCronOccurrence(test.cron, test.tz, now)
			if test.isErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.True(t, got.Equal(test.want), "got %v want %v", got, test.want)
		})
	}
}

func TestCronMatchesMinute(t *testing.T) {
	base := time.Date(2026, time.November, 14, 0, 0, 0, 0, time.UTC)
	at := func(minute int) time.Time { return base.Add(time.Duration(minute) * time.Minute) }

	tests := []struct {
		name   string
		cron   string
		tz     string
		minute time.Time
		want   bool
	}{
		{name: "matches", cron: "0 14 * * *", minute: at(14 * 60), want: true},
		{name: "one minute before", cron: "0 14 * * *", minute: at(14*60 - 1), want: false},
		{name: "every minute", cron: "* * * * *", minute: at(1), want: true},
		{name: "weekday restriction excludes Sunday", cron: "0 0 * * 1-5", minute: time.Date(2026, time.November, 15, 0, 0, 0, 0, time.UTC), want: false},
		{
			name:   "tokyo midnight matches 15:00 UTC previous day",
			cron:   "0 0 * * *",
			tz:     "Asia/Tokyo",
			minute: time.Date(2026, time.November, 13, 15, 0, 0, 0, time.UTC),
			want:   true,
		},
		{
			// 2027-03-14 is the US spring-forward day; 12:00 noon lands on
			// EDT (16:00 UTC), so matching must resolve in the local zone.
			name:   "DST spring forward in New York",
			cron:   "0 12 * * *",
			tz:     "America/New_York",
			minute: time.Date(2027, time.March, 14, 16, 0, 0, 0, time.UTC),
			want:   true,
		},
		{name: "invalid cron", cron: "bad", minute: at(0), want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := cronMatchesMinute(test.cron, test.tz, test.minute)
			if test.cron == "bad" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
}

func TestOppositeReenableExpiry(t *testing.T) {
	base := time.Date(2026, time.November, 16, 0, 0, 0, 0, time.UTC) // Monday

	tests := []struct {
		name    string
		cron    string
		tz      string
		matched time.Time
		want    time.Time
		wantNil bool
		wantErr bool
	}{
		{
			// 06:00, 07:00, 08:00, 09:00 match; 10:00 is the last quiet hour of the off window.
			name:    "business morning cluster ends at last matching minute plus one hour",
			cron:    "0 1-3,6-9 * * 1-5",
			matched: time.Date(2026, time.November, 16, 6, 0, 0, 0, time.UTC),
			want:    time.Date(2026, time.November, 16, 10, 0, 0, 0, time.UTC),
		},
		{
			name:    "single daily match",
			cron:    "0 22 * * *",
			matched: time.Date(2026, time.November, 16, 22, 0, 0, 0, time.UTC),
			want:    time.Date(2026, time.November, 16, 23, 0, 0, 0, time.UTC),
		},
		{
			name:    "two-hourly cadence flips back after one hour",
			cron:    "0 */2 * * *",
			matched: time.Date(2026, time.November, 16, 4, 0, 0, 0, time.UTC),
			want:    time.Date(2026, time.November, 16, 5, 0, 0, 0, time.UTC),
		},
		{
			// Monday 00:00 matches, the next match is the following Monday, so
			// the channel is back one hour after the matched minute.
			name:    "weekly cron: back one hour after the matched minute",
			cron:    "0 0 * * 1",
			matched: base,
			want:    time.Date(2026, time.November, 16, 1, 0, 0, 0, time.UTC),
		},
		{
			// Matches Monday 00:00; hourly matches run until Friday 23:00,
			// whose next match is the following Monday 00:00 — a 2940-minute
			// (49-hour) gap. The off window ends at Friday 23:00 + 1h, i.e.
			// the start of the weekend.
			name:    "weekly weekday cron: off window spans the weekend",
			cron:    "0 * * * 1-5",
			matched: base,
			want:    time.Date(2026, time.November, 21, 0, 0, 0, 0, time.UTC),
		},
		{
			// Every hour of January and February: the run of consecutive
			// matches lasts ~59 days. Disabled Jan 15, back one hour after
			// the February run ends: Mar 1 00:00.
			name:    "multi-month cron run resolves at the end of the run",
			cron:    "0 * * 1-2 *",
			matched: time.Date(2026, time.January, 15, 0, 0, 0, 0, time.UTC),
			want:    time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			// Every hour of January through July: a ~199-day run, longer
			// than the pinned 5-day and ~59-day runs and shorter than the
			// 366-day bound. Disabled Jan 15, back one hour after the July
			// run ends: Aug 1 00:00.
			name:    "mid-year cron run resolves at the end of the run",
			cron:    "0 * * 1-7 *",
			matched: time.Date(2026, time.January, 15, 0, 0, 0, 0, time.UTC),
			want:    time.Date(2026, time.August, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			// supercronic's non-strict Parse accepts 7-field expressions:
			// every hour of 2026. The year list exhausts at the end of the
			// run, expr.Next returns the zero time, and the run must end
			// there: back one hour after the last 2026 match, Jan 1 2027.
			name:    "year-scoped run ends when the year list exhausts",
			cron:    "0 * * * * 2026",
			matched: time.Date(2026, time.January, 15, 0, 0, 0, 0, time.UTC),
			want:    time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC),
		},
		{name: "every-minute cron has no off window", cron: "* * * * *", matched: base, wantNil: true},
		{
			// Same business cluster evaluated in Tokyo: matched at 06:00 JST
			// (21:00 UTC the prior day), off window ends 09:00 JST, back on at
			// 10:00 JST = 01:00 UTC. Verifies the location load and the
			// absolute +1h stored as an instant.
			name:    "timezone: business cluster in Tokyo",
			cron:    "0 1-3,6-9 * * 1-5",
			tz:      "Asia/Tokyo",
			matched: time.Date(2026, time.November, 15, 21, 0, 0, 0, time.UTC),
			want:    time.Date(2026, time.November, 16, 1, 0, 0, 0, time.UTC),
		},
		{
			// 2027-03-14 is the US spring-forward day. Matched at 08:00 EDT
			// (12:00 UTC); the scan runs to 14:00 EDT (18:00 UTC), whose next
			// occurrence is 06:00 EDT the next day (10:00 UTC) — a 16-hour
			// gap, so the channel is back one absolute hour later at 19:00 UTC.
			name:    "DST spring forward in New York",
			cron:    "0 6-14 * * *",
			tz:      "America/New_York",
			matched: time.Date(2027, time.March, 14, 12, 0, 0, 0, time.UTC),
			want:    time.Date(2027, time.March, 14, 19, 0, 0, 0, time.UTC),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := oppositeReenableExpiry(test.cron, test.tz, test.matched)
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if test.wantNil {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.True(t, got.Equal(test.want), "got %v want %v", *got, test.want)
		})
	}
}

func TestRunScheduledDisableSweepOppositeReenable(t *testing.T) {
	now := time.Now().UTC()
	minute := now.Truncate(time.Minute)

	client, ctx, svc, ch := withScheduledDisablePolicy(t, "opposite", &objects.ChannelScheduledDisable{
		DisableCron:  fmt.Sprintf("%d %d * * *", minute.Minute(), minute.Hour()),
		ReenableMode: "opposite",
	})

	svc.runScheduledDisableSweep(context.Background())

	updated, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	require.Equal(t, channel.StatusDisabled, updated.Status)
	require.NotNil(t, updated.AutoDisabledAt)
	// The matching minute is a single-match cluster, so the channel comes back
	// one hour later.
	require.NotNil(t, updated.AutoDisableExpiresAt)
	require.True(t, updated.AutoDisableExpiresAt.Equal(minute.Add(time.Hour)),
		"got %v want %v", updated.AutoDisableExpiresAt, minute.Add(time.Hour))
	require.Equal(t, scheduledDisableReason, lo.FromPtr(updated.ErrorMessage))

	// After the stored expiry, the sweep re-enables the channel.
	_, err = client.Channel.UpdateOneID(ch.ID).
		SetAutoDisableExpiresAt(now.Add(-time.Minute)).
		Save(ctx)
	require.NoError(t, err)

	svc.runScheduledDisableSweep(context.Background())

	recovered, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	// The disable cron may fire again within the minute; when it does the
	// re-enabled channel is immediately disabled with a fresh expiry, which is
	// the correct steady state. Only assert that recovery happened if the
	// minute did not re-match.
	if recovered.Status == channel.StatusEnabled {
		require.Nil(t, recovered.AutoDisabledAt)
		require.Nil(t, recovered.AutoDisableExpiresAt)
	} else {
		require.Equal(t, channel.StatusDisabled, recovered.Status)
		require.NotNil(t, recovered.AutoDisableExpiresAt)
	}
}

// withScheduledDisablePolicy returns a client, ctx, and service with one enabled
// channel carrying the given schedule.
func withScheduledDisablePolicy(t *testing.T, name string, sd *objects.ChannelScheduledDisable) (*ent.Client, context.Context, *ChannelService, *ent.Channel) {
	t.Helper()

	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	svc := newTestChannelService(client)
	ch := createTestChannelWithAPIKeys(t, client, ctx, name, []string{"test-key"})

	_, err := client.Channel.UpdateOneID(ch.ID).
		SetPolicies(objects.ChannelPolicies{ScheduledDisable: sd}).
		Save(ctx)
	require.NoError(t, err)

	return client, ctx, svc, ch
}

func TestRunScheduledDisableSweep(t *testing.T) {
	t.Run("non-matching cron leaves channel enabled", func(t *testing.T) {
		client, ctx, svc, ch := withScheduledDisablePolicy(t, "no-match", &objects.ChannelScheduledDisable{
			DisableCron:  "0 0 1 1 *",
			ReenableMode: "cron",
			ReenableCron: "0 0 2 1 *",
		})

		svc.runScheduledDisableSweep(context.Background())

		updated, err := client.Channel.Get(ctx, ch.ID)
		require.NoError(t, err)
		require.Equal(t, channel.StatusEnabled, updated.Status)
		require.Nil(t, updated.AutoDisabledAt)
		require.Nil(t, updated.AutoDisableExpiresAt)
	})

	t.Run("matching cron disables until reenable cron", func(t *testing.T) {
		// The sweep evaluates the cron in UTC (empty timezone), so the matching
		// minute must be computed in UTC, not the host's local zone.
		now := time.Now().UTC()
		minute := now.Truncate(time.Minute)

		client, ctx, svc, ch := withScheduledDisablePolicy(t, "match", &objects.ChannelScheduledDisable{
			DisableCron:  fmt.Sprintf("%d %d * * *", minute.Minute(), minute.Hour()),
			ReenableMode: "cron",
			ReenableCron: "0 0 2 1 *",
		})

		svc.runScheduledDisableSweep(context.Background())

		updated, err := client.Channel.Get(ctx, ch.ID)
		require.NoError(t, err)
		require.Equal(t, channel.StatusDisabled, updated.Status)
		require.NotNil(t, updated.AutoDisabledAt)
		require.NotNil(t, updated.AutoDisableExpiresAt)
		require.Equal(t, scheduledDisableReason, lo.FromPtr(updated.ErrorMessage))

		// Expected expiry: next Jan 2 00:00 UTC after now, computed with the same library.
		wantExpiry, err := nextScheduledCronOccurrence("0 0 2 1 *", "", now)
		require.NoError(t, err)
		require.True(t, updated.AutoDisableExpiresAt.Equal(wantExpiry),
			"got %v want %v", updated.AutoDisableExpiresAt, wantExpiry)

		// Idempotent: the channel is no longer enabled, so a second sweep is a no-op.
		before, err := client.Channel.Get(ctx, ch.ID)
		require.NoError(t, err)
		svc.runScheduledDisableSweep(context.Background())
		after, err := client.Channel.Get(ctx, ch.ID)
		require.NoError(t, err)
		require.Equal(t, before.UpdatedAt, after.UpdatedAt)
	})
}

func TestRunScheduledDisableSweepReenable(t *testing.T) {
	now := time.Now()
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	svc := newTestChannelService(client)
	ch := createTestChannelWithAPIKeys(t, client, ctx, "reenable", []string{"test-key"})

	disabledAt := now.Add(-time.Hour)
	expiresAt := now.Add(-time.Minute)
	_, err := client.Channel.UpdateOneID(ch.ID).
		SetPolicies(objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{
			DisableCron:  "0 0 1 1 *",
			ReenableMode: "cron",
			ReenableCron: "0 0 1 1 *",
		}}).
		SetStatus(channel.StatusDisabled).
		SetErrorMessage(scheduledDisableReason).
		SetAutoDisabledAt(disabledAt).
		SetAutoDisableExpiresAt(expiresAt).
		Save(ctx)
	require.NoError(t, err)

	svc.runScheduledDisableSweep(context.Background())

	updated, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	require.Equal(t, channel.StatusEnabled, updated.Status)
	require.Nil(t, updated.AutoDisabledAt)
	require.Nil(t, updated.AutoDisableExpiresAt)
	require.Empty(t, updated.ErrorMessage)
}

func TestRunScheduledDisableSweepOperatorDisableImmune(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	client, ctx, svc, ch := withScheduledDisablePolicy(t, "operator-disabled", &objects.ChannelScheduledDisable{
		DisableCron:  fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour()),
		ReenableMode: "cron",
		ReenableCron: "0 0 1 1 *",
	})

	// Operator disable: status flipped without the auto-disable markers.
	_, err := client.Channel.UpdateOneID(ch.ID).
		SetStatus(channel.StatusDisabled).
		Save(ctx)
	require.NoError(t, err)

	svc.runScheduledDisableSweep(context.Background())

	updated, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	require.Equal(t, channel.StatusDisabled, updated.Status)
	require.Nil(t, updated.AutoDisabledAt)
	require.Nil(t, updated.AutoDisableExpiresAt)
}

func TestRunScheduledDisableSweepNoReenableStaysDisabled(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	client, ctx, svc, ch := withScheduledDisablePolicy(t, "no-reenable", &objects.ChannelScheduledDisable{
		DisableCron: fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour()),
	})

	svc.runScheduledDisableSweep(context.Background())

	updated, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	require.Equal(t, channel.StatusDisabled, updated.Status)
	require.NotNil(t, updated.AutoDisabledAt)
	require.Nil(t, updated.AutoDisableExpiresAt)
	require.Equal(t, scheduledDisableReason, lo.FromPtr(updated.ErrorMessage))

	// Second sweep: still disabled, no expiry to trigger a recovery.
	before, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	svc.runScheduledDisableSweep(context.Background())
	after, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	require.Equal(t, channel.StatusDisabled, after.Status)
	require.Equal(t, before.UpdatedAt, after.UpdatedAt)
}

func TestRegisterScheduledTasksInclScheduledDisable(t *testing.T) {
	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	svc := newTestChannelService(client)

	exec := executors.NewPoolScheduleExecutor()
	sched := scheduler.New(exec)
	defer sched.Shutdown(context.Background())
	defer exec.Shutdown(context.Background())

	require.NoError(t, svc.RegisterScheduledTasks(context.Background(), sched))

	var found bool
	for _, task := range sched.List() {
		if task.Spec.Name == "channel-scheduled-disable" {
			found = true
			require.Equal(t, "* * * * *", task.Spec.CronExpr)
		}
	}
	require.True(t, found, "channel-scheduled-disable task not registered")

	// The two pre-existing tasks must remain registered.
	names := map[string]bool{}
	for _, task := range sched.List() {
		names[task.Spec.Name] = true
	}
	require.True(t, names["channel-model-sync"])
	require.True(t, names["channel-disabled-api-key-cleanup"])
}

func TestSweepScheduledDisableStaleScheduleDoesNotFire(t *testing.T) {
	// The sweep fires a guarded UPDATE for the channel row it read. Any admin
	// edit landing between the read and the write advances Revision, so the
	// UPDATE must affect 0 rows and the channel must not be disabled.
	now := time.Now().UTC().Truncate(time.Minute)
	client, ctx, svc, ch := withScheduledDisablePolicy(t, "stale-disable", &objects.ChannelScheduledDisable{
		DisableCron:  fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour()),
		ReenableMode: "cron",
		ReenableCron: "0 0 1 1 *",
	})

	// The sweep's read is done (snapshot); an admin edit now lands before the
	// guarded write.
	snapshot, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	_, err = client.Channel.UpdateOneID(ch.ID).
		SetRemark("edited after sweep read").
		Save(ctx)
	require.NoError(t, err)

	disabled, err := svc.sweepScheduledDisable(ctx, snapshot, snapshot.Policies.ScheduledDisable, now)
	require.NoError(t, err)
	require.False(t, disabled, "a stale schedule must not disable the channel")

	updated, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	require.Equal(t, channel.StatusEnabled, updated.Status)
	require.Nil(t, updated.AutoDisabledAt)
	require.Nil(t, updated.AutoDisableExpiresAt)
	require.Empty(t, updated.ErrorMessage)
	require.Equal(t, "edited after sweep read", lo.FromPtr(updated.Remark))
}

func TestSweepScheduledReenableStaleRowNotOverwritten(t *testing.T) {
	// Same compare-and-set on the recovery half: an edit after the sweep's
	// read must survive the re-enable UPDATE.
	now := time.Now()
	client, ctx, svc, ch := withScheduledDisablePolicy(t, "stale-reenable", &objects.ChannelScheduledDisable{
		DisableCron:  "0 0 1 1 *",
		ReenableMode: "cron",
		ReenableCron: "0 0 2 1 *",
	})

	_, err := client.Channel.UpdateOneID(ch.ID).
		SetStatus(channel.StatusDisabled).
		SetErrorMessage(scheduledDisableReason).
		SetAutoDisabledAt(now.Add(-time.Hour)).
		SetAutoDisableExpiresAt(now.Add(-time.Minute)).
		Save(ctx)
	require.NoError(t, err)

	// The sweep's read is done (snapshot); an admin edit now lands before the
	// guarded write.
	snapshot, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	_, err = client.Channel.UpdateOneID(ch.ID).
		SetRemark("edited after sweep read").
		Save(ctx)
	require.NoError(t, err)

	recovered, err := svc.sweepScheduledReenable(ctx, snapshot, now)
	require.NoError(t, err)
	require.False(t, recovered, "a stale re-enable must not overwrite a concurrent edit")

	updated, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	require.Equal(t, channel.StatusDisabled, updated.Status)
	require.NotNil(t, updated.AutoDisabledAt)
	require.NotNil(t, updated.AutoDisableExpiresAt)
	require.Equal(t, scheduledDisableReason, lo.FromPtr(updated.ErrorMessage))
	require.Equal(t, "edited after sweep read", lo.FromPtr(updated.Remark))
}

// withScheduledDisabledChannel stores a channel already disabled by its
// schedule, with the sweep's markers and a future re-enable expiry.
func withScheduledDisabledChannel(t *testing.T, name string, sd *objects.ChannelScheduledDisable, expiresAt time.Time) (*ent.Client, context.Context, *ChannelService, *ent.Channel) {
	t.Helper()

	client := enttest.NewEntClient(t, "sqlite3", "file:ent?mode=memory&_fk=0")
	ctx := authz.WithTestBypass(ent.NewContext(context.Background(), client))
	svc := newTestChannelService(client)
	ch := createTestChannelWithAPIKeys(t, client, ctx, name, []string{"test-key"})

	_, err := client.Channel.UpdateOneID(ch.ID).
		SetPolicies(objects.ChannelPolicies{ScheduledDisable: sd}).
		SetStatus(channel.StatusDisabled).
		SetErrorMessage(scheduledDisableReason).
		SetAutoDisabledAt(time.Now().Add(-time.Hour)).
		SetAutoDisableExpiresAt(expiresAt).
		Save(ctx)
	require.NoError(t, err)

	return client, ctx, svc, ch
}

func TestScheduledDisableNotOverwrittenByAPIKeyOperations(t *testing.T) {
	expiresAt := time.Now().Add(time.Hour)
	client, ctx, svc, ch := withScheduledDisabledChannel(t, "key-takeover", &objects.ChannelScheduledDisable{
		// A cron that cannot match the current minute, so the final sweep can
		// only recover the channel, never re-disable it mid-test.
		DisableCron:  "0 0 1 1 *",
		ReenableMode: "cron",
		ReenableCron: "0 1 1 1 *",
	}, expiresAt)

	// (a) Disabling the last key must not take the scheduled disable over:
	// the scheduled reason and the stored re-enable expiry survive.
	require.NoError(t, svc.DisableAPIKey(ctx, ch.ID, "test-key", 401, "key revoked"))

	updated, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	require.Equal(t, channel.StatusDisabled, updated.Status)
	require.Equal(t, scheduledDisableReason, lo.FromPtr(updated.ErrorMessage),
		"the scheduled disable reason must not be overwritten by the key path")
	require.NotNil(t, updated.AutoDisabledAt)
	require.NotNil(t, updated.AutoDisableExpiresAt)
	require.True(t, updated.AutoDisableExpiresAt.Equal(expiresAt),
		"the stored re-enable expiry must survive: got %v want %v", updated.AutoDisableExpiresAt, expiresAt)

	// (b) Re-enabling the key must not resurrect the channel early; it stays
	// disabled until the stored expiry, which the sweep then clears.
	require.NoError(t, svc.EnableAPIKey(ctx, ch.ID, "test-key"))

	recovered, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	require.Equal(t, channel.StatusDisabled, recovered.Status,
		"key recovery must not re-enable a scheduled-disabled channel")
	require.Equal(t, scheduledDisableReason, lo.FromPtr(recovered.ErrorMessage))
	require.True(t, recovered.AutoDisableExpiresAt.Equal(expiresAt))

	// Once the stored expiry passes, the sweep re-enables the channel as planned.
	_, err = client.Channel.UpdateOneID(ch.ID).
		SetAutoDisableExpiresAt(time.Now().Add(-time.Minute)).
		Save(ctx)
	require.NoError(t, err)

	svc.runScheduledDisableSweep(context.Background())

	final, err := client.Channel.Get(ctx, ch.ID)
	require.NoError(t, err)
	require.Equal(t, channel.StatusEnabled, final.Status)
	require.Nil(t, final.AutoDisabledAt)
	require.Nil(t, final.AutoDisableExpiresAt)
	require.Empty(t, final.ErrorMessage)
}

// TestScheduledDisableSurvivesQuotaReconcile pins the same ownership rule on
// the quota side: a scheduled-disabled channel whose last key exhausts through
// the quota reconciler keeps the scheduled reason and the stored re-enable
// expiry, and a later available observation does not resurrect the channel
// before the expiry.
func TestScheduledDisableSurvivesQuotaReconcile(t *testing.T) {
	env := setupQuotaKeyTestEnv(t)
	ch := env.createOpenCodeChannel(t, quotaTestKeyA, quotaTestKeyB)

	// The channel is disabled by its schedule; the markers are exactly what
	// the sweep would store.
	expiresAt := time.Now().Add(time.Hour)
	_, err := env.client.Channel.UpdateOneID(ch.ID).
		SetPolicies(objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{
			DisableCron:  "0 0 1 1 *",
			ReenableMode: "cron",
			ReenableCron: "0 0 2 1 *",
		}}).
		SetStatus(channel.StatusDisabled).
		SetErrorMessage(scheduledDisableReason).
		SetAutoDisabledAt(time.Now().Add(-time.Hour)).
		SetAutoDisableExpiresAt(expiresAt).
		Save(env.ctx)
	require.NoError(t, err)

	// A scheduled-disabled channel is not pollable, so the scheduled pass
	// skips it; the reset-refresh path reaches it and must reconcile.
	check := func(t *testing.T) {
		t.Helper()
		current := env.reload(t, ch.ID)
		env.quota.mu.Lock()
		defer env.quota.mu.Unlock()
		env.quota.checkChannelQuota(env.ctx, quotaCheckGroup{
			channels:   []*ent.Channel{current},
			accountKey: quotaAccountKey("opencode_go", current),
		}, time.Now())
	}

	// The last key exhausts mid-window.
	env.server.usage(quotaTestKeyA, 100, 10, 10)
	env.server.usage(quotaTestKeyB, 100, 10, 10)
	check(t)

	kept := env.reload(t, ch.ID)
	require.Equal(t, channel.StatusDisabled, kept.Status)
	require.Equal(t, scheduledDisableReason, lo.FromPtr(kept.ErrorMessage),
		"the scheduled disable reason must not be overwritten by the quota takeover")
	require.NotNil(t, kept.AutoDisabledAt)
	require.NotNil(t, kept.AutoDisableExpiresAt)
	require.True(t, kept.AutoDisableExpiresAt.Equal(expiresAt),
		"the stored re-enable expiry must survive the mid-window exhaustion")
	require.ElementsMatch(t, []string{quotaTestKeyA, quotaTestKeyB}, quotaOwnedKeys(kept))

	// A later available observation parks no key, but must not resurrect the
	// channel: its recovery is owned by the stored expiry.
	env.server.usage(quotaTestKeyA, 5, 5, 5)
	env.server.usage(quotaTestKeyB, 5, 5, 5)
	check(t)

	recovered := env.reload(t, ch.ID)
	require.Equal(t, channel.StatusDisabled, recovered.Status,
		"key recovery must not re-enable a scheduled-disabled channel")
	require.Equal(t, scheduledDisableReason, lo.FromPtr(recovered.ErrorMessage))
	require.NotNil(t, recovered.AutoDisableExpiresAt)
	require.True(t, recovered.AutoDisableExpiresAt.Equal(expiresAt))
	require.Empty(t, quotaOwnedKeys(recovered))
}

func TestRunScheduledDisableSweepReenableAddedAfterDisable(t *testing.T) {
	tz, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	disabledAt := time.Date(2026, 12, 3, 9, 0, 0, 0, tz)

	schedule := func(reenable bool) *objects.ChannelScheduledDisable {
		sd := &objects.ChannelScheduledDisable{
			DisableCron:     "0 9 * * *",
			DisableTimezone: "Asia/Shanghai",
		}
		if reenable {
			sd.ReenableMode = "cron"
			sd.ReenableCron = "0 18 * * *"
			sd.ReenableTimezone = "Asia/Shanghai"
		}
		return sd
	}

	t.Run("recovers at the newly added re-enable time", func(t *testing.T) {
		client, ctx, svc, ch := withScheduledDisablePolicy(t, "late-reenable", schedule(false))

		changed, err := svc.sweepChannelScheduledDisable(ctx, ch.ID, disabledAt)
		require.NoError(t, err)
		require.True(t, changed)
		row, err := client.Channel.Get(ctx, ch.ID)
		require.NoError(t, err)
		require.Equal(t, channel.StatusDisabled, row.Status)
		require.Nil(t, row.AutoDisableExpiresAt)

		_, err = client.Channel.UpdateOneID(ch.ID).SetPolicies(objects.ChannelPolicies{ScheduledDisable: schedule(true)}).Save(ctx)
		require.NoError(t, err)

		changed, err = svc.sweepChannelScheduledDisable(ctx, ch.ID, disabledAt.Add(8*time.Hour+59*time.Minute))
		require.NoError(t, err)
		require.False(t, changed)
		row, err = client.Channel.Get(ctx, ch.ID)
		require.NoError(t, err)
		require.Equal(t, channel.StatusDisabled, row.Status)

		changed, err = svc.sweepChannelScheduledDisable(ctx, ch.ID, disabledAt.Add(9*time.Hour))
		require.NoError(t, err)
		require.True(t, changed)
		row, err = client.Channel.Get(ctx, ch.ID)
		require.NoError(t, err)
		require.Equal(t, channel.StatusEnabled, row.Status)
		require.Nil(t, row.AutoDisabledAt)
		require.Nil(t, row.AutoDisableExpiresAt)
		require.Empty(t, row.ErrorMessage)
	})

	t.Run("recovers immediately when the added time already passed", func(t *testing.T) {
		client, ctx, svc, ch := withScheduledDisablePolicy(t, "late-reenable-past", schedule(false))

		_, err := svc.sweepChannelScheduledDisable(ctx, ch.ID, disabledAt)
		require.NoError(t, err)
		_, err = client.Channel.UpdateOneID(ch.ID).SetPolicies(objects.ChannelPolicies{ScheduledDisable: schedule(true)}).Save(ctx)
		require.NoError(t, err)

		changed, err := svc.sweepChannelScheduledDisable(ctx, ch.ID, disabledAt.Add(10*time.Hour))
		require.NoError(t, err)
		require.True(t, changed)
		row, err := client.Channel.Get(ctx, ch.ID)
		require.NoError(t, err)
		require.Equal(t, channel.StatusEnabled, row.Status)
	})

	t.Run("permanent key auto-disable is not touched", func(t *testing.T) {
		client, ctx, svc, ch := withScheduledDisablePolicy(t, "late-reenable-error", schedule(true))

		_, err := client.Channel.UpdateOneID(ch.ID).
			SetStatus(channel.StatusDisabled).
			SetErrorMessage(allKeysDisabledErrorPrefix + " (last error: 401)").
			SetAutoDisabledAt(disabledAt).
			ClearAutoDisableExpiresAt().
			Save(ctx)
		require.NoError(t, err)

		changed, err := svc.sweepChannelScheduledDisable(ctx, ch.ID, disabledAt.Add(9*time.Hour))
		require.NoError(t, err)
		require.False(t, changed)
		row, err := client.Channel.Get(ctx, ch.ID)
		require.NoError(t, err)
		require.Equal(t, channel.StatusDisabled, row.Status)
	})
}

// scheduledRevisionFixture fixes business time only; it never replaces the clock
// or advances UpdatedAt to make a snapshot stale.
func scheduledRevisionFixture(t *testing.T, client *ent.Client, ctx context.Context, reenable bool) (*ent.Channel, time.Time) {
	t.Helper()
	now := time.Date(2026, time.November, 16, 6, 0, 0, 0, time.UTC)
	ch := createTestChannelWithAPIKeys(t, client, ctx, "revision-scheduled", []string{"synthetic-key"})
	u := client.Channel.UpdateOneID(ch.ID).
		SetRemark("A").
		SetUpdatedAt(now.Add(-2 * time.Hour)).
		SetPolicies(objects.ChannelPolicies{ScheduledDisable: &objects.ChannelScheduledDisable{
			DisableCron: "0 6 * * *", ReenableMode: "cron", ReenableCron: "0 7 * * *",
		}})
	if reenable {
		u.SetStatus(channel.StatusDisabled).SetErrorMessage(scheduledDisableReason).
			SetAutoDisabledAt(now.Add(-time.Hour)).SetAutoDisableExpiresAt(now.Add(-time.Minute))
	}
	stored, err := u.Save(ctx)
	require.NoError(t, err)
	return stored, now
}

// observeScheduledPublication counts the synchronous row reads at both publish
// boundaries. A rejected bulk UPDATE does no reads; a publication must read the
// row before it can notify. This proves zero notification attempts without sleeps.
func observeScheduledPublication(client *ent.Client) *atomic.Int32 {
	reads := &atomic.Int32{}
	client.Channel.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			reads.Add(1)
			return next.Query(ctx, query)
		})
	}))
	return reads
}

func scheduledWebhook(t *testing.T, client *ent.Client, services ...*ChannelService) <-chan string {
	t.Helper()
	notifications := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read scheduled webhook: %v", err)
		}
		notifications <- string(body)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	system := newTestSystemServiceWithWebhookConfig(t, client, WebhookNotifierConfig{
		Targets: []WebhookTarget{{Name: "scheduled", Enabled: true, URL: server.URL, TimeoutMs: 1000,
			Body: `{"event":"{{.Event}}","trigger":"{{.Trigger.Type}}"}`}},
		Subscriptions: []WebhookSubscription{{Event: EventChannelAutoDisabled, TargetNames: []string{"scheduled"}}},
	})
	for _, svc := range services {
		svc.SystemService = system
		svc.WebhookNotifier = NewWebhookNotifier(system, httpclient.NewHttpClient())
	}
	return notifications
}

func requireScheduledWebhook(t *testing.T, notifications <-chan string) {
	t.Helper()
	select {
	case body := <-notifications:
		require.JSONEq(t, `{"event":"channel.auto_disabled","trigger":"scheduled"}`, body)
	case <-time.After(3 * time.Second):
		t.Fatal("scheduled disable did not publish its webhook")
	}
}

func TestScheduledRevisionStaleAndRecovery(t *testing.T) {
	for _, reenable := range []bool{false, true} {
		for _, edit := range []string{"equal_updated_at", "backwards_updated_at", "remark_ABA"} {
			t.Run(fmt.Sprintf("reenable=%t/%s", reenable, edit), func(t *testing.T) {
				first, second, _, ctx := channelRevisionClients(t)
				snapshot, now := scheduledRevisionFixture(t, first, ctx, reenable)
				svc := newTestChannelService(first)
				notifications := scheduledWebhook(t, first, svc)
				bus := events.NewBus()
				t.Cleanup(func() { require.NoError(t, bus.Close(context.Background())) })
				svc.EventBus = bus
				received := subscribeEvent(t, bus, events.TypeChannelAutoEnabled)

				editedAt := snapshot.UpdatedAt
				if edit == "backwards_updated_at" {
					editedAt = editedAt.Add(-time.Hour)
				}
				edited, err := second.Channel.UpdateOneID(snapshot.ID).SetRemark("B").SetUpdatedAt(editedAt).Save(ctx)
				require.NoError(t, err)
				wantRevision := snapshot.Revision + 1
				wantRemark := "B"
				if edit == "remark_ABA" {
					edited, err = second.Channel.UpdateOneID(snapshot.ID).SetRemark("A").SetUpdatedAt(snapshot.UpdatedAt).Save(ctx)
					require.NoError(t, err)
					wantRevision++
					wantRemark = "A"
				}
				require.True(t, edited.UpdatedAt.Equal(editedAt))
				require.Equal(t, wantRevision, edited.Revision)

				reads := observeScheduledPublication(first)
				var changed bool
				if reenable {
					changed, err = svc.sweepScheduledReenable(ctx, snapshot, now)
				} else {
					changed, err = svc.sweepScheduledDisable(ctx, snapshot, snapshot.Policies.ScheduledDisable, now)
				}
				require.NoError(t, err)
				require.False(t, changed)
				require.Zero(t, reads.Load(), "stale write must not enter either notification boundary")
				require.Zero(t, bus.Stats().Published)
				require.Empty(t, notifications)
				require.Empty(t, received)
				stored := second.Channel.GetX(ctx, snapshot.ID)
				require.Equal(t, edited.Revision, stored.Revision)
				require.True(t, stored.UpdatedAt.Equal(editedAt))
				require.Equal(t, wantRemark, *stored.Remark)
				require.Equal(t, snapshot.Status, stored.Status)
				require.Equal(t, snapshot.AutoDisabledAt, stored.AutoDisabledAt)
				require.Equal(t, snapshot.AutoDisableExpiresAt, stored.AutoDisableExpiresAt)
				require.Equal(t, snapshot.ErrorMessage, stored.ErrorMessage)

				// A genuine re-read, not a copied/incremented version, restores progress.
				fresh := first.Channel.GetX(ctx, snapshot.ID)
				if reenable {
					changed, err = svc.sweepScheduledReenable(ctx, fresh, now)
				} else {
					changed, err = svc.sweepScheduledDisable(ctx, fresh, fresh.Policies.ScheduledDisable, now)
				}
				require.NoError(t, err)
				require.True(t, changed)
				if reenable {
					require.Equal(t, int64(1), bus.Stats().Published)
					require.Equal(t, fresh.ID, requireEvent(t, received).Subject.Channel.ID)
				} else {
					requireScheduledWebhook(t, notifications)
				}
				stored = second.Channel.GetX(ctx, snapshot.ID)
				require.Equal(t, wantRevision+1, stored.Revision)
				require.Equal(t, wantRemark, *stored.Remark)
				if reenable {
					require.Equal(t, channel.StatusEnabled, stored.Status)
					require.Nil(t, stored.AutoDisabledAt)
					require.Nil(t, stored.AutoDisableExpiresAt)
					require.Nil(t, stored.ErrorMessage)
				} else {
					require.Equal(t, channel.StatusDisabled, stored.Status)
					require.Equal(t, scheduledDisableReason, *stored.ErrorMessage)
					require.True(t, stored.AutoDisabledAt.Equal(now))
					require.True(t, stored.AutoDisableExpiresAt.Equal(now.Add(time.Hour)))
				}
			})
		}
	}
}

func TestScheduledRevisionTwoClientsCompete(t *testing.T) {
	for _, reenable := range []bool{false, true} {
		t.Run(fmt.Sprintf("reenable=%t", reenable), func(t *testing.T) {
			first, second, _, firstCtx := channelRevisionClients(t)
			secondCtx := authz.WithTestBypass(ent.NewContext(t.Context(), second))
			snapshot, now := scheduledRevisionFixture(t, first, firstCtx, reenable)
			otherSnapshot := second.Channel.GetX(secondCtx, snapshot.ID)
			require.Equal(t, snapshot.Revision, otherSnapshot.Revision)
			services := []*ChannelService{newTestChannelService(first), newTestChannelService(second)}
			notifications := scheduledWebhook(t, first, services...)
			bus := events.NewBus()
			t.Cleanup(func() { require.NoError(t, bus.Close(context.Background())) })
			received := subscribeEvent(t, bus, events.TypeChannelAutoEnabled)
			for _, svc := range services {
				svc.EventBus = bus
			}
			firstReads := observeScheduledPublication(first)
			secondReads := observeScheduledPublication(second)

			// Both callers hold the same old version before either SQL UPDATE.
			ready := make(chan struct{}, 2)
			start := make(chan struct{})
			for _, client := range []*ent.Client{first, second} {
				client.Channel.Use(func(next ent.Mutator) ent.Mutator {
					return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
						ready <- struct{}{}
						<-start
						return next.Mutate(ctx, mutation)
					})
				})
			}
			type result struct {
				changed bool
				err     error
			}
			results := make(chan result, 2)
			for i, old := range []*ent.Channel{snapshot, otherSnapshot} {
				go func() {
					defer func() {
						if p := recover(); p != nil {
							t.Errorf("scheduled competitor panicked: %v", p)
							results <- result{err: fmt.Errorf("scheduled competitor panic: %v", p)}
						}
					}()
					ctx := firstCtx
					if i == 1 {
						ctx = secondCtx
					}
					var changed bool
					var err error
					if reenable {
						changed, err = services[i].sweepScheduledReenable(ctx, old, now)
					} else {
						changed, err = services[i].sweepScheduledDisable(ctx, old, old.Policies.ScheduledDisable, now)
					}
					results <- result{changed: changed, err: err}
				}()
			}
			<-ready
			<-ready
			close(start)
			wins := 0
			for range 2 {
				r := <-results
				require.NoError(t, r.err)
				if r.changed {
					wins++
				}
			}
			require.Equal(t, 1, wins)
			require.Equal(t, int32(1), firstReads.Load()+secondReads.Load(), "loser must not enter a notification boundary")
			if reenable {
				require.Equal(t, int64(1), bus.Stats().Published)
				require.Equal(t, snapshot.ID, requireEvent(t, received).Subject.Channel.ID)
				require.Empty(t, received)
			} else {
				requireScheduledWebhook(t, notifications)
				require.Empty(t, notifications)
			}
			stored := first.Channel.GetX(firstCtx, snapshot.ID)
			require.Equal(t, snapshot.Revision+1, stored.Revision)
			if reenable {
				require.Equal(t, channel.StatusEnabled, stored.Status)
			} else {
				require.Equal(t, channel.StatusDisabled, stored.Status)
			}
		})
	}
}

// scheduledWithoutExpiryFixture uses the real Ent clock: only the business sweep
// instant is selected. Adding the rule is an ordinary mutation after the disable.
func scheduledWithoutExpiryFixture(t *testing.T, client *ent.Client, ctx context.Context) (*ent.Channel, time.Time) {
	t.Helper()
	now := time.Now().UTC()
	disabledAt := now.Truncate(time.Minute).Add(-2 * time.Hour)
	sd := &objects.ChannelScheduledDisable{DisableCron: fmt.Sprintf("%d %d * * *", disabledAt.Minute(), disabledAt.Hour())}
	ch := createTestChannelWithAPIKeys(t, client, ctx, "revision-without-expiry", []string{"synthetic-key"})
	_, err := client.Channel.UpdateOneID(ch.ID).SetPolicies(objects.ChannelPolicies{ScheduledDisable: sd}).Save(ctx)
	require.NoError(t, err)
	svc := newTestChannelService(client)
	changed, err := svc.sweepChannelScheduledDisable(ctx, ch.ID, disabledAt)
	require.NoError(t, err)
	require.True(t, changed)
	disabled := client.Channel.GetX(ctx, ch.ID)
	require.Equal(t, channel.StatusDisabled, disabled.Status)
	require.Nil(t, disabled.AutoDisableExpiresAt)
	sd.ReenableMode = reenableModeCron
	sd.ReenableCron = "* * * * *"
	added, err := client.Channel.UpdateOneID(ch.ID).SetPolicies(objects.ChannelPolicies{ScheduledDisable: sd}).Save(ctx)
	require.NoError(t, err)
	require.Equal(t, disabled.Revision+1, added.Revision)
	due, err := scheduledReenableDue(added.Policies.ScheduledDisable, *added.AutoDisabledAt)
	require.NoError(t, err)
	require.NotNil(t, due)
	require.True(t, now.After(*due))
	return client.Channel.GetX(ctx, ch.ID), now
}

func TestScheduledRevisionWithoutExpiryStaleAndRecovery(t *testing.T) {
	first, second, raw, ctx := channelRevisionClients(t)
	snapshot, now := scheduledWithoutExpiryFixture(t, first, ctx)
	svc := newTestChannelService(first)
	notifications := scheduledWebhook(t, first, svc)
	bus := events.NewBus()
	t.Cleanup(func() { require.NoError(t, bus.Close(context.Background())) })
	svc.EventBus = bus
	received := subscribeEvent(t, bus, events.TypeChannelAutoEnabled)

	// A normal Ent edit owns its clock and must advance revision. Reproduce
	// equal database timestamps only AFTER that real mutation; never replace
	// TimeMixin's clock or manually advance the snapshot's version.
	edited, err := second.Channel.UpdateOneID(snapshot.ID).SetRemark("ordinary concurrent edit").Save(ctx)
	require.NoError(t, err)
	require.Equal(t, snapshot.Revision+1, edited.Revision)
	result, err := raw.ExecContext(ctx, "UPDATE channels SET updated_at = ? WHERE id = ?", snapshot.UpdatedAt, snapshot.ID)
	require.NoError(t, err)
	affected, err := result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), affected)
	equalTimestamp := second.Channel.GetX(ctx, snapshot.ID)
	require.True(t, equalTimestamp.UpdatedAt.Equal(snapshot.UpdatedAt))
	require.Equal(t, edited.Revision, equalTimestamp.Revision)

	var affectedWrites []int
	first.Channel.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			value, err := next.Mutate(ctx, mutation)
			if err == nil && mutation.Op() == ent.OpUpdate {
				affectedWrites = append(affectedWrites, value.(int))
			}
			return value, err
		})
	})
	reads := observeScheduledPublication(first)
	changed, err := svc.sweepScheduledReenableWithoutExpiry(ctx, snapshot)
	require.NoError(t, err)
	require.False(t, changed, "equal timestamp does not authorize an old revision")
	require.Equal(t, []int{0}, affectedWrites, "stale bulk UPDATE must affect exactly zero rows")
	require.Zero(t, reads.Load(), "stale write must not enter the notification boundary")
	require.Zero(t, bus.Stats().Published)
	require.Empty(t, received)
	require.Empty(t, notifications)
	stored := second.Channel.GetX(ctx, snapshot.ID)
	require.EqualExportedValues(t, equalTimestamp, stored)

	// The production dispatcher re-reads the version and must restore progress.
	changed, err = svc.sweepChannelScheduledDisable(ctx, snapshot.ID, now)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, []int{0, 1}, affectedWrites)
	require.Equal(t, int64(1), bus.Stats().Published)
	require.Equal(t, snapshot.ID, requireEvent(t, received).Subject.Channel.ID)
	require.Empty(t, received)
	require.Empty(t, notifications)
	stored = second.Channel.GetX(ctx, snapshot.ID)
	require.Equal(t, edited.Revision+1, stored.Revision)
	require.Equal(t, "ordinary concurrent edit", *stored.Remark)
	require.Equal(t, channel.StatusEnabled, stored.Status)
	require.Nil(t, stored.AutoDisabledAt)
	require.Nil(t, stored.AutoDisableExpiresAt)
	require.Nil(t, stored.ErrorMessage)
	changed, err = svc.sweepChannelScheduledDisable(ctx, snapshot.ID, now)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, int64(1), bus.Stats().Published)
}

func TestScheduledRevisionWithoutExpiryTwoClientsCompete(t *testing.T) {
	first, second, raw, firstCtx := channelRevisionClients(t)
	secondCtx := authz.WithTestBypass(ent.NewContext(t.Context(), second))
	snapshot, now := scheduledWithoutExpiryFixture(t, first, firstCtx)
	otherSnapshot := second.Channel.GetX(secondCtx, snapshot.ID)
	require.Equal(t, snapshot.Revision, otherSnapshot.Revision)
	services := []*ChannelService{newTestChannelService(first), newTestChannelService(second)}
	bus := events.NewBus()
	t.Cleanup(func() { require.NoError(t, bus.Close(context.Background())) })
	received := subscribeEvent(t, bus, events.TypeChannelAutoEnabled)
	for _, svc := range services {
		svc.EventBus = bus
	}
	firstReads := observeScheduledPublication(first)
	secondReads := observeScheduledPublication(second)

	// Both independent clients reach the SQL mutation boundary with the same
	// snapshot. The barrier controls the test only; no process lock guards SQL.
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	affectedWrites := make(chan int, 4)
	for _, client := range []*ent.Client{first, second} {
		var entered atomic.Bool
		client.Channel.Use(func(next ent.Mutator) ent.Mutator {
			return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
				if mutation.Op() == ent.OpUpdate && entered.CompareAndSwap(false, true) {
					ready <- struct{}{}
					<-start
				}
				value, err := next.Mutate(ctx, mutation)
				if err == nil && mutation.Op() == ent.OpUpdate {
					affectedWrites <- value.(int)
				}
				return value, err
			})
		})
	}
	type result struct {
		changed bool
		err     error
	}
	results := make(chan result, 2)
	for i, old := range []*ent.Channel{snapshot, otherSnapshot} {
		go func() {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("scheduled no-expiry competitor panicked: %v", p)
					results <- result{err: fmt.Errorf("scheduled no-expiry competitor panic: %v", p)}
				}
			}()
			ctx := firstCtx
			if i == 1 {
				ctx = secondCtx
			}
			changed, err := services[i].sweepScheduledReenableWithoutExpiry(ctx, old)
			results <- result{changed: changed, err: err}
		}()
	}
	<-ready
	<-ready
	close(start)
	wins := 0
	for range 2 {
		r := <-results
		require.NoError(t, r.err)
		if r.changed {
			wins++
		}
	}
	require.Equal(t, 1, wins)
	require.ElementsMatch(t, []int{0, 1}, []int{<-affectedWrites, <-affectedWrites})
	require.Equal(t, int32(1), firstReads.Load()+secondReads.Load(), "only the winner enters publication")
	require.Equal(t, int64(1), bus.Stats().Published)
	require.Equal(t, snapshot.ID, requireEvent(t, received).Subject.Channel.ID)
	require.Empty(t, received)
	stored := first.Channel.GetX(firstCtx, snapshot.ID)
	require.Equal(t, snapshot.Revision+1, stored.Revision)
	require.Equal(t, channel.StatusEnabled, stored.Status)
	require.Nil(t, stored.AutoDisabledAt)
	require.Nil(t, stored.AutoDisableExpiresAt)
	require.Nil(t, stored.ErrorMessage)

	// Re-enter the same disabled state through a real Ent mutation (ABA),
	// then equalize only its timestamp. The original snapshot still must lose.
	restarted, err := second.Channel.UpdateOneID(snapshot.ID).
		SetStatus(channel.StatusDisabled).SetErrorMessage(scheduledDisableReason).
		SetAutoDisabledAt(*snapshot.AutoDisabledAt).ClearAutoDisableExpiresAt().Save(secondCtx)
	require.NoError(t, err)
	require.Equal(t, snapshot.Revision+2, restarted.Revision)
	_, err = raw.ExecContext(secondCtx, "UPDATE channels SET updated_at = ? WHERE id = ?", snapshot.UpdatedAt, snapshot.ID)
	require.NoError(t, err)
	restarted = second.Channel.GetX(secondCtx, snapshot.ID)
	require.True(t, restarted.UpdatedAt.Equal(snapshot.UpdatedAt))
	changed, err := services[0].sweepScheduledReenableWithoutExpiry(firstCtx, snapshot)
	require.NoError(t, err)
	require.False(t, changed)
	require.Zero(t, <-affectedWrites)
	require.Equal(t, int64(1), bus.Stats().Published)
	require.Empty(t, received)
	changed, err = services[1].sweepChannelScheduledDisable(secondCtx, snapshot.ID, now)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, 1, <-affectedWrites)
	require.Equal(t, int64(2), bus.Stats().Published)
	require.Equal(t, snapshot.ID, requireEvent(t, received).Subject.Channel.ID)
	require.Empty(t, received)
	stored = first.Channel.GetX(firstCtx, snapshot.ID)
	require.Equal(t, restarted.Revision+1, stored.Revision)
	require.Equal(t, channel.StatusEnabled, stored.Status)
	require.Nil(t, stored.AutoDisabledAt)
	require.Nil(t, stored.AutoDisableExpiresAt)
	require.Nil(t, stored.ErrorMessage)
}
