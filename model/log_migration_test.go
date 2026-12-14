package model

import (
	"bytes"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

// TestLogSchemaAvoidsEmptyStringDefaults guards against reintroducing
// gorm:"default:”" on Log string fields. With gorm v1.25.2 and
// gorm.io/driver/postgres v1.5.2, PostgreSQL stores empty string defaults as
// ”::character varying / ”::text, which fails the driver's default-value
// normalization regex and causes AutoMigrate to repeatedly issue ALTER TABLE
// (including TYPE varchar(n) USING ...) on every master startup.
func TestLogSchemaAvoidsEmptyStringDefaults(t *testing.T) {
	parsed, err := schema.Parse(&Log{}, &sync.Map{}, schema.NamingStrategy{})
	require.NoError(t, err)

	for _, field := range parsed.Fields {
		if field.GORMDataType != schema.String {
			continue
		}
		if !field.HasDefaultValue {
			continue
		}
		assert.NotEqual(
			t,
			"",
			field.DefaultValue,
			"Log.%s (%s) must not declare an empty string default (default:'') because PostgreSQL AutoMigrate will not converge",
			field.Name,
			field.DBName,
		)
	}
}

// TestLogMigrationCheckOnly guards the startup check of an existing logs table.
// The production logs table is very large: AutoMigrate would take an ACCESS
// EXCLUSIVE lock for ALTER TABLE and block writes for CREATE INDEX. The check
// must report drift without changing columns or indexes.
func TestLogMigrationCheckOnly(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)

	// An existing logs table that lacks one modeled column and one modeled index.
	require.NoError(t, db.Migrator().CreateTable(&Log{}))
	require.NoError(t, db.Migrator().DropIndex(&Log{}, "idx_logs_group"))
	require.NoError(t, db.Migrator().DropIndex(&Log{}, "idx_logs_account_id"))
	// Drop the column with raw SQL: the sqlite driver's DropColumn recreates the
	// table and discards every index, which would make this fixture meaningless.
	require.NoError(t, db.Exec("ALTER TABLE logs DROP COLUMN account_id").Error)
	require.False(t, db.Migrator().HasIndex(&Log{}, "idx_logs_group"))
	require.False(t, db.Migrator().HasColumn(&Log{}, "account_id"))
	require.True(t, db.Migrator().HasIndex(&Log{}, "idx_logs_user_id"))
	indexCountBefore := countLogIndexes(t, db)

	origLogDB := LOG_DB
	origLogType := common.LogDatabaseType()
	var logBuf bytes.Buffer
	origErrWriter := gin.DefaultErrorWriter
	LOG_DB = db
	// Route the startup entry point to the SQL log database, not ClickHouse.
	common.SetLogDatabaseType(common.DatabaseTypeSQLite)
	gin.DefaultErrorWriter = &logBuf
	t.Cleanup(func() {
		LOG_DB = origLogDB
		common.SetLogDatabaseType(origLogType)
		gin.DefaultErrorWriter = origErrWriter
	})

	require.NoError(t, migrateLOGDB())

	assert.False(t, db.Migrator().HasColumn(&Log{}, "account_id"), "missing column must not be added")
	assert.False(t, db.Migrator().HasIndex(&Log{}, "idx_logs_group"), "missing index must not be created")
	assert.Equal(t, indexCountBefore, countLogIndexes(t, db), "no index may be created or dropped")
	assert.True(t, db.Migrator().HasIndex(&Log{}, "idx_logs_user_id"), "existing index must be left untouched")

	assert.Contains(t, logBuf.String(), "logs table is missing column account_id")
	assert.Contains(t, logBuf.String(), "logs table is missing index idx_logs_group")
}

// TestLogMigrationCreatesMissingTable keeps the fresh-install path: when no logs
// table exists it is created in full, indexes included.
func TestLogMigrationCreatesMissingTable(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)

	origLogDB := LOG_DB
	origLogType := common.LogDatabaseType()
	LOG_DB = db
	common.SetLogDatabaseType(common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		LOG_DB = origLogDB
		common.SetLogDatabaseType(origLogType)
	})

	require.NoError(t, migrateLOGDB())

	assert.True(t, db.Migrator().HasTable(&Log{}))
	assert.True(t, db.Migrator().HasColumn(&Log{}, "account_id"))
	assert.True(t, db.Migrator().HasIndex(&Log{}, "idx_logs_group"))
}

func countLogIndexes(t *testing.T, db *gorm.DB) int {
	t.Helper()
	var names []string
	require.NoError(t, db.Raw("SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = 'logs'").Scan(&names).Error)
	return len(names)
}

// TestLogColumnNeedsAlterIgnoresNullDefault pins the check's reading of
// default:NULL: a nullable column without a default is not drift, otherwise
// every startup would report recharge_input_amount and its sibling.
func TestLogColumnNeedsAlterIgnoresNullDefault(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Migrator().CreateTable(&Log{}))

	stmt := &gorm.Statement{DB: db}
	require.NoError(t, stmt.Parse(&Log{}))
	columnTypes, err := db.Migrator().ColumnTypes(&Log{})
	require.NoError(t, err)

	existing := make(map[string]gorm.ColumnType, len(columnTypes))
	for _, columnType := range columnTypes {
		existing[columnType.Name()] = columnType
	}

	for _, name := range []string{"recharge_input_amount", "recharge_after_ratio_amount"} {
		field := stmt.Schema.FieldsByDBName[name]
		require.NotNil(t, existing[name], "fixture must contain %s", name)
		alter, err := columnNeedsAlter(field, existing[name])
		require.NoError(t, err)
		assert.False(t, alter, "%s has default:NULL and must not be reported as drift", name)
	}
}
