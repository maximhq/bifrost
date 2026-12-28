package migrator

import (
	"errors"
	"fmt"
	"regexp"
	"slices"

	"gorm.io/gorm"
)

// sqliteForeignKey matches a named foreign key in the statement that made a SQLite table: its name and its column.
var sqliteForeignKey = regexp.MustCompile("(?i)CONSTRAINT [`\"]?(\\w+)[`\"]? FOREIGN KEY ?\\([`\"]?(\\w+)[`\"]?\\)")

// DropForeignKeys drops the foreign keys of table on any of columns, or all of them when none is given. A table or
// column without one is left alone. Their names are read from the database, since they depend on the version that
// made the table. SQLite makes the table again to drop one, so call it there inside WithoutSQLiteForeignKeys.
func DropForeignKeys(tx *gorm.DB, table string, columns ...string) error {
	var names, indexes []string
	if tx.Dialector.Name() == "sqlite" {
		var ddl string
		if err := tx.Table("sqlite_master").Select("sql").Where("type = 'table' AND name = ?", table).Scan(&ddl).Error; err != nil {
			return err
		}
		for _, key := range sqliteForeignKey.FindAllStringSubmatch(ddl, -1) {
			if len(columns) == 0 || slices.Contains(columns, key[2]) {
				names = append(names, key[1])
			}
		}
		// Dropping a constraint makes the table again, without its indexes.
		if err := tx.Table("sqlite_master").Where("type = 'index' AND tbl_name = ? AND sql IS NOT NULL", table).Pluck("sql", &indexes).Error; err != nil {
			return err
		}
	} else {
		schema := "CURRENT_SCHEMA()"
		if tx.Dialector.Name() == "mysql" {
			schema = "DATABASE()"
		}
		q := tx.Table("information_schema.table_constraints AS c").
			Joins("JOIN information_schema.key_column_usage AS k ON k.table_schema = c.table_schema AND k.table_name = c.table_name AND k.constraint_name = c.constraint_name").
			Where("c.constraint_type = 'FOREIGN KEY' AND c.table_schema = "+schema+" AND c.table_name = ?", table)
		if len(columns) > 0 {
			q = q.Where("k.column_name IN ?", columns)
		}
		if err := q.Distinct().Pluck("c.constraint_name", &names).Error; err != nil {
			return err
		}
	}
	if len(names) == 0 {
		return nil
	}
	for _, name := range names {
		if err := tx.Migrator().DropConstraint(table, name); err != nil {
			return fmt.Errorf("drop %s: %w", name, err)
		}
	}
	for _, index := range indexes {
		if err := tx.Exec(index).Error; err != nil {
			return fmt.Errorf("make an index again: %w", err)
		}
	}
	return nil
}

// WithoutSQLiteForeignKeys calls fn while SQLite enforces no foreign keys on db; on another database it only calls
// fn. Making a table again drops the old one, which would delete the rows whose keys cascade from it. The setting is
// a connection's and does not change inside a transaction, so the pool keeps to one connection meanwhile, and fn
// begins its own transaction.
func WithoutSQLiteForeignKeys(db *gorm.DB, fn func() error) (err error) {
	if db.Dialector.Name() != "sqlite" {
		return fn()
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	open := pool.Stats().MaxOpenConnections
	pool.SetMaxOpenConns(1)
	defer pool.SetMaxOpenConns(open)
	var enforced bool
	if err := db.Raw("PRAGMA foreign_keys").Scan(&enforced).Error; err != nil {
		return err
	}
	if enforced {
		if err := db.Exec("PRAGMA foreign_keys = OFF").Error; err != nil {
			return err
		}
		defer func() { err = errors.Join(err, db.Exec("PRAGMA foreign_keys = ON").Error) }()
	}
	return fn()
}
