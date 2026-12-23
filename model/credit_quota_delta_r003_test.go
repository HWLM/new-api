package model

// T-036 后端红测（测试A，2026-12-22）——R-003 问题①：模型层 QuotaDelta 聚合契约。
//
// 契约依据（技术负责人 R-003 拆解）：CreditRoundState 扩展 TotalCredit（该轮 type=1 行
// Σamount，分摊分母）与 TotalQuota（该轮 type=1 行 Σquota_delta，分摊分子）；
// 回款/结清/处置行不计入；QuotaDelta 持久化随 CreditRecord 读写。
//
// 红基线口径：开发B T-037 已提前落盘 credit_tx.go 聚合与 credit_record.go 字段，
// 本文件用例按当前磁盘实现预期为绿（锁契约），如实声明。
// 只写测试：不改生产、不改他人测试、不 commit/push。

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TC-036-09 GetCreditRoundInTx 聚合 TotalCredit/TotalQuota：只计入当前轮 type=1 行。
func TestR003CreditRoundStateAggregatesTotalQuota(t *testing.T) {
	db := t007bSetupSingle(t)
	t007bSeedUser(t, db, 1, "r003-agg")

	// 当前轮 cycle=2 两笔授信：quota_delta 6,849,315 + 13,698,630。
	require.NoError(t, db.Create(&CreditRecord{
		UserId: 1, Type: CreditRecordTypeCredit, CycleNo: 2, Amount: 100, QuotaDelta: 6849315,
	}).Error)
	require.NoError(t, db.Create(&CreditRecord{
		UserId: 1, Type: CreditRecordTypeCredit, CycleNo: 2, Amount: 100, QuotaDelta: 13698630,
	}).Error)
	// 噪声：回款行 quota_delta 非零不得计入；旧轮授信不得计入。
	require.NoError(t, db.Create(&CreditRecord{
		UserId: 1, Type: CreditRecordTypeRepayment, CycleNo: 2, Amount: 40, QuotaDelta: 999,
	}).Error)
	require.NoError(t, db.Create(&CreditRecord{
		UserId: 1, Type: CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 1000,
	}).Error)

	err := RunCreditTransaction(1, func(tx *gorm.DB) error {
		round, err := GetCreditRoundInTx(tx, 1)
		require.NoError(t, err)
		assert.Equal(t, 2, round.CycleNo)
		assert.InDelta(t, 200, round.TotalCredit, 1e-9, "TotalCredit=当前轮 Σamount（分摊分母）")
		assert.EqualValues(t, 20547945, round.TotalQuota, "TotalQuota=当前轮 Σquota_delta（分摊分子）")
		assert.InDelta(t, 160, round.Outstanding, 1e-9, "未结清=200-40")
		return nil
	})
	require.NoError(t, err)
}

// TC-036-10 QuotaDelta 持久化随 CreditRecord 完整读写（正/负/零三态）。
func TestR003CreditRecordPersistsQuotaDelta(t *testing.T) {
	db := t007bSetupSingle(t)
	t007bSeedUser(t, db, 2, "r003-persist")

	require.NoError(t, CreateCreditRecordInTx(db, &CreditRecord{
		UserId: 2, Type: CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 6849315,
	}))
	require.NoError(t, CreateCreditRecordInTx(db, &CreditRecord{
		UserId: 2, Type: CreditRecordTypeCredit, CycleNo: 1, Amount: -100, QuotaDelta: -6849315,
	}))
	require.NoError(t, CreateCreditRecordInTx(db, &CreditRecord{
		UserId: 2, Type: CreditRecordTypeRepayment, CycleNo: 1, Amount: 40, QuotaDelta: 0,
	}))

	var rows []CreditRecord
	require.NoError(t, db.Where("user_id = ?", 2).Order("id").Find(&rows).Error)
	require.Len(t, rows, 3)
	assert.EqualValues(t, 6849315, rows[0].QuotaDelta, "授信行 quota_delta=实际授予额度")
	assert.EqualValues(t, -6849315, rows[1].QuotaDelta, "冲回行 quota_delta=负数")
	assert.EqualValues(t, 0, rows[2].QuotaDelta, "回款行 quota_delta=0")
}
