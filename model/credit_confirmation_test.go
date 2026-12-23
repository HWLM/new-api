// R-012 合并测试文件（测试A，2026-12-23）：由 credit_confirmation_r001_test.go + credit_confirmation_t011b_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package model

import (
	"errors"
	"fmt"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ===== 来自 credit_confirmation_r001_test.go =====
// R-001 T-011 确认状态/全局事务模型层测试（测试A，2026-12-17）。
//
// 被测：model/credit_tx.go —— CreditConfirmationState（缺省未启用+Option 占位幂等）、
// CreditFrozenCheck、RunCreditConfirmationTransaction（提交/回滚）。
// 只写测试：不改生产、不 commit/push。

func r001ConfModelDB(t *testing.T) *gorm.DB {
	t.Helper()
	prevDB, prevLogDB := DB, LOG_DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	DB, LOG_DB = db, db
	require.NoError(t, db.AutoMigrate(&Option{}, &CreditRecord{}))
	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLogDB
		_ = sqlDB.Close()
	})
	return db
}

// 缺省未启用（冻结）；占位行创建幂等；enable 后冻结解除。
func TestR001ConfirmationStateDefaultAndToggle(t *testing.T) {
	db := r001ConfModelDB(t)

	// 首次读取：自动创建占位行（OnConflict DoNothing），缺省 enabled=false
	enabled, _, _, err := CreditConfirmationState(DB)
	require.NoError(t, err)
	assert.False(t, enabled)
	var cnt int64
	require.NoError(t, db.Model(&Option{}).Where("key = ?", "credit_v4_enabled").Count(&cnt).Error)
	assert.Equal(t, int64(1), cnt, "缺省占位行只应有一条")

	frozen, err := CreditFrozenCheck(DB)
	require.NoError(t, err)
	assert.True(t, frozen, "未启用=冻结")

	// 重复读取幂等（占位行不重复）
	_, _, _, err = CreditConfirmationState(DB)
	require.NoError(t, err)
	require.NoError(t, db.Model(&Option{}).Where("key = ?", "credit_v4_enabled").Count(&cnt).Error)
	assert.Equal(t, int64(1), cnt)

	// enable 后冻结解除
	require.NoError(t, db.Model(&Option{}).Where("key = ?", "credit_v4_enabled").Update("value", "true").Error)
	frozen, err = CreditFrozenCheck(DB)
	require.NoError(t, err)
	assert.False(t, frozen)
}

// 非法状态值不得误放行。
func TestR001ConfirmationStateInvalidValueFails(t *testing.T) {
	db := r001ConfModelDB(t)
	require.NoError(t, db.Create(&Option{Key: "credit_v4_enabled", Value: "garbage"}).Error)
	_, _, _, err := CreditConfirmationState(DB)
	assert.Error(t, err, "非法开关值必须报错，不得误放行")
}

// 全局确认事务：提交可见；回调失败整体回滚。
func TestR001RunCreditConfirmationTransactionCommitAndRollback(t *testing.T) {
	db := r001ConfModelDB(t)

	err := RunCreditConfirmationTransaction(func(tx *gorm.DB) error {
		return tx.Create(&Option{Key: "credit_fill_version", Value: `{"count":1,"max_id":1}`}).Error
	})
	require.NoError(t, err)
	var cnt int64
	require.NoError(t, db.Model(&Option{}).Where("key = ?", "credit_fill_version").Count(&cnt).Error)
	assert.Equal(t, int64(1), cnt, "提交后写入可见")

	boom := errors.New("boom")
	err = RunCreditConfirmationTransaction(func(tx *gorm.DB) error {
		if err := tx.Create(&Option{Key: "credit_test_rollback", Value: "x"}).Error; err != nil {
			return err
		}
		return boom
	})
	assert.ErrorIs(t, err, boom, "业务错误原样返回")
	var cnt2 int64
	require.NoError(t, db.Model(&Option{}).Where("key = ?", "credit_test_rollback").Count(&cnt2).Error)
	assert.Equal(t, int64(0), cnt2, "失败回滚不残留")
}

// ===== 来自 credit_confirmation_t011b_test.go =====
// 测试B T-011 模型层边界 / 并发 / 回滚 / 忙等待重试验收用例（owner：测试B，2026-12-17）。
//
// 被测：model/credit_tx.go 新增部分 —— CreditConfirmationState / CreditFrozenCheck /
// RunCreditConfirmationTransaction（Option 占位幂等、行锁读判写、SQLite BEGIN IMMEDIATE+有界重试+恢复 busy_timeout）。
// 契约依据：D:\test\契约-授信.md §4（历史确认接口 2026-12-17 裁定）。
// 只写测试：不改生产、不改测试A 文件、不 commit/push。

func t011bModelDB(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sdb, err := db.DB()
	require.NoError(t, err)
	sdb.SetMaxOpenConns(8)
	sdb.SetMaxIdleConns(8)

	prevDB, prevLogDB := DB, LOG_DB
	DB, LOG_DB = db, db
	require.NoError(t, db.AutoMigrate(&User{}, &CreditRecord{}, &Option{}))
	t.Cleanup(func() {
		_ = sdb.Close()
		DB, LOG_DB = prevDB, prevLogDB
	})
	return db
}

