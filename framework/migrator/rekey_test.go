package migrator

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// rekeyNamed is a table keyed by its name, with a column another build added beside the ones it
// declares.
type rekeyNamed struct {
	Name    string `gorm:"primaryKey;type:varchar(64)"`
	Comment string `gorm:"type:varchar(255)"`
}

// TableName is the table both models name.
func (rekeyNamed) TableName() string { return "rekey_test" }

// rekeyNamedOwned is the column and index another build added to rekey_test.
type rekeyNamedOwned struct {
	Owner *string `gorm:"type:varchar(255);index:idx_rekey_test_owner"`
}

// TableName is the table both models name.
func (rekeyNamedOwned) TableName() string { return "rekey_test" }

// rekeyKeyed is rekey_test keyed by an ID, with its name a unique column.
type rekeyKeyed struct {
	ID      string `gorm:"primaryKey;type:varchar(36)"`
	Name    string `gorm:"type:varchar(64);uniqueIndex:idx_rekey_test_name"`
	Comment string `gorm:"type:varchar(255)"`
}

// TableName is the table both models name.
func (rekeyKeyed) TableName() string { return "rekey_test" }

// TestKeyByUUIDKeepsTheColumnsTheModelDoesNotDeclare checks that keying a table by a UUID keeps a
// column another build added to it, which the model does not declare, with each row's value and the
// index on it, and that a second run changes nothing.
func TestKeyByUUIDKeepsTheColumnsTheModelDoesNotDeclare(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "rekey.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&rekeyNamed{}))
	require.NoError(t, db.Migrator().AddColumn(&rekeyNamedOwned{}, "Owner"))
	require.NoError(t, db.Migrator().CreateIndex(&rekeyNamedOwned{}, "idx_rekey_test_owner"))
	owner := "user-1"
	require.NoError(t, db.Table("rekey_test").Create([]map[string]any{
		{"name": "alpha", "comment": "first", "owner": owner},
		{"name": "beta", "comment": "second", "owner": nil},
	}).Error)

	ids, err := KeyByUUID(db, nil, &rekeyKeyed{}, "ID", "name")
	require.NoError(t, err)
	require.Len(t, ids, 2)

	type row struct {
		ID      string
		Name    string
		Comment string
		Owner   *string
	}
	var rows []row
	require.NoError(t, db.Table("rekey_test").Order("name").Find(&rows).Error)
	require.Equal(t, []row{
		{ID: ids["alpha"], Name: "alpha", Comment: "first", Owner: &owner},
		{ID: ids["beta"], Name: "beta", Comment: "second"},
	}, rows, "every row keeps its value of the column the model does not declare")
	keyed, err := primaryKeyIs(db, &rekeyKeyed{}, "id")
	require.NoError(t, err)
	require.True(t, keyed, "the table is keyed by the ID")
	require.True(t, db.Migrator().HasIndex(&rekeyNamedOwned{}, "idx_rekey_test_owner"), "the index on the kept column is kept")
	require.True(t, db.Migrator().HasIndex(&rekeyKeyed{}, "idx_rekey_test_name"), "the model's own index is created")

	again, err := KeyByUUID(db, nil, &rekeyKeyed{}, "ID", "name")
	require.NoError(t, err)
	require.Equal(t, ids, again, "a second run changes nothing")
}
