package service

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// Async writer for Claude thinking signatures:
//   - Relay response path calls SubmitClaudeSignature (non-blocking channel send).
//   - Background worker flushes every 3s or 50 rows using batch INSERT ... ON CONFLICT DO NOTHING.
//   - If the buffer is full or DB write fails, items are dropped and logged without ever affecting
//     the main relay response path.

const (
	claudeSignatureBufferCap     = 4096
	claudeSignatureFlushInterval = 3 * time.Second
	claudeSignatureFlushBatch    = 50
)

var (
	claudeSignatureBuffer       = make(chan *model.ClaudeSignature, claudeSignatureBufferCap)
	claudeSignatureDroppedCount atomic.Int64
	claudeSignatureWrittenCount atomic.Int64
	claudeSignatureFailedCount  atomic.Int64
	claudeSignatureWriterOnce   sync.Once

	claudeSignatureSubmitMu   sync.RWMutex
	claudeSignatureSubmitHook func(row *model.ClaudeSignature)
)

// SetClaudeSignatureSubmitHookForTest installs an optional observer invoked on
// SubmitClaudeSignature and returns a restore function. Only intended for tests.
func SetClaudeSignatureSubmitHookForTest(fn func(row *model.ClaudeSignature)) func() {
	claudeSignatureSubmitMu.Lock()
	prev := claudeSignatureSubmitHook
	claudeSignatureSubmitHook = fn
	claudeSignatureSubmitMu.Unlock()
	return func() {
		claudeSignatureSubmitMu.Lock()
		claudeSignatureSubmitHook = prev
		claudeSignatureSubmitMu.Unlock()
	}
}

// SubmitClaudeSignature non-blockingly enqueues a captured Claude thinking
// signature for asynchronous persistence. Never blocks or fails the caller.
func SubmitClaudeSignature(channelID int, modelName, signature string) {
	row := model.NewClaudeSignature(channelID, modelName, signature)
	if row == nil {
		return
	}
	claudeSignatureSubmitMu.RLock()
	hook := claudeSignatureSubmitHook
	claudeSignatureSubmitMu.RUnlock()
	if hook != nil {
		hook(row)
		return
	}
	select {
	case claudeSignatureBuffer <- row:
	default:
		claudeSignatureDroppedCount.Add(1)
	}
}

// StartClaudeSignatureWriter starts the background batch persistence worker once.
// When ctx is canceled, remaining buffered items are drained and flushed before exit.
func StartClaudeSignatureWriter(ctx context.Context) {
	claudeSignatureWriterOnce.Do(func() {
		go runClaudeSignatureWriter(ctx, claudeSignatureBuffer, claudeSignatureFlushInterval, claudeSignatureFlushBatch, model.BatchInsertClaudeSignatures)
	})
}

func runClaudeSignatureWriter(
	ctx context.Context,
	ch <-chan *model.ClaudeSignature,
	flushInterval time.Duration,
	flushBatch int,
	insertFn func(context.Context, []*model.ClaudeSignature) error,
) {
	if flushInterval <= 0 {
		flushInterval = claudeSignatureFlushInterval
	}
	if flushBatch <= 0 {
		flushBatch = claudeSignatureFlushBatch
	}
	batch := make([]*model.ClaudeSignature, 0, flushBatch)
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()

	flush := func() {
		if len(batch) == 0 {
			return
		}
		writeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := insertFn(writeCtx, batch); err != nil {
			claudeSignatureFailedCount.Add(int64(len(batch)))
			common.SysError("claude signature writer batch insert failed: " + err.Error())
		} else {
			claudeSignatureWrittenCount.Add(int64(len(batch)))
		}
		batch = batch[:0]
	}

	for {
		select {
		case row, ok := <-ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, row)
			if len(batch) >= flushBatch {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-ctx.Done():
			for {
				select {
				case row, ok := <-ch:
					if !ok {
						flush()
						return
					}
					batch = append(batch, row)
					if len(batch) >= flushBatch {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}
