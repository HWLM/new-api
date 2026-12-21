package model

import (
	"context"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupClaudeIDTestDB(t *testing.T) {
	t.Helper()
	previousDB := DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&ClaudeIDSettings{}, &ClaudeIDAlias{}))
	DB = db
	t.Cleanup(func() {
		DB = previousDB
	})
}

func TestClaudeIDSecretSurvivesConcurrentFirstUse(t *testing.T) {
	setupClaudeIDTestDB(t)
	ctx := context.Background()

	first, err := LoadOrCreateClaudeIDSecret(ctx, "candidate-one")
	require.NoError(t, err)
	assert.Equal(t, "candidate-one", first)

	second, err := LoadOrCreateClaudeIDSecret(ctx, "candidate-two")
	require.NoError(t, err)
	assert.Equal(t, "candidate-one", second, "later candidates must not overwrite the stored secret")
}

func TestClaudeIDAliasUpsertLookupRenewAndPrune(t *testing.T) {
	setupClaudeIDTestDB(t)
	ctx := context.Background()
	now := time.Now()
	expiresAt := now.Add(7 * 24 * time.Hour)

	require.NoError(t, UpsertClaudeIDAlias(ctx, "toolu_alias", "toolu_upstream", expiresAt))
	// Upserting the same alias renews expiry and keeps a single row.
	renewedAt := expiresAt.Add(24 * time.Hour)
	require.NoError(t, UpsertClaudeIDAlias(ctx, "toolu_alias", "toolu_upstream", renewedAt))

	lookupAt := now.Add(time.Hour)
	renewTo := now.Add(30 * 24 * time.Hour)
	found, err := LookupAndRenewClaudeIDAliases(ctx, []string{"toolu_alias", "toolu_missing"}, lookupAt, renewTo)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"toolu_alias": "toolu_upstream"}, found)

	var row ClaudeIDAlias
	require.NoError(t, DB.Where("alias_id = ?", "toolu_alias").First(&row).Error)
	assert.WithinDuration(t, renewTo, row.ExpiresAt, time.Second)

	// An alias past its expiry is neither returned nor renewed.
	afterExpiry := renewTo.Add(time.Minute)
	found, err = LookupAndRenewClaudeIDAliases(ctx, []string{"toolu_alias"}, afterExpiry, afterExpiry.Add(time.Hour))
	require.NoError(t, err)
	assert.Empty(t, found)

	removed, err := DeleteExpiredClaudeIDAliases(ctx, afterExpiry, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), removed)
	removed, err = DeleteExpiredClaudeIDAliases(ctx, afterExpiry, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(0), removed)
}
