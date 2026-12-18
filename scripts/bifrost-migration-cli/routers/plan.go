package routers

import (
	"fmt"
	"sort"
	"strings"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
)

// document is a config.json or Helm values file being migrated.
type document interface {
	declared() *declared
	// apply returns the file with p applied: the routing rules and Complexity Router settings
	// removed, p's routers added to the model routers and the moved routers' priorities changed.
	// Everything else is kept as it was written.
	apply(p *plan) ([]byte, error)
	// renderRouters returns routers alone, in the file's format, for --print.
	renderRouters(routers []configstore.ModelRouter) ([]byte, error)
}

// declared is what a file declares that the migration reads.
type declared struct {
	roles           []declaredRole
	rulesKey        string // where the file keeps its routing rules, for the report
	complexityKey   string // where it keeps the Complexity Router settings
	routersKey      string // where it keeps model routers
	hasRoutingRules bool   // the routing rules key is present, even empty
	hasComplexity   bool   // the Complexity Router settings key is present, even null
	rules           []tables.TableRoutingRule
	complexity      *configstore.ComplexityAnalyzerConfig
	routers         []declaredRouter    // the model routers already declared, in file order
	hasRouters      bool                // the file declares a model router list, which the gateway reconciles the stored routers to
	sourceOfTruth   bool                // the file makes config.json the source of truth
	store           *configstore.Config // config.json's config_store section; nil when absent
	storeDisabled   bool                // config_store is present and turned off
}

// declaredRouter is a model router the file already declares.
type declaredRouter struct {
	id             string
	routing        *configstore.ModelRouterRouting // nil when the entry declares no routing
	tierBoundaries bool                            // the entry sets tier_boundaries, which v3.0.0 removed
}

// stored is what a config store holds for the migration.
type stored struct {
	migrated bool                      // routing_rules_to_model_routers has run on it
	rules    []tables.TableRoutingRule // every stored routing rule
	routers  []configstore.ModelRouter // the routers made from rules: the migration's plan, or the ones it made
	all      []configstore.ModelRouter // every router's id and routing as stored now
	moved    map[string]int            // before the migration: the priority it moves each existing router to
	leftOut  []configstore.LeftOutModelRouter
	notes    []configstore.RoutingRuleMigrationNote
	keys     []storedKey
	lines    []string // what reading the store found worth reporting
}

// storedKey is a provider key, which a rule may name instead of giving its id.
type storedKey struct {
	Provider string
	Name     string
	KeyID    string
}

// plan is what the migration does to a file.
type plan struct {
	roles            []roleEdit
	routers          []configstore.ModelRouter // to add under the model routers, in order
	moved            map[int]int               // index of a declared router -> the priority its routing moves to
	previousPriority map[int]int               // original file priority for a split-mode move
	tierBoundaries   []int                     // indexes of the declared routers whose tier_boundaries is removed
	lines            []string                  // the report
}

// removeTierBoundaries plans the removal of tier_boundaries from every declared router that sets
// it: v3.0.0 removed the key, and a gateway refuses a file that still sets it.
func (p *plan) removeTierBoundaries(decl *declared) {
	for i, router := range decl.routers {
		if !router.tierBoundaries {
			continue
		}
		p.tierBoundaries = append(p.tierBoundaries, i)
		p.add("REMOVE %s[%d].tier_boundaries (model router %q): v3.0.0 removed it, and no classifier read it", decl.routersKey, i, router.id)
	}
}

// setsTierBoundaries reports whether a declared router sets tier_boundaries.
func (d *declared) setsTierBoundaries() bool {
	for _, router := range d.routers {
		if router.tierBoundaries {
			return true
		}
	}
	return false
}

func (p *plan) add(format string, args ...any) {
	p.lines = append(p.lines, fmt.Sprintf(format, args...))
}

// normalizeRule gives a file rule the scope the gateway gave it on load: global when it names
// none, with no scope id when global.
func normalizeRule(rule tables.TableRoutingRule) tables.TableRoutingRule {
	if rule.Scope == "" {
		rule.Scope = "global"
	}
	if rule.Scope == "global" {
		rule.ScopeID = nil
	}
	return rule
}