func t011bModelOption(t *testing.T, db *gorm.DB, key string) modelOptionResult {
	t.Helper()
	var opt Option
	err := db.Where("key = ?", key).First(&opt).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return modelOptionResult{}
	}
	require.NoError(t, err)
	return modelOptionResult{exists: true, value: opt.Value}
}

type modelOptionResult struct {
	exists bool
	value  string
}

// 状态边界：缺省=冻结；空串=冻结（安全）；大小写/非法值报错；争议清单/快照 JSON 损坏报错。
func TestT011BModelConfirmationStateEdgeCases(t *testing.T) {
	t.Run("missing_placeholder_defaults_frozen", func(t *testing.T) {
		db := t011bModelDB(t, filepath.Join(t.TempDir(), "state1.db"))
		enabled, disputed, version, err := CreditConfirmationState(db)
		require.NoError(t, err)
		assert.False(t, enabled, "缺省未启用=冻结")
		assert.Empty(t, disputed)
		assert.Empty(t, version)
		var n int64
		require.NoError(t, db.Model(&Option{}).Where("key = ?", "credit_v4_enabled").Count(&n).Error)
		assert.Equal(t, int64(1), n, "占位行只应有一条")
		frozen, err := CreditFrozenCheck(db)
		require.NoError(t, err)
		assert.True(t, frozen)
	})

	t.Run("empty_string_enabled_is_frozen", func(t *testing.T) {
		db := t011bModelDB(t, filepath.Join(t.TempDir(), "state2.db"))
		require.NoError(t, db.Create(&Option{Key: "credit_v4_enabled", Value: ""}).Error)
		enabled, _, _, err := CreditConfirmationState(db)
		require.NoError(t, err)
		assert.False(t, enabled, "空串等价未启用，必须冻结")
		frozen, err := CreditFrozenCheck(db)
		require.NoError(t, err)
		assert.True(t, frozen)
	})

	t.Run("invalid_enabled_value_errors", func(t *testing.T) {
		db := t011bModelDB(t, filepath.Join(t.TempDir(), "state3.db"))
		require.NoError(t, db.Create(&Option{Key: "credit_v4_enabled", Value: "TRUE"}).Error)
		_, _, _, err := CreditConfirmationState(db)
		assert.Error(t, err, "大小写不符/非法值必须报错，不得误放行")
		frozen, err := CreditFrozenCheck(db)
		assert.Error(t, err)
		assert.True(t, frozen, "读状态失败时返回 frozen=true 属失败关闭（调用方仍须检查 err）")
	})

	t.Run("invalid_disputed_json_errors", func(t *testing.T) {
		db := t011bModelDB(t, filepath.Join(t.TempDir(), "state4.db"))
		require.NoError(t, db.Create(&Option{Key: "credit_v4_enabled", Value: "false"}).Error)
		require.NoError(t, db.Create(&Option{Key: "credit_v4_disputed_user_ids", Value: "not-json"}).Error)
		_, _, _, err := CreditConfirmationState(db)
		assert.Error(t, err, "争议清单损坏必须报错，不得当作空清单")
	})

	t.Run("state_reads_version_and_disputed", func(t *testing.T) {
		db := t011bModelDB(t, filepath.Join(t.TempDir(), "state5.db"))
		require.NoError(t, db.Create(&Option{Key: "credit_v4_enabled", Value: "false"}).Error)
		require.NoError(t, db.Create(&Option{Key: "credit_fill_version", Value: `{"count":2,"max_id":9}`}).Error)
		require.NoError(t, db.Create(&Option{Key: "credit_v4_disputed_user_ids", Value: `[3,7]`}).Error)
		enabled, disputed, version, err := CreditConfirmationState(db)
		require.NoError(t, err)
		assert.False(t, enabled)
		assert.Equal(t, []int{3, 7}, disputed)
		assert.Equal(t, `{"count":2,"max_id":9}`, version)
	})
}

// 并发：8 个并发 RunCreditConfirmationTransaction 都读取/初始化状态并写入各自 Option；
// 全部成功、占位行仍只有 1 行、各自写入均落库（SQLite BEGIN IMMEDIATE 串行不泄漏 busy 错误）。
func TestT011BModelConfirmationTxConcurrentSerialization(t *testing.T) {
	db := t011bModelDB(t, filepath.Join(t.TempDir(), "conc.db"))

	var wg sync.WaitGroup
	errs := make([]error, 8)
	enabledSeen := make([]bool, 8)
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = RunCreditConfirmationTransaction(func(tx *gorm.DB) error {
				enabled, _, _, err := CreditConfirmationState(tx)
				if err != nil {
					return err
				}
				enabledSeen[i] = enabled
				return tx.Create(&Option{Key: fmt.Sprintf("credit_t011b_conc_%d", i), Value: "1"}).Error
			})
		}(i)
	}
	close(start)
	wg.Wait()
	for i := 0; i < 8; i++ {
		require.NoError(t, errs[i], "并发确认事务[%d] 不应失败", i)
		assert.False(t, enabledSeen[i], "缺省应读到未启用")
	}
	var placeholder, writers int64
	require.NoError(t, db.Model(&Option{}).Where("key = ?", "credit_v4_enabled").Count(&placeholder).Error)
	assert.Equal(t, int64(1), placeholder, "并发初始化占位行仍只应 1 行")
	require.NoError(t, db.Model(&Option{}).Where("key LIKE ?", "credit_t011b_conc_%").Count(&writers).Error)
	assert.Equal(t, int64(8), writers, "每个并发事务的写入都必须落库")
}

