package logging

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAttachLogRedactionDataCopiesContextValue verifies async log entries carry transient redaction data.
func TestAttachLogRedactionDataCopiesContextValue(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	schemas.SetRedactionDataOnContext(ctx, schemas.RedactionData{
		LiteralReplacements: schemas.RedactionMapsByPhase{
			Input:  map[string]string{"alex_rivera@gmail.com": "[EMAIL-1]"},
			Output: map[string]string{"rivera@example.com": "[EMAIL-2]"},
		},
		ReversibleMappings: schemas.RedactionMapsByPhase{
			Input: map[string]string{"EMAIL-1": "alex_rivera@gmail.com"},
		},
	})
	entry := &logstore.Log{}

	attachLogRedactionData(ctx, entry, true)

	require.NotNil(t, entry.RedactionData)
	assert.Equal(t, map[string]string{"EMAIL-1": "alex_rivera@gmail.com"}, entry.RedactionData.ReversibleMappings.Input)
	assert.Equal(t, map[string]string{"alex_rivera@gmail.com": "[EMAIL-1]"}, entry.RedactionData.LiteralReplacements.Input)
	assert.Equal(t, map[string]string{"rivera@example.com": "[EMAIL-2]"}, entry.RedactionData.LiteralReplacements.Output)
}

// TestAttachLogRedactionDataClonesContextMaps verifies async log entries own their redaction maps.
func TestAttachLogRedactionDataClonesContextMaps(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	reversibleMappings := map[string]string{"EMAIL-1": "alex_rivera@gmail.com"}
	inputLiteralReplacements := map[string]string{"alex_rivera@gmail.com": "[EMAIL-1]"}
	outputLiteralReplacements := map[string]string{"rivera@example.com": "[EMAIL-2]"}
	schemas.SetRedactionDataOnContext(ctx, schemas.RedactionData{
		LiteralReplacements: schemas.RedactionMapsByPhase{
			Input:  inputLiteralReplacements,
			Output: outputLiteralReplacements,
		},
		ReversibleMappings: schemas.RedactionMapsByPhase{
			Input: reversibleMappings,
		},
	})
	entry := &logstore.Log{}

	attachLogRedactionData(ctx, entry, true)
	reversibleMappings["EMAIL-1"] = "mutated@example.com"
	inputLiteralReplacements["alex_rivera@gmail.com"] = "[MUTATED]"
	outputLiteralReplacements["rivera@example.com"] = "[MUTATED]"

	require.NotNil(t, entry.RedactionData)
	assert.Equal(t, "alex_rivera@gmail.com", entry.RedactionData.ReversibleMappings.Input["EMAIL-1"])
	assert.Equal(t, "[EMAIL-1]", entry.RedactionData.LiteralReplacements.Input["alex_rivera@gmail.com"])
	assert.Equal(t, "[EMAIL-2]", entry.RedactionData.LiteralReplacements.Output["rivera@example.com"])
}

// TestAttachLogRedactionDataSkipsDisabledContentLogging verifies disabled content logging drops sensitive data.
func TestAttachLogRedactionDataSkipsDisabledContentLogging(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	schemas.SetRedactionDataOnContext(ctx, schemas.RedactionData{
		ReversibleMappings: schemas.RedactionMapsByPhase{
			Input: map[string]string{"EMAIL-1": "alex_rivera@gmail.com"},
		},
	})
	entry := &logstore.Log{}

	attachLogRedactionData(ctx, entry, false)

	assert.Nil(t, entry.RedactionData)
}

// TestAttachLogRedactionDataIgnoresMissingContext verifies nil inputs are safe for processing callbacks.
func TestAttachLogRedactionDataIgnoresMissingContext(t *testing.T) {
	entry := &logstore.Log{}

	attachLogRedactionData(nil, entry, true)
	attachLogRedactionData(schemas.NewBifrostContext(context.Background(), time.Time{}), entry, true)

	assert.Nil(t, entry.RedactionData)
}

// TestAttachMCPLogRedactionDataCopiesContextValue verifies MCP entries receive an owned redaction snapshot.
func TestAttachMCPLogRedactionDataCopiesContextValue(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	reversibleMappings := map[string]string{"EMAIL-1": "alex_rivera@gmail.com"}
	schemas.SetRedactionDataOnContext(ctx, schemas.RedactionData{
		ReversibleMappings: schemas.RedactionMapsByPhase{Input: reversibleMappings},
	})
	entry := &logstore.MCPToolLog{}

	attachMCPLogRedactionData(ctx, entry, true)
	reversibleMappings["EMAIL-1"] = "mutated@example.com"

	require.NotNil(t, entry.RedactionData)
	assert.Equal(t, "alex_rivera@gmail.com", entry.RedactionData.ReversibleMappings.Input["EMAIL-1"])
}

// TestAttachMCPLogRedactionDataSkipsUnavailableContent verifies disabled logging and missing inputs never attach sensitive data.
func TestAttachMCPLogRedactionDataSkipsUnavailableContent(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
	schemas.SetRedactionDataOnContext(ctx, schemas.RedactionData{
		ReversibleMappings: schemas.RedactionMapsByPhase{Input: map[string]string{"EMAIL-1": "alex_rivera@gmail.com"}},
	})
	entry := &logstore.MCPToolLog{}

	attachMCPLogRedactionData(ctx, entry, false)
	attachMCPLogRedactionData(nil, entry, true)
	attachMCPLogRedactionData(ctx, nil, true)

	assert.Nil(t, entry.RedactionData)
}

// TestUnauthenticatedRefusalCarriesNoRedactionData: the mappings hold the original values a
// guardrail replaced, so a row whose content is dropped because governance accepted no caller for
// the request keeps none, on the insert path and on the reconcile onto an evicted partial. A
// refusal of a caller governance did accept keeps them.
func TestUnauthenticatedRefusalCarriesNoRedactionData(t *testing.T) {
	refusal := func(statusCode int) *schemas.BifrostError {
		return &schemas.BifrostError{StatusCode: &statusCode, ExtraFields: schemas.BifrostErrorExtraFields{ErrorType: schemas.ErrorTypePolicyAccessDenied}}
	}
	for _, tc := range []struct {
		name       string
		statusCode int
		reconcile  bool
		wantData   bool
	}{
		{name: "refused with no caller accepted", statusCode: 401},
		{name: "refused with no caller accepted, reconciling onto a partial", statusCode: 401, reconcile: true},
		{name: "an accepted caller refused", statusCode: 403, wantData: true},
		{name: "an accepted caller refused, reconciling onto a partial", statusCode: 403, reconcile: true, wantData: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plugin := policyTestPlugin(t, nil, nil, false)
			plugin.ctx = context.Background()
			plugin.writeQueue = make(chan *writeQueueEntry, 1)
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			schemas.SetRedactionDataOnContext(ctx, schemas.RedactionData{
				ReversibleMappings: schemas.RedactionMapsByPhase{Input: map[string]string{"EMAIL-1": "alex_rivera@gmail.com"}},
			})
			entry := &logstore.Log{ID: "req-refused", ErrorDetailsParsed: refusal(tc.statusCode)}

			var queued *logstore.Log
			if tc.reconcile {
				plugin.persistCompletedEntry(ctx, entry, true)
				queued = (<-plugin.writeQueue).logUpdate
			} else {
				plugin.storeOrEnqueueEntry(ctx, entry, nil)
				queued = (<-plugin.writeQueue).log
			}
			require.NotNil(t, queued)
			assert.Equal(t, tc.wantData, queued.RedactionData != nil)
		})
	}
}