// ruleNameKey is how the gateway matched a rule declared without an id to the stored rule it
// became: by scope, scope id and name.
func ruleNameKey(rule tables.TableRoutingRule) string {
	scopeID := ""
	if rule.ScopeID != nil {
		scopeID = *rule.ScopeID
	}
	return rule.Scope + "\x00" + scopeID + "\x00" + rule.Name
}

func ruleLabel(rule tables.TableRoutingRule) string {
	if rule.ID == "" {
		return fmt.Sprintf("%q (no id)", rule.Name)
	}
	return fmt.Sprintf("%q (%s)", rule.Name, rule.ID)
}

func sameScope(a, b *configstore.ModelRouterRouting) bool {
	idA, idB := "", ""
	if a.ScopeID != nil {
		idA = *a.ScopeID
	}
	if b.ScopeID != nil {
		idB = *b.ScopeID
	}
	return a.Scope == b.Scope && idA == idB
}

// keyLookup finds a stored key's id by provider and name, as the gateway resolved a rule's
// provider_key_name: the provider as written first, then ignoring case.
type keyLookup struct {
	exact map[string]string
	fold  map[string]string
}

func newKeyLookup(keys []storedKey) keyLookup {
	k := keyLookup{exact: make(map[string]string, len(keys)), fold: make(map[string]string, len(keys))}
	for _, key := range keys {
		k.exact[key.Provider+"\x00"+key.Name] = key.KeyID
		k.fold[strings.ToLower(key.Provider)+"\x00"+key.Name] = key.KeyID
	}
	return k
}

func (k keyLookup) id(provider, name string) (string, bool) {
	if id, ok := k.exact[provider+"\x00"+name]; ok {
		return id, true
	}
	id, ok := k.fold[strings.ToLower(provider)+"\x00"+name]
	return id, ok
}

// resolveKeyNames returns rule with each provider_key_name of its targets and fallbacks replaced by
// the key id it names, as the gateway did before saving it, and the names it replaced by key id.
// unresolved lists the names no stored key has.
func resolveKeyNames(rule tables.TableRoutingRule, keys keyLookup) (resolved tables.TableRoutingRule, names map[string]string, unresolved []string) {
	resolved = rule
	names = map[string]string{}
	resolved.Targets = make([]tables.TableRoutingTarget, len(rule.Targets))
	for i, target := range rule.Targets {
		if target.ProviderKeyName != nil && strings.TrimSpace(*target.ProviderKeyName) != "" {
			name := strings.TrimSpace(*target.ProviderKeyName)
			provider := ""
			if target.Provider != nil {
				provider = strings.TrimSpace(*target.Provider)
			}
			if id, ok := keys.id(provider, name); ok {
				target.KeyID = &id
				names[id] = name
			} else {
				unresolved = append(unresolved, provider+"/"+name)
			}
		}
		target.ProviderKeyName = nil
		resolved.Targets[i] = target
	}
	resolved.ParsedFallbacks = make([]tables.RoutingFallback, len(rule.ParsedFallbacks))
	for i, fallback := range rule.ParsedFallbacks {
		if fallback.ProviderKeyName != nil && strings.TrimSpace(*fallback.ProviderKeyName) != "" {
			name := strings.TrimSpace(*fallback.ProviderKeyName)
			if id, ok := keys.id(string(fallback.Provider), name); ok {
				fallback.KeyID = id
				names[id] = name
			} else {
				unresolved = append(unresolved, string(fallback.Provider)+"/"+name)
			}
		}
		fallback.ProviderKeyName = nil
		resolved.ParsedFallbacks[i] = fallback
	}
	if len(rule.ParsedFallbacks) == 0 {
		resolved.ParsedFallbacks = rule.ParsedFallbacks
	}
	return resolved, names, unresolved
}

