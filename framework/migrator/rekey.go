package migrator

import (
	"database/sql"
	"fmt"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"gorm.io/gorm"
	gormschema "gorm.io/gorm/schema"
)

// rekeyBatch is how many rows a rebuild writes back per statement, which keeps a batch under the
// drivers' bind-parameter limits.
const rekeyBatch = 200

// KeyByUUID makes the table of model keyed by a UUID instead of keyColumn, the natural key it was
// keyed by: model declares field, the ID, as its primary key and keyColumn as a unique column. A
// table still keyed by keyColumn gets the column backing field when missing and a new UUID in it for
// every row with none, and is then rebuilt from model, every row kept, so the ID becomes the primary
// key. A column the table has that model does not declare, one another build added to it, is kept
// with its values, and so is each index over only such columns (see undeclaredColumns). It returns
// the ID of every row by its keyColumn value, so a step that moves other tables onto the ID can map
// their rows. A table already keyed by the ID is only read, so running it again
// changes nothing, and a table that does not exist gives no IDs. The rebuild drops the table: on
// SQLite it must run with foreign keys off, or the drop deletes the rows that reference it, and on
// Postgres the drop removes the foreign keys other tables hold on it, which come back when
// RekeyByParentID rebuilds those tables.
func KeyByUUID(tx *gorm.DB, logger schemas.Logger, model any, field, keyColumn string) (map[string]string, error) {
	mig := tx.Migrator()
	if !mig.HasTable(model) {
		return map[string]string{}, nil
	}
	stmt := &gorm.Statement{DB: tx}
	if err := stmt.Parse(model); err != nil {
		return nil, fmt.Errorf("failed to parse schema for %T: %w", model, err)
	}
	f := stmt.Schema.LookUpField(field)
	if f == nil {
		return nil, fmt.Errorf("failed to look up field with name: %s", field)
	}
	keyed, err := primaryKeyIs(tx, model, f.DBName)
	if err != nil {
		return nil, err
	}
	if !keyed {
		if err := AddColumnIfNotExists(tx, logger, model, field); err != nil {
			return nil, err
		}
	}
	var rows []struct {
		RekeyKey string
		RekeyID  sql.NullString
	}
	if err := tx.Table(stmt.Table).Select(keyColumn + " AS rekey_key, " + f.DBName + " AS rekey_id").Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read %s: %w", stmt.Table, err)
	}
	ids := make(map[string]string, len(rows))
	for _, row := range rows {
		id := row.RekeyID.String
		if !row.RekeyID.Valid || id == "" {
			id = uuid.NewString()
			if err := tx.Table(stmt.Table).Where(keyColumn+" = ?", row.RekeyKey).UpdateColumn(f.DBName, id).Error; err != nil {
				return nil, fmt.Errorf("set the %s of %s %q: %w", f.DBName, stmt.Table, row.RekeyKey, err)
			}
		}
		ids[row.RekeyKey] = id
	}
	if keyed {
		return ids, nil
	}
	extra, err := undeclaredColumns(tx, model, stmt.Schema)
	if err != nil {
		return nil, err
	}
	n, err := rebuild(tx, model, extra, func(map[string]any) bool { return true })
	if err != nil {
		return nil, err
	}
	if logger != nil {
		logger.Info("[migrator] %s is now keyed by %s (%d rows)", stmt.Table, f.DBName, n)
	}
	return ids, nil
}

// undeclared holds the columns a table has that its model does not declare, as one struct type
// with a field per column, whose tags give the column's type and the indexes on it, so the columns
// can be added to the table again once it is rebuilt from the model.
type undeclared struct {
	model   any
	fields  []string
	columns map[string]bool
	indexes []string
}

// undeclaredColumns reads the columns the table of model has that model does not declare, which
// another build added to it, with the indexes that cover only such columns. Each column is described
// by its database type and is added back nullable, with no default: the rows written back carry
// their values. An index is carried by its name, columns and uniqueness only, so an index that also
// covers a declared column is not created again and a partial index comes back over every row: a
// build that adds a column to a table keyed this way indexes it with a plain index of its own. It
// returns nil when the table has no such column.
func undeclaredColumns(tx *gorm.DB, model any, s *gormschema.Schema) (*undeclared, error) {
	mig := tx.Migrator()
	types, err := mig.ColumnTypes(model)
	if err != nil {
		return nil, fmt.Errorf("read the columns of %s: %w", s.Table, err)
	}
	tags := map[string][]string{}
	var order []string
	for _, ct := range types {
		if _, ok := s.FieldsByDBName[ct.Name()]; ok {
			continue
		}
		tags[ct.Name()] = []string{"column:" + ct.Name(), "type:" + columnDDLType(ct)}
		order = append(order, ct.Name())
	}
	if len(order) == 0 {
		return nil, nil
	}
	indexes, err := mig.GetIndexes(model)
	if err != nil {
		return nil, fmt.Errorf("read the indexes of %s: %w", s.Table, err)
	}
	out := &undeclared{columns: make(map[string]bool, len(order))}
	for _, idx := range indexes {
		if primary, ok := idx.PrimaryKey(); ok && primary {
			continue
		}
		columns := idx.Columns()
		covered := len(columns) > 0
		for _, column := range columns {
			if _, ok := tags[column]; !ok {
				covered = false
			}
		}
		if !covered {
			continue
		}
		kind := "index"
		if unique, ok := idx.Unique(); ok && unique {
			kind = "uniqueIndex"
		}
		for i, column := range columns {
			tags[column] = append(tags[column], fmt.Sprintf("%s:%s,priority:%d", kind, idx.Name(), i+1))
		}
		out.indexes = append(out.indexes, idx.Name())
	}
	fields := make([]reflect.StructField, 0, len(order))
	for i, column := range order {
		name := fmt.Sprintf("Column%d", i)
		fields = append(fields, reflect.StructField{
			Name: name,
			Type: reflect.TypeOf(sql.NullString{}),
			Tag:  reflect.StructTag(`gorm:"` + strings.Join(tags[column], ";") + `"`),
		})
		out.fields = append(out.fields, name)
		out.columns[column] = true
	}
	out.model = reflect.New(reflect.StructOf(fields)).Interface()
	return out, nil
}

