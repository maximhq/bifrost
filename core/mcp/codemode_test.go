package mcp

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/mcp/internal/codemodepin"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordCodeMode keeps one code mode record and lists its binding level in the listToolFiles
// description, so a test can tell which record the tools were offered under.
type recordCodeMode struct {
	*catalogueCodeMode
	record   atomic.Pointer[CodeModeConfig]
	executed *CodeModeConfig // the record ExecuteTool ran under
}

// newRecordCodeMode returns a code mode that keeps its record at the given binding level.
func newRecordCodeMode(level schemas.CodeModeBindingLevel) *recordCodeMode {
	c := &recordCodeMode{catalogueCodeMode: newCatalogueCodeMode()}
	c.record.Store(MergeCodeModeConfig(nil, &CodeModeConfig{BindingLevel: level}))
	return c
}

// CodeModeConfig returns a copy of the record the code mode holds.
func (c *recordCodeMode) CodeModeConfig() *CodeModeConfig { return c.record.Load().clone() }

// SetCodeModeConfig replaces the record with config merged onto the defaults.
func (c *recordCodeMode) SetCodeModeConfig(config *CodeModeConfig) error {
	c.record.Store(MergeCodeModeConfig(nil, config))
	return nil
}

// GetToolsFor returns one tool whose description names the binding level of config.
func (c *recordCodeMode) GetToolsFor(config *CodeModeConfig) []schemas.ChatTool {
	return []schemas.ChatTool{{Type: "function", Function: &schemas.ChatToolFunction{Name: ToolTypeListToolFiles, Description: schemas.Ptr(string(config.BindingLevel))}}}
}

// ExecuteTool records the record pinned on ctx and returns an empty tool message.
func (c *recordCodeMode) ExecuteTool(ctx *schemas.BifrostContext, toolCall schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error) {
	c.executed = PinnedCodeModeConfig(ctx)
	return &schemas.ChatMessage{Role: schemas.ChatMessageRoleTool}, nil
}

// MergeCodeModeConfig fills what neither record sets, keeps base's fields an update leaves zero,
// and returns a record that shares nothing with its arguments.
func TestMergeCodeModeConfig_FillsDefaultsAndKeepsUnsetFields(t *testing.T) {
	defaults := MergeCodeModeConfig(nil, nil)
	assert.Equal(t, schemas.CodeModeBindingLevelServer, defaults.BindingLevel)
	assert.Equal(t, schemas.DefaultToolExecutionTimeout, defaults.ToolExecutionTimeout)
	assert.Equal(t, schemas.CodeModeLanguageStarlark, defaults.Language)
	require.NotNil(t, defaults.Limits)
	assert.Equal(t, schemas.MCPCodeModeLimits{}.WithDefaults(), *defaults.Limits)

	limits := &schemas.MCPCodeModeLimits{MaxSourceBytes: 16}
	base := MergeCodeModeConfig(nil, &CodeModeConfig{BindingLevel: schemas.CodeModeBindingLevelTool, ToolExecutionTimeout: time.Second, Limits: limits})
	merged := MergeCodeModeConfig(base, &CodeModeConfig{ToolExecutionTimeout: 2 * time.Second})
	assert.Equal(t, schemas.CodeModeBindingLevelTool, merged.BindingLevel)
	assert.Equal(t, 2*time.Second, merged.ToolExecutionTimeout)
	assert.Equal(t, 16, merged.Limits.MaxSourceBytes)
	assert.Equal(t, time.Second, base.ToolExecutionTimeout, "the base record must not change")
	limits.MaxSourceBytes = 99
	assert.Equal(t, 16, merged.Limits.MaxSourceBytes, "the record must not share the caller's limits")

	// The language is a field like the others: an update sets it, and one that leaves it empty
	// keeps the base's.
	javaScript := MergeCodeModeConfig(base, &CodeModeConfig{Language: schemas.CodeModeLanguageJavaScript})
	assert.Equal(t, schemas.CodeModeLanguageJavaScript, javaScript.Language)
	assert.Equal(t, schemas.CodeModeBindingLevelTool, javaScript.BindingLevel)
	kept := MergeCodeModeConfig(javaScript, &CodeModeConfig{ToolExecutionTimeout: 3 * time.Second})
	assert.Equal(t, schemas.CodeModeLanguageJavaScript, kept.Language, "an update without a language must keep the base's")
	assert.Equal(t, schemas.CodeModeLanguageStarlark, base.Language, "the base record must not change")
}