// planFromStore plans the migration of a file whose rules the config store holds: each rule the
// file declares is found among the stored rules, by id or, for a rule declared without one, by its
// scope and name, and the routers made from those stored rules are the ones written.
func planFromStore(decl *declared, st *stored) (*plan, error) {
	p := &plan{moved: map[int]int{}, previousPriority: map[int]int{}}
	p.lines = append(p.lines, st.lines...)
	if st.migrated {
		p.add("NOTE the config store has been upgraded already: the routers below are the ones the upgrade made, as they are now")
	} else {
		p.add("NOTE the config store has not been upgraded yet: the routers below are the ones the upgrade will make from it as it is now, so change no rule before upgrading")
	}

	byID := make(map[string]*tables.TableRoutingRule, len(st.rules))
	for i := range st.rules {
		byID[st.rules[i].ID] = &st.rules[i]
	}
	claimed := map[string]bool{}
	for _, rule := range decl.rules {
		if rule.ID != "" {
			claimed[rule.ID] = true
		}
	}
	byName := map[string][]*tables.TableRoutingRule{}
	for i := range st.rules {
		if !claimed[st.rules[i].ID] {
			key := ruleNameKey(st.rules[i])
			byName[key] = append(byName[key], &st.rules[i])
		}
	}
	keys := newKeyLookup(st.keys)

	matched := map[string]bool{}
	var order []string                         // the matched stored rule ids, in file order
	labels := map[string]string{}              // stored rule id -> how the file names it
	keyNames := map[string]map[string]string{} // stored rule id -> key id -> the name the file gives it
	for _, fileRule := range decl.rules {
		rule := normalizeRule(fileRule)
		label := ruleLabel(rule)
		var match *tables.TableRoutingRule
		if rule.ID != "" {
			match = byID[rule.ID]
		} else if candidates := byName[ruleNameKey(rule)]; len(candidates) == 1 {
			match = candidates[0]
		} else if len(candidates) > 1 {
			p.add("SKIP rule %s: %d stored rules have its name in its scope, and the file gives no id to tell them apart, so no router is written for it", label, len(candidates))
			continue
		}
		if match == nil {
			p.add("SKIP rule %s is not in the config store: the gateway never loaded it, so it routes nothing and no router is written for it", label)
			continue
		}
		if matched[match.ID] {
			p.add("SKIP rule %s: the file declares stored rule %q more than once; it is written once", label, match.ID)
			continue
		}
		matched[match.ID] = true
		order = append(order, match.ID)
		labels[match.ID] = label
		resolved, names, unresolved := resolveKeyNames(rule, keys)
		if len(names) > 0 {
			keyNames[match.ID] = names
		}
		if len(unresolved) > 0 {
			p.add("WARN rule %s names provider keys the config store does not have (%s); its routers keep the keys the stored rule has", label, strings.Join(unresolved, ", "))
			continue
		}
		if match.ConfigHash != "" {
			if hash, err := configstore.GenerateRoutingRuleHash(resolved); err == nil && hash != match.ConfigHash {
				p.add("WARN rule %s in the file differs from the one in the config store, which is what the gateway routes by: its routers follow the stored rule. Edit them after the upgrade if the file's version is the one you want", label)
			}
		}
	}

	declaredIDs := map[string]bool{}
	for _, router := range decl.routers {
		declaredIDs[strings.TrimSpace(router.id)] = true
	}
	withRouter := map[string]bool{}
	for _, router := range st.routers {
		var mine, others []string
		for _, id := range router.Meta.RoutingRuleIDs {
			if matched[id] {
				mine = append(mine, id)
			} else {
				others = append(others, id)
			}
		}
		if len(mine) == 0 {
			continue
		}
		for _, id := range mine {
			withRouter[id] = true
		}
		if declaredIDs[router.ID] {
			p.add("NOTE router %q is already declared under %s and is left as it is", router.ID, decl.routersKey)
			continue
		}
		names := map[string]string{}
		ruleLabels := make([]string, 0, len(mine))
		for _, id := range mine {
			for keyID, name := range keyNames[id] {
				names[keyID] = name
			}
			ruleLabels = append(ruleLabels, labels[id])
		}
		p.routers = append(p.routers, outputRouter(router, names))
		p.add("PLAN rule %s -> %s router %q", strings.Join(ruleLabels, " + "), tables.NormalizeModelRouterMode(router.Mode), router.ID)
		if len(others) > 0 {
			p.add("NOTE router %q also routes for stored rules the file does not declare (%s), as the upgrade made one router for them", router.ID, strings.Join(others, ", "))
		}
	}
	notes := map[string]configstore.RoutingRuleMigrationNote{}
	for _, note := range st.notes {
		notes[note.RuleID] = note
	}
	for _, id := range order {
		note := notes[id]
		for _, adjusted := range note.Adjusted {
			p.add("NOTE rule %s: %s", labels[id], adjusted)
		}
		for _, flagged := range note.Flagged {
			p.add("WARN rule %s: %s", labels[id], flagged)
		}
		if !withRouter[id] && len(note.Flagged) == 0 {
			p.add("NOTE rule %s has no router in the config store: its router was deleted since the upgrade", labels[id])
		}
	}
	for _, left := range st.leftOut {
		p.add("WARN router %q made from the rules cannot be saved, so the upgrade leaves it out, and so does this file: %v", left.ID, left.Err)
	}

	groupSplitChains(p.routers, st.routers)
	planMoves(p, decl, st)

	if unmatched := len(st.rules) - len(matched); unmatched > 0 {
		p.add("NOTE %d rule(s) saved in the config store are not in this file; the routers made from them stay in the config store", unmatched)
	}
	addRemovals(p, decl)
	keepRoutersInStore(p, decl, st)
	return p, nil
}