// 回调业务错误：不重试（仅执行一次）、错误原样返回、整事务回滚（含占位行与已写 Option 零残留）。
func TestT011BModelConfirmationTxCallbackErrorNoRetry(t *testing.T) {
	db := t011bModelDB(t, filepath.Join(t.TempDir(), "rollback.db"))
	boom := errors.New("t011b boom")
	var ran int32

	err := RunCreditConfirmationTransaction(func(tx *gorm.DB) error {
		atomic.AddInt32(&ran, 1)
		if err := tx.Create(&Option{Key: "credit_t011b_tmp", Value: "1"}).Error; err != nil {
			return err
		}
		return boom
	})
	require.ErrorIs(t, err, boom, "业务错误应原样返回")
	assert.Equal(t, int32(1), atomic.LoadInt32(&ran), "业务错误不得重试回调")

	var total int64
	require.NoError(t, db.Model(&Option{}).Count(&total).Error)
	assert.Zero(t, total, "失败事务不得残留占位行或已写 Option")

	// 故障已消除，重试成功并落库。
	require.NoError(t, RunCreditConfirmationTransaction(func(tx *gorm.DB) error {
		return tx.Create(&Option{Key: "credit_t011b_tmp", Value: "1"}).Error
	}))
	var opt modelOptionResult
	var cnt int64
	require.NoError(t, db.Model(&Option{}).Where("key = ?", "credit_t011b_tmp").Count(&cnt).Error)
	assert.Equal(t, int64(1), cnt)
	opt = t011bModelOption(t, db, "credit_v4_enabled")
	assert.True(t, opt.exists, "成功事务应同时落占位行")
	assert.Equal(t, "false", opt.value)
}

// 忙等待/重试：另有连接持写锁 5.6s（超过事务内 5000ms busy_timeout）。
// 首轮 BEGIN IMMEDIATE 超时 → 封装整体回滚并在新事务重试成功；回调最终只成功 1 次；
// 连接归还前恢复原 busy_timeout(1234)。
func TestT011BModelConfirmationTxBusyRetryAndRestore(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "busy.db")
	dsn := "file:" + filepath.ToSlash(dbPath) + "?_pragma=busy_timeout(1234)"
	db := t011bModelDB(t, dsn)

	var before int
	require.NoError(t, db.Connection(func(conn *gorm.DB) error {
		return conn.Raw("PRAGMA busy_timeout").Scan(&before).Error
	}))
	require.Equal(t, 1234, before, "DSN _pragma=busy_timeout(1234) 应生效")

	locker, err := gorm.Open(sqlite.Open("file:"+filepath.ToSlash(dbPath)), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	lsdb, err := locker.DB()
	require.NoError(t, err)
	lsdb.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = lsdb.Close() })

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
	err = RunCreditConfirmationTransaction(func(tx *gorm.DB) error {
		atomic.AddInt32(&ran, 1)
		return tx.Create(&Option{Key: "credit_t011b_busy", Value: "1"}).Error
	})
	elapsed := time.Since(begin)
	require.NoError(t, err, "持锁超过 5s 后应由有界重试在新事务中成功")
	require.NoError(t, <-releaseErr)
	assert.Equal(t, int32(1), atomic.LoadInt32(&ran), "重试成功后回调只成功执行一次")
	assert.GreaterOrEqual(t, elapsed, 4900*time.Millisecond, "首轮应等待约 5000ms busy_timeout 后触发重试")
	assert.Less(t, elapsed, 12*time.Second)

	var rows int64
	require.NoError(t, db.Model(&Option{}).Where("key = ?", "credit_t011b_busy").Count(&rows).Error)
	assert.Equal(t, int64(1), rows, "重试只落一行")
	opt := t011bModelOption(t, db, "credit_v4_enabled")
	assert.True(t, opt.exists, "成功事务应落占位行")
	assert.Equal(t, int64(1), func() int64 {
		var n int64
		require.NoError(t, db.Model(&Option{}).Where("key = ?", "credit_v4_enabled").Count(&n).Error)
		return n
	}())

	var after int
	require.NoError(t, db.Connection(func(conn *gorm.DB) error {
		return conn.Raw("PRAGMA busy_timeout").Scan(&after).Error
	}))
	assert.Equal(t, 1234, after, "事务结束应恢复连接原 busy_timeout")
}
