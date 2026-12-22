package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupAgentTokenGroupSyncTest(t *testing.T) {
	t.Helper()
	truncateTables(t)
	require.NoError(t, DB.Exec("DELETE FROM tokens").Error)
	require.NoError(t, DB.Exec("DELETE FROM users").Error)

	oldRedisEnabled := common.RedisEnabled
	oldBatchUpdateEnabled := common.BatchUpdateEnabled
	common.RedisEnabled = false
	common.BatchUpdateEnabled = false
	t.Cleanup(func() {
		common.RedisEnabled = oldRedisEnabled
		common.BatchUpdateEnabled = oldBatchUpdateEnabled
	})
}

func createAgentTokenGroupSyncFixture(t *testing.T, tokenGroup string) (User, Token) {
	t.Helper()
	user := User{
		Id:       9401,
		Username: "agent-sync-user",
		Password: "password",
		Status:   common.UserStatusEnabled,
		IsAgent:  true,
	}
	require.NoError(t, DB.Create(&user).Error)

	token := Token{
		Id:             9402,
		UserId:         user.Id,
		Key:            "agent-sync-key",
		Name:           "agent-sync-token",
		Status:         common.TokenStatusEnabled,
		Group:          tokenGroup,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
		IsAgentToken:   true,
	}
	require.NoError(t, DB.Create(&token).Error)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", user.Id).Update("agent_token_id", token.Id).Error)
	return user, token
}

func TestSyncAgentTokenGroupTxSkipsGroupSyncInV4(t *testing.T) {
	setupAgentTokenGroupSyncTest(t)
	previous := pricing_group_setting.IsPricingGroupV2ReadEnabled()
	pricing_group_setting.SetPricingGroupV2ReadEnabled(true)
	t.Cleanup(func() {
		pricing_group_setting.SetPricingGroupV2ReadEnabled(previous)
	})

	user, token := createAgentTokenGroupSyncFixture(t, "合作客户")
	var key string
	err := DB.Transaction(func(tx *gorm.DB) error {
		var err error
		key, err = SyncAgentTokenGroupTx(tx, user.Id, "超级VIP")
		return err
	})
	require.NoError(t, err)
	assert.Empty(t, key)

	var got Token
	require.NoError(t, DB.First(&got, token.Id).Error)
	assert.Equal(t, "合作客户", got.Group)
}

func TestSyncAgentTokenGroupTxSyncsGroupOnLegacyPath(t *testing.T) {
	setupAgentTokenGroupSyncTest(t)
	previous := pricing_group_setting.IsPricingGroupV2ReadEnabled()
	pricing_group_setting.SetPricingGroupV2ReadEnabled(false)
	t.Cleanup(func() {
		pricing_group_setting.SetPricingGroupV2ReadEnabled(previous)
	})

	user, token := createAgentTokenGroupSyncFixture(t, "合作客户")
	var key string
	err := DB.Transaction(func(tx *gorm.DB) error {
		var err error
		key, err = SyncAgentTokenGroupTx(tx, user.Id, "超级VIP")
		return err
	})
	require.NoError(t, err)
	assert.Equal(t, token.Key, key)

	var got Token
	require.NoError(t, DB.First(&got, token.Id).Error)
	assert.Equal(t, "超级VIP", got.Group)
}