// keepRoutersInStore leaves the routers made from the file's rules in the config store, where the
// upgrade makes them, and the file without a model router list, when the file makes config.json
// the source of truth and declares no routers: the gateway then leaves the stored routers alone,
// while a list would make it delete every stored router the list leaves out, except the ones made
// from rules that no file has declared.
func keepRoutersInStore(p *plan, decl *declared, st *stored) {
	if !decl.sourceOfTruth || decl.hasRouters || len(p.routers) == 0 {
		return
	}
	listed := make(map[string]bool, len(p.routers))
	for _, router := range p.routers {
		listed[router.ID] = true
	}
	fromRules := make(map[string]bool, len(st.routers))
	for _, router := range st.routers {
		if router.ConfigHash == "" {
			fromRules[router.ID] = true
		}
	}
	var deleted []string
	for _, router := range st.all {
		if !listed[router.ID] && !fromRules[router.ID] {
			deleted = append(deleted, fmt.Sprintf("%q", router.ID))
		}
	}
	if len(deleted) == 0 {
		return
	}
	p.add("KEEP the %d router(s) above in the config store, where the upgrade makes them, and add no %s to the file: the file makes config.json the source of truth and declares no model routers, so the gateway leaves the stored ones alone, and a list of these alone would make it delete %s. To manage the routers in the file, declare all of them under %s",
		len(p.routers), decl.routersKey, strings.Join(deleted, ", "), decl.routersKey)
	p.routers = nil
}

// planMoves gives each router the file declares with routing the priority the upgrade gives it,
// so the file does not put it back where it was: the upgrade moves every router of a scope that
// gets routers from rules after them, whether or not their priority was taken. Before the upgrade
// that is the priority in its plan; after, the priority stored for a router in such a scope.
func planMoves(p *plan, decl *declared, st *stored) {
	stored := make(map[string]*configstore.ModelRouterRouting, len(st.all))
	for i := range st.all {
		stored[st.all[i].ID] = st.all[i].Routing
	}
	ruleScopes := map[string]bool{}
	for _, router := range st.routers {
		if router.Routing != nil {
			ruleScopes[scopeKey(router.Routing)] = true
		}
	}
	for i, router := range decl.routers {
		if router.routing == nil {
			continue
		}
		id := strings.TrimSpace(router.id)
		now := stored[id]
		// The file's scope is read as the gateway reads it: a routing that names none is global,
		// and a global one has no scope id.
		file := *router.routing
		if now == nil || configstore.ValidateModelRouterRouting(&file) != nil || !sameScope(now, &file) {
			continue
		}
		to, ok := st.moved[id]
		if st.migrated {
			to, ok = now.Priority, ruleScopes[scopeKey(now)]
		}
		if !ok || to == router.routing.Priority {
			continue
		}
		p.moved[i] = to
		if !decl.sourceOfTruth {
			p.previousPriority[i] = router.routing.Priority
		}
		p.add("MOVE router %q: priority %d -> %d, after the routers made from rules in its scope, as the upgrade moves it", router.id, router.routing.Priority, to)
	}
}

