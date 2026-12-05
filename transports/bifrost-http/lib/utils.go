package lib

import (
	"context"
	"errors"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
)

// ReadDBRowWithRetries reads, from the config store rather than the live store, a row a write just
// committed, for a reload. A read that fails with an error is retried livestore.DefaultWriteRetryWait
// apart until ctx's deadline or, when it has none, for livestore.DefaultWriteRetryBudget, as the
// reload's live-store refresh is. A missing row (configstore.ErrNotFound) and a row this version
// cannot read (configstore.ErrConfigUnreadable) are returned at once, since reading again cannot
// change them; read handles waiting for a row not readable yet. The write stands whatever this
// returns, so a failure is a *SavedNotAppliedError. A reload uses it for a row it reads before its
// refresh, to build the answer or run a gate, and a handler for the row it reads back to answer.
func ReadDBRowWithRetries[T any](ctx context.Context, read func(context.Context) (T, error)) (T, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(livestore.DefaultWriteRetryBudget)
	}
	for {
		row, err := read(ctx)
		if err == nil {
			return row, nil
		}
		if errors.Is(err, configstore.ErrNotFound) || errors.Is(err, configstore.ErrConfigUnreadable) || ctx.Err() != nil || !time.Now().Add(livestore.DefaultWriteRetryWait).Before(deadline) {
			return row, &SavedNotAppliedError{Err: err}
		}
		timer := time.NewTimer(livestore.DefaultWriteRetryWait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return row, &SavedNotAppliedError{Err: err}
		case <-timer.C:
		}
	}
}
