package model

import (
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// CreditRoundState 是锁定用户后，在同一事务内读取的最新轮状态。
// CycleNo=0 表示尚未确认历史或没有授信；Settled 一旦为真不可重开。
type CreditRoundState struct {
	CycleNo     int
	Outstanding float64
	// TotalCredit 该轮 type=1 行的 Σamount（人民币 ¥），作为冲回分摊的分母。
	TotalCredit float64
	// TotalQuota 该轮 type=1 行的 Σquota_delta（实际授予额度口径），冲回时按比例分摊。
	TotalQuota int64
	// MissingBaseline 该轮 type=1 且 amount>0 但 quota_delta=0 的历史授信行数（缺授予额度基线）。
	MissingBaseline int64
	Settled         bool
}

// GetCreditRoundInTx 必须在 RunCreditTransaction 回调中使用，不能用请求快照代替。
func GetCreditRoundInTx(tx *gorm.DB, userId int) (CreditRoundState, error) {
	var state CreditRoundState
	if err := tx.Model(&CreditRecord{}).Where("user_id = ?", userId).
		Select("COALESCE(MAX(cycle_no), 0)").Scan(&state.CycleNo).Error; err != nil {
		return state, err
	}
	if state.CycleNo == 0 {
		return state, nil
	}
	var totals struct {
		Outstanding     float64
		SettleCount     int64
		TotalCredit     float64
		TotalQuota      int64
		MissingBaseline int64
	}
	err := tx.Model(&CreditRecord{}).Where("user_id = ? AND cycle_no = ?", userId, state.CycleNo).
		Select("COALESCE(SUM(CASE WHEN type = ? THEN amount WHEN type = ? THEN -COALESCE(applied_amount, amount) ELSE 0 END), 0) AS outstanding, "+
			"SUM(CASE WHEN type = ? THEN 1 ELSE 0 END) AS settle_count, "+
			"COALESCE(SUM(CASE WHEN type = ? THEN amount ELSE 0 END), 0) AS total_credit, "+
			"COALESCE(SUM(CASE WHEN type = ? THEN COALESCE(quota_delta, 0) ELSE 0 END), 0) AS total_quota, "+
			"SUM(CASE WHEN type = ? AND amount > 0 AND COALESCE(quota_delta, 0) = 0 THEN 1 ELSE 0 END) AS missing_baseline",
			CreditRecordTypeCredit, CreditRecordTypeRepayment, CreditRecordTypeSettle, CreditRecordTypeCredit, CreditRecordTypeCredit, CreditRecordTypeCredit).
		Scan(&totals).Error
	state.Outstanding, state.Settled = totals.Outstanding, totals.SettleCount > 0
	state.TotalCredit, state.TotalQuota = totals.TotalCredit, totals.TotalQuota
	state.MissingBaseline = totals.MissingBaseline
	return state, err
}

// RunCreditTransaction 串行化同一用户的授信业务。回调可能重入，不能在其中写审计/缓存等事务外副作用。
// SQLite 在专用连接上 BEGIN IMMEDIATE，busy/locked 整体回滚后开启新事务重算；
// 不改变全局连接池 DSN 或其他连接的事务模式。
func RunCreditTransaction(userId int, fn func(tx *gorm.DB) error) error {
	if !common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		return DB.Transaction(func(tx *gorm.DB) error {
			var user User
			if err := lockForUpdate(tx).Select("id").First(&user, userId).Error; err != nil {
				return err
			}
			return fn(tx)
		})
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		err = DB.Connection(func(conn *gorm.DB) error {
			tx := conn.Session(&gorm.Session{SkipDefaultTransaction: true})
			var previousTimeout int
			if err := tx.Raw("PRAGMA busy_timeout").Scan(&previousTimeout).Error; err != nil {
				return err
			}
			// _busy_timeout DSN 被当前驱动忽略；PRAGMA 与 _pragma=busy_timeout 等价，
			// 这里只对借出的连接临时生效，归还连接前恢复。
			if err := tx.Exec("PRAGMA busy_timeout = 5000").Error; err != nil {
				return err
			}
			defer tx.Exec(fmt.Sprintf("PRAGMA busy_timeout = %d", previousTimeout))
			if err := tx.Exec("BEGIN IMMEDIATE").Error; err != nil {
				return err
			}
			committed := false
			defer func() {
				if !committed {
					tx.Exec("ROLLBACK")
				}
			}()
			var user User
			if err := tx.Select("id").First(&user, userId).Error; err != nil {
				return err
			}
			if err := fn(tx); err != nil {
				return err
			}
			if err := tx.Exec("COMMIT").Error; err != nil {
				return err
			}
			committed = true
			return nil
		})
		var coded interface{ Code() int }
		if err == nil || !errors.As(err, &coded) || (coded.Code()&0xff != 5 && coded.Code()&0xff != 6) {
			return err
		}
		if attempt < 2 {
			time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
		}
	}
	return err
}

