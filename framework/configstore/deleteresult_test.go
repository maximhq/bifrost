package configstore

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// deleteContractCase is one config-store delete checked by TestDeletesReturnTheirHoldersAndRemovedRows.
type deleteContractCase struct {
	name string
	// seed commits the row the delete removes and the records that become its holders.
	seed func(t *testing.T, ctx context.Context, s *RDBConfigStore)
	// link writes, through db, what makes the holders refer to the row and the rows the delete
	// removes with it.
	link func(t *testing.T, db *gorm.DB)
	// del deletes the row, inside tx when one is given.
	del func(ctx context.Context, s *RDBConfigStore, tx ...*gorm.DB) (schemas.DeleteResult, error)
	// missing deletes a row that does not exist.
	missing func(ctx context.Context, s *RDBConfigStore) (schemas.DeleteResult, error)
	want    schemas.DeleteResult
}

// deleteErr drops a delete's result, for a test that checks only its error.
func deleteErr(_ schemas.DeleteResult, err error) error {
	return err
}

// vkRefs names virtual keys as delete holders.
func vkRefs(ids ...string) []schemas.RecordRef {
	return recordRefs(RecordKindVirtualKey, ids...)
}

// recordRefs names records of one kind.
func recordRefs(kind string, ids ...string) []schemas.RecordRef {
	refs := make([]schemas.RecordRef, 0, len(ids))
	for _, id := range ids {
		refs = append(refs, schemas.RecordRef{Kind: kind, ID: id})
	}
	return refs
}

// createRows inserts rows through db without touching their associations.
func createRows(t *testing.T, db *gorm.DB, rows any) {
	t.Helper()
	require.NoError(t, db.Omit(clause.Associations).Create(rows).Error)
}

// seedVirtualKeys commits virtual keys with the given IDs.
func seedVirtualKeys(t *testing.T, ctx context.Context, s *RDBConfigStore, ids ...string) {
	t.Helper()
	for _, id := range ids {
		require.NoError(t, s.CreateVirtualKey(ctx, &tables.TableVirtualKey{ID: id, Name: "key " + id, Value: *schemas.NewSecretVar("value-" + id), IsActive: schemas.Ptr(true)}))
	}
}

