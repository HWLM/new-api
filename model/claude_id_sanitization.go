package model

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm/clause"
)

// ClaudeIDSettings stores the deployment-wide HMAC secret used to alias Claude
// response identifiers (Message ID / Tool Use ID / Request ID). There is at
// most one row (ID = 1); the secret never leaves the server.
type ClaudeIDSettings struct {
	ID         uint      `gorm:"primaryKey"`
	HMACSecret string    `gorm:"type:varchar(128);not null"`
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

func (ClaudeIDSettings) TableName() string {
	return "claude_id_settings"
}

// ClaudeIDAlias maps a masked tool-use ID back to the upstream tool-use ID so
// the next request that carries the alias can be restored before forwarding.
type ClaudeIDAlias struct {
	AliasID    string    `gorm:"primaryKey;type:varchar(64)"`
	UpstreamID string    `gorm:"type:varchar(512);not null"`
	Kind       string    `gorm:"type:varchar(16);not null"`
	CreatedAt  time.Time
	ExpiresAt  time.Time `gorm:"index;not null"`
}

func (ClaudeIDAlias) TableName() string {
	return "claude_id_aliases"
}

// LoadOrCreateClaudeIDSecret reads the deployment HMAC secret, inserting the
// candidate hex value on first use. Concurrent instances converge on the row
// created first because the insert ignores conflicts.
func LoadOrCreateClaudeIDSecret(ctx context.Context, candidateHex string) (string, error) {
	if DB == nil {
		return "", errors.New("database not initialized")
	}
	row := ClaudeIDSettings{ID: 1, HMACSecret: candidateHex}
	if err := DB.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return "", err
	}
	var stored ClaudeIDSettings
	if err := DB.WithContext(ctx).Where("id = ?", 1).First(&stored).Error; err != nil {
		return "", err
	}
	return stored.HMACSecret, nil
}

// UpsertClaudeIDAlias writes or renews one tool-use ID alias mapping.
func UpsertClaudeIDAlias(ctx context.Context, aliasID, upstreamID string, expiresAt time.Time) error {
	if DB == nil {
		return errors.New("database not initialized")
	}
	alias := ClaudeIDAlias{
		AliasID:    aliasID,
		UpstreamID: upstreamID,
		Kind:       "tool",
		ExpiresAt:  expiresAt,
	}
	return DB.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "alias_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"upstream_id", "kind", "expires_at"}),
	}).Create(&alias).Error
}

// LookupAndRenewClaudeIDAliases returns the live upstream IDs for the given
// tool aliases and extends their expiry to renewTo. Renewal is best effort and
// never drops an already-read mapping.
func LookupAndRenewClaudeIDAliases(ctx context.Context, aliases []string, now, renewTo time.Time) (map[string]string, error) {
	if DB == nil {
		return nil, errors.New("database not initialized")
	}
	result := make(map[string]string, len(aliases))
	if len(aliases) == 0 {
		return result, nil
	}
	var rows []ClaudeIDAlias
	if err := DB.WithContext(ctx).
		Where("alias_id IN ? AND expires_at > ?", aliases, now).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	alive := make([]string, 0, len(rows))
	for _, row := range rows {
		result[row.AliasID] = row.UpstreamID
		alive = append(alive, row.AliasID)
	}
	if len(alive) > 0 {
		_ = DB.WithContext(ctx).
			Model(&ClaudeIDAlias{}).
			Where("alias_id IN ? AND expires_at > ?", alive, now).
			Update("expires_at", renewTo).Error
	}
	return result, nil
}

// DeleteExpiredClaudeIDAliases deletes up to limit expired alias rows and
// returns how many were removed.
func DeleteExpiredClaudeIDAliases(ctx context.Context, now time.Time, limit int) (int64, error) {
	if DB == nil {
		return 0, errors.New("database not initialized")
	}
	if limit < 1 {
		limit = 1
	}
	var ids []string
	if err := DB.WithContext(ctx).
		Model(&ClaudeIDAlias{}).
		Where("expires_at <= ?", now).
		Order("expires_at").
		Limit(limit).
		Pluck("alias_id", &ids).Error; err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	res := DB.WithContext(ctx).Where("alias_id IN ?", ids).Delete(&ClaudeIDAlias{})
	return res.RowsAffected, res.Error
}
