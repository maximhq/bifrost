package registry

import (
	"context"
	"fmt"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
)

// Agent is one agent-gateway registration, keyed by its name, as its row stores it: the upstream
// it fronts, how it authenticates there, with its credentials decrypted, whether it is enabled and
// whether it is open to every identified caller without a grant. Its grants (VirtualKeyIDs) are not
// read: governance reads them from each virtual key. Records are shared: readers never change them,
// and the account serves the embedded registration as it is. A disabled registration keeps its
// record, so a refresh that reads it disabled replaces the enabled one. A registration stored in a
// form this version cannot read (a secret that does not decrypt, a value that does not decode) fails
// every read of it with configstore.ErrConfigUnreadable naming it: the boot load and a refresh of the
// whole kind fail, and a refresh of it by name fails and keeps its record.
type Agent struct {
	schemas.AgentRegistration
}

// AgentName is an agent record's primary key.
func AgentName(a *Agent) string { return a.Name }

// AgentsAllowedByDefault is the index of the enabled agents allowed by default, all under
// AllowedByDefaultKey, so a request can ask whether any agent is open to every identified caller
// without ranging over the registrations.
const AgentsAllowedByDefault = "allowed_by_default"

// AllowedByDefaultKey is the one key AgentsAllowedByDefault holds.
const AllowedByDefaultKey = "true"

// AgentAllowedByDefault indexes an enabled agent allowed by default under AllowedByDefaultKey, and
// any other agent under no key.
func AgentAllowedByDefault(a *Agent) []string {
	if a.Enabled && a.AllowByDefault {
		return []string{AllowedByDefaultKey}
	}
	return nil
}

// AgentsPage reads up to limit registrations named after the cursor, in name order, and returns the
// next cursor, "" after the last page. A registration this version cannot read fails the read.
func AgentsPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]*Agent, string, error) {
	recs, err := readAgents(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where("name > ?", after).Order("name").Limit(limit) })
	if err != nil || len(recs) < limit {
		return recs, "", err
	}
	return recs, recs[len(recs)-1].Name, nil
}

// AgentsByName reads the named registrations; a name with no row is left out, and a registration
// this version cannot read fails the read, as reading it from the config store does.
func AgentsByName(ctx context.Context, db *gorm.DB, names []string) ([]*Agent, error) {
	return readAgents(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where(queryscope.InStrings(q, "name", names)) })
}

// readAgents reads the registrations where selects, building each record as the config store's
// GetAgentRegistration builds the registration, without its grants: the row's AfterFind decrypts its
// secrets. The rows are read without their hooks, so a registration that does not decrypt or decode
// fails the read naming it, with configstore.ErrConfigUnreadable, rather than with the bare error the
// hook or the read would give.
func readAgents(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB) ([]*Agent, error) {
	var rows []tables.TableAgentRegistration
	if err := where(db.WithContext(ctx).Session(&gorm.Session{SkipHooks: true})).Find(&rows).Error; err != nil {
		return nil, undecodableAgent(ctx, db, where, err)
	}
	out := make([]*Agent, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		if err := row.AfterFind(nil); err != nil {
			return nil, unreadableAgent(row.Name, err)
		}
		out = append(out, &Agent{AgentRegistration: schemas.AgentRegistration{
			Name:                                   row.Name,
			AgentCardURL:                           row.AgentCardURL,
			Enabled:                                row.Enabled,
			AllowByDefault:                         row.AllowByDefault,
			ForwardAcceptedCredential:              row.ForwardAcceptedCredential,
			ForwardAcceptedCredentialOverridesAuth: row.ForwardAcceptedCredentialOverridesAuth,
			DiscoveryAuth:                          row.DiscoveryAuth,
			RuntimeAuth:                            row.RuntimeAuth,
			CredentialOrigins:                      row.CredentialOrigins,
			RequirePublicTarget:                    row.RequirePublicTarget,
			ConfigHash:                             row.ConfigHash,
			CreatedAt:                              row.CreatedAt,
			UpdatedAt:                              row.UpdatedAt,
		}})
	}
	return out, nil
}

// undecodableAgent returns the error a read of the registrations where selects fails with, given
// the read's own error. A stored JSON value that does not decode fails the read of every
// registration read with it, so the registrations are then read one by one to name the one whose
// value does not decode; any other failure is returned as it is.
func undecodableAgent(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB, err error) error {
	if !isDecodeError(err) {
		return err
	}
	var names []string
	if where(db.WithContext(ctx).Model(&tables.TableAgentRegistration{})).Pluck("name", &names).Error != nil {
		return err
	}
	for _, name := range names {
		var row tables.TableAgentRegistration
		if rowErr := db.WithContext(ctx).Session(&gorm.Session{SkipHooks: true}).Where("name = ?", name).Take(&row).Error; isDecodeError(rowErr) {
			return unreadableAgent(name, rowErr)
		}
	}
	return err
}

// unreadableAgent is the error a read fails with for a registration stored in a form this version
// cannot read, naming it.
func unreadableAgent(name string, err error) error {
	return fmt.Errorf("agent %q: %w: %w", name, configstore.ErrConfigUnreadable, err)
}