// deleteContractCases lists every config-store delete that returns a schemas.DeleteResult.
func deleteContractCases() []deleteContractCase {
	return []deleteContractCase{
		{
			name: "DeleteProvider",
			seed: func(t *testing.T, ctx context.Context, s *RDBConfigStore) {
				require.NoError(t, s.AddProvider(ctx, schemas.OpenAI, ProviderConfig{}))
			},
			link: func(t *testing.T, db *gorm.DB) {
				createRows(t, db, &[]tables.TableVirtualKeyProviderConfig{
					{VirtualKeyID: "vk-1", Provider: "openai"},
					{VirtualKeyID: "vk-1", Provider: "openai"},
					{VirtualKeyID: "vk-2", Provider: "openai"},
					{VirtualKeyID: "vk-3", Provider: "anthropic"},
				})
				createRows(t, db, &[]tables.TableModelConfig{
					{ID: "mc-1", ModelName: "gpt-4o", Provider: schemas.Ptr("openai")},
					{ID: "mc-2", ModelName: "gpt-4o", Provider: schemas.Ptr("anthropic")},
				})
			},
			del: func(ctx context.Context, s *RDBConfigStore, tx ...*gorm.DB) (schemas.DeleteResult, error) {
				return s.DeleteProvider(ctx, schemas.OpenAI, tx...)
			},
			missing: func(ctx context.Context, s *RDBConfigStore) (schemas.DeleteResult, error) {
				return s.DeleteProvider(ctx, schemas.Cohere)
			},
			want: schemas.DeleteResult{Holders: vkRefs("vk-1", "vk-2"), Removed: recordRefs(RecordKindModelConfig, "mc-1")},
		},
		{
			name: "DeleteProviderKey",
			seed: func(t *testing.T, ctx context.Context, s *RDBConfigStore) {
				require.NoError(t, s.AddProvider(ctx, schemas.OpenAI, ProviderConfig{}))
				for _, id := range []string{"k1", "k2"} {
					require.NoError(t, s.CreateProviderKey(ctx, schemas.OpenAI, schemas.Key{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-" + id), Models: schemas.WhiteList{"*"}, Weight: 1}))
				}
			},
			link: func(t *testing.T, db *gorm.DB) {
				keyRow := func(keyID string) uint {
					var key tables.TableKey
					require.NoError(t, db.Where("key_id = ?", keyID).First(&key).Error)
					return key.ID
				}
				createRows(t, db, &[]tables.TableVirtualKeyProviderConfig{
					{ID: 101, VirtualKeyID: "vk-1", Provider: "openai"},
					{ID: 102, VirtualKeyID: "vk-2", Provider: "openai"},
					{ID: 103, VirtualKeyID: "vk-3", Provider: "openai"},
				})
				createRows(t, db, &[]tables.TableVirtualKeyProviderConfigKey{
					{TableVirtualKeyProviderConfigID: 101, TableKeyID: keyRow("k1")},
					{TableVirtualKeyProviderConfigID: 102, TableKeyID: keyRow("k1")},
					{TableVirtualKeyProviderConfigID: 103, TableKeyID: keyRow("k2")},
				})
			},
			del: func(ctx context.Context, s *RDBConfigStore, tx ...*gorm.DB) (schemas.DeleteResult, error) {
				return s.DeleteProviderKey(ctx, schemas.OpenAI, "k1", tx...)
			},
			missing: func(ctx context.Context, s *RDBConfigStore) (schemas.DeleteResult, error) {
				return s.DeleteProviderKey(ctx, schemas.OpenAI, "k-missing")
			},
			want: schemas.DeleteResult{Holders: vkRefs("vk-1", "vk-2")},
		},
		{
			name: "DeleteMCPClientConfig",
			seed: func(t *testing.T, ctx context.Context, s *RDBConfigStore) {
				for _, id := range []string{"docs", "search"} {
					require.NoError(t, s.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
						ID: id, Name: id, ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionString: schemas.NewSecretVar("https://" + id + ".invalid/mcp"),
					}))
				}
			},
			link: func(t *testing.T, db *gorm.DB) {
				clientRow := func(clientID string) uint {
					var client tables.TableMCPClient
					require.NoError(t, db.Where("client_id = ?", clientID).First(&client).Error)
					return client.ID
				}
				createRows(t, db, &[]tables.TableVirtualKeyMCPConfig{
					{VirtualKeyID: "vk-1", MCPClientID: clientRow("docs")},
					{VirtualKeyID: "vk-2", MCPClientID: clientRow("docs")},
					{VirtualKeyID: "vk-3", MCPClientID: clientRow("search")},
				})
			},
			del: func(ctx context.Context, s *RDBConfigStore, tx ...*gorm.DB) (schemas.DeleteResult, error) {
				return s.DeleteMCPClientConfig(ctx, "docs", tx...)
			},
			missing: func(ctx context.Context, s *RDBConfigStore) (schemas.DeleteResult, error) {
				return s.DeleteMCPClientConfig(ctx, "missing")
			},
			want: schemas.DeleteResult{Holders: vkRefs("vk-1", "vk-2")},
		},
		{
			name: "DeleteRelay",
			seed: func(t *testing.T, ctx context.Context, s *RDBConfigStore) {
				require.NoError(t, s.CreateRelay(ctx, testRelay("tavily"), ""))
				require.NoError(t, s.CreateRelay(ctx, testRelay("exa"), ""))
			},
			link: func(t *testing.T, db *gorm.DB) {
				now := time.Now().UTC()
				createRows(t, db, &[]tables.TableVirtualKeyRelayGrant{
					{VirtualKeyID: "vk-1", RelayName: "tavily", CreatedAt: now},
					{VirtualKeyID: "vk-2", RelayName: "tavily", CreatedAt: now},
					{VirtualKeyID: "vk-3", RelayName: "exa", CreatedAt: now},
				})
			},
			del: func(ctx context.Context, s *RDBConfigStore, tx ...*gorm.DB) (schemas.DeleteResult, error) {
				return s.DeleteRelay(ctx, "tavily", tx...)
			},
			missing: func(ctx context.Context, s *RDBConfigStore) (schemas.DeleteResult, error) {
				return s.DeleteRelay(ctx, "missing")
			},
			want: schemas.DeleteResult{Holders: vkRefs("vk-1", "vk-2")},
		},
		{
			name: "DeleteAgentRegistration",
			seed: func(t *testing.T, ctx context.Context, s *RDBConfigStore) {
				for _, name := range []string{"planner", "writer"} {
					require.NoError(t, s.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: name, AgentCardURL: "https://" + name + ".example.com", Enabled: true}))
				}
			},
			link: func(t *testing.T, db *gorm.DB) {
				now := time.Now().UTC()
				createRows(t, db, &[]tables.TableVirtualKeyAgentGrant{
					{VirtualKeyID: "vk-1", AgentName: "planner", CreatedAt: now},
					{VirtualKeyID: "vk-2", AgentName: "planner", CreatedAt: now},
					{VirtualKeyID: "vk-3", AgentName: "writer", CreatedAt: now},
				})
			},
			del: func(ctx context.Context, s *RDBConfigStore, tx ...*gorm.DB) (schemas.DeleteResult, error) {
				return s.DeleteAgentRegistration(ctx, "planner", tx...)
			},
			missing: func(ctx context.Context, s *RDBConfigStore) (schemas.DeleteResult, error) {
				return s.DeleteAgentRegistration(ctx, "missing")
			},
			want: schemas.DeleteResult{Holders: vkRefs("vk-1", "vk-2")},
		},
		{
			name: "DeleteVirtualMCP",
			seed: func(t *testing.T, ctx context.Context, s *RDBConfigStore) {
				require.NoError(t, s.CreateVirtualMCP(ctx, &tables.TableVirtualMCP{ID: 7, Name: "eng", Enabled: true}))
				require.NoError(t, s.CreateVirtualMCP(ctx, &tables.TableVirtualMCP{ID: 8, Name: "ops", Enabled: true}))
			},
			link: func(t *testing.T, db *gorm.DB) {
				createRows(t, db, &[]tables.TableVirtualKeyVirtualMCP{
					{VirtualMCPID: 7, VirtualKeyID: "vk-1"},
					{VirtualMCPID: 7, VirtualKeyID: "vk-2"},
					{VirtualMCPID: 8, VirtualKeyID: "vk-3"},
				})
			},
			del: func(ctx context.Context, s *RDBConfigStore, tx ...*gorm.DB) (schemas.DeleteResult, error) {
				return s.DeleteVirtualMCP(ctx, 7, tx...)
			},
			missing: func(ctx context.Context, s *RDBConfigStore) (schemas.DeleteResult, error) {
				return s.DeleteVirtualMCP(ctx, 999)
			},
			want: schemas.DeleteResult{Holders: vkRefs("vk-1", "vk-2")},
		},
		{
			name: "DeleteTeam",
			seed: func(t *testing.T, ctx context.Context, s *RDBConfigStore) {
				require.NoError(t, s.CreateTeam(ctx, &tables.TableTeam{ID: "team-1", Name: "one"}))
				seedVirtualKeys(t, ctx, s, "vk-1", "vk-2", "vk-3")
			},
			link: func(t *testing.T, db *gorm.DB) {
				require.NoError(t, db.Model(&tables.TableVirtualKey{}).Where("id IN ?", []string{"vk-1", "vk-2"}).UpdateColumn("team_id", "team-1").Error)
			},
			del: func(ctx context.Context, s *RDBConfigStore, tx ...*gorm.DB) (schemas.DeleteResult, error) {
				return s.DeleteTeam(ctx, "team-1", tx...)
			},
			missing: func(ctx context.Context, s *RDBConfigStore) (schemas.DeleteResult, error) {
				return s.DeleteTeam(ctx, "missing")
			},
			want: schemas.DeleteResult{Holders: vkRefs("vk-1", "vk-2")},
		},
		{
			name: "DeleteCustomer",
			seed: func(t *testing.T, ctx context.Context, s *RDBConfigStore) {
				require.NoError(t, s.CreateCustomer(ctx, &tables.TableCustomer{ID: "cust-1", Name: "one"}))
				require.NoError(t, s.CreateTeam(ctx, &tables.TableTeam{ID: "team-1", Name: "one"}))
				require.NoError(t, s.CreateTeam(ctx, &tables.TableTeam{ID: "team-2", Name: "two"}))
				seedVirtualKeys(t, ctx, s, "vk-1", "vk-2")
			},
			link: func(t *testing.T, db *gorm.DB) {
				require.NoError(t, db.Model(&tables.TableTeam{}).Where("id = ?", "team-1").UpdateColumn("customer_id", "cust-1").Error)
				require.NoError(t, db.Model(&tables.TableVirtualKey{}).Where("id = ?", "vk-1").UpdateColumn("customer_id", "cust-1").Error)
			},
			del: func(ctx context.Context, s *RDBConfigStore, tx ...*gorm.DB) (schemas.DeleteResult, error) {
				return s.DeleteCustomer(ctx, "cust-1", tx...)
			},
			missing: func(ctx context.Context, s *RDBConfigStore) (schemas.DeleteResult, error) {
				return s.DeleteCustomer(ctx, "missing")
			},
			want: schemas.DeleteResult{Holders: append(recordRefs(RecordKindTeam, "team-1"), vkRefs("vk-1")...)},
		},
		{
			name: "DeleteFolder",
			seed: func(t *testing.T, ctx context.Context, s *RDBConfigStore) {
				require.NoError(t, s.CreateFolder(ctx, &tables.TableFolder{ID: "folder-1", Name: "one"}))
			},
			link: func(t *testing.T, db *gorm.DB) {
				now := time.Now().UTC()
				createRows(t, db, &[]tables.TablePrompt{
					{ID: "p-1", Name: "one", FolderID: schemas.Ptr("folder-1"), CreatedAt: now, UpdatedAt: now},
					{ID: "p-2", Name: "two", FolderID: schemas.Ptr("folder-1"), CreatedAt: now, UpdatedAt: now},
					{ID: "p-3", Name: "three", CreatedAt: now, UpdatedAt: now},
				})
			},
			del: func(ctx context.Context, s *RDBConfigStore, tx ...*gorm.DB) (schemas.DeleteResult, error) {
				return s.DeleteFolder(ctx, "folder-1", tx...)
			},
			missing: func(ctx context.Context, s *RDBConfigStore) (schemas.DeleteResult, error) {
				return s.DeleteFolder(ctx, "missing")
			},
			want: schemas.DeleteResult{Removed: recordRefs(RecordKindPrompt, "p-1", "p-2")},
		},
		{
			name: "DeletePromptVersion",
			seed: func(t *testing.T, ctx context.Context, s *RDBConfigStore) {
				require.NoError(t, s.CreatePrompt(ctx, &tables.TablePrompt{ID: "p-1", Name: "one"}))
			},
			link: func(t *testing.T, db *gorm.DB) {
				createRows(t, db, &tables.TablePromptVersion{ID: 7, PromptID: "p-1", VersionNumber: 1, IsLatest: true, CreatedAt: time.Now().UTC()})
			},
			del: func(ctx context.Context, s *RDBConfigStore, tx ...*gorm.DB) (schemas.DeleteResult, error) {
				return s.DeletePromptVersion(ctx, 7, tx...)
			},
			missing: func(ctx context.Context, s *RDBConfigStore) (schemas.DeleteResult, error) {
				return s.DeletePromptVersion(ctx, 999)
			},
			want: schemas.DeleteResult{Holders: recordRefs(RecordKindPrompt, "p-1")},
		},
	}
}

