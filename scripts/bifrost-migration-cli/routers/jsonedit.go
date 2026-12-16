package routers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/tidwall/gjson"
)

// Where config.json keeps what the migration reads and writes.
const (
	jsonRulesPath      = "governance.routing_rules"
	jsonComplexityPath = "governance.complexity_analyzer_config"
	jsonRoutersPath    = "model_routers"
)

// jsonDocument is a config.json. Its edits change only the bytes of what they edit, so the rest
// of the file keeps its order, spacing and formatting.
type jsonDocument struct {
	data []byte
	unit string // one level of the file's indentation; empty for a file on one line
	decl *declared
}

func parseJSONDocument(data []byte) (*jsonDocument, error) {
	if !gjson.ValidBytes(data) {
		return nil, errors.New("not valid JSON")
	}
	if !gjson.ParseBytes(data).IsObject() {
		return nil, errors.New("not a JSON object")
	}
	decl := &declared{rulesKey: jsonRulesPath, complexityKey: jsonComplexityPath, routersKey: jsonRoutersPath}
	if roles := gjson.GetBytes(data, "governance.roles"); roles.Exists() {
		if err := json.Unmarshal([]byte(roles.Raw), &decl.roles); err != nil {
			return nil, fmt.Errorf("governance.roles: %w", err)
		}
	}
	if rules := gjson.GetBytes(data, jsonRulesPath); rules.Exists() {
		decl.hasRoutingRules = true
		if rules.Type != gjson.Null {
			if err := json.Unmarshal([]byte(rules.Raw), &decl.rules); err != nil {
				return nil, fmt.Errorf("%s: %w", jsonRulesPath, err)
			}
		}
	}
	if complexity := gjson.GetBytes(data, jsonComplexityPath); complexity.Exists() {
		decl.hasComplexity = true
		if complexity.Type != gjson.Null {
			decl.complexity = &configstore.ComplexityAnalyzerConfig{}
			if err := json.Unmarshal([]byte(complexity.Raw), decl.complexity); err != nil {
				return nil, fmt.Errorf("%s: %w", jsonComplexityPath, err)
			}
		}
	}
	// A null list is no list: the gateway reads it as an omitted section.
	routers := gjson.GetBytes(data, jsonRoutersPath)
	decl.hasRouters = routers.Exists() && routers.Type != gjson.Null
	decl.sourceOfTruth = strings.EqualFold(strings.TrimSpace(gjson.GetBytes(data, "source_of_truth").String()), "config.json")
	if routers.IsArray() {
		for i, entry := range routers.Array() {
			router, err := decodeDeclaredRouter([]byte(entry.Raw))
			if err != nil {
				return nil, fmt.Errorf("%s[%d]: %w", jsonRoutersPath, i, err)
			}
			decl.routers = append(decl.routers, router)
		}
	}
	if store := gjson.GetBytes(data, "config_store"); store.Exists() && store.Type != gjson.Null {
		decl.store = &configstore.Config{}
		if err := json.Unmarshal([]byte(store.Raw), decl.store); err != nil {
			return nil, fmt.Errorf("config_store: %w", err)
		}
		decl.storeDisabled = !decl.store.Enabled
	}
	return &jsonDocument{data: data, unit: indentUnit(data), decl: decl}, nil
}

// decodeDeclaredRouter reads the id and routing of a declared model router, and whether it sets
// tier_boundaries to anything but null.
func decodeDeclaredRouter(data []byte) (declaredRouter, error) {
	var entry struct {
		ID             string                          `json:"id"`
		Routing        *configstore.ModelRouterRouting `json:"routing"`
		TierBoundaries json.RawMessage                 `json:"tier_boundaries"`
	}
	if err := json.Unmarshal(data, &entry); err != nil {
		return declaredRouter{}, err
	}
	tiers := strings.TrimSpace(string(entry.TierBoundaries))
	return declaredRouter{id: entry.ID, routing: entry.Routing, tierBoundaries: tiers != "" && tiers != "null"}, nil
}

func (d *jsonDocument) declared() *declared { return d.decl }

