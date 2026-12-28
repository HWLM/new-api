package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestClaudeSignatureWriterFlushesOnBatchAndShutdown(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.ClaudeSignature{}))
	prevDB := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = prevDB })

	ch := make(chan *model.ClaudeSignature, 16)
	ctx, cancel := context.WithCancel(context.Background())

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		runClaudeSignatureWriter(ctx, ch, 50*time.Millisecond, 2, model.BatchInsertClaudeSignatures)
	}()

	ch <- model.NewClaudeSignature(73, "claude-opus-5-5", "sig-alpha")
	ch <- model.NewClaudeSignature(73, "claude-opus-5-5", "sig-beta")
	ch <- model.NewClaudeSignature(73, "claude-opus-5-5", "sig-alpha") // duplicate
	ch <- model.NewClaudeSignature(73, "claude-sonnet-5-5", "sig-gamma")

	cancel()
	wg.Wait()

	var rows []model.ClaudeSignature
	require.NoError(t, db.Order("id ASC").Find(&rows).Error)
	require.Len(t, rows, 3)
	assert.Equal(t, "sig-alpha", rows[0].Signature)
	assert.Equal(t, "sig-beta", rows[1].Signature)
	assert.Equal(t, "sig-gamma", rows[2].Signature)
}

func TestClaudeSignatureWriterToleratesInsertFailure(t *testing.T) {
	ch := make(chan *model.ClaudeSignature, 8)
	ctx, cancel := context.WithCancel(context.Background())

	var calls int
	var mu sync.Mutex
	failingInsert := func(ctx context.Context, rows []*model.ClaudeSignature) error {
		mu.Lock()
		calls++
		mu.Unlock()
		return errors.New("simulated db outage")
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		runClaudeSignatureWriter(ctx, ch, 20*time.Millisecond, 2, failingInsert)
	}()

	ch <- model.NewClaudeSignature(73, "claude-opus-5-5", "sig-fail-1")
	ch <- model.NewClaudeSignature(73, "claude-opus-5-5", "sig-fail-2")
	ch <- model.NewClaudeSignature(73, "claude-opus-5-5", "sig-fail-3")

	cancel()
	wg.Wait()

	mu.Lock()
	assert.GreaterOrEqual(t, calls, 1)
	mu.Unlock()
}