// A request keeps the record its code mode tools were first offered under: a configuration change
// mid-turn reaches the next request, and the tool calls of this one run under the pinned record.
// A manual call pins the record current at its entry.
func TestCodeModeRecord_PinnedPerRequest(t *testing.T) {
	m := newCatalogueManager(t)
	codeMode := newRecordCodeMode(schemas.CodeModeBindingLevelServer)
	m.toolsManager.SetCodeMode(codeMode)

	turn := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	require.Nil(t, PinnedCodeModeConfig(turn))
	assert.True(t, strings.HasPrefix(listToolFilesDescription(t, m, turn), "server"))
	pinned := PinnedCodeModeConfig(turn)
	require.NotNil(t, pinned)

	require.NoError(t, m.UpdateCodeModeConfig(&CodeModeConfig{BindingLevel: schemas.CodeModeBindingLevelTool}))
	assert.True(t, strings.HasPrefix(listToolFilesDescription(t, m, turn), "server"), "the turn keeps the record it pinned")
	fresh := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	assert.True(t, strings.HasPrefix(listToolFilesDescription(t, m, fresh), "tool"), "the next request reads the new record")

	call := &schemas.ChatAssistantMessageToolCall{ID: schemas.Ptr("1"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(ToolTypeExecuteToolCode), Arguments: "{}"}}
	child := schemas.NewBifrostContext(turn, schemas.NoDeadline)
	_, _, _, err := m.toolsManager.executeToolInternal(child, call, nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, pinned, codeMode.executed, "a tool call of the turn runs under the turn's record")

	manual := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, _, _, err = m.toolsManager.executeToolInternal(manual, call, nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, codeMode.CodeModeConfig(), codeMode.executed, "a manual call pins the current record at its entry")
	assert.Equal(t, codeMode.CodeModeConfig(), PinnedCodeModeConfig(manual))
}

// The pin's key is unexported: a plugin writing a value under any key it can name, the context's
// own keys included, leaves the pinned record as it was, and a second pin never replaces the first.
func TestCodeModeRecord_PluginCannotChangeThePin(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	first := MergeCodeModeConfig(nil, nil)
	other := MergeCodeModeConfig(nil, &CodeModeConfig{BindingLevel: schemas.CodeModeBindingLevelTool})
	require.Equal(t, first, pinCodeModeConfig(ctx, func() *CodeModeConfig { return first }))

	ctx.SetValue("codeModeConfigKey", other)
	ctx.SetValue(schemas.BifrostContextKey("codeModeConfigKey"), other)
	ctx.SetValue(struct{}{}, other)
	ctx.BlockRestrictedWrites()
	ctx.SetValue(schemas.BifrostContextKey("mcp.codeModeConfigKey"), other)
	assert.Equal(t, first, PinnedCodeModeConfig(ctx))
	assert.Equal(t, first, pinCodeModeConfig(ctx, func() *CodeModeConfig { return other }), "the first pin wins")
	assert.Equal(t, first, PinnedCodeModeConfig(schemas.NewBifrostContext(ctx, schemas.NoDeadline)), "a child context reads its request's pin")
}

// The pin is stored where no plugin reaches it: GetUserValues and Value do not list it, and what
// PinnedCodeModeConfig hands out is a copy, Limits included, so changing it changes neither the
// pin nor the record it was pinned from, which the holder hands over as a copy too. Concurrent
// first pins agree on one record.
func TestCodeModeRecord_PinIsPrivateAndImmutable(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	source := MergeCodeModeConfig(nil, &CodeModeConfig{ToolExecutionTimeout: 7 * time.Second})
	pinCodeModeConfig(ctx, func() *CodeModeConfig { return source.clone() })
	for key, value := range ctx.GetUserValues() {
		if _, isRecord := value.(*CodeModeConfig); isRecord {
			t.Fatalf("GetUserValues lists the pin under %v", key)
		}
	}
	got := PinnedCodeModeConfig(ctx)
	require.NotNil(t, got)
	got.ToolExecutionTimeout = time.Hour
	got.Limits.MaxToolCalls = 1
	again := PinnedCodeModeConfig(ctx)
	assert.Equal(t, 7*time.Second, again.ToolExecutionTimeout, "a returned record changed the pin")
	assert.NotEqual(t, 1, again.Limits.MaxToolCalls, "a returned record's limits changed the pin")
	source.Limits.MaxToolCalls = 2
	assert.NotEqual(t, 2, PinnedCodeModeConfig(ctx).Limits.MaxToolCalls, "the pin shares the source record's limits")

	race := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	records := make([]*CodeModeConfig, 32)
	var wg sync.WaitGroup
	for i := range records {
		wg.Add(1)
		go func() {
			defer wg.Done()
			records[i] = pinCodeModeConfig(race, func() *CodeModeConfig {
				return MergeCodeModeConfig(nil, &CodeModeConfig{ToolExecutionTimeout: time.Duration(i+1) * time.Second})
			})
		}()
	}
	wg.Wait()
	for _, record := range records {
		assert.Same(t, records[0], record, "concurrent first pins disagree")
	}
	assert.Equal(t, records[0], PinnedCodeModeConfig(race))
}

// BenchmarkCodeModePinPerRequest measures the pin work of one request: the record pinned when
// the tools are offered and again when executeToolCode runs, and read three times by the host.
func BenchmarkCodeModePinPerRequest(b *testing.B) {
	holder := newRecordCodeMode(schemas.CodeModeBindingLevelServer)
	b.ReportAllocs()
	for b.Loop() {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		pinCodeModeConfig(ctx, holder.CodeModeConfig)
		pinCodeModeConfig(ctx, holder.CodeModeConfig)
		for i := 0; i < 3; i++ {
			if codemodepin.Pinned(ctx) == nil {
				b.Fatal("no pin")
			}
		}
	}
}
