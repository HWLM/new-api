// R-012 合并测试文件（测试A，2026-12-23）：由 credit_record_r001_test.go + credit_record_timezone_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package model

import (
	"fmt"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"strings"
	"testing"
	"time"
)

// ===== 来自 credit_record_r001_test.go =====
// R-001 T-002 模型层验收测试（测试A，2026-12-16）。
//
// 被测：model/credit_record.go —— 五列/类型常量/三索引/多 NULL 唯一语义/
// COALESCE 聚合（TotalApplied）/ GetActiveCreditSnapshot / GetActiveCreditedUserIds。
// 契约依据：D:\test\契约-授信.md v1.0（已冻结）§1/§3。
//
// 只写测试：不改生产、不改既有断言、不 commit/push。
// 全部用例走私有隔离库并保存/恢复全局 DB/LOG_DB（同包顺序执行，无 t.Parallel）。

// r001CreditIsolatedDB 打开私有内存 SQLite 并替换全局 DB/LOG_DB（cleanup 恢复）。
// 聚合/判定函数走全局 DB，必须替换；不替包 TestMain 共享库导入污染。
func r001CreditIsolatedDB(t *testing.T) *gorm.DB {
	t.Helper()
	prevDB, prevLogDB := DB, LOG_DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	DB, LOG_DB = db, db
	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLogDB
		_ = sqlDB.Close()
	})
	return db
}

type r001ColumnInfo struct {
	Cid     int
	Name    string
	Type    string
	Notnull int
	Dflt    interface{}
	Pk      int
}

func r001Columns(t *testing.T, db *gorm.DB, table string) map[string]r001ColumnInfo {
	t.Helper()
	rows, err := db.Raw(fmt.Sprintf("PRAGMA table_info(%s)", table)).Rows()
	require.NoError(t, err)
	defer rows.Close()
	out := make(map[string]r001ColumnInfo)
	for rows.Next() {
		var c r001ColumnInfo
		require.NoError(t, rows.Scan(&c.Cid, &c.Name, &c.Type, &c.Notnull, &c.Dflt, &c.Pk))
		out[c.Name] = c
	}
	require.NoError(t, rows.Err())
	return out
}

type r001IndexInfo struct {
	Seq     int
	Name    string
	Unique  int
	Origin  string
	Partial int
}

func r001Indexes(t *testing.T, db *gorm.DB, table string) []r001IndexInfo {
	t.Helper()
	rows, err := db.Raw(fmt.Sprintf("PRAGMA index_list(%s)", table)).Rows()
	require.NoError(t, err)
	defer rows.Close()
	var out []r001IndexInfo
	for rows.Next() {
		var ix r001IndexInfo
		require.NoError(t, rows.Scan(&ix.Seq, &ix.Name, &ix.Unique, &ix.Origin, &ix.Partial))
		out = append(out, ix)
	}
	require.NoError(t, rows.Err())
	return out
}

func r001IndexColumns(t *testing.T, db *gorm.DB, index string) []string {
	t.Helper()
	rows, err := db.Raw(fmt.Sprintf("PRAGMA index_info(%s)", index)).Rows()
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var seqno, cid int
		var name string
		require.NoError(t, rows.Scan(&seqno, &cid, &name))
		out = append(out, name)
	}
	require.NoError(t, rows.Err())
	return out
}

func r001FindIndex(t *testing.T, indexes []r001IndexInfo, name string) r001IndexInfo {
	t.Helper()
	for _, ix := range indexes {
		if ix.Name == name {
			return ix
		}
	}
	t.Fatalf("index %q not found", name)
	return r001IndexInfo{}
}

func r001SeedCredit(t *testing.T, db *gorm.DB, rows ...*CreditRecord) {
	t.Helper()
	for _, r := range rows {
		require.NoError(t, db.Create(r).Error)
	}
}

func r001F(v float64) *float64 { return &v }
func r001I(v int) *int         { return &v }

