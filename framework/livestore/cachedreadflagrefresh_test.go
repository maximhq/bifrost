package livestore

import (
	"context"
	"errors"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestRateLimitRefreshThatCannotReadKeepsThePreviousCachedReadFlag checks that a rate limit whose
// exclude_cached_read_tokens was saved but whose refresh cannot read the row keeps the record
// memory held, flag included, and that the next refresh that reads the row publishes the saved flag.
func TestRateLimitRefreshThatCannotReadKeepsThePreviousCachedReadFlag(t *testing.T) {
	ctx := context.Background()
	cs := governanceDB(t)
	tokens, window := int64(1000), "1h"
	require.NoError(t, cs.CreateRateLimit(ctx, &tables.TableRateLimit{ID: "rl-flag", TokenMaxLimit: &tokens, TokenResetDuration: &window}))
	db := cs.DB()
	s := loadedGovernance(t, db)
	before, ok := s.Collections.RateLimits.Get("rl-flag")
	require.True(t, ok)
	require.False(t, before.ExcludeCachedReadTokens)

	require.NoError(t, db.Model(&tables.TableRateLimit{}).Where("id = ?", "rl-flag").Update("exclude_cached_read_tokens", true).Error)
	const failReads = "test:fail_rate_limit_reads"
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(failReads, func(tx *gorm.DB) {
		if tx.Statement.Table == (tables.TableRateLimit{}).TableName() {
			_ = tx.AddError(errors.New("rate limit read failed"))
		}
	}))
	removed := false
	t.Cleanup(func() {
		if !removed {
			_ = db.Callback().Query().Remove(failReads)
		}
	})

	require.Error(t, s.Refresh(ctx, []Ref{{Kind: KindRateLimit, ID: "rl-flag"}}), "the refresh reports the failed read")
	kept, ok := s.Collections.RateLimits.Get("rl-flag")
	require.True(t, ok)
	require.Same(t, before, kept, "memory keeps the previous record")
	require.False(t, kept.ExcludeCachedReadTokens, "and the previous flag")

	require.NoError(t, db.Callback().Query().Remove(failReads))
	removed = true
	require.NoError(t, s.Refresh(ctx, []Ref{{Kind: KindRateLimit, ID: "rl-flag"}}))
	after, ok := s.Collections.RateLimits.Get("rl-flag")
	require.True(t, ok)
	require.True(t, after.ExcludeCachedReadTokens, "a refresh that reads the row publishes the saved flag")
}
