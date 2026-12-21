package model

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const pricingGroupVersionMigrationKey = "user_pricing_group_versions_moved_v1"

// migrateUserPricingGroupVersions runs after the users column is created and
// before the app reads grants. The marker and backfill commit together.
func migrateUserPricingGroupVersions(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		marker := tx.Clauses(clause.OnConflict{DoNothing: true}).
			Create(&Option{Key: pricingGroupVersionMigrationKey, Value: "1"})
		if marker.Error != nil || marker.RowsAffected == 0 {
			return marker.Error
		}
		const legacyTable = "user_pricing_group_versions"
		if !tx.Migrator().HasTable(legacyTable) {
			return nil
		}

		// Backfill by user ID, including users with an explicitly empty grant set.
		legacyVersion := tx.Table(legacyTable).Select("version").Where("user_id = users.id")
		legacyUsers := tx.Table(legacyTable).Select("user_id").Where("version > ?", 0)
		return tx.Unscoped().Model(&User{}).
			Where("pricing_group_version = ? AND id IN (?)", 0, legacyUsers).
			UpdateColumn("pricing_group_version", legacyVersion).Error
	})
}
