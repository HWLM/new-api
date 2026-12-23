package model

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupClaudeSignatureTestDB(t *testing.T) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&ClaudeSignature{}))
	prev := DB
	DB = db
	t.Cleanup(func() { DB = prev })
}

func TestBatchInsertClaudeSignaturesDeduplicatesAndIgnoresConflicts(t *testing.T) {
	setupClaudeSignatureTestDB(t)
	ctx := context.Background()

	longSig := strings.Repeat("AbCdEfGh1234567890+/", 120) // 2400 chars
	sig2 := strings.Repeat("ZyXwVuTs9876543210/+", 80)

	// First batch includes an in-batch duplicate and an empty signature.
	err := BatchInsertClaudeSignatures(ctx, []*ClaudeSignature{
		NewClaudeSignature(73, "claude-opus-5-5", longSig),
		NewClaudeSignature(73, "claude-opus-5-5", longSig),
		NewClaudeSignature(73, "claude-sonnet-5-5", sig2),
		nil,
		{ChannelId: 73, ModelName: "claude-opus-5-5", Signature: "   "},
	})
	require.NoError(t, err)

	// Second batch repeats longSig (DB unique conflict) and adds a new one.
	sig3 := "CAQSzAUKEAgTGAI4AUIIdGhpbmtpbmc_sig3"
	err = BatchInsertClaudeSignatures(ctx, []*ClaudeSignature{
		NewClaudeSignature(74, "claude-opus-4-6", longSig),
		NewClaudeSignature(73, "claude-haiku-5-5", sig3),
	})
	require.NoError(t, err)

	var rows []ClaudeSignature
	require.NoError(t, DB.Order("id ASC").Find(&rows).Error)
	require.Len(t, rows, 3)

	assert.Equal(t, 73, rows[0].ChannelId)
	assert.Equal(t, "claude-opus-5-5", rows[0].ModelName)
	assert.Equal(t, longSig, rows[0].Signature)
	assert.Equal(t, ComputeClaudeSignatureHash(longSig), rows[0].SignatureHash)
	assert.Len(t, rows[0].SignatureHash, 64)
	assert.Greater(t, rows[0].CreatedAt, int64(0))

	assert.Equal(t, sig2, rows[1].Signature)
	assert.Equal(t, sig3, rows[2].Signature)
}
