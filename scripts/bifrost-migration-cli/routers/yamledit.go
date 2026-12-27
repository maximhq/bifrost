package routers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/maximhq/bifrost/framework/configstore"
	"gopkg.in/yaml.v3"
)

// Where a Helm values file keeps what the migration reads and writes.
const (
	yamlRulesKey      = "bifrost.governance.routingRules"
	yamlComplexityKey = "bifrost.governance.complexityAnalyzerConfig"
	yamlRoutersKey    = "bifrost.modelRouters"
)

// yamlDocument is a Helm values file. Its edits replace whole lines, found from the positions the
// YAML parser gives each key, so every comment, blank line and value they do not touch is kept as
// written.
type yamlDocument struct {
	raw   []byte
	lines []string
	crlf  bool
	decl  *declared

	bifrost    *yaml.Node // the mapping under bifrost, nil when absent
	governance *yaml.Node // the mapping under bifrost.governance, nil when absent
	routers    *yaml.Node // the value of bifrost.modelRouters, nil when absent
	root       *yaml.Node // the file's top mapping
}

// yamlPath is the chain of mappings, each with the index of a key in it, from the top of the
// file down to one key.
type yamlPath []yamlStep

type yamlStep struct {
	mapping *yaml.Node
	index   int // of the key in mapping.Content
}

func (p yamlPath) key() *yaml.Node {
	last := p[len(p)-1]
	return last.mapping.Content[last.index]
}

func (p yamlPath) value() *yaml.Node {
	last := p[len(p)-1]
	return last.mapping.Content[last.index+1]
}

// find returns the path to key in the mapping at the end of p (the top of the file for an empty p).
func (d *yamlDocument) find(p yamlPath, key string) (yamlPath, bool) {
	mapping := d.root
	if len(p) > 0 {
		mapping = p.value()
	}
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil, false
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return append(append(yamlPath(nil), p...), yamlStep{mapping: mapping, index: i}), true
		}
	}
	return nil, false
}

func parseYAMLDocument(data []byte) (*yamlDocument, error) {
	var file yaml.Node
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	text := string(data)
	d := &yamlDocument{raw: data, crlf: strings.Contains(text, "\r\n")}
	d.lines = strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	d.decl = &declared{rulesKey: yamlRulesKey, complexityKey: yamlComplexityKey, routersKey: yamlRoutersKey}
	if len(file.Content) == 0 || file.Content[0].Kind != yaml.MappingNode {
		d.root = &yaml.Node{Kind: yaml.MappingNode}
		return d, nil
	}
	d.root = file.Content[0]
	bifrost, ok := d.find(nil, "bifrost")
	if !ok || bifrost.value().Kind != yaml.MappingNode {
		return d, nil
	}
	d.bifrost = bifrost.value()
	if governance, ok := d.find(bifrost, "governance"); ok && governance.value().Kind == yaml.MappingNode {
		d.governance = governance.value()
		if roles, ok := d.find(governance, "roles"); ok {
			if err := decodeYAMLAsJSON(roles.value(), &d.decl.roles); err != nil {
				return nil, fmt.Errorf("bifrost.governance.roles: %w", err)
			}
		}
		if rules, ok := d.find(governance, "routingRules"); ok {
			d.decl.hasRoutingRules = true
			if err := decodeYAMLAsJSON(rules.value(), &d.decl.rules); err != nil {
				return nil, fmt.Errorf("%s: %w", yamlRulesKey, err)
			}
		}
		if complexity, ok := d.find(governance, "complexityAnalyzerConfig"); ok {
			d.decl.hasComplexity = true
			if complexity.value().Tag != "!!null" {
				d.decl.complexity = &configstore.ComplexityAnalyzerConfig{}
				if err := decodeYAMLAsJSON(complexity.value(), d.decl.complexity); err != nil {
					return nil, fmt.Errorf("%s: %w", yamlComplexityKey, err)
				}
			}
		}
	}
	if value := mappingValue(d.bifrost, "sourceOfTruth"); value != nil && value.Kind == yaml.ScalarNode {
		d.decl.sourceOfTruth = strings.EqualFold(strings.TrimSpace(value.Value), "config.json")
	}
	if routers, ok := d.find(bifrost, "modelRouters"); ok {
		// The chart renders the key into config.json whenever it is present, a null one as [].
		d.decl.hasRouters = true
		d.routers = routers.value()
		if d.routers.Kind == yaml.SequenceNode {
			for i, item := range d.routers.Content {
				var raw any
				if err := item.Decode(&raw); err != nil {
					return nil, fmt.Errorf("%s[%d]: %w", yamlRoutersKey, i, err)
				}
				data, err := json.Marshal(raw)
				if err != nil {
					return nil, fmt.Errorf("%s[%d]: %w", yamlRoutersKey, i, err)
				}
				router, err := decodeDeclaredRouter(data)
				if err != nil {
					return nil, fmt.Errorf("%s[%d]: %w", yamlRoutersKey, i, err)
				}
				d.decl.routers = append(d.decl.routers, router)
			}
		}
	}
	return d, nil
}

