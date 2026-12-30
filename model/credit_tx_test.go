// R-012 合并测试文件（测试A，2026-12-23）：由 credit_tx_r001_test.go + credit_tx_t003b_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package model

import (
	"errors"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ===== 来自 credit_tx_r001_test.go =====
// R-001 T-003 credit_tx 锁封装基本行为测试（测试A，2026-12-16）。
//
// 被测：model/credit_tx.go —— RunCreditTransaction 提交 / 回滚语义（SQLite BEGIN IMMEDIATE 路径）。
// 并发竞态与有界重试注入归测试B，本文件只锁基本行为。
// 只写测试：不改生产、不 commit/push。

func r001TxTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	prevDB, prevLogDB := DB, LOG_DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	DB, LOG_DB = db, db
	require.NoError(t, db.AutoMigrate(&User{}, &CreditRecord{}))
	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLogDB
		_ = sqlDB.Close()
	})
	return db
}

// 回调提交：写入在事务成功后可见。
func TestR001RunCreditTransactionCommit(t *testing.T) {
	db := r001TxTestDB(t)
	require.NoError(t, db.Create(&User{Id: 1, Username: "u1", AffCode: "u1", Role: 1}).Error)

	err := RunCreditTransaction(1, func(tx *gorm.DB) error {
		round, err := GetCreditRoundInTx(tx, 1)
		require.NoError(t, err)
		assert.Equal(t, 0, round.CycleNo)
		assert.False(t, round.Settled)
		return tx.Create(&CreditRecord{UserId: 1, Type: CreditRecordTypeCredit, Amount: 100, CycleNo: 1}).Error
	})
	require.NoError(t, err)
	var count int64
	require.NoError(t, db.Model(&CreditRecord{}).Count(&count).Error)
	assert.Equal(t, int64(1), count, "提交后写入应可见")
}

// 回调失败：整体回滚，不落任何行；错误原样返回。
func TestR001RunCreditTransactionRollback(t *testing.T) {
	db := r001TxTestDB(t)
	require.NoError(t, db.Create(&User{Id: 1, Username: "u1", AffCode: "u1", Role: 1}).Error)

	boom := errors.New("boom")
	err := RunCreditTransaction(1, func(tx *gorm.DB) error {
		if err := tx.Create(&CreditRecord{UserId: 1, Type: CreditRecordTypeCredit, Amount: 100, CycleNo: 1}).Error; err != nil {
			return err
		}
		return boom
	})
	assert.ErrorIs(t, err, boom, "业务错误应原样返回")
	var count int64
	require.NoError(t, db.Model(&CreditRecord{}).Count(&count).Error)
	assert.Equal(t, int64(0), count, "回滚后不得残留行")
}

// 事务内读轮状态：多轮/结清场景下 GetCreditRoundInTx 返回当前轮与结清标记。
func TestR001GetCreditRoundInTxState(t *testing.T) {
	db := r001TxTestDB(t)
	require.NoError(t, db.Create(&User{Id: 1, Username: "u1", AffCode: "u1", Role: 1}).Error)

	require.NoError(t, db.Create(&CreditRecord{UserId: 1, Type: CreditRecordTypeCredit, Amount: 100, CycleNo: 1}).Error)
	require.NoError(t, db.Create(&CreditRecord{UserId: 1, Type: CreditRecordTypeRepayment, Amount: 40, AppliedAmount: r001F(40), CycleNo: 1}).Error)

	err := RunCreditTransaction(1, func(tx *gorm.DB) error {
		round, err := GetCreditRoundInTx(tx, 1)
		require.NoError(t, err)
		assert.Equal(t, 1, round.CycleNo)
		assert.False(t, round.Settled)
		assert.InDelta(t, 60.0, round.Outstanding, 1e-9, "100-40=60")
		return nil
	})
	require.NoError(t, err)

	// 结清后：Settled=true、未结清≤0
	require.NoError(t, db.Create(&CreditRecord{UserId: 1, Type: CreditRecordTypeRepayment, Amount: 60, AppliedAmount: r001F(60), CycleNo: 1}).Error)
	require.NoError(t, db.Create(&CreditRecord{UserId: 1, Type: CreditRecordTypeSettle, CycleNo: 1, SettleKey: r001I(1)}).Error)
	err = RunCreditTransaction(1, func(tx *gorm.DB) error {
		round, err := GetCreditRoundInTx(tx, 1)
		require.NoError(t, err)
		assert.True(t, round.Settled)
		assert.InDelta(t, 0.0, round.Outstanding, 1e-9)
		return nil
	})
	require.NoError(t, err)
}

