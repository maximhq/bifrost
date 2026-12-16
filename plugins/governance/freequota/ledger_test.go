package freequota

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func ledgerConfig(t *testing.T) Config {
	return Config{EnrollmentVerified: true, ExclusiveTraffic: true, OrganizationID: "org-test",
		AllowedKeyIDs: []string{"key-test"}, DatabasePath: filepath.Join(t.TempDir(), "quota.db"),
		StartAtUTC: time.Date(2026, 9, 28, 0, 0, 0, 0, time.UTC), LargeDailyTokens: 100, SmallDailyTokens: 1000,
		MaxOutputTokens: 10, SafetyTokens: 1, Models: map[string]Model{"gpt-5.6-luna": {Pool: "small", ChatInputCeiling: 100}}}
}

func TestLedgerAdmissionSettlementAndRestart(t *testing.T) {
	c := ledgerConfig(t)
	now := c.StartAtUTC.Add(-time.Hour)
	l, err := openLedger(c, func() time.Time { return now })
	require.NoError(t, err)
	now = c.StartAtUTC
	a, err := l.reserve(context.Background(), "large", 80)
	require.NoError(t, err)
	_, err = l.reserve(context.Background(), "large", 21)
	require.Error(t, err)
	require.NoError(t, a.Settle(20, 10))
	require.NoError(t, a.Settle(20, 10))
	_, err = l.reserve(context.Background(), "large", 70)
	require.NoError(t, err)
	require.NoError(t, l.Close())
	l, err = openLedger(c, func() time.Time { return now })
	require.NoError(t, err)
	defer l.Close()
	_, err = l.reserve(context.Background(), "large", 1)
	require.Error(t, err)
	_, err = l.reserve(context.Background(), "small", 1000)
	require.NoError(t, err)
}

func TestLedgerConcurrentConnectionsCannotOverspend(t *testing.T) {
	c := ledgerConfig(t)
	now := c.StartAtUTC.Add(-time.Hour)
	a, err := openLedger(c, func() time.Time { return now })
	require.NoError(t, err)
	defer a.Close()
	b, err := openLedger(c, func() time.Time { return now })
	require.NoError(t, err)
	defer b.Close()
	now = c.StartAtUTC
	var accepted atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l := a
			if i%2 == 0 {
				l = b
			}
			if _, err := l.reserve(context.Background(), "large", 10); err == nil {
				accepted.Add(1)
			}
		}(i)
	}
	wg.Wait()
	require.EqualValues(t, 10, accepted.Load())
}

func TestLedgerUncertainUsageSurvivesMidnight(t *testing.T) {
	c := ledgerConfig(t)
	now := c.StartAtUTC.Add(-time.Hour)
	l, err := openLedger(c, func() time.Time { return now })
	require.NoError(t, err)
	defer l.Close()
	now = c.StartAtUTC
	a, err := l.reserve(context.Background(), "large", 80)
	require.NoError(t, err)
	now = now.Add(24 * time.Hour)
	_, err = l.reserve(context.Background(), "large", 21)
	require.Error(t, err)
	require.NoError(t, a.Settle(20, 10))
	_, err = l.reserve(context.Background(), "large", 70)
	require.NoError(t, err)
	_, err = l.reserve(context.Background(), "large", 1)
	require.Error(t, err)
}

func TestLedgerMissingFileAndLateBootstrapFailClosed(t *testing.T) {
	c := ledgerConfig(t)
	now := c.StartAtUTC
	_, err := openLedger(c, func() time.Time { return now })
	require.Error(t, err)
	now = now.Add(-time.Hour)
	l, err := openLedger(c, func() time.Time { return now })
	require.NoError(t, err)
	defer l.Close()
	now = c.StartAtUTC
	require.NoError(t, os.Remove(c.DatabasePath))
	_, err = l.reserve(context.Background(), "large", 1)
	require.Error(t, err)
}

func TestLedgerUnexpectedUsageBlocksFutureAdmissions(t *testing.T) {
	c := ledgerConfig(t)
	now := c.StartAtUTC.Add(-time.Hour)
	l, err := openLedger(c, func() time.Time { return now })
	require.NoError(t, err)
	defer l.Close()
	now = c.StartAtUTC
	a, err := l.reserve(context.Background(), "large", 20)
	require.NoError(t, err)
	require.Error(t, a.Settle(20, 1))
	_, err = l.reserve(context.Background(), "small", 1)
	require.Error(t, err)
}

func TestLedgerSettlementPreservesDayAcrossClockRollback(t *testing.T) {
	c := ledgerConfig(t)
	now := c.StartAtUTC.Add(-time.Hour)
	l, err := openLedger(c, func() time.Time { return now })
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	now = c.StartAtUTC
	a, err := l.reserve(context.Background(), "large", 100)
	require.NoError(t, err)
	now = now.Add(24 * time.Hour)
	require.NoError(t, a.Settle(5, 5))

	// Settlement is the only operation that has observed the new UTC day.
	now = c.StartAtUTC
	_, err = l.reserve(context.Background(), "large", 90)
	require.Error(t, err, "clock rollback must not reopen yesterday's allowance")
	require.NoError(t, l.Close())
	l, err = openLedger(c, func() time.Time { return now })
	require.NoError(t, err)
	_, err = l.reserve(context.Background(), "large", 90)
	require.Error(t, err, "the observed UTC day must survive restart")

	// Correcting the clock restores only the unspent allowance, not a new pool.
	now = now.Add(24 * time.Hour)
	_, err = l.reserve(context.Background(), "large", 90)
	require.NoError(t, err)
	_, err = l.reserve(context.Background(), "large", 1)
	require.Error(t, err)
}