// decodeYAMLAsJSON decodes node into out as config.json would: the chart renders these values into
// config.json unchanged.
func decodeYAMLAsJSON(node *yaml.Node, out any) error {
	var raw any
	if err := node.Decode(&raw); err != nil {
		return err
	}
	if raw == nil {
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func (d *yamlDocument) declared() *declared { return d.decl }

// lineEdit replaces lines[start:end] with lines; start == end inserts.
type lineEdit struct {
	start, end int
	lines      []string
}

func indentOf(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }

// removalRange is blockRange with the comment lines written right above the key at its
// indentation, which describe it and go with it, and with one of the blank lines around it when it
// sits between two, so the lines left keep the file's spacing.
func (d *yamlDocument) removalRange(p yamlPath) (start, end int) {
	start, end = d.blockRange(p)
	keyIndent := p.key().Column - 1
	for start > 0 {
		line := d.lines[start-1]
		if !strings.HasPrefix(strings.TrimSpace(line), "#") || indentOf(line) != keyIndent {
			break
		}
		start--
	}
	if start > 0 && end < len(d.lines) && strings.TrimSpace(d.lines[start-1]) == "" && strings.TrimSpace(d.lines[end]) == "" {
		end++
	}
	return start, end
}

// blockRange is the lines the key at the end of p and its value take: from the key's line to the
// line before the next key at its level or above, less the blank lines and the comments at its
// indentation or less that end it, which belong to whatever follows.
func (d *yamlDocument) blockRange(p yamlPath) (start, end int) {
	key := p.key()
	start = key.Line - 1
	end = len(d.lines)
	for i := len(p) - 1; i >= 0; i-- {
		if step := p[i]; step.index+2 < len(step.mapping.Content) {
			end = step.mapping.Content[step.index+2].Line - 1
			break
		}
	}
	keyIndent := key.Column - 1
	for end > start+1 {
		line := d.lines[end-1]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || (strings.HasPrefix(trimmed, "#") && indentOf(line) <= keyIndent) {
			end--
			continue
		}
		break
	}
	return start, end
}

// unit is one level of the file's indentation, read from how far bifrost's keys sit in from it.
func (d *yamlDocument) unit() int {
	if d.bifrost != nil && len(d.bifrost.Content) > 0 {
		if bifrost, ok := d.find(nil, "bifrost"); ok {
			if n := d.bifrost.Content[0].Column - bifrost.key().Column; n > 0 {
				return n
			}
		}
	}
	return 2
}

func (d *yamlDocument) apply(p *plan) ([]byte, error) {
	out, err := d.edit(p)
	if err != nil {
		return nil, err
	}
	var check yaml.Node
	if err := yaml.Unmarshal(out, &check); err != nil {
		return nil, fmt.Errorf("%w (%v)", errEditMismatch, err)
	}
	if err := verifyEdit(d.raw, out, p, yamlLayout); err != nil {
		return nil, err
	}
	return out, nil
}

// edit returns the file's lines with p applied.
func (d *yamlDocument) edit(p *plan) ([]byte, error) {
	bifrost, ok := d.find(nil, "bifrost")
	if !ok {
		return d.join(d.lines), nil
	}
	unit := d.unit()
	var edits []lineEdit

	// A router list that is written again carries the moved priorities itself, and drops the
	// tier_boundaries removed from its nodes before it is written.
	rewritten := len(p.routers) > 0 && d.routers != nil && !d.blockList()
	tiers, err := d.tierBoundaryEdits(bifrost, p.tierBoundaries, rewritten)
	if err != nil {
		return nil, err
	}
	edits = append(edits, tiers...)

	// The routers are queued before the priorities: a priority added under the last router's
	// routing goes in at the line the routers are appended at, and goes in above them.
	if len(p.routers) > 0 {
		edit, err := d.routersEdit(bifrost, p, unit)
		if err != nil {
			return nil, err
		}
		edits = append(edits, edit)
	}
	if !rewritten {
		moved, err := d.priorityEdits(bifrost, p)
		if err != nil {
			return nil, err
		}
		edits = append(edits, moved...)
	}

	if governance, ok := d.find(bifrost, "governance"); ok && d.governance != nil {
		if len(p.roles) > 0 {
			roles, ok := d.find(governance, "roles")
			if !ok {
				return nil, errEditMismatch
			}
			if err := editRoleNodes(roles.value(), p.roles); err != nil {
				return nil, err
			}
			// Inline governance is already rendered as a whole below.
			if d.governance.Style&yaml.FlowStyle == 0 {
				start, end := d.blockRange(roles)
				key := *roles.key()
				key.HeadComment = "" // outside blockRange
				lines, err := blockLines(&yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{&key, roles.value()}}, key.Column-1, unit)
				if err != nil {
					return nil, err
				}
				edits = append(edits, lineEdit{start: start, end: end, lines: lines})
			}
		}
		removed := map[string]bool{"routingRules": true, "complexityAnalyzerConfig": true}
		kept := &yaml.Node{Kind: yaml.MappingNode}
		for i := 0; i+1 < len(d.governance.Content); i += 2 {
			if !removed[d.governance.Content[i].Value] {
				kept.Content = append(kept.Content, d.governance.Content[i], d.governance.Content[i+1])
			}
		}
		switch {
		case len(kept.Content) == 0:
			start, end := d.removalRange(governance)
			edits = append(edits, lineEdit{start: start, end: end})
		case d.governance.Style&yaml.FlowStyle != 0:
			// Written inline, the keys share lines with the ones kept, so the mapping is written
			// again in block form without the removed keys.
			start, end := d.blockRange(governance)
			indent := governance.key().Column - 1
			lines, err := blockLines(kept, indent+unit, unit)
			if err != nil {
				return nil, err
			}
			edits = append(edits, lineEdit{start: start, end: end, lines: append([]string{strings.Repeat(" ", indent) + "governance:"}, lines...)})
		default:
			for key := range removed {
				if path, ok := d.find(governance, key); ok {
					start, end := d.removalRange(path)
					edits = append(edits, lineEdit{start: start, end: end})
				}
			}
		}
	}

	// Applied from the bottom up, so each edit's line numbers still hold; at one line, a removal
	// goes before an insertion, so the insertion is not removed with it, and insertions keep the
	// order they were queued in, each going in above the ones before it.
	sort.SliceStable(edits, func(i, j int) bool {
		if edits[i].start != edits[j].start {
			return edits[i].start > edits[j].start
		}
		return edits[i].end > edits[j].end
	})
	lines := append([]string(nil), d.lines...)
	for _, edit := range edits {
		next := make([]string, 0, len(lines)-(edit.end-edit.start)+len(edit.lines))
		next = append(next, lines[:edit.start]...)
		next = append(next, edit.lines...)
		lines = append(next, lines[edit.end:]...)
	}
	return d.join(lines), nil
}

// tierBoundaryEdits removes tier_boundaries from the declared routers at indexes. When the router
// list is written again (rewritten), the key is dropped from each router's node, which is what is
// written; otherwise the key's lines are removed, and a router whose first key it is hands its "- "
// to the key after it. A router written inline shares its lines with its other keys, so it is
// refused, as is a router that holds nothing else.
func (d *yamlDocument) tierBoundaryEdits(bifrost yamlPath, indexes []int, rewritten bool) ([]lineEdit, error) {
	if len(indexes) == 0 {
		return nil, nil
	}
	if d.routers == nil || d.routers.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("%s is not a list", yamlRoutersKey)
	}
	var edits []lineEdit
	for _, index := range indexes {
		if index >= len(d.routers.Content) {
			return nil, fmt.Errorf("%s[%d] is not in the file", yamlRoutersKey, index)
		}
		item := d.routers.Content[index]
		at := -1
		for i := 0; i+1 < len(item.Content); i += 2 {
			if item.Content[i].Value == "tier_boundaries" {
				at = i
				break
			}
		}
		if at < 0 {
			continue
		}
		if rewritten {
			item.Content = append(item.Content[:at:at], item.Content[at+2:]...)
			continue
		}
		if item.Style&yaml.FlowStyle != 0 || d.routers.Style&yaml.FlowStyle != 0 {
			return nil, fmt.Errorf("%s[%d] is written inline, so its tier_boundaries cannot be removed in place: remove it by hand", yamlRoutersKey, index)
		}
		if len(item.Content) == 2 {
			return nil, fmt.Errorf("%s[%d] holds only tier_boundaries: remove the entry by hand", yamlRoutersKey, index)
		}
		key := item.Content[at]
		start := key.Line - 1
		keyIndent := key.Column - 1
		end, err := d.routerFieldEnd(bifrost, index, at)
		if err != nil {
			return nil, err
		}
		if at > 0 {
			edits = append(edits, lineEdit{start: start, end: end})
			continue
		}
		// The key opens the item: its "- " moves onto the next key's line, which sits at the
		// key's indentation on a line of its own.
		next := item.Content[at+2]
		nextLine := next.Line - 1
		if next.Column-1 != keyIndent || indentOf(d.lines[nextLine]) != keyIndent || keyIndent < 2 {
			return nil, fmt.Errorf("%s[%d] opens with tier_boundaries in a layout this command does not rewrite: remove it by hand", yamlRoutersKey, index)
		}
		opener := d.lines[start]
		dash := strings.Index(opener, "-")
		if dash < 0 || dash >= keyIndent {
			return nil, fmt.Errorf("%s[%d] opens with tier_boundaries in a layout this command does not rewrite: remove it by hand", yamlRoutersKey, index)
		}
		rewrittenLine := opener[:keyIndent] + strings.TrimLeft(d.lines[nextLine], " ")
		edits = append(edits, lineEdit{start: start, end: nextLine + 1, lines: []string{rewrittenLine}})
	}
	return edits, nil
}