func (d *jsonDocument) apply(p *plan) ([]byte, error) {
	out := append([]byte(nil), d.data...)
	var err error
	for _, edit := range p.roles {
		path := fmt.Sprintf("governance.roles.%d.", edit.index)
		for _, i := range edit.rename {
			out, err = replaceJSONValue(out, fmt.Sprintf("%spermissions.%d.resource", path, i), []byte(`"Routers"`))
			if err != nil {
				return nil, err
			}
		}
		for _, i := range edit.drop {
			item := gjson.GetBytes(out, fmt.Sprintf("%spermissions.%d", path, i))
			if !item.Exists() {
				return nil, errEditMismatch
			}
			out = deleteJSONItem(out, item.Index, item.Index+len(item.Raw))
		}
		out = deleteJSONKey(out, path+"entity_dac.RoutingRules")
		if edit.scope != "" {
			value, _ := json.Marshal(edit.scope)
			scopes := gjson.GetBytes(out, path+"entity_dac")
			if !scopes.IsObject() {
				return nil, errEditMismatch
			}
			if scopes.Get("Routers").Exists() {
				out, err = replaceJSONValue(out, path+"entity_dac.Routers", value)
				if err != nil {
					return nil, err
				}
			} else {
				out = d.addKey(out, scopes, "Routers", value)
			}
		}
	}
	for _, index := range p.tierBoundaries {
		out = deleteJSONKey(out, fmt.Sprintf("%s.%d.tier_boundaries", jsonRoutersPath, index))
	}
	for index, priority := range p.moved {
		if out, err = d.setInt(out, fmt.Sprintf("%s.%d.routing", jsonRoutersPath, index), "priority", priority); err != nil {
			return nil, err
		}
	}
	for index, previous := range p.previousPriority {
		path := fmt.Sprintf("%s.%d", jsonRoutersPath, index)
		if gjson.GetBytes(out, path+".migration").Exists() {
			if out, err = d.setInt(out, path+".migration", "previous_priority", previous); err != nil {
				return nil, err
			}
			continue
		}
		router := gjson.GetBytes(out, path)
		out = d.addKey(out, router, "migration", []byte(fmt.Sprintf(`{"previous_priority":%d}`, previous)))
	}
	items, err := routersJSON(p.routers)
	if err != nil {
		return nil, err
	}
	if len(items) > 0 {
		routers := gjson.GetBytes(out, jsonRoutersPath)
		switch {
		case routers.IsArray():
			out = d.appendToArray(out, routers, items)
		case routers.Exists() && routers.Type != gjson.Null:
			return nil, fmt.Errorf("%s is not a list", jsonRoutersPath)
		default:
			if routers.Exists() {
				out = deleteJSONKey(out, jsonRoutersPath)
			}
			out = d.addRootKey(out, jsonRoutersPath, items)
		}
	}
	out = deleteJSONKey(out, jsonRulesPath)
	out = deleteJSONKey(out, jsonComplexityPath)
	if governance := gjson.GetBytes(out, "governance"); governance.IsObject() && len(governance.Map()) == 0 {
		out = deleteJSONKey(out, "governance")
	}
	if !gjson.ValidBytes(out) {
		return nil, errors.New("the edited file is not valid JSON")
	}
	if err := verifyEdit(d.data, out, p, jsonLayout); err != nil {
		return nil, err
	}
	return out, nil
}

// setInt replaces an integer field or appends it to the enclosing object.
func (d *jsonDocument) setInt(data []byte, path, key string, n int) ([]byte, error) {
	object := gjson.GetBytes(data, path)
	if !object.IsObject() {
		return nil, fmt.Errorf("%s is not an object", path)
	}
	value := []byte(strconv.Itoa(n))
	if object.Get(key).Exists() {
		return replaceJSONValue(data, path+"."+key, value)
	}
	return d.addKey(data, object, key, value), nil
}

// addKey adds key, holding value, as the last key of object: on its own line at the indentation of
// the object's keys when the object spans lines, and inline when it is written on one line.
func (d *jsonDocument) addKey(data []byte, object gjson.Result, key string, value []byte) []byte {
	start := object.Index
	closing := start + len(object.Raw) - 1
	last := closing - 1
	for last > start && isJSONSpace(data[last]) {
		last--
	}
	name, _ := json.Marshal(key)
	colon := ": "
	if d.unit == "" {
		colon = ":"
	}
	entry := append(append(append([]byte(nil), name...), colon...), value...)
	if last == start {
		return splice(data, start+1, closing, entry)
	}
	if !bytes.Contains([]byte(object.Raw), []byte("\n")) {
		sep := ", "
		if d.unit == "" {
			sep = ","
		}
		return splice(data, last+1, last+1, append([]byte(sep), entry...))
	}
	firstKey := bytes.IndexByte(data[start+1:closing], '"') + start + 1
	insert := append([]byte(",\n"+lineIndent(data, firstKey)), entry...)
	return splice(data, last+1, last+1, insert)
}

func (d *jsonDocument) renderRouters(routers []configstore.ModelRouter) ([]byte, error) {
	items, err := routersJSON(routers)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString("[")
	for i, item := range items {
		if i > 0 {
			buf.WriteString(",")
		}
		buf.WriteString("\n  ")
		buf.Write(indentJSON(item, "  ", "  "))
	}
	if len(items) > 0 {
		buf.WriteString("\n")
	}
	buf.WriteString("]\n")
	return buf.Bytes(), nil
}

// indentUnit is the indentation of the first indented line: one level of the file's indentation.
func indentUnit(data []byte) string {
	for _, line := range bytes.Split(data, []byte("\n"))[1:] {
		trimmed := bytes.TrimLeft(line, " \t")
		if len(bytes.TrimSpace(trimmed)) == 0 {
			continue
		}
		if indent := line[:len(line)-len(trimmed)]; len(indent) > 0 {
			return string(indent)
		}
		return "  "
	}
	return ""
}

// lineIndent is the leading space of the line pos is on.
func lineIndent(data []byte, pos int) string {
	start := bytes.LastIndexByte(data[:pos], '\n') + 1
	end := start
	for end < len(data) && (data[end] == ' ' || data[end] == '\t') {
		end++
	}
	return string(data[start:end])
}

