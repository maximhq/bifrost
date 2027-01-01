package lib

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
)

// ConvertConfigCommand is how an operator converts a config.json written for the retired
// organization blocks. The boot warning names it.
const ConvertConfigCommand = "bifrost-http -convert-config <path to config.json> -out <path to write>"

// ConfigSectionConverter rewrites one retired part of an old config.json into the current shape. A
// build registers one for each retired section it owns, so the converter and the boot load cover
// it without this package knowing the section.
type ConfigSectionConverter struct {
	// Name labels the converter in notes.
	Name string
	// Retired lists the JSON paths of the retired fields doc still uses, empty when it uses none.
	Retired func(doc map[string]any) []string
	// Convert rewrites the retired fields in place, reporting anything it drops or changes through note.
	Convert func(doc map[string]any, note func(format string, args ...any)) error
	// RetiredHashes returns the config hashes a converted record may have been stored under while the
	// file still used the retired shape, nil for a type this converter does not own. listed holds the
	// IDs of the governance.budgets rows the record owns.
	RetiredHashes func(record configstore.EntityConfig, listed []string) ([]string, error)
}

var (
	configSectionConvertersMu sync.RWMutex
	configSectionConverters   []ConfigSectionConverter
)

// RegisterConfigSectionConverter adds a converter that runs after the built-in one, in registration
// order. Register before LoadConfig, so the boot check knows the section is retired.
func RegisterConfigSectionConverter(c ConfigSectionConverter) {
	configSectionConvertersMu.Lock()
	defer configSectionConvertersMu.Unlock()
	configSectionConverters = append(configSectionConverters, c)
}

// sectionConverters returns the built-in converter followed by the registered ones.
func sectionConverters() []ConfigSectionConverter {
	configSectionConvertersMu.RLock()
	defer configSectionConvertersMu.RUnlock()
	return append([]ConfigSectionConverter{organizationConverter}, configSectionConverters...)
}

// RetiredConfigFields lists the JSON paths of every retired field doc still uses, across the
// built-in and registered converters.
func RetiredConfigFields(doc map[string]any) []string {
	var paths []string
	for _, c := range sectionConverters() {
		if c.Retired != nil {
			paths = append(paths, c.Retired(doc)...)
		}
	}
	return paths
}

// loadRetiredConfig converts a config.json that still uses retired fields, in memory, and warns once
// naming them and what the conversion dropped. The file is left as it is, and a file with nothing
// retired comes back unchanged.
func loadRetiredConfig(data []byte, doc map[string]any, path string) ([]byte, map[string]any, error) {
	retired := RetiredConfigFields(doc)
	if len(retired) == 0 {
		return data, doc, nil
	}
	converted, notes, err := ConvertConfig(data)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to convert the deprecated fields of %s: %w", path, err)
	}
	var out map[string]any
	if err := json.Unmarshal(converted, &out); err != nil {
		return nil, nil, fmt.Errorf("failed to read the converted config: %w", err)
	}
	const shown = 10
	more := ""
	if len(retired) > shown {
		more = fmt.Sprintf(" and %d more", len(retired)-shown)
	}
	message := fmt.Sprintf("config file %s uses deprecated fields, loaded as governance.entities records and owner {type, id}: %s%s.", path, strings.Join(retired[:min(len(retired), shown)], ", "), more)
	if len(notes) > 0 {
		message += " Notes: " + strings.Join(notes, "; ") + "."
	}
	logger.Warn("%s Convert the file with: %s", message, ConvertConfigCommand)
	return converted, out, nil
}

// storedUnderRetiredHash reports whether hash is one the record was stored under while the file used
// the retired shape, which means the file has not changed it since.
func storedUnderRetiredHash(hash string, record configstore.EntityConfig, budgets []tables.TableBudget) bool {
	if hash == "" {
		return false
	}
	var listed []string
	for i := range budgets {
		if b := &budgets[i]; b.OwnerType != nil && b.OwnerID != nil && *b.OwnerType == record.Type && *b.OwnerID == record.ID {
			listed = append(listed, b.ID)
		}
	}
	for _, c := range sectionConverters() {
		if c.RetiredHashes == nil {
			continue
		}
		hashes, err := c.RetiredHashes(record, listed)
		if err != nil {
			logger.Warn("failed to generate the earlier hash of %s record %s: %v", record.Type, record.ID, err)
			continue
		}
		if slices.Contains(hashes, hash) {
			return true
		}
	}
	return false
}