// ===== 来自 credit_tx_t003b_test.go =====
// 测试B T-003 credit_tx 并发/回滚/忙等待重试验收用例（owner：测试B）。
// 覆盖：RunCreditTransaction 在 SQLite 文件库上的串行重算、结清唯一键冲突整体回滚、
// BEGIN IMMEDIATE + 5000ms busy_timeout 跨超时有界重试且回调最终只成功一次、连接 busy_timeout 恢复。
// 只写测试：不改生产、不改测试A 文件、不 commit/push。

func t003bOpenFileDB(t *testing.T, dsn string, maxOpen int) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sdb, err := db.DB()
	require.NoError(t, err)
	sdb.SetMaxOpenConns(maxOpen)
	sdb.SetMaxIdleConns(maxOpen)
	return db
}

// t003bUseFileDB 把全局 DB/LOG_DB 指向隔离 SQLite 文件库（可多连接），用例结束恢复。
func t003bUseFileDB(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	prevDB, prevLogDB := DB, LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	prevRedis, prevMem, prevBatch := common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled

	db := t003bOpenFileDB(t, dsn, 8)
	DB, LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	common.MemoryCacheEnabled = false
	common.BatchUpdateEnabled = false
	require.NoError(t, db.AutoMigrate(&User{}, &CreditRecord{}))
	t.Cleanup(func() {
		if sdb, err := db.DB(); err == nil {
			_ = sdb.Close()
		}
		DB, LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
		common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled = prevRedis, prevMem, prevBatch
	})
	return db
}

func t003bSeedModelUser(t *testing.T, db *gorm.DB, id int) {
	t.Helper()
	require.NoError(t, db.Create(&User{
		Id: id, Username: fmt.Sprintf("t003b_m%d", id), AffCode: fmt.Sprintf("t003b_ma%03d", id),
	}).Error)
}

// 两个并发事务各自在锁内重读当前轮并重算；结果必须串行：applied={40,60}、1 条结清、
// 无丢失更新（若都按未结清 100 计算，就会出现两笔 applied=60 或超额核销）。
func TestT003BModelConcurrentTransactionsRecompute(t *testing.T) {
	db := t003bUseFileDB(t, filepath.Join(t.TempDir(), "t003b-concurrent.db"))
	t003bSeedModelUser(t, db, 1)
	require.NoError(t, db.Create(&CreditRecord{UserId: 1, Type: CreditRecordTypeCredit, CycleNo: 1, Amount: 100}).Error)

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			biz := fmt.Sprintf("T003B-BIZ-%d", i)
			errs[i] = RunCreditTransaction(1, func(tx *gorm.DB) error {
				round, err := GetCreditRoundInTx(tx, 1)
				if err != nil {
					return err
				}
				if round.Outstanding <= 0 {
					return nil
				}
				amount := 60.0
				applied := math.Min(amount, round.Outstanding)
				rec := &CreditRecord{
					UserId: 1, Type: CreditRecordTypeRepayment, CycleNo: 1,
					BusinessNo: &biz, Amount: amount, AppliedAmount: &applied,
				}
				if err := tx.Create(rec).Error; err != nil {
					return err
				}
				if round.Outstanding-applied <= 0 {
					cycle := 1
					return tx.Create(&CreditRecord{
						UserId: 1, Type: CreditRecordTypeSettle, CycleNo: 1, SettleKey: &cycle,
					}).Error
				}
				return nil
			})
		}(i)
	}
	close(start)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	var rows []CreditRecord
	require.NoError(t, db.Where("user_id = ?", 1).Order("id").Find(&rows).Error)
	require.Len(t, rows, 4, "授信 + 2 回款 + 1 结清")
	var applied []float64
	settles := 0
	for _, r := range rows {
		switch r.Type {
		case CreditRecordTypeRepayment:
			require.NotNil(t, r.AppliedAmount)
			applied = append(applied, *r.AppliedAmount)
		case CreditRecordTypeSettle:
			settles++
		}
	}
	sort.Float64s(applied)
	require.Len(t, applied, 2)
	assert.InDelta(t, 40.0, applied[0], 1e-9)
	assert.InDelta(t, 60.0, applied[1], 1e-9)
	assert.Equal(t, 1, settles, "只能有 1 条结清事件")
}

