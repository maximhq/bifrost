package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"gorm.io/gorm"
)

// promptReloadStore implements only the prompt repository slice of ConfigStore.
type promptReloadStore struct {
	configstore.ConfigStore
	writeErr error
}

func (s *promptReloadStore) GetFolderByID(context.Context, string) (*tables.TableFolder, error) {
	return &tables.TableFolder{ID: "folder-1", Name: "folder"}, nil
}

// DeleteFolder answers writeErr.
func (s *promptReloadStore) DeleteFolder(context.Context, string) error { return s.writeErr }
func (s *promptReloadStore) GetPrompts(context.Context, *string) ([]tables.TablePrompt, error) {
	return []tables.TablePrompt{{ID: "prompt-1", Name: "prompt"}}, nil
}
func (s *promptReloadStore) GetPromptByID(context.Context, string) (*tables.TablePrompt, error) {
	return &tables.TablePrompt{ID: "prompt-1", Name: "prompt"}, nil
}
func (s *promptReloadStore) CreatePrompt(context.Context, *tables.TablePrompt, ...*gorm.DB) error {
	return s.writeErr
}
func (s *promptReloadStore) UpdatePrompt(context.Context, *tables.TablePrompt) error {
	return s.writeErr
}
func (s *promptReloadStore) DeletePrompt(context.Context, string) error { return s.writeErr }
func (s *promptReloadStore) CreatePromptVersion(context.Context, *tables.TablePromptVersion) error {
	return s.writeErr
}

// DeletePromptVersion answers writeErr.
func (s *promptReloadStore) DeletePromptVersion(context.Context, uint) error { return s.writeErr }
func (s *promptReloadStore) GetPromptVersionByID(context.Context, uint) (*tables.TablePromptVersion, error) {
	return &tables.TablePromptVersion{ID: 1, PromptID: "prompt-1", VersionNumber: 1}, nil
}
func (s *promptReloadStore) GetPromptSessionByID(context.Context, uint) (*tables.TablePromptSession, error) {
	return &tables.TablePromptSession{
		ID:       1,
		PromptID: "prompt-1",
		Name:     "session",
		Messages: []tables.TablePromptSessionMessage{{PromptID: "prompt-1", Message: promptTestMessage}},
	}, nil
}
func (s *promptReloadStore) CreatePromptSession(context.Context, *tables.TablePromptSession) error {
	return s.writeErr
}
func (s *promptReloadStore) UpdatePromptSession(context.Context, *tables.TablePromptSession) error {
	return s.writeErr
}
func (s *promptReloadStore) RenamePromptSession(context.Context, uint, string) error {
	return s.writeErr
}
func (s *promptReloadStore) DeletePromptSession(context.Context, uint) error { return s.writeErr }

// promptTestMessage is the smallest valid message body; a zero PromptMessage fails to marshal.
var promptTestMessage = tables.PromptMessage(`{"role":"user","content":"hi"}`)

// countingPromptReloader records the prompt manager calls a write makes and answers each with err.
type countingPromptReloader struct {
	calls         int
	ids           []string
	removed       bool
	folderID      string
	folderRemoved bool
	err           error
}

// ReloadPrompts records the prompts named.
func (r *countingPromptReloader) ReloadPrompts(_ context.Context, promptIDs []string, _ ...livestore.RefreshOption) error {
	r.calls++
	r.ids, r.removed = promptIDs, false
	return r.err
}

// RemovePrompt records the prompt named as removed.
func (r *countingPromptReloader) RemovePrompt(_ context.Context, id string) error {
	r.calls++
	r.ids, r.removed = []string{id}, true
	return r.err
}

// ReloadPromptFolder records the folder named.
func (r *countingPromptReloader) ReloadPromptFolder(_ context.Context, id string, _ ...livestore.RefreshOption) error {
	r.calls++
	r.folderID, r.folderRemoved = id, false
	return r.err
}

// RemovePromptFolder records the folder named as removed.
func (r *countingPromptReloader) RemovePromptFolder(_ context.Context, id string) error {
	r.calls++
	r.folderID, r.folderRemoved = id, true
	return r.err
}

// promptMutation is one write endpoint: its handler, route param, and request body.
type promptMutation struct {
	name    string
	invoke  func(h *PromptsHandler, ctx *fasthttp.RequestCtx)
	routeID string
	body    any
}

func promptMutations() []promptMutation {
	return []promptMutation{
		{
			name:    "deleteFolder",
			invoke:  (*PromptsHandler).deleteFolder,
			routeID: "folder-1",
		},
		{
			name:   "createPrompt",
			invoke: (*PromptsHandler).createPrompt,
			body:   CreatePromptRequest{Name: "greeting"},
		},
		{
			name:    "updatePrompt",
			invoke:  (*PromptsHandler).updatePrompt,
			routeID: "prompt-1",
			body:    UpdatePromptRequest{Name: "greeting v2"},
		},
		{
			name:    "deletePrompt",
			invoke:  (*PromptsHandler).deletePrompt,
			routeID: "prompt-1",
		},
		{
			name:    "createVersion",
			invoke:  (*PromptsHandler).createVersion,
			routeID: "prompt-1",
			body:    CreateVersionRequest{CommitMessage: "first", Messages: []tables.PromptMessage{promptTestMessage}},
		},
		{
			name:    "deleteVersion",
			invoke:  (*PromptsHandler).deleteVersion,
			routeID: "1",
		},
		{
			name:    "createSession",
			invoke:  (*PromptsHandler).createSession,
			routeID: "prompt-1",
			body:    CreateSessionRequest{Name: "scratch", Messages: []tables.PromptMessage{promptTestMessage}},
		},
		{
			name:    "updateSession",
			invoke:  (*PromptsHandler).updateSession,
			routeID: "1",
			body:    UpdateSessionRequest{Name: "scratch", Messages: []tables.PromptMessage{promptTestMessage}},
		},
		{
			name:    "deleteSession",
			invoke:  (*PromptsHandler).deleteSession,
			routeID: "1",
		},
		{
			name:    "renameSession",
			invoke:  (*PromptsHandler).renameSession,
			routeID: "1",
			body:    RenameSessionRequest{Name: "renamed"},
		},
		{
			name:    "commitSession",
			invoke:  (*PromptsHandler).commitSession,
			routeID: "1",
			body:    CommitSessionRequest{CommitMessage: "publish"},
		},
	}
}