// blockList reports whether bifrost.modelRouters is a list written in block form with items.
func (d *yamlDocument) blockList() bool {
	return d.routers != nil && d.routers.Kind == yaml.SequenceNode && d.routers.Style&yaml.FlowStyle == 0 && len(d.routers.Content) > 0
}

// mappingValue returns the value of key in mapping, or nil.
func mappingValue(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

// byteOffset converts a column the YAML parser counts in characters into a byte offset in line.
func byteOffset(line string, column int) int {
	n := 0
	for offset := range line {
		if n == column {
			return offset
		}
		n++
	}
	return len(line)
}

// closingBrace returns the byte offset of the brace that closes the flow mapping opening at open,
// skipping quoted text, or -1 when it is not on this line.
func closingBrace(line string, open int) int {
	depth := 0
	for i := open; i < len(line); i++ {
		switch c := line[i]; c {
		case '"', '\'':
			for i++; i < len(line) && line[i] != c; i++ {
				if c == '"' && line[i] == '\\' {
					i++
				}
			}
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// routerFieldEnd finds the line after a block field using the next key, router
// or end of the list. Node positions alone give only the start of a multiline
// value, which can include blank lines or a less indented closing brace.
func (d *yamlDocument) routerFieldEnd(bifrost yamlPath, index, at int) (int, error) {
	item := d.routers.Content[index]
	key := item.Content[at]
	start := key.Line - 1
	var end int
	switch {
	case at+2 < len(item.Content):
		end = item.Content[at+2].Line - 1
	case index+1 < len(d.routers.Content):
		end = d.routers.Content[index+1].Line - 1
	default:
		routers, ok := d.find(bifrost, "modelRouters")
		if !ok {
			return 0, fmt.Errorf("%s is not in the file", yamlRoutersKey)
		}
		_, end = d.blockRange(routers)
	}
	keyIndent := key.Column - 1
	for end > start+1 {
		line := d.lines[end-1]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || (strings.HasPrefix(trimmed, "#") && indentOf(line) <= keyIndent) {
			end--
			continue
		}
		break
	}
	return end, nil
}

// priorityEdits updates routing.priority and records the old file priority
// in migration.previous_priority for split mode. Edits on one line are
// applied together so the original column offsets stay valid.
func (d *yamlDocument) priorityEdits(bifrost yamlPath, p *plan) ([]lineEdit, error) {
	type change struct {
		start, end int
		text       string
	}
	byLine := map[int][]change{}
	var edits []lineEdit
	setInt := func(index int, mapping *yaml.Node, key string, n int) error {
		if mapping == nil || mapping.Kind != yaml.MappingNode {
			return fmt.Errorf("%s[%d] needs a mapping for %s", yamlRoutersKey, index, key)
		}
		text := strconv.Itoa(n)
		switch value := mappingValue(mapping, key); {
		case value != nil && value.Kind == yaml.ScalarNode:
			line := value.Line - 1
			start := byteOffset(d.lines[line], value.Column-1)
			width := len(value.Value)
			if value.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 {
				width += 2
			}
			if start+width > len(d.lines[line]) {
				return errEditMismatch
			}
			byLine[line] = append(byLine[line], change{start: start, end: start + width, text: text})
		case value != nil:
			return fmt.Errorf("%s[%d] has a non-numeric %s", yamlRoutersKey, index, key)
		case mapping.Style&yaml.FlowStyle != 0:
			line := mapping.Line - 1
			open := byteOffset(d.lines[line], mapping.Column-1)
			end := closingBrace(d.lines[line], open)
			entry := key + ": " + text
			if end < 0 {
				end = open + 1
				entry += ", "
			} else if len(mapping.Content) > 0 {
				entry = ", " + entry
			}
			byLine[line] = append(byLine[line], change{start: end, end: end, text: entry})
		default:
			at := slices.Index(d.routers.Content[index].Content, mapping) - 1
			end, err := d.routerFieldEnd(bifrost, index, at)
			if err != nil {
				return err
			}
			indent := strings.Repeat(" ", mapping.Content[0].Column-1)
			edits = append(edits, lineEdit{start: end, end: end, lines: []string{indent + key + ": " + text}})
		}
		return nil
	}
	for index, priority := range p.moved {
		if d.routers == nil || d.routers.Kind != yaml.SequenceNode || index >= len(d.routers.Content) {
			return nil, fmt.Errorf("%s[%d] is not in the file", yamlRoutersKey, index)
		}
		item := d.routers.Content[index]
		if previous, ok := p.previousPriority[index]; ok {
			hint := fmt.Sprintf("migration: {previous_priority: %d}", previous)
			if migration := mappingValue(item, "migration"); migration != nil {
				if err := setInt(index, migration, "previous_priority", previous); err != nil {
					return nil, err
				}
			} else if item.Style&yaml.FlowStyle != 0 {
				line := item.Line - 1
				// Insert before the first key, including in a multi-line flow mapping.
				at := byteOffset(d.lines[line], item.Column)
				byLine[line] = append(byLine[line], change{start: at, end: at, text: hint + ", "})
			} else {
				if len(item.Content) < 2 {
					return nil, errEditMismatch
				}
				at, err := d.routerFieldEnd(bifrost, index, len(item.Content)-2)
				if err != nil {
					return nil, err
				}
				indent := strings.Repeat(" ", item.Content[0].Column-1)
				edits = append(edits, lineEdit{start: at, end: at, lines: []string{indent + hint}})
			}
		}
		if err := setInt(index, mappingValue(item, "routing"), "priority", priority); err != nil {
			return nil, err
		}
	}
	for line, changes := range byLine {
		sort.Slice(changes, func(i, j int) bool { return changes[i].start > changes[j].start })
		text := d.lines[line]
		for _, c := range changes {
			text = text[:c.start] + c.text + text[c.end:]
		}
		edits = append(edits, lineEdit{start: line, end: line + 1, lines: []string{text}})
	}
	return edits, nil
}

// setNodeInt updates an integer in a mapping when the list is rendered again.
func setNodeInt(mapping *yaml.Node, key string, n int) error {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return errEditMismatch
	}
	value := mappingValue(mapping, key)
	if value == nil {
		value = &yaml.Node{}
		mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
	}
	value.Kind, value.Tag, value.Value, value.Style = yaml.ScalarNode, "!!int", strconv.Itoa(n), 0
	return nil
}

// routersEdit adds routers to bifrost.modelRouters: after its last item when it is a list written
// in block form, or by writing the key again, with its items (their moved priorities set) and the
// new ones in block form and the comment on its line kept, when it is empty, null or written
// inline. Without the key, it is added as bifrost's last key.
func (d *yamlDocument) routersEdit(bifrost yamlPath, p *plan, unit int) (lineEdit, error) {
	routers, moved := p.routers, p.moved
	path, ok := d.find(bifrost, "modelRouters")
	if !ok {
		start, end := d.blockRange(bifrost)
		if end <= start+1 && (d.bifrost == nil || len(d.bifrost.Content) == 0) {
			return lineEdit{}, errors.New("bifrost has no keys to add modelRouters beside")
		}
		indent := d.bifrost.Content[0].Column - 1
		items, err := yamlItems(routers, nil, indent+unit, unit)
		if err != nil {
			return lineEdit{}, err
		}
		return lineEdit{start: end, end: end, lines: append([]string{strings.Repeat(" ", indent) + "modelRouters:"}, items...)}, nil
	}
	value := path.value()
	start, end := d.blockRange(path)
	if d.blockList() {
		first := d.lines[value.Content[0].Line-1]
		dash := strings.Index(first, "-")
		if dash < 0 {
			dash = path.key().Column - 1 + unit
		}
		items, err := yamlItems(routers, nil, dash, unit)
		if err != nil {
			return lineEdit{}, err
		}
		return lineEdit{start: end, end: end, lines: items}, nil
	}
	var existing []*yaml.Node
	if value.Kind == yaml.SequenceNode {
		existing = value.Content
	}
	for index, priority := range moved {
		if index >= len(existing) {
			return lineEdit{}, fmt.Errorf("%s[%d] is not in the file", yamlRoutersKey, index)
		}
		item := existing[index]
		if previous, ok := p.previousPriority[index]; ok {
			migration := mappingValue(item, "migration")
			if migration == nil {
				migration = &yaml.Node{Kind: yaml.MappingNode}
				item.Content = append(item.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "migration"}, migration)
			}
			if err := setNodeInt(migration, "previous_priority", previous); err != nil {
				return lineEdit{}, err
			}
		}
		if err := setNodeInt(mappingValue(item, "routing"), "priority", priority); err != nil {
			return lineEdit{}, fmt.Errorf("%s[%d]: %w", yamlRoutersKey, index, err)
		}
	}
	indent := path.key().Column - 1
	items, err := yamlItems(routers, existing, indent+unit, unit)
	if err != nil {
		return lineEdit{}, err
	}
	header := strings.Repeat(" ", indent) + "modelRouters:"
	if comment := path.key().LineComment + value.LineComment; comment != "" {
		header += " " + comment
	}
	return lineEdit{start: start, end: end, lines: append([]string{header}, items...)}, nil
}

// blockLines writes the keys of mapping in block form, each line indented by indent.
func blockLines(mapping *yaml.Node, indent, unit int) ([]string, error) {
	blockStyle(mapping)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(unit)
	if err := enc.Encode(mapping); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	pad := strings.Repeat(" ", indent)
	var lines []string
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if line == "" {
			lines = append(lines, "")
			continue
		}
		lines = append(lines, pad+line)
	}
	return lines, nil
}

// yamlItems writes existing and then routers as block list items whose dash is at indent.
func yamlItems(routers []configstore.ModelRouter, existing []*yaml.Node, indent, unit int) ([]string, error) {
	nodes := append([]*yaml.Node(nil), existing...)
	for _, router := range routers {
		data, err := routerJSON(router)
		if err != nil {
			return nil, err
		}
		var node yaml.Node
		if err := yaml.Unmarshal(data, &node); err != nil {
			return nil, fmt.Errorf("model router %q: %w", router.ID, err)
		}
		nodes = append(nodes, node.Content[0])
	}
	pad := strings.Repeat(" ", indent)
	var lines []string
	for _, node := range nodes {
		blockStyle(node)
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(unit)
		if err := enc.Encode(node); err != nil {
			return nil, err
		}
		if err := enc.Close(); err != nil {
			return nil, err
		}
		for i, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
			if i == 0 {
				lines = append(lines, pad+"- "+line)
			} else if line == "" {
				lines = append(lines, "")
			} else {
				lines = append(lines, pad+"  "+line)
			}
		}
	}
	return lines, nil
}

