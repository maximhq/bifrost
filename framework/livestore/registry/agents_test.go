package registry

import (
	"context"
	"errors"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestAgentsPageAndByID checks that agent pages walk every registration in ID order with its name
// and its enabled and allow-by-default flags, that a disabled registration is still read, and that
// an ID with no row is left out.
func TestAgentsPageAndByID(t *testing.T) {
	ctx := context.Background()
	db := newProviderDB(t, nil).DB()
	for _, a := range []*tables.TableAgentRegistration{
		{ID: "agent-3", Name: "alpha", AgentCardURL: "https://alpha.example/card", Enabled: true},
		{ID: "agent-1", Name: "gamma", AgentCardURL: "https://gamma.example/card", Enabled: true, AllowByDefault: true},
		{ID: "agent-2", Name: "beta", AgentCardURL: "https://beta.example/card", Enabled: true},
	} {
		require.NoError(t, db.Create(a).Error)
	}
	require.NoError(t, db.Model(&tables.TableAgentRegistration{}).Where("name = ?", "beta").Update("enabled", false).Error)

	type policy struct {
		ID, Name                string
		Enabled, AllowByDefault bool
	}
	var got []policy
	after := ""
	for {
		rows, next, err := AgentsPage(ctx, db, after, 2)
		require.NoError(t, err)
		for _, a := range rows {
			got = append(got, policy{ID: AgentID(a), Name: a.Name, Enabled: a.Enabled, AllowByDefault: a.AllowByDefault})
		}
		if next == "" {
			break
		}
		after = next
	}
	require.Equal(t, []policy{
		{ID: "agent-1", Name: "gamma", Enabled: true, AllowByDefault: true},
		{ID: "agent-2", Name: "beta"},
		{ID: "agent-3", Name: "alpha", Enabled: true},
	}, got)

	rows, err := AgentsByID(ctx, db, []string{"agent-3", "gone"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "alpha", rows[0].Name)
}

// TestAgentRecordCarriesTheRegistration checks that an agent record carries the registration its
// row stores, with the credentials the runtime authenticates with, so the account can serve it as
// it is.
func TestAgentRecordCarriesTheRegistration(t *testing.T) {
	ctx := context.Background()
	db := newProviderDB(t, nil).DB()
	runtimeAuth := &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeHeaders, Headers: map[string]schemas.SecretVar{"Authorization": *schemas.NewSecretVar("Bearer upstream-secret")}}
	require.NoError(t, db.Create(&tables.TableAgentRegistration{
		ID: "agent-1", Name: "alpha", AgentCardURL: "https://alpha.example/card", Enabled: true,
		ForwardAcceptedCredential: true, RuntimeAuth: runtimeAuth, CredentialOrigins: []string{"https://alpha.example"},
	}).Error)

	rows, err := AgentsByID(ctx, db, []string{"agent-1"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	reg := rows[0].AgentRegistration
	require.Equal(t, "https://alpha.example/card", reg.AgentCardURL)
	require.True(t, reg.ForwardAcceptedCredential)
	require.Equal(t, []string{"https://alpha.example"}, reg.CredentialOrigins)
	require.NotNil(t, reg.RuntimeAuth)
	header := reg.RuntimeAuth.Headers["Authorization"]
	require.Equal(t, "Bearer upstream-secret", header.GetValue())
	require.False(t, reg.CreatedAt.IsZero())
}

// TestAnAgentStoredUnreadableFailsEveryReadOfIt checks that a registration this version cannot read,
// one whose secret does not decrypt or one whose stored value does not decode, fails every page and
// by-ID read that reaches it with configstore.ErrConfigUnreadable naming it, while a read that does
// not reach it loads the others, and that a read the database cannot answer fails with its own error.
func TestAnAgentStoredUnreadableFailsEveryReadOfIt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt func(db *gorm.DB) error
	}{
		{name: "a secret that does not decrypt", corrupt: func(db *gorm.DB) error {
			// A secret marked encrypted that is not ciphertext, which no key decrypts.
			undecryptable := &schemas.UpstreamAuth{Type: schemas.MCPAuthTypeHeaders, Headers: map[string]schemas.SecretVar{"Authorization": *schemas.NewSecretVar("Bearer not ciphertext")}}
			return db.Session(&gorm.Session{SkipHooks: true}).Model(&tables.TableAgentRegistration{}).Where("name = ?", "beta").
				Select("runtime_auth", "encryption_status").
				Updates(&tables.TableAgentRegistration{RuntimeAuth: undecryptable, EncryptionStatus: tables.EncryptionStatusEncrypted}).Error
		}},
		{name: "a value that does not decode", corrupt: func(db *gorm.DB) error {
			// An object where the credential origins hold a list of strings.
			return db.Model(&tables.TableAgentRegistration{}).Where("name = ?", "beta").UpdateColumn("credential_origins", gorm.Expr("?", `{"origin":"header"}`)).Error
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := newProviderDB(t, nil).DB()
			for _, name := range []string{"alpha", "beta", "gamma"} {
				require.NoError(t, db.Create(&tables.TableAgentRegistration{ID: "id-" + name, Name: name, AgentCardURL: "https://" + name + ".example/card", Enabled: true}).Error)
			}
			require.NoError(t, tc.corrupt(db))

			for _, limit := range []int{1, 2, 10} {
				after := ""
				var err error
				for {
					var rows []*Agent
					var next string
					rows, next, err = AgentsPage(ctx, db, after, limit)
					if err != nil || next == "" || len(rows) == 0 {
						break
					}
					after = next
				}
				require.ErrorIs(t, err, configstore.ErrConfigUnreadable, "limit %d", limit)
				require.Contains(t, err.Error(), `"beta"`, "limit %d: the error names the agent", limit)
			}
			_, err := AgentsByID(ctx, db, []string{"id-alpha", "id-beta"})
			require.ErrorIs(t, err, configstore.ErrConfigUnreadable)
			require.Contains(t, err.Error(), `"beta"`, "the error names the agent")

			rows, err := AgentsByID(ctx, db, []string{"id-alpha", "id-gamma"})
			require.NoError(t, err, "a read that does not reach the agent loads the others")
			require.Len(t, rows, 2)

			failing := errors.New("database is closed")
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:agent_reads_fail", func(tx *gorm.DB) {
				if tx.Statement.Table == (tables.TableAgentRegistration{}).TableName() {
					_ = tx.AddError(failing)
				}
			}))
			_, err = AgentsByID(ctx, db, []string{"id-alpha", "id-beta"})
			require.ErrorIs(t, err, failing, "a read the database cannot answer fails with its error")
			require.NotErrorIs(t, err, configstore.ErrConfigUnreadable)
			_, _, err = AgentsPage(ctx, db, "", 10)
			require.ErrorIs(t, err, failing, "a read the database cannot answer fails the page with its error")
		})
	}
}