// budgetStoredBeforeOwners reports whether a stored budget differs from the file's only in that its
// hash was taken before hashes covered the owner.
func budgetStoredBeforeOwners(stored, file tables.TableBudget) bool {
	if file.OwnerType == nil || file.OwnerID == nil || stored.OwnerType == nil || stored.OwnerID == nil ||
		*file.OwnerType != *stored.OwnerType || *file.OwnerID != *stored.OwnerID {
		return false
	}
	file.OwnerType, file.OwnerID = nil, nil
	hash, err := configstore.GenerateBudgetHash(file)
	return err == nil && hash == stored.ConfigHash
}

// configHashStamp replaces the hash a row is stored under, leaving the rest of the row alone.
type configHashStamp struct {
	row  any // the row with its primary key set
	hash string
}

// stampConfigHashes writes the current hash on rows kept under an earlier form of it, so the next
// change to the file is told apart from them.
func stampConfigHashes(tx *gorm.DB, stamps []configHashStamp) error {
	for _, s := range stamps {
		if err := tx.Model(s.row).UpdateColumn("config_hash", s.hash).Error; err != nil {
			return fmt.Errorf("failed to update a config hash: %w", err)
		}
	}
	return nil
}

// ConvertConfig rewrites a config.json document that uses retired fields into the current shape,
// returning the new document and notes about anything dropped or changed. Keys are written in
// alphabetical order, and numbers keep their exact text. A document with nothing retired comes back
// re-encoded, with no notes.
func ConvertConfig(data []byte) ([]byte, []string, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var doc map[string]any
	if err := decoder.Decode(&doc); err != nil {
		return nil, nil, fmt.Errorf("failed to parse config: %w", err)
	}
	if doc == nil {
		return nil, nil, errors.New("config is not a JSON object")
	}
	var notes []string
	for _, c := range sectionConverters() {
		if c.Convert == nil {
			continue
		}
		name := c.Name
		note := func(format string, args ...any) {
			notes = append(notes, name+": "+fmt.Sprintf(format, args...))
		}
		if err := c.Convert(doc, note); err != nil {
			return nil, notes, fmt.Errorf("%s: %w", c.Name, err)
		}
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(doc); err != nil {
		return nil, notes, fmt.Errorf("failed to write config: %w", err)
	}
	return out.Bytes(), notes, nil
}

// RunConvertConfig implements -convert-config: it converts the file at in and writes the result to
// out, or to stdout when out is empty. Converting a file onto itself keeps the original beside it as
// <in>.bak. Notes go to stderr.
func RunConvertConfig(in, out string, stdout, stderr io.Writer) error {
	data, err := os.ReadFile(in)
	if err != nil {
		return fmt.Errorf("failed to read %s: %w", in, err)
	}
	converted, notes, err := ConvertConfig(data)
	for _, n := range notes {
		fmt.Fprintln(stderr, "note: "+n)
	}
	if err != nil {
		return err
	}
	if out == "" {
		_, err := stdout.Write(converted)
		return err
	}
	if same, _ := sameFile(in, out); same {
		if err := os.WriteFile(in+".bak", data, 0o600); err != nil {
			return fmt.Errorf("failed to keep a copy of %s: %w", in, err)
		}
		fmt.Fprintf(stderr, "kept the original as %s.bak\n", in)
	}
	if err := os.WriteFile(out, converted, 0o600); err != nil {
		return fmt.Errorf("failed to write %s: %w", out, err)
	}
	fmt.Fprintf(stderr, "wrote %s\n", out)
	return nil
}

// ConvertConfigArgs finds -convert-config and -out in command-line arguments, in the forms the flag
// package accepts (one or two dashes, a space or "="), for a binary that must handle the conversion
// before its own setup runs. ok is false when -convert-config is absent.
func ConvertConfigArgs(args []string) (in, out string, ok bool) {
	for i := 0; i < len(args); i++ {
		name, value, hasValue := strings.Cut(strings.TrimLeft(args[i], "-"), "=")
		if !strings.HasPrefix(args[i], "-") || (name != "convert-config" && name != "out") {
			continue
		}
		if !hasValue && i+1 < len(args) {
			i++
			value = args[i]
		}
		if name == "convert-config" {
			in, ok = value, value != ""
		} else {
			out = value
		}
	}
	return in, out, ok
}

// sameFile reports whether two paths name the same existing file.
func sameFile(a, b string) (bool, error) {
	ai, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(ai, bi), nil
}

// organizationConverter is the built-in converter: governance.teams and governance.customers become
// records in governance.entities, a team's customer_id its primary parent, and the per-kind owner
// fields of virtual keys and budgets the owner they name.
var organizationConverter = ConfigSectionConverter{
	Name:    "organization",
	Retired: retiredOrganizationFields,
	Convert: convertOrganization,
	// Teams and customers were hashed with the budgets they declared, and by some releases' upgrades
	// with the listed budgets they owned too.
	RetiredHashes: configstore.RetiredEntityHashes,
}

// retiredOwnerFields are the per-kind owner fields keys and budgets no longer read.
var retiredOwnerFields = []struct{ field, entityType string }{
	{"team_id", schemas.EntityTypeTeam},
	{"customer_id", schemas.EntityTypeCustomer},
	{"business_unit_id", schemas.EntityTypeBusinessUnit},
}

// retiredOrganizationFields lists the retired organization fields doc uses.
func retiredOrganizationFields(doc map[string]any) []string {
	gov, _ := doc["governance"].(map[string]any)
	if gov == nil {
		return nil
	}
	var paths []string
	for _, section := range []string{"teams", "customers"} {
		if _, ok := gov[section]; ok {
			paths = append(paths, "governance."+section)
		}
	}
	for i, vk := range ConfigObjects(gov["virtual_keys"]) {
		for _, f := range retiredOwnerFields {
			if _, ok := vk[f.field]; ok {
				paths = append(paths, fmt.Sprintf("governance.virtual_keys[%d].%s", i, f.field))
			}
		}
		for _, field := range []string{"owner_type", "owner_id"} {
			if _, ok := vk[field]; ok {
				paths = append(paths, fmt.Sprintf("governance.virtual_keys[%d].%s", i, field))
			}
		}
	}
	for i, b := range ConfigObjects(gov["budgets"]) {
		for _, f := range retiredOwnerFields {
			if _, ok := b[f.field]; ok {
				paths = append(paths, fmt.Sprintf("governance.budgets[%d].%s", i, f.field))
			}
		}
	}
	return paths
}

// recordFields are the keys a retired team, customer or business unit entry shares with a record in
// governance.entities, copied over as they are.
var recordFields = []string{"name", "source_id", "budgets", "rate_limit_id", "rate_limit", "calendar_aligned",
	"disable_content_logging", "profile", "config", "claims", "access_profile"}

// readOnlyRecordFields are counts the API returns on records, which a file may carry from a copied
// response; they are dropped without a note.
var readOnlyRecordFields = []string{"virtual_key_count", "team_count", "member_count", "config_hash", "created_at", "updated_at"}

// ConvertRecords turns the entries of a retired per-type section into the records of entityType's
// section in governance.entities, and removes the retired one. An empty section stays an empty section,
// so it still speaks for its type. parents names, for an entry, the parents it
// declares through its own fields (handled names those fields); every other field the record shape
// lacks is dropped with a note. An entry's budget_id names a governance.budgets row it holds, which
// is given the record as owner. Converters of other retired sections call it the same way.
func ConvertRecords(gov map[string]any, section, entityType string, parents func(entry map[string]any) []map[string]any, handled []string, note func(string, ...any)) {
	raw, present := gov[section]
	if !present {
		return
	}
	delete(gov, section)
	sections, _ := gov["entities"].(map[string]any)
	if sections == nil {
		sections = map[string]any{}
	}
	entities, _ := sections[entityType].([]any)
	if entities == nil {
		entities = []any{}
	}
	for i, entry := range ConfigObjects(raw) {
		record := map[string]any{}
		id, hasID := entry["id"]
		if hasID {
			record["id"] = id
		}
		for _, field := range recordFields {
			if value, ok := entry[field]; ok {
				record[field] = value
			}
		}
		if parents != nil {
			if list := parents(entry); len(list) > 0 {
				items := make([]any, 0, len(list))
				for _, p := range list {
					items = append(items, p)
				}
				record["parents"] = items
			}
		}
		label := fmt.Sprintf("%s[%d]", section, i)
		if hasID {
			label = fmt.Sprintf("%s %v", entityType, id)
		}
		if budgetID, ok := entry["budget_id"].(string); ok && budgetID != "" {
			if hasID {
				ownListedBudget(gov, budgetID, entityType, fmt.Sprint(id), label, note)
			} else {
				note("%s has no id, so its budget_id %q is dropped: give the record an id and set owner_type/owner_id on that budget", label, budgetID)
			}
		}
		for _, field := range sortedKeys(entry) {
			if field == "id" || field == "budget_id" || containsString(recordFields, field) || containsString(handled, field) || containsString(readOnlyRecordFields, field) {
				continue
			}
			note("%s: dropped %s, which records do not have", label, field)
		}
		entities = append(entities, record)
	}
	sections[entityType] = entities
	gov["entities"] = sections
}

// ownListedBudget makes the governance.budgets row with this id owned by the record.
func ownListedBudget(gov map[string]any, budgetID, ownerType, ownerID, label string, note func(string, ...any)) {
	for _, b := range ConfigObjects(gov["budgets"]) {
		if b["id"] == budgetID {
			b["owner_type"], b["owner_id"] = ownerType, ownerID
			return
		}
	}
	note("%s names budget_id %q, which governance.budgets does not declare; dropped", label, budgetID)
}

// convertOrganization rewrites teams, customers and the per-kind owner fields of doc in place.
func convertOrganization(doc map[string]any, note func(string, ...any)) error {
	gov, _ := doc["governance"].(map[string]any)
	if gov == nil {
		return nil
	}
	ConvertRecords(gov, "customers", schemas.EntityTypeCustomer, nil, nil, note)
	// A team's budget_id was never applied, so it is dropped rather than turned into ownership.
	for i, team := range ConfigObjects(gov["teams"]) {
		if budgetID, ok := team["budget_id"]; ok {
			delete(team, "budget_id")
			if s, _ := budgetID.(string); s != "" {
				note("team %v: dropped budget_id %q, which was never applied; list the budget under the team's budgets, or set owner_type/owner_id on it, to have the team hold it", cmpOr(team["id"], i), s)
			}
		}
	}
	ConvertRecords(gov, "teams", schemas.EntityTypeTeam, func(entry map[string]any) []map[string]any {
		if id, ok := entry["customer_id"].(string); ok && id != "" {
			return []map[string]any{{"type": schemas.EntityTypeCustomer, "id": id, "primary": true}}
		}
		return nil
	}, []string{"customer_id"}, note)
	for i, vk := range ConfigObjects(gov["virtual_keys"]) {
		convertKeyOwner(vk, fmt.Sprintf("virtual key %v", cmpOr(vk["id"], vk["name"], i)), note)
	}
	for i, b := range ConfigObjects(gov["budgets"]) {
		label := fmt.Sprintf("budget %v", cmpOr(b["id"], i))
		_, hasOwner := b["owner_type"]
		for _, f := range retiredOwnerFields {
			id, ok := b[f.field]
			if !ok {
				continue
			}
			delete(b, f.field)
			s, _ := id.(string)
			switch {
			case s == "":
			case f.entityType == schemas.EntityTypeBusinessUnit:
				// Never read on a listed budget: a unit declares its budgets itself.
				note("%s: dropped business_unit_id, which was never applied; declare the budget on the business unit's record", label)
			case hasOwner:
				note("%s: dropped %s, since it already names an owner", label, f.field)
			default:
				b["owner_type"], b["owner_id"] = f.entityType, s
				hasOwner = true
			}
		}
	}
	return nil
}

// convertKeyOwner replaces a key's per-kind owner fields, or its owner pair, with owner {type, id}.
// The first one set wins, team before customer before business unit, as the retired loader read them.
func convertKeyOwner(vk map[string]any, label string, note func(string, ...any)) {
	var owner map[string]any
	if existing, ok := vk["owner"].(map[string]any); ok {
		owner = existing
	}
	ownerType, _ := vk["owner_type"].(string)
	ownerID, _ := vk["owner_id"].(string)
	delete(vk, "owner_type")
	delete(vk, "owner_id")
	if owner == nil && ownerType != "" && ownerID != "" {
		owner = map[string]any{"type": ownerType, "id": ownerID}
	}
	for _, f := range retiredOwnerFields {
		id, ok := vk[f.field]
		if !ok {
			continue
		}
		delete(vk, f.field)
		s, _ := id.(string)
		if s == "" {
			continue
		}
		if owner != nil {
			note("%s: dropped %s %q, since the key already names an owner (a key has one owner)", label, f.field, s)
			continue
		}
		owner = map[string]any{"type": f.entityType, "id": s}
	}
	if owner != nil {
		vk["owner"] = owner
	}
}

// ConfigObjects returns the JSON objects in a decoded array, skipping anything else.
func ConfigObjects(v any) []map[string]any {
	list, _ := v.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// containsString reports whether list holds s.
func containsString(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

// cmpOr returns the first value that is neither nil nor an empty string.
func cmpOr(values ...any) any {
	for _, v := range values {
		if s, ok := v.(string); ok && s == "" {
			continue
		}
		if v != nil {
			return v
		}
	}
	return nil
}

// sortedKeys returns m's keys in order, for stable notes.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
