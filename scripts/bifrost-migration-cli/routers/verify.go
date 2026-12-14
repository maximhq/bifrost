package routers

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"gopkg.in/yaml.v3"
)

// layout says where a file format keeps what the migration changes, and how it is decoded.
type layout struct {
	governance    []string // the path to the governance object
	rulesKey      string   // the routing rules key in it
	complexityKey string   // the Complexity Router settings key in it
	routers       []string // the path to the model routers list
	decode        func([]byte, *any) error
}

var (
	jsonLayout = layout{
		governance: []string{"governance"}, rulesKey: "routing_rules", complexityKey: "complexity_analyzer_config",
		routers: []string{"model_routers"},
		decode:  func(data []byte, out *any) error { return json.Unmarshal(data, out) },
	}
	yamlLayout = layout{
		governance: []string{"bifrost", "governance"}, rulesKey: "routingRules", complexityKey: "complexityAnalyzerConfig",
		routers: []string{"bifrost", "modelRouters"},
		decode:  func(data []byte, out *any) error { return yaml.Unmarshal(data, out) },
	}
)

// errEditMismatch is returned when an edited file does not hold what was planned.
var errEditMismatch = errors.New("the edited file does not hold exactly what was planned, so it was not written: this file's layout is one the tool cannot edit in place. Run with --print to get the model routers and edit the file by hand")

// verifyEdit checks that output holds input with exactly p applied: the routing rules and Complexity
// Router settings removed (and the governance object with them, when nothing else was in it), the
// moved routers' priorities changed, and p's routers added after the declared ones, and nothing
// else changed. Comments and formatting are not compared; every value is.
func verifyEdit(input, output []byte, p *plan, l layout) error {
	var want, got any
	if err := l.decode(input, &want); err != nil {
		return fmt.Errorf("read the input again: %w", err)
	}
	if err := l.decode(output, &got); err != nil {
		return fmt.Errorf("%w (%v)", errEditMismatch, err)
	}
	root, ok := want.(map[string]any)
	if !ok {
		return errEditMismatch
	}
	if parent, key, ok := walk(root, l.governance); ok {
		if governance, ok := parent[key].(map[string]any); ok {
			delete(governance, l.rulesKey)
			delete(governance, l.complexityKey)
			if len(governance) == 0 {
				delete(parent, key)
			}
		}
	}
	parent, key, ok := walk(root, l.routers)
	if !ok && (len(p.routers) > 0 || len(p.moved) > 0 || len(p.tierBoundaries) > 0) {
		return errEditMismatch
	}
	if ok {
		list, _ := parent[key].([]any)
		for _, index := range p.tierBoundaries {
			if index >= len(list) {
				return errEditMismatch
			}
			item, _ := list[index].(map[string]any)
			if item == nil {
				return errEditMismatch
			}
			delete(item, "tier_boundaries")
		}
		for index, priority := range p.moved {
			if index >= len(list) {
				return errEditMismatch
			}
			item, _ := list[index].(map[string]any)
			routing, _ := item["routing"].(map[string]any)
			if routing == nil {
				return errEditMismatch
			}
			var value any
			if err := l.decode([]byte(fmt.Sprint(priority)), &value); err != nil {
				return err
			}
			routing["priority"] = value
		}
		for _, router := range p.routers {
			data, err := routerJSON(router)
			if err != nil {
				return err
			}
			var value any
			if err := l.decode(data, &value); err != nil {
				return err
			}
			list = append(list, value)
		}
		if len(p.routers) > 0 {
			parent[key] = list
		}
	}
	if !reflect.DeepEqual(want, got) {
		return errEditMismatch
	}
	return nil
}

// walk returns the map holding the last key of path, creating nothing; ok is false when a map on
// the way is missing.
func walk(root map[string]any, path []string) (parent map[string]any, key string, ok bool) {
	current := root
	for _, step := range path[:len(path)-1] {
		next, isMap := current[step].(map[string]any)
		if !isMap {
			return nil, "", false
		}
		current = next
	}
	return current, path[len(path)-1], true
}