// scopeKey groups routings by the scope they are tried in.
func scopeKey(routing *configstore.ModelRouterRouting) string {
	id := ""
	if routing.ScopeID != nil {
		id = *routing.ScopeID
	}
	return routing.Scope + "\x00" + id
}

// addRemovals reports the keys the file loses.
func addRemovals(p *plan, decl *declared) {
	if decl.hasRoutingRules {
		p.add("REMOVE %s (%d rule(s))", decl.rulesKey, len(decl.rules))
	}
	if decl.hasComplexity {
		classifiers := 0
		for _, router := range p.routers {
			if tables.NormalizeModelRouterMode(router.Mode) == tables.ModelRouterModeClassifier {
				classifiers++
			}
		}
		if classifiers > 0 {
			p.add("REMOVE %s (the %d classifier router(s) above carry the Complexity Router settings)", decl.complexityKey, classifiers)
		} else {
			p.add("REMOVE %s (no rule in the file reads complexity_tier, so nothing used it)", decl.complexityKey)
		}
	}
}

// fileKeyPrefix marks a key a file rule names by provider_key_name while the mapping runs, which
// keeps it apart from the rule's other targets as a key id would.
const fileKeyPrefix = "\x00provider_key_name\x00"

// planFromFile plans the migration of a file from the file alone, for a gateway whose config
// store keeps nothing between starts, or that has none: the routers are made from the file's rules
// and Complexity Router settings with the mapping the upgrade uses. A rule declared without an id
// gives its router its name as id.
func planFromFile(decl *declared) (*plan, error) {
	p := &plan{moved: map[int]int{}}
	taken := map[string]bool{"defaults": true}
	for _, router := range decl.routers {
		taken[strings.TrimSpace(router.id)] = true
	}
	for _, rule := range decl.rules {
		if id := strings.TrimSpace(rule.ID); id != "" {
			taken[id] = true
		}
	}
	names := map[string]string{}
	rules := make([]tables.TableRoutingRule, 0, len(decl.rules))
	for _, fileRule := range decl.rules {
		rule := normalizeRule(fileRule)
		if strings.TrimSpace(rule.ID) == "" {
			rule.ID = uniqueRuleID(rule, taken)
			taken[rule.ID] = true
			p.add("NOTE rule %q has no id: its router takes the id %q", rule.Name, rule.ID)
		}
		rule.Targets = append([]tables.TableRoutingTarget(nil), rule.Targets...)
		for i := range rule.Targets {
			target := &rule.Targets[i]
			if target.ProviderKeyName == nil || strings.TrimSpace(*target.ProviderKeyName) == "" {
				target.ProviderKeyName = nil
				continue
			}
			name := strings.TrimSpace(*target.ProviderKeyName)
			if target.KeyID == nil || strings.TrimSpace(*target.KeyID) == "" {
				provider := ""
				if target.Provider != nil {
					provider = *target.Provider
				}
				marker := fileKeyPrefix + provider + "\x00" + name
				target.KeyID = &marker
				names[marker] = name
			}
			target.ProviderKeyName = nil
		}
		rules = append(rules, rule)
	}

	var settings *configstore.ComplexityAnalyzerConfig
	if decl.complexity != nil {
		normalized := decl.complexity.Normalized()
		if err := normalized.Validate(); err != nil {
			p.add("WARN %s is not valid, so routers made from rules that read complexity_tier get the default phrases and no classifier settings, as the upgrade gives them: %v", decl.complexityKey, err)
		} else {
			settings = &normalized
		}
	}
	// Every declared router is passed, so no router made from a rule takes its id. The routers are
	// read as the gateway reads them: the first declaration of an id whose routing is valid is the
	// router, with its routing normalized, and the mapping moves only it; a later declaration of
	// the id, or one whose routing the gateway refuses, passes no routing.
	existing := make([]configstore.ModelRouter, 0, len(decl.routers))
	indexByID := make(map[string]int, len(decl.routers))
	for i, router := range decl.routers {
		entry := configstore.ModelRouter{ID: strings.TrimSpace(router.id)}
		var routing *configstore.ModelRouterRouting
		if router.routing != nil {
			normalized := *router.routing
			if configstore.ValidateModelRouterRouting(&normalized) != nil {
				existing = append(existing, entry)
				continue
			}
			routing = &normalized
		}
		if _, ok := indexByID[entry.ID]; !ok {
			indexByID[entry.ID] = i
			entry.Routing = routing
		}
		existing = append(existing, entry)
	}
	migration, err := configstore.PlanModelRoutersFromRoutingRules(rules, settings, existing)
	if err != nil {
		return nil, fmt.Errorf("map the routing rules to model routers: %w", err)
	}
	ruleNames := make(map[string]string, len(rules))
	for _, rule := range rules {
		ruleNames[rule.ID] = rule.Name
	}
	for _, router := range migration.Routers {
		p.routers = append(p.routers, outputRouter(router, names))
		labels := make([]string, 0, len(router.Meta.RoutingRuleIDs))
		for _, id := range router.Meta.RoutingRuleIDs {
			labels = append(labels, fmt.Sprintf("%q", ruleNames[id]))
		}
		p.add("PLAN rule %s -> %s router %q", strings.Join(labels, " + "), tables.NormalizeModelRouterMode(router.Mode), router.ID)
	}
	groupSplitChains(p.routers, migration.Routers)
	for _, note := range migration.Notes {
		for _, adjusted := range note.Adjusted {
			p.add("NOTE rule %q: %s", note.RuleName, adjusted)
		}
		for _, flagged := range note.Flagged {
			p.add("WARN rule %q: %s", note.RuleName, flagged)
		}
	}
	for _, left := range migration.LeftOut {
		p.add("WARN router %q made from the rules cannot be saved and is left out: %v", left.ID, left.Err)
	}
	for _, moved := range migration.Moved {
		if i, ok := indexByID[moved.RouterID]; ok {
			p.moved[i] = moved.Routing.Priority
			p.add("MOVE router %q: priority %d -> %d, after the routers made from rules in its scope", moved.RouterID, decl.routers[i].routing.Priority, moved.Routing.Priority)
		}
	}
	addRemovals(p, decl)
	return p, nil
}

