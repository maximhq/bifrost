package configstore

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Hashes a build from before these fields were hashed stored for the client below (and for the
// same client with a price, and with code mode on), pinned so that a default never moves them.
const (
	mcpHashBaseBeforeNewFields   = "dba8570c0d8909e3c149ff0aec1a66bb052998a8869cdd2df6d2efab36925d9f"
	mcpHashPricedBeforeNewFields = "75ff8f204786e4ea4c2852bdd4706f97b0e2b3d7a871595371e337e4673b91e4"
)

func mcpHashFieldsClient() tables.TableMCPClient {
	return tables.TableMCPClient{Name: "client", ConnectionType: "http", AuthType: "headers", ToolsToExecute: schemas.WhiteList{"*"}}
}

func mcpHashOf(t *testing.T, m tables.TableMCPClient) string {
	t.Helper()
	h, err := GenerateMCPClientHash(m)
	require.NoError(t, err)
	return h
}

type mcpHashFieldRow struct {
	name string
	set  func(m *tables.TableMCPClient)
}

func mcpHashFieldRows() []mcpHashFieldRow {
	f := false
	return []mcpHashFieldRow{
		{"tools_to_auto_execute", func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"a", "b"} }},
		{"tools_to_auto_execute_all", func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"*"} }},
		{"allowed_extra_headers", func(m *tables.TableMCPClient) { m.AllowedExtraHeaders = schemas.WhiteList{"x-a", "x-b"} }},
		{"is_ping_available_false", func(m *tables.TableMCPClient) { m.IsPingAvailable = &f }},
		{"allow_by_default", func(m *tables.TableMCPClient) { m.AllowByDefault = true }},
		{"require_public_target", func(m *tables.TableMCPClient) { m.RequirePublicTarget = true }},
		{"max_instructions_length", func(m *tables.TableMCPClient) { m.MaxInstructionsLength = 5000 }},
	}
}

func mcpLegacyHashOf(t *testing.T, m tables.TableMCPClient) string {
	t.Helper()
	h, err := MCPClientLegacyHash(m)
	require.NoError(t, err)
	return h
}

func TestGenerateMCPClientHash_DefaultsKeepTheLegacyFormula(t *testing.T) {
	base := mcpHashFieldsClient()
	assert.Equal(t, mcpHashBaseBeforeNewFields, mcpLegacyHashOf(t, base))

	tr := true
	defaults := mcpHashFieldsClient()
	defaults.ToolsToAutoExecute = schemas.WhiteList{}
	defaults.AllowedExtraHeaders = schemas.WhiteList{}
	defaults.IsPingAvailable = &tr
	assert.Equal(t, mcpHashBaseBeforeNewFields, mcpLegacyHashOf(t, defaults), "the legacy formula reads none of the six fields")
	assert.Equal(t, mcpHashOf(t, base), mcpHashOf(t, defaults), "an empty list allows nothing, as an omitted one does, and a missing is_ping_available is true")

	priced := mcpHashFieldsClient()
	priced.ToolPricing = map[string]float64{"search": 0.5}
	assert.Equal(t, mcpHashPricedBeforeNewFields, mcpLegacyHashOf(t, priced))
}

func TestGenerateMCPClientHash_EveryClientMovesToTheNewFormat(t *testing.T) {
	base := mcpHashFieldsClient()
	assert.NotEqual(t, mcpLegacyHashOf(t, base), mcpHashOf(t, base), "a client that sets none of the six fields must not hash as it did before, or its stored hash could not be told from a current one")
	assert.Len(t, mcpHashOf(t, base), 64)
}

func TestGenerateMCPClientHash_NewFieldsDriftTheHash(t *testing.T) {
	seen := map[string]string{mcpHashOf(t, mcpHashFieldsClient()): "default"}
	for _, row := range mcpHashFieldRows() {
		m := mcpHashFieldsClient()
		row.set(&m)
		h := mcpHashOf(t, m)
		assert.NotEqual(t, mcpHashOf(t, mcpHashFieldsClient()), h, "%s must drift the hash", row.name)
		if other, dup := seen[h]; dup {
			t.Errorf("%s hashes the same as %s", row.name, other)
		}
		seen[h] = row.name
	}
}

