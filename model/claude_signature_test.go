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

func TestClaudeSignatureMaxLengthFilter(t *testing.T) {
	setupClaudeSignatureTestDB(t)
	ctx := context.Background()

	exactMax := strings.Repeat("a", MaxClaudeSignatureLength)
	overMax := strings.Repeat("b", MaxClaudeSignatureLength+1)

	rowOK := NewClaudeSignature(75, "claude-opus-5-5", exactMax)
	require.NotNil(t, rowOK)
	assert.Equal(t, exactMax, rowOK.Signature)

	rowTooLong := NewClaudeSignature(75, "claude-opus-5-5", overMax)
	assert.Nil(t, rowTooLong)

	// Even if a caller constructs ClaudeSignature directly, BatchInsertClaudeSignatures filters > 4000 chars.
	err := BatchInsertClaudeSignatures(ctx, []*ClaudeSignature{
		rowOK,
		{ChannelId: 75, ModelName: "claude-opus-5-5", Signature: overMax},
	})
	require.NoError(t, err)

	var rows []ClaudeSignature
	require.NoError(t, DB.Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, exactMax, rows[0].Signature)
}

func TestGetRandomClaudeSignatureSameModelAndFallback(t *testing.T) {
	setupClaudeSignatureTestDB(t)
	ctx := context.Background()

	// Empty table -> ("", nil)
	sig, err := GetRandomClaudeSignature(ctx, "claude-opus-5-5")
	require.NoError(t, err)
	assert.Equal(t, "", sig)

	err = BatchInsertClaudeSignatures(ctx, []*ClaudeSignature{
		NewClaudeSignature(75, "claude-opus-5-5", "sig_opus_1"),
		NewClaudeSignature(75, "claude-opus-5-5", "sig_opus_2"),
		NewClaudeSignature(75, "claude-sonnet-4-6", "sig_sonnet_1"),
	})
	require.NoError(t, err)

	// Same-model lookup returns one of the model's signatures.
	for i := 0; i < 10; i++ {
		got, err := GetRandomClaudeSignature(ctx, "claude-opus-5-5")
		require.NoError(t, err)
		assert.Contains(t, []string{"sig_opus_1", "sig_opus_2"}, got)
	}

	// Missing model falls back to any available signature in claude_signatures.
	gotFallback, err := GetRandomClaudeSignature(ctx, "claude-nonexistent-9")
	require.NoError(t, err)
	assert.Contains(t, []string{"sig_opus_1", "sig_opus_2", "sig_sonnet_1"}, gotFallback)
}