// CP-01：五列存在、可空性与默认值符合契约 §1。
func TestR001CreditRecordSchemaColumns(t *testing.T) {
	db := r001CreditIsolatedDB(t)
	require.NoError(t, db.AutoMigrate(&CreditRecord{}))

	cols := r001Columns(t, db, "credit_records")

	cyc, ok := cols["cycle_no"]
	require.True(t, ok, "cycle_no 列缺失")
	assert.Equal(t, 1, cyc.Notnull, "cycle_no 应为 NOT NULL")
	assert.Equal(t, "0", fmt.Sprint(cyc.Dflt), "cycle_no 默认值应为 0")

	biz, ok := cols["business_no"]
	require.True(t, ok, "business_no 列缺失")
	assert.Equal(t, 0, biz.Notnull, "business_no 应可 NULL")
	assert.Contains(t, strings.ToUpper(biz.Type), "VARCHAR", "business_no 应为 varchar(64)")

	settle, ok := cols["settle_key"]
	require.True(t, ok, "settle_key 列缺失")
	assert.Equal(t, 0, settle.Notnull, "settle_key 应可 NULL")

	applied, ok := cols["applied_amount"]
	require.True(t, ok, "applied_amount 列缺失")
	assert.Equal(t, 0, applied.Notnull, "applied_amount 应可 NULL")

	parent, ok := cols["parent_id"]
	require.True(t, ok, "parent_id 列缺失")
	assert.Equal(t, "0", fmt.Sprint(parent.Dflt), "parent_id 默认值应为 0")
}

// CP-02：类型常量值=1/2/3/4。
func TestR001CreditRecordTypeConstants(t *testing.T) {
	assert.Equal(t, 1, CreditRecordTypeCredit)
	assert.Equal(t, 2, CreditRecordTypeRepayment)
	assert.Equal(t, 3, CreditRecordTypeSettle)
	assert.Equal(t, 4, CreditRecordTypeDisposal)
}

// CP-03：三个索引建出，唯一性与列序符合契约 §1。
func TestR001CreditRecordIndexes(t *testing.T) {
	db := r001CreditIsolatedDB(t)
	require.NoError(t, db.AutoMigrate(&CreditRecord{}))

	indexes := r001Indexes(t, db, "credit_records")

	biz := r001FindIndex(t, indexes, "idx_credit_records_user_business_type")
	assert.Equal(t, 1, biz.Unique, "UNIQUE(user_id,business_no,type) 应为唯一索引")
	assert.Equal(t, []string{"user_id", "business_no", "type"},
		r001IndexColumns(t, db, biz.Name))

	settle := r001FindIndex(t, indexes, "idx_credit_records_user_settle")
	assert.Equal(t, 1, settle.Unique, "UNIQUE(user_id,settle_key) 应为唯一索引")
	assert.Equal(t, []string{"user_id", "settle_key"},
		r001IndexColumns(t, db, settle.Name))

	cyc := r001FindIndex(t, indexes, "idx_credit_records_user_cycle")
	assert.Equal(t, 0, cyc.Unique, "INDEX(user_id,cycle_no) 应为普通索引")
	assert.Equal(t, []string{"user_id", "cycle_no"},
		r001IndexColumns(t, db, cyc.Name))
}

// CP-04：多 NULL 唯一语义（SQLite 实测）——business_no/settle_key 为 NULL 的多行共存，
// 相同 (user_id,business_no,type) 的非 NULL 行重复插入被拒，跨 type 同号不冲突。
func TestR001CreditRecordMultiNullUniqueness(t *testing.T) {
	db := r001CreditIsolatedDB(t)
	require.NoError(t, db.AutoMigrate(&CreditRecord{}))

	// 两行 business_no=NULL 共存
	require.NoError(t, db.Create(&CreditRecord{UserId: 1, Type: CreditRecordTypeCredit, Amount: 10}).Error)
	require.NoError(t, db.Create(&CreditRecord{UserId: 1, Type: CreditRecordTypeCredit, Amount: 20}).Error)

	// 两行 settle_key=NULL 共存（type=2 均 NULL）
	require.NoError(t, db.Create(&CreditRecord{UserId: 2, Type: CreditRecordTypeRepayment, Amount: 5}).Error)
	require.NoError(t, db.Create(&CreditRecord{UserId: 2, Type: CreditRecordTypeRepayment, Amount: 6}).Error)

	// 相同 (user,business_no,type) 重复插入被唯一约束拒绝
	no := "BIZ-001"
	require.NoError(t, db.Create(&CreditRecord{UserId: 3, Type: CreditRecordTypeRepayment, Amount: 100, BusinessNo: &no}).Error)
	assert.Error(t, db.Create(&CreditRecord{UserId: 3, Type: CreditRecordTypeRepayment, Amount: 100, BusinessNo: &no}).Error,
		"同 (user_id,business_no,type) 重复插入应被拒")

	// 跨 type 同号不冲突（联合唯一含 type）
	require.NoError(t, db.Create(&CreditRecord{UserId: 3, Type: CreditRecordTypeDisposal, Amount: 10, BusinessNo: &no}).Error)
}

