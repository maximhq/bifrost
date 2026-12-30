package routers

import "slices"

// Only these fields participate in the migration. Both formats edit the
// original entries so unrelated role fields and permissions survive.
type declaredRole struct {
	Name        string            `json:"name"`
	DAC         string            `json:"dac"`
	EntityDAC   map[string]string `json:"entity_dac"`
	Permissions []struct {
		Resource  string `json:"resource"`
		Operation string `json:"operation"`
	} `json:"permissions"`
}

type roleEdit struct {
	index  int
	rename []int  // permission indexes
	drop   []int  // duplicate permissions, removed from the end
	scope  string // new Routers override, empty to keep the existing one
}

// planRoles mirrors Enterprise's copyRoutingRulesScopesToRouters. Resolve
// scopes against the grants the role held before merging its permissions.
func planRoles(roles []declaredRole) []roleEdit {
	var edits []roleEdit
	for i, role := range roles {
		edit := roleEdit{index: i}
		seen := make(map[string]bool)
		var rules, routers bool
		for j, p := range role.Permissions {
			switch p.Resource {
			case "RoutingRules":
				rules = true
			case "Routers":
				routers = true
			default:
				continue
			}
			if seen[p.Operation] {
				edit.drop = append(edit.drop, j)
			} else if p.Resource == "RoutingRules" {
				edit.rename = append(edit.rename, j)
			}
			seen[p.Operation] = true
		}
		if _, legacy := role.EntityDAC["RoutingRules"]; !rules && !legacy {
			continue
		}
		slices.Reverse(edit.drop) // Keep earlier permission indexes valid during deletion.
		if rules {
			ruleScope, routerScope := role.scope("RoutingRules"), role.scope("Routers")
			want := ruleScope
			if routers && ruleScope != routerScope {
				// Team, business unit and customer scopes are incomparable.
				// Only own-data is contained in all three.
				switch {
				case ruleScope == "all-data":
					want = routerScope
				case routerScope != "all-data":
					want = "own-data"
				}
			}
			if want != routerScope {
				edit.scope = want
			}
		}
		edits = append(edits, edit)
	}
	return edits
}

func (role declaredRole) scope(resource string) string {
	scope, ok := role.EntityDAC[resource]
	if !ok {
		scope = role.DAC
		if scope == "" {
			return "all-data"
		}
	}
	switch scope {
	case "all-data", "team-data", "business-unit-data", "customer-data", "own-data":
		return scope
	default:
		return "own-data"
	}
}
