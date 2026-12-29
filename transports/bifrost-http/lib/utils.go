package lib

import (
	"context"
	"errors"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
)

// ReadDBRowWithRetries reads, from the config store rather than the live store, a row a write
// committed, for a reload, with the retries the reload's live-store refresh is given
// (livestore.RetryRead): with no opts it reads with RefreshRetry, retrying a read that fails with an
// error livestore.DefaultWriteRetryWait apart until ctx's deadline or, when it has none, for
// livestore.DefaultWriteRetryBudget, and reading a row it does not find again DBLookupMaxRetries
// times, DBLookupDelay apart: unlike the refresh it cannot know whether memory held the row, so it
// waits for any row it does not find. A row this version cannot read
// (configstore.ErrConfigUnreadable) is returned at once whatever opts say, since reading it again
// cannot change it. read reports a missing row as configstore.ErrNotFound. The write stands whatever
// this returns, so a failure, a row still missing included, is a *SavedNotAppliedError. A reload
// uses it for a row it reads before its refresh, to build the answer or run a gate, and a handler
// for the row it reads back to answer.
func ReadDBRowWithRetries[T any](ctx context.Context, read func(context.Context) (T, error), opts ...livestore.RefreshOption) (T, error) {
	if len(opts) == 0 {
		opts = RefreshRetry()
	}
	var row T
	var readErr error
	_, err := livestore.RetryRead(ctx, func(ctx context.Context) (bool, error) {
		row, readErr = read(ctx)
		if errors.Is(readErr, configstore.ErrConfigUnreadable) {
			return true, nil
		}
		if errors.Is(readErr, configstore.ErrNotFound) {
			return false, nil
		}
		return true, readErr
	}, opts...)
	if err == nil {
		err = readErr
	}
	if err != nil {
		return row, &SavedNotAppliedError{Err: err}
	}
	return row, nil
}
