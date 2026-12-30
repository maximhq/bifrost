package server

import (
	"context"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/queryscope"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestReloadPromptsFollowsEachWrite checks that a prompt write refreshes only the prompt it names:
// a refresh brings the prompt and its versions into memory, a version write re-read through its
// prompt replaces the versions, a removal drops the prompt with its versions, and no IDs is a no-op.
func TestReloadPromptsFollowsEachWrite(t *testing.T) {
	SetLogger(bifrost.NewNoOpLogger())
	ctx := context.Background()
	config := libtest.Config(t, nil, nil)
	server := &BifrostHTTPServer{Config: config, Ctx: schemas.NewBifrostContext(ctx, schemas.NoDeadline)}
	prompts, versions := config.LiveStore.Collections.Prompts, config.LiveStore.Collections.PromptVersions

	require.NoError(t, config.ConfigStore.CreatePrompt(ctx, &configstoreTables.TablePrompt{ID: "p1", Name: "Support"}))
	require.NoError(t, config.ConfigStore.CreatePrompt(ctx, &configstoreTables.TablePrompt{ID: "p2", Name: "Other"}))
	require.NoError(t, server.ReloadPrompts(ctx, nil))
	_, held := prompts.Get("p1")
	require.False(t, held, "no IDs refreshes nothing")

	require.NoError(t, server.ReloadPrompts(ctx, []string{"p1"}))
	_, held = prompts.Get("p1")
	require.True(t, held)
	_, held = prompts.Get("p2")
	require.False(t, held, "only the named prompt is refreshed")

	version := &configstoreTables.TablePromptVersion{PromptID: "p1", Messages: []configstoreTables.TablePromptVersionMessage{{Message: []byte(`{"role":"system","content":"hi"}`)}}}
	require.NoError(t, config.ConfigStore.CreatePromptVersion(ctx, version))
	require.NoError(t, server.ReloadPrompts(ctx, []string{"p1"}))
	latest, held := versions.GetBy(registry.PromptVersionLatest, "p1")
	require.True(t, held, "a version write is read through its prompt")
	require.Len(t, latest.Messages, 1)

	require.NoError(t, config.ConfigStore.DeletePrompt(ctx, "p1"))
	require.NoError(t, server.RemovePrompt(ctx, "p1"))
	_, held = prompts.Get("p1")
	require.False(t, held, "a removed prompt is dropped")
	_, held = versions.GetBy(registry.PromptVersionLatest, "p1")
	require.False(t, held, "its versions go with it")
}

// TestReloadPromptsServesWhatIsStoredWhateverTheCallerSees checks that a refresh run on an
// editor's request serves the saved prompt, not only what the editor's data access lets them see:
// the refresh is the gateway's, so a scoped editor's save must not hide the prompt from it.
func TestReloadPromptsServesWhatIsStoredWhateverTheCallerSees(t *testing.T) {
	SetLogger(bifrost.NewNoOpLogger())
	ctx := context.Background()
	config := libtest.Config(t, nil, nil)
	server := &BifrostHTTPServer{Config: config, Ctx: schemas.NewBifrostContext(ctx, schemas.NoDeadline)}

	require.NoError(t, config.ConfigStore.CreatePrompt(ctx, &configstoreTables.TablePrompt{ID: "p1", Name: "Support"}))
	version := &configstoreTables.TablePromptVersion{PromptID: "p1", Messages: []configstoreTables.TablePromptVersionMessage{{Message: []byte(`{"role":"system","content":"hi"}`)}}}
	require.NoError(t, config.ConfigStore.CreatePromptVersion(ctx, version))
	callerCtx := queryscope.WithQueryScope(ctx, func(db *gorm.DB) *gorm.DB { return db.Where("1 = 0") })
	visible, err := config.ConfigStore.GetPrompts(callerCtx, nil)
	require.NoError(t, err)
	require.Empty(t, visible, "the caller sees no prompt")

	require.NoError(t, server.ReloadPrompts(callerCtx, []string{"p1"}))
	_, ok := config.LiveStore.Collections.Prompts.Get("p1")
	require.True(t, ok, "the refresh serves the prompt the caller cannot see")
	latest, ok := config.LiveStore.Collections.PromptVersions.GetBy(registry.PromptVersionLatest, "p1")
	require.True(t, ok)
	require.Len(t, latest.Messages, 1)
}

// TestAPromptKeepsALatestVersionWhenItsLatestIsDeleted checks the delete of a prompt's latest
// version, which updates the prompt: memory holds a latest version at every moment, so a request
// that names no version is always answered with one. It is the deleted version until the prompt is
// re-read, and it stays the deleted one when that read fails.
func TestAPromptKeepsALatestVersionWhenItsLatestIsDeleted(t *testing.T) {
	SetLogger(bifrost.NewNoOpLogger())
	ctx := context.Background()
	config := libtest.Config(t, nil, nil)
	server := &BifrostHTTPServer{Config: config, Ctx: schemas.NewBifrostContext(ctx, schemas.NoDeadline)}
	versions := config.LiveStore.Collections.PromptVersions

	require.NoError(t, config.ConfigStore.CreatePrompt(ctx, &configstoreTables.TablePrompt{ID: "p1", Name: "Support"}))
	rows := make([]*configstoreTables.TablePromptVersion, 3)
	for i := range rows {
		rows[i] = &configstoreTables.TablePromptVersion{PromptID: "p1", Messages: []configstoreTables.TablePromptVersionMessage{{Message: []byte(`{"role":"system","content":"hi"}`)}}}
		require.NoError(t, config.ConfigStore.CreatePromptVersion(ctx, rows[i]))
	}
	require.NoError(t, server.ReloadPrompts(ctx, []string{"p1"}))

	reads := 0
	require.NoError(t, config.ConfigStore.DB().Callback().Query().Before("gorm:query").Register("test:latest_version_held", func(*gorm.DB) {
		reads++
		_, held := versions.GetBy(registry.PromptVersionLatest, "p1")
		require.True(t, held, "the prompt has no latest version while its rows are read")
	}))
	var failures readFailures
	failures.install(t, config.ConfigStore.DB())
	remove := func(version *configstoreTables.TablePromptVersion, failed int32) error {
		failures.left.Store(0)
		require.NoError(t, config.ConfigStore.DeletePromptVersion(ctx, version.ID))
		reads = 0
		failures.left.Store(failed)
		// A deadline shorter than the write retry's wait, so a failed read is not retried.
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return server.ReloadPrompts(ctx, []string{"p1"})
	}

	require.NoError(t, remove(rows[2], 0))
	require.NotZero(t, reads)
	latest, held := versions.GetBy(registry.PromptVersionLatest, "p1")
	require.True(t, held)
	require.Equal(t, rows[1].ID, latest.ID)
	_, held = versions.Get(registry.NumericID(rows[2].ID))
	require.False(t, held, "the deleted version goes with the re-read")

	err := remove(rows[1], -1)
	require.True(t, lib.IsSavedNotApplied(err), "got %v", err)
	latest, held = versions.GetBy(registry.PromptVersionLatest, "p1")
	require.True(t, held, "a failed read keeps the version the prompt had")
	require.Equal(t, rows[1].ID, latest.ID)
}