// TestDeletesReturnTheirHoldersAndRemovedRows checks every config-store delete that returns a
// schemas.DeleteResult: it names each record that referred to the deleted row and stays (Holders)
// and each row deleted with it that memory cannot reach through a link (Removed), read in the
// delete's own transaction or in the caller's, where rows written earlier in that transaction
// count too; and a row that does not exist is ErrNotFound with nothing named.
func TestDeletesReturnTheirHoldersAndRemovedRows(t *testing.T) {
	for _, tc := range deleteContractCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("own transaction", func(t *testing.T) {
				ctx := context.Background()
				s := setupRDBTestStore(t)
				tc.seed(t, ctx, s)
				tc.link(t, s.DB().WithContext(ctx))
				got, err := tc.del(ctx, s)
				require.NoError(t, err)
				assert.ElementsMatch(t, tc.want.Holders, got.Holders, "holders")
				assert.ElementsMatch(t, tc.want.Removed, got.Removed, "removed")
			})
			t.Run("caller transaction", func(t *testing.T) {
				ctx := context.Background()
				s := setupRDBTestStore(t)
				tc.seed(t, ctx, s)
				var got schemas.DeleteResult
				err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
					tc.link(t, tx)
					var err error
					got, err = tc.del(ctx, s, tx)
					return err
				})
				require.NoError(t, err)
				assert.ElementsMatch(t, tc.want.Holders, got.Holders, "holders")
				assert.ElementsMatch(t, tc.want.Removed, got.Removed, "removed")
			})
			t.Run("missing row", func(t *testing.T) {
				ctx := context.Background()
				s := setupRDBTestStore(t)
				tc.seed(t, ctx, s)
				got, err := tc.missing(ctx, s)
				require.ErrorIs(t, err, ErrNotFound)
				assert.Empty(t, got.Holders)
				assert.Empty(t, got.Removed)
			})
		})
	}
}
