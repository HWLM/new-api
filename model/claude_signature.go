package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// MaxClaudeSignatureLength is the maximum character (rune) length accepted for
// persisting Claude thinking signatures; longer signatures are ignored.
const MaxClaudeSignatureLength = 4000

// ClaudeSignature stores thinking block signatures returned by Claude models
// for channels with save_claude_signature enabled.
type ClaudeSignature struct {
	Id            int64  `gorm:"primaryKey;autoIncrement" json:"id"`
	ChannelId     int    `gorm:"not null;index:idx_cs_chan_model_created,priority:1" json:"channel_id"`
	ModelName     string `gorm:"type:varchar(128);not null;default:'';index:idx_cs_chan_model_created,priority:2" json:"model_name"`
	SignatureHash string `gorm:"type:varchar(64);not null;uniqueIndex" json:"signature_hash"`
	Signature     string `gorm:"type:text;not null" json:"signature"`
	CreatedAt     int64  `gorm:"not null;index:idx_cs_created;index:idx_cs_chan_model_created,priority:3" json:"created_at"`
}

func (ClaudeSignature) TableName() string {
	return "claude_signatures"
}

// ComputeClaudeSignatureHash returns the lowercase SHA-256 hex digest of a
// signature string, used as the fixed-length 64-char unique index key.
func ComputeClaudeSignatureHash(signature string) string {
	sum := sha256.Sum256([]byte(signature))
	return hex.EncodeToString(sum[:])
}

// NewClaudeSignature constructs a ClaudeSignature row with computed hash and timestamp.
// Returns nil when signature is empty or exceeds MaxClaudeSignatureLength characters.
func NewClaudeSignature(channelID int, modelName, signature string) *ClaudeSignature {
	trimmed := strings.TrimSpace(signature)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > MaxClaudeSignatureLength {
		return nil
	}
	model := strings.TrimSpace(modelName)
	if len(model) > 128 {
		model = model[:128]
	}
	return &ClaudeSignature{
		ChannelId:     channelID,
		ModelName:     model,
		SignatureHash: ComputeClaudeSignatureHash(trimmed),
		Signature:     trimmed,
		CreatedAt:     time.Now().Unix(),
	}
}

// BatchInsertClaudeSignatures inserts a batch of signatures, silently ignoring
// duplicates on signature_hash across PostgreSQL, MySQL, and SQLite.
func BatchInsertClaudeSignatures(ctx context.Context, rows []*ClaudeSignature) error {
	if DB == nil {
		return errors.New("database not initialized")
	}
	if len(rows) == 0 {
		return nil
	}
	dedup := make([]*ClaudeSignature, 0, len(rows))
	seen := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		if r == nil {
			continue
		}
		sig := strings.TrimSpace(r.Signature)
		if sig == "" || utf8.RuneCountInString(sig) > MaxClaudeSignatureLength {
			continue
		}
		r.Signature = sig
		if r.SignatureHash == "" {
			r.SignatureHash = ComputeClaudeSignatureHash(sig)
		}
		if r.CreatedAt == 0 {
			r.CreatedAt = time.Now().Unix()
		}
		if _, exists := seen[r.SignatureHash]; exists {
			continue
		}
		seen[r.SignatureHash] = struct{}{}
		dedup = append(dedup, r)
	}
	if len(dedup) == 0 {
		return nil
	}
	return DB.WithContext(ctx).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "signature_hash"}},
			DoNothing: true,
		}).
		CreateInBatches(dedup, 100).Error
}

// GetRandomClaudeSignature selects a random signature from claude_signatures.
// It prefers a row matching modelName; if none is found for that model, it falls
// back to a random row from any model. Returns ("", nil) when the table is empty.
func GetRandomClaudeSignature(ctx context.Context, modelName string) (string, error) {
	if DB == nil {
		return "", errors.New("database not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	randomExpr := "RANDOM()"
	if DB.Dialector != nil && strings.EqualFold(DB.Dialector.Name(), "mysql") {
		randomExpr = "RAND()"
	}

	model := strings.TrimSpace(modelName)
	if model != "" {
		var row ClaudeSignature
		err := DB.WithContext(ctx).
			Select("signature").
			Where("model_name = ? AND signature <> ''", model).
			Order(randomExpr).
			Limit(1).
			Take(&row).Error
		if err == nil {
			if sig := strings.TrimSpace(row.Signature); sig != "" {
				return sig, nil
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return "", err
		}
	}

	var fallback ClaudeSignature
	err := DB.WithContext(ctx).
		Select("signature").
		Where("signature <> ''").
		Order(randomExpr).
		Limit(1).
		Take(&fallback).Error
	if err == nil {
		return strings.TrimSpace(fallback.Signature), nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	return "", err
}