// columnDDLType is the type a column is declared with, as the database reports it: SQLite gives the
// declared type whole, Postgres its type name, to which the length of a character type and the
// precision and scale of a numeric one are added.
func columnDDLType(ct gorm.ColumnType) string {
	if declared, ok := ct.ColumnType(); ok && declared != "" {
		return declared
	}
	name := ct.DatabaseTypeName()
	switch strings.ToLower(name) {
	case "varchar", "character varying", "bpchar", "char", "character":
		if length, ok := ct.Length(); ok && length > 0 {
			return fmt.Sprintf("%s(%d)", name, length)
		}
	case "numeric", "decimal":
		if precision, scale, ok := ct.DecimalSize(); ok && precision > 0 {
			return fmt.Sprintf("%s(%d,%d)", name, precision, scale)
		}
	}
	return name
}

// primaryKeyIs reports whether column is the primary key of the table of model.
func primaryKeyIs(tx *gorm.DB, model any, column string) (bool, error) {
	types, err := tx.Migrator().ColumnTypes(model)
	if err != nil {
		return false, err
	}
	for _, ct := range types {
		if ct.Name() == column {
			pk, ok := ct.PrimaryKey()
			return ok && pk, nil
		}
	}
	return false, nil
}

// RekeyByParentID moves the table of model from naming its parent by name (nameColumn) to naming
// it by ID (idColumn): it rebuilds the table from model, which keys and constrains it on idColumn,
// with each row's idColumn set to ids[name]. The rows keep nameColumn when model still has it. A
// row whose name ids does not hold names a parent that no longer exists, so it is logged and not
// written back. The table must be a leaf: dropping it drops nothing else, and its own foreign keys
// come back from model. A foreign key another model declares on it, such as a has-many on its
// holder, does not; the caller creates it again when it reports the table rebuilt. A table that
// already has idColumn, or does not exist, is left as it is and reported not rebuilt.
func RekeyByParentID(tx *gorm.DB, logger schemas.Logger, model any, nameColumn, idColumn string, ids map[string]string) (bool, error) {
	mig := tx.Migrator()
	if !mig.HasTable(model) || mig.HasColumn(model, idColumn) {
		return false, nil
	}
	stmt := &gorm.Statement{DB: tx}
	if err := stmt.Parse(model); err != nil {
		return false, fmt.Errorf("failed to parse schema for %T: %w", model, err)
	}
	table := stmt.Table
	n, err := rebuild(tx, model, nil, func(row map[string]any) bool {
		name := columnString(row[nameColumn])
		id, ok := ids[name]
		if !ok {
			if logger != nil {
				logger.Warn("[migrator] %s: dropping a row whose %s %q names nothing that exists", table, nameColumn, name)
			}
			return false
		}
		row[idColumn] = id
		return true
	})
	if err != nil {
		return false, err
	}
	if logger != nil {
		logger.Info("[migrator] %s now names its parent by %s (%d rows)", table, idColumn, n)
	}
	return true, nil
}

// rebuild reads every row of the table of model, drops the table, creates it again from model, adds
// back the columns and indexes extra describes when it is not nil, and writes back each row keep
// accepts, after keep has edited it, holding only the columns the rebuilt table has. It returns how
// many rows it wrote back.
func rebuild(tx *gorm.DB, model any, extra *undeclared, keep func(row map[string]any) bool) (int, error) {
	mig := tx.Migrator()
	stmt := &gorm.Statement{DB: tx}
	if err := stmt.Parse(model); err != nil {
		return 0, fmt.Errorf("failed to parse schema for %T: %w", model, err)
	}
	table := stmt.Table
	var rows []map[string]any
	if err := tx.Table(table).Find(&rows).Error; err != nil {
		return 0, fmt.Errorf("read %s: %w", table, err)
	}
	if err := mig.DropTable(model); err != nil {
		return 0, fmt.Errorf("drop %s: %w", table, err)
	}
	if err := mig.CreateTable(model); err != nil {
		return 0, fmt.Errorf("create %s: %w", table, err)
	}
	if extra != nil {
		added := tx.Table(table).Migrator()
		for _, field := range extra.fields {
			if err := added.AddColumn(extra.model, field); err != nil {
				return 0, fmt.Errorf("add back a column of %s: %w", table, err)
			}
		}
		for _, index := range extra.indexes {
			if err := added.CreateIndex(extra.model, index); err != nil {
				return 0, fmt.Errorf("create %s on %s again: %w", index, table, err)
			}
		}
	}
	kept := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if !keep(row) {
			continue
		}
		for column := range row {
			if _, ok := stmt.Schema.FieldsByDBName[column]; !ok && (extra == nil || !extra.columns[column]) {
				delete(row, column)
			}
		}
		kept = append(kept, row)
	}
	for start := 0; start < len(kept); start += rekeyBatch {
		batch := kept[start:min(start+rekeyBatch, len(kept))]
		if err := tx.Table(table).Create(&batch).Error; err != nil {
			return 0, fmt.Errorf("write %s back: %w", table, err)
		}
	}
	return len(kept), nil
}

// columnString is a text column's value as a map read returns it, which a driver may give as bytes.
func columnString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	case nil:
		return ""
	default:
		return fmt.Sprint(s)
	}
}