// uniqueRuleID is the id a rule declared without one gives its router: its name, then its name
// with its scope, then with a number, whichever is not taken.
func uniqueRuleID(rule tables.TableRoutingRule, taken map[string]bool) string {
	base := strings.TrimSpace(rule.Name)
	if base == "" {
		base = "routing-rule"
	}
	if !taken[base] {
		return base
	}
	scoped := base + "-" + rule.Scope
	if rule.ScopeID != nil {
		scoped += "-" + *rule.ScopeID
	}
	if !taken[scoped] {
		return scoped
	}
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s-%d", scoped, n)
		if !taken[candidate] {
			return candidate
		}
	}
}

// groupSplitChains gives pieces of one chained rule a common key when the
// file recreates them in an empty store. Use the first generated router ID,
// which is unique even when the original rule ID was taken or too long.
func groupSplitChains(output, routers []configstore.ModelRouter) {
	first := map[string]string{}
	group := map[string]string{}
	for _, router := range routers {
		if router.Routing == nil || !router.Routing.Chain || router.Meta == nil || len(router.Meta.RoutingRuleIDs) != 1 {
			continue
		}
		rule := router.Meta.RoutingRuleIDs[0]
		if id, ok := first[rule]; ok {
			group[id], group[router.ID] = id, id
		} else {
			first[rule] = router.ID
		}
	}
	for i := range output {
		if id, ok := group[output[i].ID]; ok {
			output[i].Migration = &configstore.ModelRouterFileMigration{ChainGroup: id}
		}
	}
}

