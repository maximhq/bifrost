package migrator

import (
	"database/sql"
	"fmt"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"gorm.io/gorm"
)

// rekeyBatch is how many rows a rebuild writes back per statement, which keeps a batch under the
// drivers' bind-parameter limits.
const rekeyBatch = 200

// KeyByUUID makes the table of model keyed by a UUID instead of keyColumn, the natural key it was
// keyed by: model declares field, the ID, as its primary key and keyColumn as a unique column. A
// table still keyed by keyColumn gets the column backing field when missing and a new UUID in it for
// every row with none, and is then rebuilt from model, every row kept, so the ID becomes the primary
// key. It returns the ID of every row by its keyColumn value, so a step that moves other tables onto
// the ID can map their rows. A table already keyed by the ID is only read, so running it again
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
	n, err := rebuild(tx, model, func(map[string]any) bool { return true })
	if err != nil {
		return nil, err
	}
	if logger != nil {
		logger.Info("[migrator] %s is now keyed by %s (%d rows)", stmt.Table, f.DBName, n)
	}
	return ids, nil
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
	n, err := rebuild(tx, model, func(row map[string]any) bool {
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

// rebuild reads every row of the table of model, drops the table, creates it again from model and
// writes back each row keep accepts, after keep has edited it, holding only the columns model has.
// It returns how many rows it wrote back.
func rebuild(tx *gorm.DB, model any, keep func(row map[string]any) bool) (int, error) {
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
	kept := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if !keep(row) {
			continue
		}
		for column := range row {
			if _, ok := stmt.Schema.FieldsByDBName[column]; !ok {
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