// CP-05：COALESCE(applied_amount, amount) 聚合口径。
// 历史行 applied=NULL → 按 amount 全额作核销；新行 applied 有值 → 按 applied；
// 超额行实收/核销分离：TotalRepayment=实收、TotalApplied=核销。
func TestR001CreditRecordCOALESCEAggregation(t *testing.T) {
	db := r001CreditIsolatedDB(t)
	require.NoError(t, db.AutoMigrate(&CreditRecord{}))

	// U1：历史行（applied NULL）：授信 200、回款 120
	r001SeedCredit(t, db,
		&CreditRecord{UserId: 1, Type: CreditRecordTypeCredit, Amount: 200},
		&CreditRecord{UserId: 1, Type: CreditRecordTypeRepayment, Amount: 120, AppliedAmount: nil},
	)
	// U2：新行（applied 有值）：授信 100、回款 40 applied=40
	r001SeedCredit(t, db,
		&CreditRecord{UserId: 2, Type: CreditRecordTypeCredit, Amount: 100},
		&CreditRecord{UserId: 2, Type: CreditRecordTypeRepayment, Amount: 40, AppliedAmount: r001F(40)},
	)
	// U5：超额分离：授信 100、回款实收 120 核销 100
	r001SeedCredit(t, db,
		&CreditRecord{UserId: 5, Type: CreditRecordTypeCredit, Amount: 100},
		&CreditRecord{UserId: 5, Type: CreditRecordTypeRepayment, Amount: 120, AppliedAmount: r001F(100)},
	)

	byUsers, err := SumCreditByUsers(nil)
	require.NoError(t, err)

	u1 := byUsers[1]
	assert.InDelta(t, 200.0, u1.TotalCredit, 1e-9)
	assert.InDelta(t, 120.0, u1.TotalRepayment, 1e-9, "TotalRepayment 保留实收口径")
	assert.InDelta(t, 120.0, u1.TotalApplied, 1e-9, "历史行 COALESCE(NULL,amount)=120")
	assert.InDelta(t, 80.0, u1.TotalCredit-u1.TotalApplied, 1e-9, "U1 未结清=200-120=80")

	u2 := byUsers[2]
	assert.InDelta(t, 100.0, u2.TotalCredit, 1e-9)
	assert.InDelta(t, 40.0, u2.TotalRepayment, 1e-9)
	assert.InDelta(t, 40.0, u2.TotalApplied, 1e-9, "新行按 applied 核销")
	assert.InDelta(t, 60.0, u2.TotalCredit-u2.TotalApplied, 1e-9, "U2 未结清=100-40=60")

	u5 := byUsers[5]
	assert.InDelta(t, 120.0, u5.TotalRepayment, 1e-9, "实收 120 必须与核销分离")
	assert.InDelta(t, 100.0, u5.TotalApplied, 1e-9, "核销 100 只算 applied")
	assert.InDelta(t, 0.0, u5.TotalCredit-u5.TotalApplied, 1e-9, "U5 未结清=100-100=0")
}