func promptRequestCtx(t *testing.T, m promptMutation) *fasthttp.RequestCtx {
	t.Helper()
	ctx := &fasthttp.RequestCtx{}
	if m.routeID != "" {
		ctx.SetUserValue("id", m.routeID)
	}
	if m.body != nil {
		payload, err := json.Marshal(m.body)
		require.NoError(t, err)
		ctx.Request.SetBody(payload)
	}
	return ctx
}

// The reload is what gossips the change, so every write endpoint has to do it.
func TestPromptMutationsReloadCache(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, m := range promptMutations() {
		t.Run(m.name, func(t *testing.T) {
			reloader := &countingPromptReloader{}
			handler, err := NewPromptsHandler(&promptReloadStore{}, reloader)
			require.NoError(t, err)
			ctx := promptRequestCtx(t, m)

			m.invoke(handler, ctx)

			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			require.Equal(t, 1, reloader.calls)
		})
	}
}

func TestPromptMutationsDoNotReloadOnStoreFailure(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, m := range promptMutations() {
		t.Run(m.name, func(t *testing.T) {
			reloader := &countingPromptReloader{}
			handler, err := NewPromptsHandler(&promptReloadStore{writeErr: errors.New("database unavailable")}, reloader)
			require.NoError(t, err)
			ctx := promptRequestCtx(t, m)

			m.invoke(handler, ctx)

			require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
			require.Zero(t, reloader.calls, "peers must not be told to reload a write that did not land")
		})
	}
}

// A failed refresh answers 500 naming the write, which stands in the database while memory still
// holds the previous prompts.
func TestPromptMutationsReportReloaderProblems(t *testing.T) {
	SetLogger(&mockLogger{})
	body := CreatePromptRequest{Name: "greeting"}
	payload, err := json.Marshal(body)
	require.NoError(t, err)

	t.Run("failing reloader", func(t *testing.T) {
		reloader := &countingPromptReloader{err: errors.New("database unavailable")}
		handler, err := NewPromptsHandler(&promptReloadStore{}, reloader)
		require.NoError(t, err)
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.SetBody(payload)

		handler.createPrompt(ctx)

		require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
		require.Contains(t, string(ctx.Response.Body()), "Prompt created in database but failed to reload in-memory state")
		require.Equal(t, 1, reloader.calls)
	})
}

// Each write names what it changed: a prompt or version write its prompt, a folder delete the
// folder, removed, whose prompts the live store removes with it, and a session write none.
func TestPromptMutationsNameTheirPrompts(t *testing.T) {
	SetLogger(&mockLogger{})
	want := map[string]struct {
		ids           []string
		removed       bool
		folderID      string
		folderRemoved bool
	}{
		"deleteFolder":  {folderID: "folder-1", folderRemoved: true},
		"deletePrompt":  {ids: []string{"prompt-1"}, removed: true},
		"deleteVersion": {ids: []string{"prompt-1"}},
		"createSession": {},
	}
	for _, m := range promptMutations() {
		w, ok := want[m.name]
		if !ok {
			continue
		}
		t.Run(m.name, func(t *testing.T) {
			reloader := &countingPromptReloader{}
			handler, err := NewPromptsHandler(&promptReloadStore{}, reloader)
			require.NoError(t, err)
			ctx := promptRequestCtx(t, m)

			m.invoke(handler, ctx)

			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			require.Equal(t, w.ids, reloader.ids)
			require.Equal(t, w.removed, reloader.removed)
			require.Equal(t, w.folderID, reloader.folderID)
			require.Equal(t, w.folderRemoved, reloader.folderRemoved)
		})
	}
}

// promptMutationEvents is the typed audit event each write endpoint records.
var promptMutationEvents = map[string]string{
	"deleteFolder":  "prompt_folder.deleted",
	"createPrompt":  "prompt.created",
	"updatePrompt":  "prompt.updated",
	"deletePrompt":  "prompt.deleted",
	"createVersion": "prompt_version.created",
	"deleteVersion": "prompt_version.deleted",
	"createSession": "prompt_session.created",
	"updateSession": "prompt_session.updated",
	"deleteSession": "prompt_session.deleted",
	"renameSession": "prompt_session.renamed",
	"commitSession": "prompt_session.committed",
}

// A write that is saved before the reload fails keeps its typed event; a write that fails records none.
func TestPromptMutationsRecordTheSavedWriteWhenReloadFails(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, m := range promptMutations() {
		t.Run(m.name, func(t *testing.T) {
			handler, err := NewPromptsHandler(&promptReloadStore{}, &countingPromptReloader{err: errors.New("database unavailable")})
			require.NoError(t, err)
			ctx := promptRequestCtx(t, m)
			m.invoke(handler, ctx)
			require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			requireSingleAuditChange(t, ctx, promptMutationEvents[m.name])

			failed := promptRequestCtx(t, m)
			failing, err := NewPromptsHandler(&promptReloadStore{writeErr: errors.New("database unavailable")}, &countingPromptReloader{})
			require.NoError(t, err)
			m.invoke(failing, failed)
			require.Empty(t, liveAuditChanges(failed), "a write that did not land records nothing")
		})
	}
}
