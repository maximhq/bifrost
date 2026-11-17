package governance

import "github.com/maximhq/bifrost/framework/entitygraph"

// EntityGraph returns the organization as entity types and record links: the snapshot the live store
// keeps current from teams and any part a deployment adds. It is never nil and must be treated as
// read-only. Charging and attribution do not read it yet.
func (gs *LocalGovernanceStore) EntityGraph() *entitygraph.Graph { return gs.live.Views.EntityGraph() }