// CreditConfirmationState 必须在调用者事务内读取；同一开关行串行化管理操作和业务写入。
// 缺省未启用。不可解析的状态返回错误，不能误放行。
func CreditConfirmationState(tx *gorm.DB) (enabled bool, disputed []int, version string, err error) {
	base := tx.Session(&gorm.Session{NewDB: true})
	if err = base.Clauses(clause.OnConflict{DoNothing: true}).Create(&Option{Key: "credit_v4_enabled", Value: "false"}).Error; err != nil {
		return
	}
	var option Option
	if err = lockForUpdate(base).Where(&Option{Key: "credit_v4_enabled"}).First(&option).Error; err != nil {
		return
	}
	switch option.Value {
	case "true":
		enabled = true
	case "false", "":
	default:
		err = fmt.Errorf("invalid credit_v4_enabled state")
		return
	}
	var options []Option
	if err = base.Where(map[string]interface{}{"key": []string{"credit_fill_version", "credit_v4_disputed_user_ids"}}).Find(&options).Error; err != nil {
		return
	}
	for _, row := range options {
		if row.Key == "credit_fill_version" {
			version = row.Value
		} else if row.Value != "" {
			if err = common.UnmarshalJsonStr(row.Value, &disputed); err != nil {
				return
			}
		}
	}
	return
}

// CreditFrozenCheck 只读取全局冻结态；逐用户争议隔离由写入口读取 State 后检查。
func CreditFrozenCheck(tx *gorm.DB) (bool, error) {
	enabled, _, _, err := CreditConfirmationState(tx)
	return !enabled, err
}

// RunCreditConfirmationTransaction 不依赖目标用户；回调可重入，审计必须成功后执行。
func RunCreditConfirmationTransaction(fn func(tx *gorm.DB) error) error {
	write := func(tx *gorm.DB) error {
		if _, _, _, err := CreditConfirmationState(tx); err != nil {
			return err
		}
		return fn(tx)
	}
	if !common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		return DB.Transaction(write)
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		err = DB.Connection(func(conn *gorm.DB) error {
			tx := conn.Session(&gorm.Session{NewDB: true, SkipDefaultTransaction: true})
			var previousTimeout int
			if err := tx.Raw("PRAGMA busy_timeout").Scan(&previousTimeout).Error; err != nil {
				return err
			}
			if err := tx.Exec("PRAGMA busy_timeout = 5000").Error; err != nil {
				return err
			}
			defer tx.Exec(fmt.Sprintf("PRAGMA busy_timeout = %d", previousTimeout))
			if err := tx.Exec("BEGIN IMMEDIATE").Error; err != nil {
				return err
			}
			committed := false
			defer func() {
				if !committed {
					tx.Exec("ROLLBACK")
				}
			}()
			if err := write(tx); err != nil {
				return err
			}
			if err := tx.Exec("COMMIT").Error; err != nil {
				return err
			}
			committed = true
			return nil
		})
		var coded interface{ Code() int }
		if err == nil || !errors.As(err, &coded) || (coded.Code()&0xff != 5 && coded.Code()&0xff != 6) {
			return err
		}
		if attempt < 2 {
			time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
		}
	}
	return err
}
