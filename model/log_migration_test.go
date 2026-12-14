package model

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm/schema"
)

// TestLogSchemaAvoidsEmptyStringDefaults guards against reintroducing
// gorm:"default:''" on Log string fields. With gorm v1.25.2 and
// gorm.io/driver/postgres v1.5.2, PostgreSQL stores empty string defaults as
// ''::character varying / ''::text, which fails the driver's default-value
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