// 结清写入失败（唯一键冲突）必须整体回滚已写入的回款行；事务结束后连接可继续使用。
func TestT003BModelSettleInsertFailureRollsBackWholeTx(t *testing.T) {
	db := t003bUseFileDB(t, filepath.Join(t.TempDir(), "t003b-rollback.db"))
	t003bSeedModelUser(t, db, 3)

	err := RunCreditTransaction(3, func(tx *gorm.DB) error {
		if err := tx.Create(&CreditRecord{UserId: 3, Type: CreditRecordTypeCredit, CycleNo: 1, Amount: 100}).Error; err != nil {
			return err
		}
		biz := "T003B-RB"
		applied := 100.0
		if err := tx.Create(&CreditRecord{
			UserId: 3, Type: CreditRecordTypeRepayment, CycleNo: 1, BusinessNo: &biz, Amount: 100, AppliedAmount: &applied,
		}).Error; err != nil {
			return err
		}
		key := 1
		if err := tx.Create(&CreditRecord{
			UserId: 3, Type: CreditRecordTypeSettle, CycleNo: 1, SettleKey: &key,
		}).Error; err != nil {
			return err
		}
		// 第二次同 settle_key 插入触发 UNIQUE(user_id, settle_key) 失败，整个事务必须回滚。
		return tx.Create(&CreditRecord{
			UserId: 3, Type: CreditRecordTypeSettle, CycleNo: 1, SettleKey: &key,
		}).Error
	})
	require.Error(t, err)
	assert.Contains(t, strings.ToUpper(err.Error()), "UNIQUE")

	var count int64
	require.NoError(t, db.Model(&CreditRecord{}).Where("user_id = ?", 3).Count(&count).Error)
	assert.Zero(t, count, "结清写入失败必须整体回滚，不得残留授信/回款/首条结清")

	// 事务后连接与锁已正常释放，可继续执行新事务。
	require.NoError(t, RunCreditTransaction(3, func(tx *gorm.DB) error {
		return tx.Create(&CreditRecord{UserId: 3, Type: CreditRecordTypeCredit, CycleNo: 1, Amount: 50}).Error
	}))
	require.NoError(t, db.Model(&CreditRecord{}).Where("user_id = ?", 3).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

// 两并发事务各自无条件写结清事件：UNIQUE(user_id, settle_key) 只允许一个提交，
// 失败方已插入的回款行随事务整体回滚，不留孤儿回款。
func TestT003BModelConcurrentSettleUniqueConflictRollsBackLoser(t *testing.T) {
	db := t003bUseFileDB(t, filepath.Join(t.TempDir(), "t003b-settle-race.db"))
	t003bSeedModelUser(t, db, 4)
	require.NoError(t, db.Create(&CreditRecord{UserId: 4, Type: CreditRecordTypeCredit, CycleNo: 1, Amount: 100}).Error)

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			biz := fmt.Sprintf("T003B-RACE-%d", i)
			errs[i] = RunCreditTransaction(4, func(tx *gorm.DB) error {
				applied := 100.0
				if err := tx.Create(&CreditRecord{
					UserId: 4, Type: CreditRecordTypeRepayment, CycleNo: 1, BusinessNo: &biz, Amount: 100, AppliedAmount: &applied,
				}).Error; err != nil {
					return err
				}
				key := 1
				return tx.Create(&CreditRecord{
					UserId: 4, Type: CreditRecordTypeSettle, CycleNo: 1, SettleKey: &key,
				}).Error
			})
		}(i)
	}
	close(start)
	wg.Wait()

	var okCount, conflictCount int
	for _, err := range errs {
		if err == nil {
			okCount++
		} else if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "settle_key") {
			conflictCount++
		} else {
			t.Fatalf("非预期错误: %v", err)
		}
	}
	assert.Equal(t, 1, okCount, "只能有一个事务提交")
	assert.Equal(t, 1, conflictCount, "另一个应因 settle_key 唯一冲突回滚")

	var rows []CreditRecord
	require.NoError(t, db.Where("user_id = ?", 4).Order("id").Find(&rows).Error)
	require.Len(t, rows, 3, "授信 + 1 回款 + 1 结清；失败方回款行不得残留")
	var reps, settles int
	for _, r := range rows {
		switch r.Type {
		case CreditRecordTypeRepayment:
			reps++
		case CreditRecordTypeSettle:
			settles++
		}
	}
	assert.Equal(t, 1, reps)
	assert.Equal(t, 1, settles)
}