// indentJSON formats item with each line after the first starting with prefix.
func indentJSON(item []byte, prefix, unit string) []byte {
	var buf bytes.Buffer
	if err := json.Indent(&buf, item, prefix, unit); err != nil {
		return item
	}
	return buf.Bytes()
}

func isJSONSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// appendToArray adds items after the last element of array, each on its own line at the indentation
// of the array's elements (or one level in from the line the array opens on).
func (d *jsonDocument) appendToArray(data []byte, array gjson.Result, items [][]byte) []byte {
	start := array.Index
	closing := start + len(array.Raw) - 1
	last := closing - 1
	for last > start && isJSONSpace(data[last]) {
		last--
	}
	empty := last == start
	if d.unit == "" {
		var buf bytes.Buffer
		for i, item := range items {
			if !empty || i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(item)
		}
		return splice(data, last+1, last+1, buf.Bytes())
	}
	openIndent := lineIndent(data, start)
	elemIndent := openIndent + d.unit
	if elements := array.Array(); len(elements) > 0 {
		elemIndent = lineIndent(data, elements[0].Index)
	}
	var buf bytes.Buffer
	for i, item := range items {
		if !empty || i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString("\n" + elemIndent)
		buf.Write(indentJSON(item, elemIndent, d.unit))
	}
	if empty {
		buf.WriteString("\n" + openIndent)
		return splice(data, start+1, closing, buf.Bytes())
	}
	return splice(data, last+1, last+1, buf.Bytes())
}

// addRootKey adds key, holding items as a list, as the last key of the file's object.
func (d *jsonDocument) addRootKey(data []byte, key string, items [][]byte) []byte {
	closing := bytes.LastIndexByte(data, '}')
	last := closing - 1
	for last >= 0 && isJSONSpace(data[last]) {
		last--
	}
	name, _ := json.Marshal(key)
	var buf bytes.Buffer
	if data[last] != '{' {
		buf.WriteByte(',')
	}
	if d.unit == "" {
		buf.Write(name)
		buf.WriteString(":[")
		buf.Write(bytes.Join(items, []byte(",")))
		buf.WriteString("]")
		return splice(data, last+1, last+1, buf.Bytes())
	}
	elemIndent := d.unit + d.unit
	buf.WriteString("\n" + d.unit)
	buf.Write(name)
	buf.WriteString(": [")
	for i, item := range items {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString("\n" + elemIndent)
		buf.Write(indentJSON(item, elemIndent, d.unit))
	}
	buf.WriteString("\n" + d.unit + "]")
	if data[last] == '{' {
		buf.WriteString("\n")
	}
	return splice(data, last+1, last+1, buf.Bytes())
}

// deleteJSONKey removes the key path names, with its value and the comma that separates it from
// its neighbour, and leaves every other byte as it was.
func deleteJSONKey(data []byte, path string) []byte {
	value := gjson.GetBytes(data, path)
	if !value.Exists() {
		return data
	}
	valueEnd := value.Index + len(value.Raw)
	i := value.Index - 1
	for i >= 0 && isJSONSpace(data[i]) {
		i--
	}
	if i < 0 || data[i] != ':' {
		return data
	}
	i--
	for i >= 0 && isJSONSpace(data[i]) {
		i--
	}
	if i < 0 || data[i] != '"' {
		return data
	}
	i--
	for i >= 0 && !(data[i] == '"' && !escaped(data, i)) {
		i--
	}
	return deleteJSONItem(data, i, valueEnd)
}

// deleteJSONItem removes an object member or array element with its separator.
func deleteJSONItem(data []byte, keyStart, valueEnd int) []byte {
	before := keyStart - 1
	for before >= 0 && isJSONSpace(data[before]) {
		before--
	}
	if before >= 0 && data[before] == ',' {
		return splice(data, before, valueEnd, nil)
	}
	after := valueEnd
	for after < len(data) && isJSONSpace(data[after]) {
		after++
	}
	if after < len(data) && data[after] == ',' {
		after++
		for after < len(data) && isJSONSpace(data[after]) {
			after++
		}
		return splice(data, keyStart, after, nil)
	}
	// The only item leaves an empty container.
	return splice(data, before+1, after, nil)
}

// escaped reports whether the quote at i is escaped by an odd number of backslashes.
func escaped(data []byte, i int) bool {
	n := 0
	for j := i - 1; j >= 0 && data[j] == '\\'; j-- {
		n++
	}
	return n%2 == 1
}

// replaceJSONValue replaces the value path names with value.
func replaceJSONValue(data []byte, path string, value []byte) ([]byte, error) {
	current := gjson.GetBytes(data, path)
	if !current.Exists() {
		return nil, fmt.Errorf("%s is not in the file", path)
	}
	return splice(data, current.Index, current.Index+len(current.Raw), value), nil
}

// splice returns data with data[start:end] replaced by insert.
func splice(data []byte, start, end int, insert []byte) []byte {
	out := make([]byte, 0, len(data)-(end-start)+len(insert))
	out = append(out, data[:start]...)
	out = append(out, insert...)
	return append(out, data[end:]...)
}