// CP-06a：GetActiveCreditedUserIds —— 存在当前轮（cycle_no>0、无结清事件）且当前轮未结清>0。
// 已结清无后续轮 / 仅历史 cycle_no=0 行（即使净额>0）不在列。
func TestR001GetActiveCreditedUserIds(t *testing.T) {
	db := r001CreditIsolatedDB(t)
	require.NoError(t, db.AutoMigrate(&CreditRecord{}))

	// U2：轮1 未结清 60 → 在列
	r001SeedCredit(t, db,
		&CreditRecord{UserId: 2, Type: CreditRecordTypeCredit, Amount: 100, CycleNo: 1},
		&CreditRecord{UserId: 2, Type: CreditRecordTypeRepayment, Amount: 40, AppliedAmount: r001F(40), CycleNo: 1},
	)
	// U3：轮1 已结清 + 轮2 未结清 50 → 在列（当前轮=2）
	r001SeedCredit(t, db,
		&CreditRecord{UserId: 3, Type: CreditRecordTypeCredit, Amount: 100, CycleNo: 1},
		&CreditRecord{UserId: 3, Type: CreditRecordTypeRepayment, Amount: 100, AppliedAmount: r001F(100), CycleNo: 1},
		&CreditRecord{UserId: 3, Type: CreditRecordTypeSettle, Amount: 0, CycleNo: 1, SettleKey: r001I(1)},
		&CreditRecord{UserId: 3, Type: CreditRecordTypeCredit, Amount: 50, CycleNo: 2},
	)
	// U4：轮1 已结清、无后续轮 → 不在列（撤标）
	r001SeedCredit(t, db,
		&CreditRecord{UserId: 4, Type: CreditRecordTypeCredit, Amount: 100, CycleNo: 1},
		&CreditRecord{UserId: 4, Type: CreditRecordTypeRepayment, Amount: 100, AppliedAmount: r001F(100), CycleNo: 1},
		&CreditRecord{UserId: 4, Type: CreditRecordTypeSettle, Amount: 0, CycleNo: 1, SettleKey: r001I(1)},
	)
	// U5：超额结清轮 → 不在列
	r001SeedCredit(t, db,
		&CreditRecord{UserId: 5, Type: CreditRecordTypeCredit, Amount: 100, CycleNo: 1},
		&CreditRecord{UserId: 5, Type: CreditRecordTypeRepayment, Amount: 120, AppliedAmount: r001F(100), CycleNo: 1},
		&CreditRecord{UserId: 5, Type: CreditRecordTypeSettle, Amount: 0, CycleNo: 1, SettleKey: r001I(1)},
	)
	// U7：仅历史 cycle_no=0 行，净额 80>0 → 不标授信
	r001SeedCredit(t, db,
		&CreditRecord{UserId: 7, Type: CreditRecordTypeCredit, Amount: 200, CycleNo: 0},
		&CreditRecord{UserId: 7, Type: CreditRecordTypeRepayment, Amount: 120, AppliedAmount: nil, CycleNo: 0},
	)

	ids, err := GetActiveCreditedUserIds()
	require.NoError(t, err)
	set := make(map[int]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	assert.True(t, set[2], "U2 轮1 未结清应在列")
	assert.True(t, set[3], "U3 当前轮2 未结清应在列")
	assert.False(t, set[4], "U4 已结清无后续轮应撤标")
	assert.False(t, set[5], "U5 超额结清轮不应在列")
	assert.False(t, set[7], "U7 仅历史 cycle0 行不应标授信")
}

// CP-06b：GetActiveCreditSnapshot —— 当前轮快照。
// 承诺语义：仅 cycle_no>0 且无 type=3 且未结清>0；历史 cycle0 → credited=false；
// 金额精度无阈值不抹零：未结清 0.001>0 仍判授信（不按阈值夹成结清）。
func TestR001GetActiveCreditSnapshot(t *testing.T) {
	db := r001CreditIsolatedDB(t)
	require.NoError(t, db.AutoMigrate(&CreditRecord{}))

	// U2：轮1 未结清 60
	r001SeedCredit(t, db,
		&CreditRecord{UserId: 2, Type: CreditRecordTypeCredit, Amount: 100, CycleNo: 1},
		&CreditRecord{UserId: 2, Type: CreditRecordTypeRepayment, Amount: 40, AppliedAmount: r001F(40), CycleNo: 1},
	)
	// U3：轮1 结清 + 轮2 未结清 50
	r001SeedCredit(t, db,
		&CreditRecord{UserId: 3, Type: CreditRecordTypeCredit, Amount: 100, CycleNo: 1},
		&CreditRecord{UserId: 3, Type: CreditRecordTypeRepayment, Amount: 100, AppliedAmount: r001F(100), CycleNo: 1},
		&CreditRecord{UserId: 3, Type: CreditRecordTypeSettle, Amount: 0, CycleNo: 1, SettleKey: r001I(1)},
		&CreditRecord{UserId: 3, Type: CreditRecordTypeCredit, Amount: 50, CycleNo: 2},
	)
	// U4：轮1 已结清、无后续轮
	r001SeedCredit(t, db,
		&CreditRecord{UserId: 4, Type: CreditRecordTypeCredit, Amount: 100, CycleNo: 1},
		&CreditRecord{UserId: 4, Type: CreditRecordTypeRepayment, Amount: 100, AppliedAmount: r001F(100), CycleNo: 1},
		&CreditRecord{UserId: 4, Type: CreditRecordTypeSettle, Amount: 0, CycleNo: 1, SettleKey: r001I(1)},
	)
	// U7：仅历史 cycle0 净额>0
	r001SeedCredit(t, db,
		&CreditRecord{UserId: 7, Type: CreditRecordTypeCredit, Amount: 200, CycleNo: 0},
		&CreditRecord{UserId: 7, Type: CreditRecordTypeRepayment, Amount: 120, AppliedAmount: nil, CycleNo: 0},
	)
	// U9：未结清 0.001>0（授信 100、核销 99.999）→ 无阈值不抹零，仍授信
	r001SeedCredit(t, db,
		&CreditRecord{UserId: 9, Type: CreditRecordTypeCredit, Amount: 100, CycleNo: 1},
		&CreditRecord{UserId: 9, Type: CreditRecordTypeRepayment, Amount: 99.999, AppliedAmount: r001F(99.999), CycleNo: 1},
	)

	cyc, cred, err := GetActiveCreditSnapshot(2)
	require.NoError(t, err)
	assert.True(t, cred)
	assert.Equal(t, 1, cyc)

	cyc, cred, err = GetActiveCreditSnapshot(3)
	require.NoError(t, err)
	assert.True(t, cred)
	assert.Equal(t, 2, cyc)

	_, cred, err = GetActiveCreditSnapshot(4)
	require.NoError(t, err)
	assert.False(t, cred, "已结清无后续轮不应授信")

	cyc, cred, err = GetActiveCreditSnapshot(7)
	require.NoError(t, err)
	assert.False(t, cred, "历史 cycle0 不应授信")
	assert.Equal(t, 0, cyc, "无当前轮时 cycleNo 应为 0")

	cyc, cred, err = GetActiveCreditSnapshot(9)
	require.NoError(t, err)
	assert.True(t, cred, "未结清 0.001>0 不得按阈值抹成结清")
	assert.Equal(t, 1, cyc)

	cyc, cred, err = GetActiveCreditSnapshot(999)
	require.NoError(t, err)
	assert.False(t, cred)
	assert.Equal(t, 0, cyc)
}

// legacyCreditRecord 旧 schema 定义（仅旧列），用于「既有旧表加列重跑」测试。
// 用 gorm 建旧表（DDL 由驱动自生成，加列迁移时的 DDL 解析稳定），而非 Raw SQL。
type legacyCreditRecord struct {
	Id         int `gorm:"primaryKey"`
	UserId     int `gorm:"index;index:idx_credit_records_user_type,priority:1"`
	Type       int `gorm:"index:idx_credit_records_user_type,priority:2"`
	Amount     float64
	Remark     string `gorm:"type:text"`
	OperatorId int    `gorm:"default:0"`
	CreatedAt  int64  `gorm:"autoCreateTime;index"`
}

func (legacyCreditRecord) TableName() string { return "credit_records" }

// CP-11：既有旧 schema credit_records 加列重跑——旧行保留、cycle_no=0、
// business_no/settle_key/applied_amount 为 NULL（不回填）、parent_id=0；
// 迁移重跑幂等；加列后 COALESCE 聚合口径不变。
func TestR001CreditRecordLegacySchemaAddColumns(t *testing.T) {
	db := r001CreditIsolatedDB(t)

	// 旧结构建表 + 历史数据（无新五列）
	require.NoError(t, db.AutoMigrate(&legacyCreditRecord{}))
	require.NoError(t, db.Create(&legacyCreditRecord{UserId: 1, Type: 1, Amount: 200, CreatedAt: 1000}).Error)
	require.NoError(t, db.Create(&legacyCreditRecord{UserId: 1, Type: 2, Amount: 120, CreatedAt: 2000}).Error)

	// 真实 AutoMigrate 加列（SQLite 重建表路径），重跑幂等
	require.NoError(t, db.AutoMigrate(&CreditRecord{}))
	require.NoError(t, db.AutoMigrate(&CreditRecord{}))

	cols := r001Columns(t, db, "credit_records")
	for _, name := range []string{"cycle_no", "business_no", "settle_key", "applied_amount", "parent_id"} {
		assert.Contains(t, cols, name, "迁移后缺少列 "+name)
	}

	// 旧行保留且新列不回填
	var rows []CreditRecord
	require.NoError(t, db.Order("id").Find(&rows).Error)
	require.Len(t, rows, 2)
	assert.Equal(t, 0, rows[0].CycleNo, "历史行 cycle_no 应为默认 0")
	assert.Nil(t, rows[0].BusinessNo)
	assert.Nil(t, rows[0].SettleKey)
	assert.Nil(t, rows[0].AppliedAmount, "历史 applied 不得回填")
	assert.Equal(t, 0, rows[0].ParentId)

	// 加列后 COALESCE 口径：未结清=200-120=80
	byUsers, err := SumCreditByUsers(nil)
	require.NoError(t, err)
	u1 := byUsers[1]
	assert.InDelta(t, 200.0, u1.TotalCredit, 1e-9)
	assert.InDelta(t, 120.0, u1.TotalApplied, 1e-9)
	assert.InDelta(t, 80.0, u1.TotalCredit-u1.TotalApplied, 1e-9)
}

// ===== 来自 credit_record_timezone_test.go =====
// 授信按天 / 按月分桶必须按应用时区（与 vip_daily_consumptions.stat_date 同口径），
// 不能交给数据库时间函数：postgres 容器默认 UTC 时，北京时间 00:00-07:59 的授信
// 会被归到前一天，「按天统计」里就冒出查询范围外的日期行。
//
// 应用时区取 UTC+14（Pacific/Kiritimati），与数据库 / 操作系统时区都不同。
// 注意：SQLite 驱动的 'localtime' 修饰符跟随 Go 的 time.Local，所以单靠 SQLite
// 无法复现 postgres 会话时区（UTC）造成的偏差，因此额外的用例直接锁 creditPeriodKey
// 的分桶口径，确保分桶永远在应用侧完成。
func TestCreditBucketsUseApplicationTimezone(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&CreditRecord{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM credit_records") })

	appZone, err := time.LoadLocation("Pacific/Kiritimati")
	require.NoError(t, err)
	previousLocal := time.Local
	time.Local = appZone
	t.Cleanup(func() { time.Local = previousLocal })

	// 应用时区 2026-11-01 00:30 = UTC 2026-10-31 10:30：跨日且跨月
	earlyMorning := time.Date(2026, 11, 1, 0, 30, 0, 0, appZone).Unix()
	evening := time.Date(2026, 11, 1, 20, 0, 0, 0, appZone).Unix()
	require.NoError(t, DB.Create(&[]CreditRecord{
		{UserId: 7, Type: CreditRecordTypeCredit, Amount: 300, CreatedAt: earlyMorning},
		{UserId: 7, Type: CreditRecordTypeRepayment, Amount: 100, CreatedAt: evening},
		{UserId: 8, Type: CreditRecordTypeCredit, Amount: 50, CreatedAt: evening},
	}).Error)

	dayStart := time.Date(2026, 11, 1, 0, 0, 0, 0, appZone).Unix()
	dayEnd := time.Date(2026, 11, 1, 23, 59, 59, 0, appZone).Unix()

	daily, err := SumCreditByUserDay(dayStart, dayEnd, nil)
	require.NoError(t, err)
	assert.Equal(t, []CreditDailyAggregate{
		{Day: "2026-11-01", UserId: 7, TotalCredit: 300, TotalRepayment: 100, TotalApplied: 100},
		{Day: "2026-11-01", UserId: 8, TotalCredit: 50},
	}, daily)

	monthly, err := SumCreditByUserMonth(dayStart, dayEnd, []int{7})
	require.NoError(t, err)
	assert.Equal(t, []CreditMonthlyAggregate{
		{Month: "2026-11", UserId: 7, TotalCredit: 300, TotalRepayment: 100, TotalApplied: 100},
	}, monthly)

	trend, err := SumCreditTrendBuckets(CreditRecordTypeCredit, dayStart, dayEnd, false)
	require.NoError(t, err)
	assert.Equal(t, []CreditTrendBucket{{Bucket: "2026-11-01", Amount: 350}}, trend)

	assert.Equal(t, "2026-11-01", creditPeriodKey(earlyMorning, "2006-01-02"))
	assert.Equal(t, "2026-11", creditPeriodKey(earlyMorning, "2006-01"))

	noUsers, err := SumCreditByUserDay(dayStart, dayEnd, []int{})
	require.NoError(t, err)
	assert.Empty(t, noUsers)
}