// 忙等待/重试：另有连接持写锁 5.6s，超过事务内 5000ms busy_timeout。
// 首轮 BEGIN IMMEDIATE 等待超时报 SQLITE_BUSY，封装必须整体回滚并在新事务重试成功；
// 回调最终只成功执行一次、只落一行、连接归还前恢复原 busy_timeout(1234)。
func TestT003BModelBusyTimeoutRetryAndRestore(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "t003b-busy.db")
	dsn := "file:" + filepath.ToSlash(dbPath) + "?_pragma=busy_timeout(1234)"
	db := t003bUseFileDB(t, dsn)
	t003bSeedModelUser(t, db, 2)

	var before int
	require.NoError(t, db.Connection(func(conn *gorm.DB) error {
		return conn.Raw("PRAGMA busy_timeout").Scan(&before).Error
	}))
	require.Equal(t, 1234, before, "DSN _pragma=busy_timeout(1234) 应生效")

	locker := t003bOpenFileDB(t, "file:"+filepath.ToSlash(dbPath), 1)
	t.Cleanup(func() {
		if sdb, err := locker.DB(); err == nil {
			_ = sdb.Close()
		}
	})
	started := make(chan struct{})
	releaseErr := make(chan error, 1)
	go func() {
		if err := locker.Exec("BEGIN IMMEDIATE").Error; err != nil {
			releaseErr <- err
			close(started)
			return
		}
		close(started)
		time.Sleep(5600 * time.Millisecond)
		releaseErr <- locker.Exec("COMMIT").Error
	}()
	<-started

	var ran int32
	begin := time.Now()
	err := RunCreditTransaction(2, func(tx *gorm.DB) error {
		atomic.AddInt32(&ran, 1)
		return tx.Create(&CreditRecord{UserId: 2, Type: CreditRecordTypeCredit, CycleNo: 1, Amount: 100}).Error
	})
	elapsed := time.Since(begin)
	require.NoError(t, err, "持锁超过 5s 后应由有界重试在新事务中成功")
	require.NoError(t, <-releaseErr)
	assert.Equal(t, int32(1), atomic.LoadInt32(&ran), "重试成功后回调只成功执行一次")
	assert.GreaterOrEqual(t, elapsed, 4900*time.Millisecond, "首轮应等待约 5000ms busy_timeout 后触发重试")
	assert.Less(t, elapsed, 12*time.Second)

	var count int64
	require.NoError(t, db.Model(&CreditRecord{}).Where("user_id = ?", 2).Count(&count).Error)
	assert.Equal(t, int64(1), count, "重试只落一行")

	var after int
	require.NoError(t, db.Connection(func(conn *gorm.DB) error {
		return conn.Raw("PRAGMA busy_timeout").Scan(&after).Error
	}))
	assert.Equal(t, 1234, after, "事务结束应恢复连接原 busy_timeout")
}