func TestGenerateMCPClientHash_NewFieldValuesMatter(t *testing.T) {
	hash := func(set func(m *tables.TableMCPClient)) string {
		m := mcpHashFieldsClient()
		set(&m)
		return mcpHashOf(t, m)
	}
	assert.NotEqual(t,
		hash(func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"a"} }),
		hash(func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"b"} }))
	assert.NotEqual(t,
		hash(func(m *tables.TableMCPClient) { m.AllowedExtraHeaders = schemas.WhiteList{"x-a"} }),
		hash(func(m *tables.TableMCPClient) { m.AllowedExtraHeaders = schemas.WhiteList{"x-b"} }))
	assert.NotEqual(t,
		hash(func(m *tables.TableMCPClient) { m.MaxInstructionsLength = 5000 }),
		hash(func(m *tables.TableMCPClient) { m.MaxInstructionsLength = 6000 }))
	assert.NotEqual(t,
		hash(func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"a"} }),
		hash(func(m *tables.TableMCPClient) { m.AllowedExtraHeaders = schemas.WhiteList{"a"} }),
		"the same names in two lists are two settings")
	assert.Equal(t,
		hash(func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"b", "a"} }),
		hash(func(m *tables.TableMCPClient) { m.ToolsToAutoExecute = schemas.WhiteList{"a", "b"} }),
		"the order of a list carries no meaning")
	assert.Equal(t,
		hash(func(m *tables.TableMCPClient) { m.AllowedExtraHeaders = schemas.WhiteList{"x-b", "x-a"} }),
		hash(func(m *tables.TableMCPClient) { m.AllowedExtraHeaders = schemas.WhiteList{"x-a", "x-b"} }))
}

func TestMCPClientHashMatchesLegacy_NewFields(t *testing.T) {
	all := mcpHashFieldsClient()
	for _, row := range mcpHashFieldRows() {
		if row.name == "tools_to_auto_execute_all" {
			continue
		}
		row.set(&all)
	}
	rows := append(mcpHashFieldRows(), mcpHashFieldRow{"all_together", func(m *tables.TableMCPClient) { *m = all }})

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			m := mcpHashFieldsClient()
			row.set(&m)
			ok, err := MCPClientHashMatchesLegacy(m, mcpHashBaseBeforeNewFields, false)
			require.NoError(t, err)
			assert.True(t, ok, "a client that sets %s, stored by a build that did not hash it, is the same file", row.name)

			ok, err = MCPClientHashMatchesLegacy(m, mcpHashOf(t, m), false)
			require.NoError(t, err)
			assert.False(t, ok, "a stored hash of the current format is never legacy, or an edit to only these fields could not be applied")

			m.Description = "edited in the file"
			ok, err = MCPClientHashMatchesLegacy(m, mcpHashBaseBeforeNewFields, false)
			require.NoError(t, err)
			assert.False(t, ok, "an edit to a field that was hashed is a file edit whatever else changed")

			m = mcpHashFieldsClient()
			row.set(&m)
			ok, err = MCPClientHashMatchesLegacy(m, mcpHashBaseBeforeNewFields+"0", false)
			require.NoError(t, err)
			assert.False(t, ok, "a hash of no known form is not legacy")
		})
	}
}

func TestMCPClientHashMatchesLegacy_NewFieldsOnTopOfOlderGenerations(t *testing.T) {
	for _, row := range mcpHashFieldRows() {
		t.Run(row.name, func(t *testing.T) {
			priced := mcpHashFieldsClient()
			priced.ToolPricing = map[string]float64{"search": 0.5}
			row.set(&priced)
			ok, err := MCPClientHashMatchesLegacy(priced, mcpHashPricedBeforeNewFields, false)
			require.NoError(t, err)
			assert.True(t, ok, "stored before the new fields and after tool pricing")
			ok, err = MCPClientHashMatchesLegacy(priced, mcpHashBaseBeforeNewFields, false)
			require.NoError(t, err)
			assert.True(t, ok, "stored before the new fields and before tool pricing")

			code := mcpHashFieldsClient()
			code.IsCodeModeClient = true
			row.set(&code)
			ok, err = MCPClientHashMatchesLegacy(code, mcpHashBaseBeforeNewFields, true)
			require.NoError(t, err)
			assert.True(t, ok, "stored before the new fields and before code mode")
			ok, err = MCPClientHashMatchesLegacy(code, mcpHashBaseBeforeNewFields, false)
			require.NoError(t, err)
			assert.False(t, ok, "code mode newly declared is a file edit")
		})
	}
}