// blockStyle writes node and everything in it in block form, letting the encoder quote a string
// only where YAML needs it.
func blockStyle(node *yaml.Node) {
	node.Style = 0
	for _, child := range node.Content {
		blockStyle(child)
	}
}

func (d *yamlDocument) join(lines []string) []byte {
	sep := "\n"
	if d.crlf {
		sep = "\r\n"
	}
	return []byte(strings.Join(lines, sep))
}

func (d *yamlDocument) renderRouters(routers []configstore.ModelRouter) ([]byte, error) {
	items, err := yamlItems(routers, nil, 4, 2)
	if err != nil {
		return nil, err
	}
	return []byte("bifrost:\n  modelRouters:\n" + strings.Join(items, "\n") + "\n"), nil
}

// editRoleNodes edits the existing nodes so comments on retained permissions
// and scopes stay attached. Never rewrite a shared YAML anchor through an alias.
func editRoleNodes(roles *yaml.Node, edits []roleEdit) error {
	for _, edit := range edits {
		if roles.Kind != yaml.SequenceNode || edit.index >= len(roles.Content) {
			return errEditMismatch
		}
		role := roles.Content[edit.index]
		permissions := mappingValue(role, "permissions")
		for _, i := range edit.rename {
			if permissions == nil || permissions.Kind != yaml.SequenceNode || i >= len(permissions.Content) {
				return errEditMismatch
			}
			resource := mappingValue(permissions.Content[i], "resource")
			if resource == nil || resource.Kind != yaml.ScalarNode {
				return errEditMismatch
			}
			resource.Value = "Routers"
		}
		for _, j := range edit.drop {
			if permissions == nil || permissions.Kind != yaml.SequenceNode || j >= len(permissions.Content) {
				return errEditMismatch
			}
			permissions.Content = slices.Delete(permissions.Content, j, j+1)
		}
		scopes := mappingValue(role, "entity_dac")
		if scopes == nil {
			continue
		}
		router := mappingValue(scopes, "Routers")
		if router != nil && edit.scope != "" {
			router.SetString(edit.scope)
		}
		for j := 0; j+1 < len(scopes.Content); j += 2 {
			if scopes.Content[j].Value != "RoutingRules" {
				continue
			}
			if router == nil && edit.scope != "" {
				scopes.Content[j].Value = "Routers"
				scopes.Content[j+1].SetString(edit.scope)
			} else {
				scopes.Content = slices.Delete(scopes.Content, j, j+2)
			}
			break
		}
	}
	return nil
}