// outputRouter is router as a file declares it: without what the store keeps for itself, and with
// each key a rule named by provider_key_name named the same way (keyNames maps its id to the name).
func outputRouter(router configstore.ModelRouter, keyNames map[string]string) configstore.ModelRouter {
	out := router
	out.Meta = nil
	out.MigratedFromRoutingRules = false
	out.ConfigHash = ""
	out.ConfigHashes = configstore.ComplexityAnalyzerConfigHashes{}
	out.EmbeddingFingerprint = ""
	if router.Routing != nil {
		routing := *router.Routing
		routing.PriorityUnset = false
		out.Routing = &routing
	}
	out.Targets = make([]tables.TableModelRouterTarget, len(router.Targets))
	for i, target := range router.Targets {
		target.RouterID = ""
		target.Fallbacks = nil
		if target.KeyID != nil {
			if name, ok := keyNames[*target.KeyID]; ok {
				target.ProviderKeyName = &name
				target.KeyID = nil
			}
		}
		target.ParsedFallbacks = renameFallbackKeys(target.ParsedFallbacks, keyNames)
		out.Targets[i] = target
	}
	sortTargets(out.Targets)
	return out
}

// tierRank orders a classifier router's targets from the simplest tier up.
var tierRank = map[string]int{tables.ModelRouterTierSimple: 0, tables.ModelRouterTierMedium: 1, tables.ModelRouterTierComplex: 2}

// sortTargets puts targets in one order whatever order they were read in: by tier, then heaviest
// first, then by provider, model and key. A router picks among a tier's targets by weight, so the
// order routes nothing differently; it only keeps the file the same from one run to the next.
func sortTargets(targets []tables.TableModelRouterTarget) {
	rank := func(tier string) int {
		if r, ok := tierRank[tier]; ok {
			return r
		}
		return len(tierRank)
	}
	str := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	sort.SliceStable(targets, func(i, j int) bool {
		a, b := targets[i], targets[j]
		if rank(a.Tier) != rank(b.Tier) {
			return rank(a.Tier) < rank(b.Tier)
		}
		if a.Weight != b.Weight {
			return a.Weight > b.Weight
		}
		if str(a.Provider) != str(b.Provider) {
			return str(a.Provider) < str(b.Provider)
		}
		if str(a.Model) != str(b.Model) {
			return str(a.Model) < str(b.Model)
		}
		keyA, keyB := str(a.KeyID), str(b.KeyID)
		if a.ProviderKeyName != nil {
			keyA = *a.ProviderKeyName
		}
		if b.ProviderKeyName != nil {
			keyB = *b.ProviderKeyName
		}
		return keyA < keyB
	})
}

func renameFallbackKeys(fallbacks []tables.RoutingFallback, keyNames map[string]string) []tables.RoutingFallback {
	if len(fallbacks) == 0 {
		return fallbacks
	}
	out := make([]tables.RoutingFallback, len(fallbacks))
	for i, fallback := range fallbacks {
		if name, ok := keyNames[fallback.KeyID]; ok && fallback.KeyID != "" {
			renamed := tables.RoutingFallback{Fallback: fallback.Fallback, ProviderKeyName: &name}
			renamed.KeyID = ""
			out[i] = renamed
			continue
		}
		out[i] = fallback
	}
	return out
}

// sortRouters orders routers by scope, then by the order they are tried in.
func sortRouters(routers []configstore.ModelRouter) {
	sort.SliceStable(routers, func(i, j int) bool {
		a, b := routers[i].Routing, routers[j].Routing
		if a == nil || b == nil {
			return a != nil
		}
		if a.Scope != b.Scope {
			return a.Scope < b.Scope
		}
		idA, idB := "", ""
		if a.ScopeID != nil {
			idA = *a.ScopeID
		}
		if b.ScopeID != nil {
			idB = *b.ScopeID
		}
		if idA != idB {
			return idA < idB
		}
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		return routers[i].ID < routers[j].ID
	})
}
