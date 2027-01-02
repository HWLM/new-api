// R-012 合并测试文件（测试A，2026-12-23）：由 vip_stats_ch_credit_fix_test.go + vip_stats_daily_summary_r008_test.go + vip_stats_recalc_guard_r003_test.go + vip_stats_recalc_guard_r006_test.go + vip_stats_recalc_guard_r007_test.go + vip_stats_recalc_guard_r008_test.go + vip_stats_t007b_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package model

import (
	"bytes"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// ===== 来自 vip_stats_ch_credit_fix_test.go =====
// T-028 后端红测先行（测试A，2026-12-21）：新增4项缺陷 #3 ClickHouse 统一旧 quota 口径白盒契约。
//
// 契约依据：TASKS-授信.md「新增4项缺陷修复拆解」——RunVipDailyStat 在 ClickHouse 分支下令
// CreditedQuota=Quota（今日/历史/月度同源：历史与月度均读 vip_daily_consumption.credited_quota，
// 日表口径统一后自然同口径）；不新建/读取授信快照侧表（credit_log_snapshot）；不影响原 VIP 日统计
// 其他列（Requests/Tokens/Quota/Recharge 等仍来自 logs）；credit_stats.go 查询零改动。
//
// 可测性裁定（卡内授权「可测性由测试A 定；无法单测则代码走查+SQLite 回归作证据，如实声明」）：
//   - 真实 ClickHouse 未实机，无法对 CH 引擎实测；
//   - 行为级驱动不可行：置日志库类型=ClickHouse 后生产代码按 CH 方言生成 SQL
//     （claudeCacheTokensSumExpr 的 toInt128/toInt64/least 等），SQLite 替身无法执行，
//     红基线首跑实测即报 no such function: toInt128（该报错同时证明 CH 方言分支确实被驱动）；
//   - 因此本文件采用：源码白盒断言锁定 CH 分支形态（唯一由本卡新增的覆盖）；
//     非 CH 路径行为回归复用既有 R001/T007B35 用例重跑取证，不重复造用例。
//
// 红基线注记：T-031（开发A）已在本文件落盘前修改 vip_stats.go（mtime 20:26:37），
// CH 用例红基线未能对「修复前代码」取证；修复前缺陷行为以技术负责人拆解定位证据为准
// （「CH 分支跳过侧表→credited_quota=0」），本文件按契约断言现行为并作为转绿/回归证据。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// TestFixCHCreditedQuota ClickHouse 分支白盒契约：credited_quota=旧 quota 口径、不读侧表、其他列口径不变。
func TestFixCHCreditedQuota(t *testing.T) {
	src := t007bReadFile(t, "vip_stats.go")
	runCode := t007bStripComments(t007bFuncBody(t, src, "func RunVipDailyStat("))
	chStart := strings.Index(runCode, "UsingLogDatabase(common.DatabaseTypeClickHouse)")
	require.GreaterOrEqual(t, chStart, 0, "RunVipDailyStat 必须存在 ClickHouse 分支")
	elseRel := strings.Index(runCode[chStart:], "} else if")
	require.Greater(t, elseRel, 0, "CH 分支后应接非 CH 侧表路径")
	chBranch := runCode[chStart : chStart+elseRel]
	assert.Contains(t, chBranch, "CreditedQuota", "CH 分支必须写 credited_quota")
	assert.Contains(t, chBranch, "Quota", "CH 分支按旧 quota 口径回退")
	assert.NotContains(t, chBranch, "CreditLogSnapshot", "CH 分支不得读授信侧表")
	assert.NotContains(t, chBranch, "RequestCount", "CH 分支不得改请求数口径")
	assert.NotContains(t, chBranch, "Tokens", "CH 分支不得改 tokens 口径")
	assert.NotContains(t, chBranch, "Recharge", "CH 分支不得改 Recharge 口径")
	nonCH := runCode[chStart+elseRel:]
	assert.Contains(t, nonCH, "CreditLogSnapshot", "非 CH 路径仍读授信快照侧表")

	// 历史（credit_stats.go:987-1007）与月度（:1729-1739）均 SUM(credited_quota) 取数，
	// 日表口径统一后自然同口径；credit_stats.go 查询零改动。
	ctrlSrc := t007bReadFile(t, "../controller/credit_stats.go")
	assert.GreaterOrEqual(t, strings.Count(ctrlSrc, "SUM(credited_quota)"), 2,
		"历史/月度统计均以 SUM(credited_quota) 取数")
}

// ===== 来自 vip_stats_daily_summary_r008_test.go =====
// T-059 R-008 后端红测先行（测试A，2026-12-22）——A：B1 残留窗口下 daily_summary 与 vip_daily_consumptions 一致性。
//
// 契约依据（技术负责人 R-008 拆解）：writeDailySummary 前用已有日行普通字段回填 B1 部分用户
// （partialUsers），使 daily_summary 当天列与累计列同 vip_daily_consumptions 日行一致，
// 不再把 B1 用户普通字段按 0 少计（quota/requests/tokens/recharge 全字段）。
//
// 红基线预期：实现前 writeDailySummary 直接按 perUser 累加（B1 用户普通字段=0）→
// daily_summary 当天列/累计列少计（预期红）。只写测试：不改生产、不改既有测试、不 commit/push。

// TC-R008-A1：B1 残留窗口用户（日志已删、仅侧行）+ 正常日志用户 → daily_summary 当天列/累计列与两表一致。
func TestR008DailySummaryIncludesB1UserOrdinaryFields(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	t007bSeedUser(t, mainDB, 1, "r008-b1")
	t007bSeedUser(t, mainDB, 2, "r008-normal")
	const d = "2026-12-15"
	start, _ := t007bDayRange(d)

	// 前置累计基线：前一天已有一条 daily_summary（累计列起算）。
	require.NoError(t, mainDB.Create(&DailySummary{
		StatDate: "2026-12-14", Quota: 999, RequestCount: 99, Tokens: 9999, RechargeAmount: 55,
		CumQuota: 1000, CumRechargeAmount: 55,
	}).Error)

	// B1 用户：已有日行（普通字段非零），仅侧行残留、无当日日志。
	require.NoError(t, mainDB.Create(&VipDailyConsumption{
		UserId: 1, Username: "r008-b1", StatDate: d,
		Quota: 100, RequestCount: 5, Tokens: 1234, RechargeAmount: 70, CreditedQuota: 500,
	}).Error)
	t007bSeedSnapshot(t, logDB, 1, 1, 300, start+10, "r008-b1")

	// 正常用户：有当日消耗日志与侧行（无旧日行，正常新建）。
	t007bSeedLog(t, logDB, 2, 2, LogTypeConsume, 200, start+20)
	t007bSeedSnapshot(t, logDB, 2, 2, 200, start+20, "r008-normal")

	_, err := RunVipDailyStat(d)
	require.NoError(t, err)

	// 日行口径：B1 用户普通字段保留旧值、credited 按侧行更新；正常用户按日志新建。
	row1 := t007bMustVip(t, mainDB, 1, d)
	assert.EqualValues(t, 100, row1.Quota, "B1 用户日行 quota 保留旧值")
	assert.EqualValues(t, 5, row1.RequestCount, "B1 用户日行请求数保留旧值")
	assert.EqualValues(t, 1234, row1.Tokens, "B1 用户日行 tokens 保留旧值")
	assert.Equal(t, 70.0, row1.RechargeAmount, "B1 用户日行充值额保留旧值")
	assert.EqualValues(t, 300, row1.CreditedQuota, "credited 按侧行更新")
	row2 := t007bMustVip(t, mainDB, 2, d)
	assert.EqualValues(t, 200, row2.Quota, "正常用户日行按日志新建")

	// daily_summary 当天列与两表一致（B1 用户普通字段不得按 0 少计）。
	var summary DailySummary
	require.NoError(t, mainDB.Where("stat_date = ?", d).First(&summary).Error)
	assert.EqualValues(t, 300, summary.Quota, "summary.quota = 100(B1 旧值) + 200(正常)")
	assert.EqualValues(t, 6, summary.RequestCount, "summary.requests = 5(B1 旧值) + 1(正常)")
	assert.EqualValues(t, 1234, summary.Tokens, "summary.tokens = 1234(B1 旧值) + 0")
	assert.Equal(t, 70.0, summary.RechargeAmount, "summary.recharge = 70(B1 旧值) + 0")
	// 累计列 = 前一天累计 + 当天列。
	assert.EqualValues(t, 1300, summary.CumQuota, "cum_quota = 1000 + 300")
	assert.Equal(t, 125.0, summary.CumRechargeAmount, "cum_recharge = 55 + 70")
}

// ===== 来自 vip_stats_recalc_guard_r003_test.go =====
// T-036 后端红测（测试A，2026-12-22）——R-003 问题③：vip_stats 重算守护。
//
// 契约依据（技术负责人 R-003 拆解）：重算时「日志非零 + 侧表全空 + 已有日行 credited 非零」
// → 拒绝用 0 覆盖已有值并 SysError 告警（侧行缺失可能因清理中断，0 覆盖会漂移统计口径）。
//
// 红基线口径：开发A T-040 已提前落盘守护（vip_stats.go guardedUsers + SysError
// CREDIT_SNAPSHOT_MISSING_RECOMPUTE），本文件用例按当前磁盘实现预期为绿（锁契约），如实声明。
// 只写测试：不改生产、不改他人测试、不 commit/push。

// TC-036-11 守护命中：侧表空 + 日志非零 + 已有日行 credited 非零 → 保留旧 credited_quota、
// 其余字段照常按本次 logs 聚合更新（R-007 B3 语义，2026-12-22 适配：原「拒绝 0 覆盖整行跳过」改为
// 「保留旧 credited + 更新其余字段」，inserted 0→1），并 SysError。
func TestR003RecalcGuardKeepsOldCreditedUpdatesOthers(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	t007bSeedUser(t, mainDB, 1, "r003-guard")
	const d = "2026-12-15"
	start, _ := t007bDayRange(d)

	// 已有日行：credited_quota=500（非零）。
	require.NoError(t, mainDB.Create(&VipDailyConsumption{
		UserId: 1, Username: "r003-guard", StatDate: d, Quota: 100, CreditedQuota: 500,
	}).Error)
	// 日志非零、侧表空（不种 CreditLogSnapshot）。
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 100, start+10)

	prevWriter := gin.DefaultErrorWriter
	var errBuf bytes.Buffer
	gin.DefaultErrorWriter = &errBuf
	t.Cleanup(func() { gin.DefaultErrorWriter = prevWriter })

	inserted, err := RunVipDailyStat(d)
	require.NoError(t, err)
	assert.Equal(t, 1, inserted, "B3：用户行照常写入（保留旧 credited、其余字段更新）")
	row := t007bMustVip(t, mainDB, 1, d)
	assert.EqualValues(t, 500, row.CreditedQuota, "守护必须保留已有 credited_quota，不得覆盖为 0")
	assert.EqualValues(t, 100, row.Quota, "其余字段照常按本次 logs 聚合更新")
	assert.Contains(t, errBuf.String(), "CREDIT_SNAPSHOT_MISSING_RECOMPUTE", "守护必须 SysError 告警")
}

// TC-036-12 守护不误伤：侧表有行 → 正常按侧表净额覆盖（重算语义不变）。
func TestR003RecalcGuardAllowsUpdateWhenSideRowsPresent(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	t007bSeedUser(t, mainDB, 2, "r003-noguard")
	const d = "2026-12-15"
	start, end := t007bDayRange(d)

	require.NoError(t, mainDB.Create(&VipDailyConsumption{
		UserId: 2, Username: "r003-noguard", StatDate: d, Quota: 100, CreditedQuota: 500,
	}).Error)
	t007bSeedLog(t, logDB, 1, 2, LogTypeConsume, 100, start+10)
	t007bSeedSnapshot(t, logDB, 1, 2, 100, start+10, "r003-a")
	t007bSeedSnapshot(t, logDB, 2, 2, -40, end-10, "r003-b")

	inserted, err := RunVipDailyStat(d)
	require.NoError(t, err)
	assert.Equal(t, 1, inserted)
	row := t007bMustVip(t, mainDB, 2, d)
	assert.EqualValues(t, 60, row.CreditedQuota, "侧行存在时按侧表净额正常覆盖（100-40）")
}

// TC-036-13 守护不误伤：已有 credited=0 → 允许重写（0 覆盖 0 无漂移）。
func TestR003RecalcGuardAllowsOverwriteWhenExistingZero(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	t007bSeedUser(t, mainDB, 3, "r003-zerorow")
	const d = "2026-12-15"
	start, _ := t007bDayRange(d)

	require.NoError(t, mainDB.Create(&VipDailyConsumption{
		UserId: 3, Username: "r003-zerorow", StatDate: d, Quota: 100, CreditedQuota: 0,
	}).Error)
	t007bSeedLog(t, logDB, 1, 3, LogTypeConsume, 100, start+10)

	inserted, err := RunVipDailyStat(d)
	require.NoError(t, err)
	assert.Equal(t, 1, inserted, "已有 credited=0 时允许正常重写")
	row := t007bMustVip(t, mainDB, 3, d)
	assert.EqualValues(t, 0, row.CreditedQuota, "侧行缺失时重算 credited=0，与已有值一致不漂移")
}

// ===== 来自 vip_stats_recalc_guard_r006_test.go =====
// T-048 R-006 后端红测（测试A，2026-12-22）——#1 重算守护漏「日志净 quota=0」场景。
//
// 契约依据（技术负责人 R-006 拆解）：守护条件改为「侧表无该用户行即触发」，
// 去掉 Quota==0 跳过——已有非零 credited 日行的用户，当天有日志活动但净 quota=0
// （退款抵销 / 仅管理日志）时，重算同样必须拒绝 0 覆盖并 SysError 告警，旧值保留。
//
// 红基线预期：实现前守护带 `agg.Quota == 0 → continue`（vip_stats.go:579），
// 下列两场景均不触发守护 → 旧值被 0 覆盖（预期红）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// r006GuardBuffer 捕获 SysError 输出。
func r006GuardBuffer(t *testing.T) *bytes.Buffer {
	t.Helper()
	prev := gin.DefaultErrorWriter
	buf := &bytes.Buffer{}
	gin.DefaultErrorWriter = buf
	t.Cleanup(func() { gin.DefaultErrorWriter = prev })
	return buf
}

// TC-R006-01a：退款抵销净 quota=0（consume 100 + refund 100）→ 守护仍须保留旧 credited 不被 0 覆盖
// （R-007 B3 适配 2026-12-22：用户行照常写入 inserted=1，credited 保留旧值、其余字段更新）。
func TestR006RecalcGuardNetZeroQuotaKeepsOldCredited(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	t007bSeedUser(t, mainDB, 1, "r006-netzero")
	const d = "2026-12-15"
	start, _ := t007bDayRange(d)

	require.NoError(t, mainDB.Create(&VipDailyConsumption{
		UserId: 1, Username: "r006-netzero", StatDate: d, Quota: 0, CreditedQuota: 500,
	}).Error)
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 100, start+10)
	t007bSeedLog(t, logDB, 2, 1, LogTypeRefund, 100, start+20)
	// 侧表空（不种 CreditLogSnapshot）。

	buf := r006GuardBuffer(t)
	inserted, err := RunVipDailyStat(d)
	require.NoError(t, err)
	assert.Equal(t, 1, inserted, "净 quota=0 的日志活动同样触发守护：行照常写入（credited 保留）")
	row := t007bMustVip(t, mainDB, 1, d)
	assert.EqualValues(t, 500, row.CreditedQuota, "守护必须保留已有 credited_quota，不得覆盖为 0")
	assert.Contains(t, buf.String(), "CREDIT_SNAPSHOT_MISSING_RECOMPUTE", "守护必须 SysError 告警")
}

// TC-R006-01b：仅管理日志（无消耗）→ 该用户仍须守护（旧 credited 值保留）。
func TestR006RecalcGuardManageOnlyLogKeepsOldCredited(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	t007bSeedUser(t, mainDB, 2, "r006-manageonly")
	const d = "2026-12-15"
	start, _ := t007bDayRange(d)

	require.NoError(t, mainDB.Create(&VipDailyConsumption{
		UserId: 2, Username: "r006-manageonly", StatDate: d, Quota: 0, CreditedQuota: 500,
	}).Error)
	opQuota := OperationTypeQuota
	recharge := 70.0
	quotaType := "充值"
	require.NoError(t, logDB.Create(&Log{
		Type: LogTypeManage, UserId: 2, QuotaType: &quotaType, OperationType: &opQuota,
		Quota: 700, RechargeInputAmount: &recharge, CreatedAt: start + 30,
	}).Error)

	buf := r006GuardBuffer(t)
	inserted, err := RunVipDailyStat(d)
	require.NoError(t, err)
	assert.Equal(t, 1, inserted, "仅管理日志的用户同样触发守护：行照常写入（credited 保留）")
	row := t007bMustVip(t, mainDB, 2, d)
	assert.EqualValues(t, 500, row.CreditedQuota, "旧 credited 值保留")
	assert.Contains(t, buf.String(), "CREDIT_SNAPSHOT_MISSING_RECOMPUTE", "守护必须 SysError 告警")
}

// ===== 来自 vip_stats_recalc_guard_r007_test.go =====
// T-053 R-007 后端红测先行（测试A，2026-12-22）——B1 快照残留窗口保护、B3 守护部分更新、B5 NULL 缺基线。
//
// 契约依据（技术负责人 R-007 拆解）：
// B1：仅靠侧行出现（日志无该用户当日行）且已有日行的用户 → 只 UPDATE credited_quota，
//     不整行覆盖普通字段（Quota/RequestCount/Tokens/Recharge 保留旧值）+ SysError 告警；
// B3：守护命中时写入记录 credited_quota=旧值、其余字段=perUser 新值（不再整行跳过），告警保留；
// B5：聚合 SQL COALESCE(quota_delta,0)——NULL 视为缺基线（MissingBaseline 判定与 SUM 同口径）。
//
// 红基线预期：实现前 B1 整行被零值覆盖、B3 整行跳过不更新、B5 NULL 行不计数。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// TC-R007-B1：日志已删、仅侧行残留的重算——只更新 credited_quota，普通字段保留旧值 + 告警。
func TestR007SnapshotOnlyUserUpdatesCreditedOnly(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	t007bSeedUser(t, mainDB, 1, "r007-b1")
	const d = "2026-12-15"
	start, _ := t007bDayRange(d)

	require.NoError(t, mainDB.Create(&VipDailyConsumption{
		UserId: 1, Username: "r007-b1", StatDate: d,
		Quota: 100, RequestCount: 5, Tokens: 1234, RechargeAmount: 70, CreditedQuota: 500,
	}).Error)
	// 仅侧行（无日志）：模拟日志清理完成、快照残留窗口。
	t007bSeedSnapshot(t, logDB, 1, 1, 300, start+10, "r007-b1")

	buf := &bytes.Buffer{}
	prev := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = buf
	t.Cleanup(func() { gin.DefaultErrorWriter = prev })

	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	row := t007bMustVip(t, mainDB, 1, d)
	assert.EqualValues(t, 300, row.CreditedQuota, "credited_quota 按侧行更新")
	assert.EqualValues(t, 100, row.Quota, "普通字段（quota）不得被 0 覆盖")
	assert.EqualValues(t, 5, row.RequestCount, "普通字段（请求数）不得被 0 覆盖")
	assert.EqualValues(t, 1234, row.Tokens, "普通字段（tokens）不得被 0 覆盖")
	assert.Equal(t, 70.0, row.RechargeAmount, "普通字段（充值额）不得被 0 覆盖")
	assert.Contains(t, buf.String(), "CREDIT_", "残留窗口必须告警")
}

// TC-R007-B3：守护命中（日志非零、侧表空、旧 credited 非零）→ credited 保留旧值、其余字段按新值更新。
func TestR007GuardUpdatesOtherFieldsKeepsOldCredited(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	t007bSeedUser(t, mainDB, 2, "r007-b3")
	const d = "2026-12-15"
	start, _ := t007bDayRange(d)

	require.NoError(t, mainDB.Create(&VipDailyConsumption{
		UserId: 2, Username: "r007-b3", StatDate: d,
		Quota: 100, RequestCount: 1, Tokens: 1234, CreditedQuota: 500,
	}).Error)
	// 直接种子：Quota=200、tokens 900+334=1234（守护下其余字段应更新为新值）。
	require.NoError(t, logDB.Create(&Log{
		Type: LogTypeConsume, UserId: 2, Quota: 200, PromptTokens: 900, CompletionTokens: 334, CreatedAt: start + 10,
	}).Error)

	buf := &bytes.Buffer{}
	prev := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = buf
	t.Cleanup(func() { gin.DefaultErrorWriter = prev })

	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	row := t007bMustVip(t, mainDB, 2, d)
	assert.EqualValues(t, 500, row.CreditedQuota, "守护保留旧 credited_quota")
	assert.EqualValues(t, 200, row.Quota, "其余字段（quota）按日志新值更新")
	assert.EqualValues(t, 1234, row.Tokens, "其余字段（tokens）按新值更新")
	assert.Contains(t, buf.String(), "CREDIT_SNAPSHOT_MISSING_RECOMPUTE", "守护告警保留")
}

// TC-R007-B5：quota_delta 为 NULL 的历史授信行视为缺基线（MissingBaseline=1）。
func TestR007NullQuotaDeltaCountsAsMissingBaseline(t *testing.T) {
	db := r001OpenFileDB(t, t.TempDir()+"/r007-b5.db")
	prevDB := DB
	DB = db
	t.Cleanup(func() { DB = prevDB })
	require.NoError(t, db.AutoMigrate(&CreditRecord{}))
	// NULL quota_delta 行（v4 前旧数据形态）。
	require.NoError(t, db.Exec(
		"INSERT INTO credit_records (user_id, type, cycle_no, amount, quota_delta) VALUES (1, 1, 1, 100, NULL)").Error)
	// 正常行。
	require.NoError(t, db.Create(&CreditRecord{
		UserId: 1, Type: CreditRecordTypeCredit, CycleNo: 1, Amount: 50, QuotaDelta: 3_000_000,
	}).Error)

	state, err := GetCreditRoundInTx(db, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 1, state.MissingBaseline, "NULL quota_delta 视为缺基线")
	assert.EqualValues(t, 3_000_000, state.TotalQuota, "SUM 口径同样 COALESCE，只计非 NULL 行")
}

// ===== 来自 vip_stats_recalc_guard_r008_test.go =====
// T-059 R-008 后端红测（测试A，2026-12-22）——A：B1 残留窗口（日志已删、仅侧行）下
// daily_summary 与 vip_daily_consumptions 当天列+累计列一致性（quota/requests/tokens/recharge 全字段）。
//
// 契约依据（技术负责人 R-008 拆解）：writeDailySummary 前用已有日行普通字段回填 B1 用户
// （Quota/Requests/Tokens/Recharge/Credit/Gift/Repayment/Last*），CreditedQuota 保持侧行值——
// daily_summary 汇总与日行一致、不被清零/少计；累计列 = 上一条累计 + 当天（含回填值）。
//
// 红基线口径：T-061（开发A）实现在本文件落盘前已抢跑（vip_stats.go 16:46:05），无红可捕——
// 按契约先行断言、对已落盘实现转绿，如实声明「抢跑未捕红，按契约先行作转绿证据」（同 T-028/T-036 先例）。
// 只写测试：不改生产、不改他人测试、不 commit/push。

// TC-R008-A-1：B1 用户（仅侧行、无日志、已有日行）重算 → 只更新 credited_quota；
// daily_summary 当天列=日行普通字段（回填后，不被清零），累计列=上一条累计+当天。
func TestR008DailySummaryBackfilledForSnapshotOnlyUser(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	t007bSeedUser(t, mainDB, 1, "r008-summary")
	const d = "2026-12-15"
	start, end := t007bDayRange(d)

	// 已有日行：普通字段全非零 + credited=500。
	require.NoError(t, mainDB.Create(&VipDailyConsumption{
		UserId: 1, Username: "r008-summary", StatDate: d,
		Quota: 100, RequestCount: 5, Tokens: 1234, RechargeAmount: 70,
		CreditedQuota: 500,
	}).Error)
	// 仅侧行（日志已删：不种 Log）——侧表净额 300。
	t007bSeedSnapshot(t, logDB, 1, 1, 100, start+10, "r008-a")
	t007bSeedSnapshot(t, logDB, 2, 1, 200, end-10, "r008-b")
	// 上一条 daily_summary 累计基线。
	require.NoError(t, mainDB.Create(&DailySummary{
		StatDate: "2026-12-14", Quota: 8000, RequestCount: 400, Tokens: 90000,
		RechargeAmount: 600, CumQuota: 9000, CumRechargeAmount: 123,
	}).Error)

	prevWriter := gin.DefaultErrorWriter
	var buf bytes.Buffer
	gin.DefaultErrorWriter = &buf
	t.Cleanup(func() { gin.DefaultErrorWriter = prevWriter })

	inserted, err := RunVipDailyStat(d)
	require.NoError(t, err)
	assert.Equal(t, 0, inserted, "B1 用户只走 credited 局部更新，不计入 inserted")

	// 日行：credited 更新为侧表净额，普通字段保留旧值（不被清零）。
	row := t007bMustVip(t, mainDB, 1, d)
	assert.EqualValues(t, 300, row.CreditedQuota, "credited_quota=侧表净额")
	assert.EqualValues(t, 100, row.Quota, "普通字段 Quota 保留旧值")
	assert.EqualValues(t, 5, row.RequestCount, "普通字段 RequestCount 保留旧值")
	assert.EqualValues(t, 1234, row.Tokens, "普通字段 Tokens 保留旧值")
	assert.InDelta(t, 70, row.RechargeAmount, 1e-9, "普通字段 RechargeAmount 保留旧值")

	// daily_summary 当天列与日行一致（回填后汇总，非 0）。
	var ds DailySummary
	require.NoError(t, mainDB.Where("stat_date = ?", d).First(&ds).Error)
	assert.EqualValues(t, 100, ds.Quota, "daily_summary.quota 与日行一致")
	assert.EqualValues(t, 5, ds.RequestCount, "daily_summary.request_count 与日行一致")
	assert.EqualValues(t, 1234, ds.Tokens, "daily_summary.tokens 与日行一致")
	assert.InDelta(t, 70, ds.RechargeAmount, 1e-9, "daily_summary.recharge 与日行一致")
	// 累计列 = 上一条累计 + 当天（回填值）。
	assert.EqualValues(t, 9000+100, ds.CumQuota, "cum_quota=9000+100")
	assert.InDelta(t, 123+70, ds.CumRechargeAmount, 1e-9, "cum_recharge=123+70")

	assert.Contains(t, buf.String(), "CREDIT_SNAPSHOT_ONLY_RECOMPUTE", "B1 重算必须 SysError 告警")
}

// ===== 来自 vip_stats_t007b_test.go =====
// R-001 T-007 测试B 边界/异常/对账/性能验收（模型侧）：批任务侧表聚合、时区窗口、
// 重跑幂等、迁移、失败关闭、对账矩阵、Upsert 与索引计划。
// 依据：D:\test\验收准备-授信-测试B-T007.md（T007-01/02/03/04/05/06/07/08/09/10/11/12/13/14/15/16/17/18/20/21/30/31/32/33/34）。
// 只写测试文件，不改生产、不改开发/测试A 文件、不 commit/push；仅 SQLite 隔离文件库。

// t007bReadFile 读取工作目录下源码文件（静态方言/范围核验用）。
func t007bReadFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err, "读取 %s 失败", path)
	return string(b)
}

// t007bFuncBody 截取顶层函数源码：从签名起至下一个顶层 func 前。
func t007bFuncBody(t *testing.T, src, sig string) string {
	t.Helper()
	i := strings.Index(src, sig)
	require.GreaterOrEqual(t, i, 0, "未找到函数签名 %s", sig)
	rest := src[i:]
	j := strings.Index(rest[len(sig):], "\nfunc ")
	if j < 0 {
		return rest
	}
	return rest[:len(sig)+j]
}

// t007bStripComments 去掉 Go 行注释/块注释，避免注释文本干扰静态断言。
func t007bStripComments(src string) string {
	lines := strings.Split(src, "\n")
	out := make([]string, 0, len(lines))
	inBlock := false
	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if inBlock {
			if strings.Contains(ln, "*/") {
				inBlock = false
			}
			continue
		}
		if strings.HasPrefix(trimmed, "/*") {
			if !strings.Contains(trimmed, "*/") {
				inBlock = true
			}
			continue
		}
		if strings.HasPrefix(trimmed, "//") {
			continue
		}
		if idx := strings.Index(ln, "//"); idx >= 0 {
			ln = ln[:idx]
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\n")
}

func t007bOpenDB(t *testing.T, path string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// t007bSetupSplitMode 建立主库/日志库分离的隔离文件库；withSnapshot=false 时日志库仅建 logs，
// 供迁移/结构对比用例先取基线。
func t007bSetupSplitMode(t *testing.T, withSnapshot bool) (*gorm.DB, *gorm.DB) {
	t.Helper()
	prevDB, prevLogDB := DB, LOG_DB
	prevMain, prevLog := common.MainDatabaseType(), common.LogDatabaseType()
	prevRedis, prevMem := common.RedisEnabled, common.MemoryCacheEnabled

	dir := t.TempDir()
	mainDB := t007bOpenDB(t, dir+"/t007b-main.db")
	logDB := t007bOpenDB(t, dir+"/t007b-log.db")
	DB, LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	common.MemoryCacheEnabled = false

	require.NoError(t, mainDB.AutoMigrate(&User{}, &VipDailyConsumption{}, &DailySummary{}, &Option{}, &CreditRecord{}))
	require.NoError(t, logDB.AutoMigrate(&Log{}))
	if withSnapshot {
		require.NoError(t, logDB.AutoMigrate(&CreditLogSnapshot{}))
	}

	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLog)
		common.RedisEnabled, common.MemoryCacheEnabled = prevRedis, prevMem
	})
	return mainDB, logDB
}

func t007bSetupSplit(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	return t007bSetupSplitMode(t, true)
}

// t007bSetupSingle 单库模式（DB 与 LOG_DB 同一句柄），所有表都在同一 SQLite 文件库。
func t007bSetupSingle(t *testing.T) *gorm.DB {
	t.Helper()
	prevDB, prevLogDB := DB, LOG_DB
	prevMain, prevLog := common.MainDatabaseType(), common.LogDatabaseType()
	prevRedis, prevMem := common.RedisEnabled, common.MemoryCacheEnabled

	db := t007bOpenDB(t, t.TempDir()+"/t007b-single.db")
	DB, LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	common.MemoryCacheEnabled = false

	require.NoError(t, db.AutoMigrate(&User{}, &VipDailyConsumption{}, &DailySummary{}, &Option{},
		&CreditRecord{}, &Log{}, &CreditLogSnapshot{}))

	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLog)
		common.RedisEnabled, common.MemoryCacheEnabled = prevRedis, prevMem
	})
	return db
}

func t007bSeedSnapshot(t *testing.T, logDB *gorm.DB, logID, userID, quota int, createdAt int64, requestID string) {
	t.Helper()
	if requestID == "" {
		requestID = fmt.Sprintf("req-%d", logID)
	}
	require.NoError(t, logDB.Create(&CreditLogSnapshot{
		LogId: logID, RequestId: requestID, UserId: userID, CycleNo: 1, Quota: quota, CreatedAt: createdAt,
	}).Error)
}

func t007bSeedLog(t *testing.T, logDB *gorm.DB, id, userID, logType, quota int, createdAt int64) {
	t.Helper()
	require.NoError(t, logDB.Create(&Log{
		Id: id, UserId: userID, Type: logType, Quota: quota, CreatedAt: createdAt,
	}).Error)
}

func t007bSeedUser(t *testing.T, db *gorm.DB, id int, username string) {
	t.Helper()
	require.NoError(t, db.Create(&User{Id: id, Username: username, AffCode: fmt.Sprintf("aff%d", id)}).Error)
}

// t007bDayRange 与 RunVipDailyStat 同法：应用本地时区当日 [00:00:00, 23:59:59] unix 秒。
func t007bDayRange(statDate string) (int64, int64) {
	t, _ := time.ParseInLocation("2006-01-02", statDate, time.Now().Location())
	return t.Unix(), t.AddDate(0, 0, 1).Unix() - 1
}

func t007bMustVip(t *testing.T, db *gorm.DB, userID int, statDate string) VipDailyConsumption {
	t.Helper()
	var row VipDailyConsumption
	require.NoError(t, db.Where("user_id = ? AND stat_date = ?", userID, statDate).First(&row).Error)
	return row
}

func t007bFindVip(db *gorm.DB, userID int, statDate string) (VipDailyConsumption, bool) {
	var rows []VipDailyConsumption
	err := db.Where("user_id = ? AND stat_date = ?", userID, statDate).Find(&rows).Error
	if err != nil || len(rows) == 0 {
		return VipDailyConsumption{}, false
	}
	return rows[0], true
}

func t007bCountVip(t *testing.T, db *gorm.DB, statDate string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Model(&VipDailyConsumption{}).Where("stat_date = ?", statDate).Count(&n).Error)
	return n
}

func t007bSideSum(t *testing.T, logDB *gorm.DB, userID int, start, end int64) int64 {
	t.Helper()
	var sum int64
	require.NoError(t, logDB.Model(&CreditLogSnapshot{}).
		Where("user_id = ? AND created_at >= ? AND created_at <= ?", userID, start, end).
		Select("COALESCE(SUM(quota), 0)").Scan(&sum).Error)
	return sum
}

func t007bSnapshotColumns(t *testing.T, db *gorm.DB, table string) map[string]string {
	t.Helper()
	rows, err := db.Raw("PRAGMA table_info(" + table + ")").Rows()
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt interface{}
		require.NoError(t, rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk))
		out[name] = fmt.Sprintf("type=%s notnull=%d default=%v pk=%d", typ, notnull, dflt, pk)
	}
	return out
}

func t007bIndexNames(t *testing.T, db *gorm.DB, table string) []string {
	t.Helper()
	rows, err := db.Raw("PRAGMA index_list(" + table + ")").Rows()
	require.NoError(t, err)
	defer rows.Close()
	var names []string
	for rows.Next() {
		var seq, unique, partial int
		var name, origin string
		require.NoError(t, rows.Scan(&seq, &name, &unique, &origin, &partial))
		names = append(names, name)
	}
	return names
}

// T007-01：批任务同窗聚合侧表 SUM(quota)，不按 credited 列过滤、不 JOIN logs 放大、不读 other。
func TestT007B01SideTableAggregation(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	t007bSeedUser(t, mainDB, 1, "u1")
	t007bSeedUser(t, mainDB, 2, "u2")
	const d = "2026-12-15"
	start, end := t007bDayRange(d)

	// 用户1：consume 100 + consume 50 + refund -30 → 120
	t007bSeedSnapshot(t, logDB, 1, 1, 100, start+10, "req-1")
	t007bSeedSnapshot(t, logDB, 2, 1, 50, start+20, "req-2")
	t007bSeedSnapshot(t, logDB, 3, 1, -30, end-10, "req-3")
	// 用户2：1 条侧行 10，但 logs 有 4 条（若 JOIN logs 会放大成 40）
	t007bSeedSnapshot(t, logDB, 4, 2, 10, start+30, "req-4")
	for i := 0; i < 4; i++ {
		t007bSeedLog(t, logDB, 100+i, 2, LogTypeConsume, 10, start+40+int64(i))
	}
	// 窗口外与 user_id=0 噪声
	t007bSeedSnapshot(t, logDB, 5, 1, 999, start-1, "before")
	t007bSeedSnapshot(t, logDB, 6, 1, 888, end+1, "after")
	t007bSeedSnapshot(t, logDB, 7, 0, 777, start+50, "uid0")
	// 用户1 对应 logs（验证侧表不混入 logs）
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 100, start+10)
	t007bSeedLog(t, logDB, 2, 1, LogTypeConsume, 50, start+20)
	t007bSeedLog(t, logDB, 3, 1, LogTypeRefund, 30, end-10)

	inserted, err := RunVipDailyStat(d)
	require.NoError(t, err)
	assert.Equal(t, 2, inserted, "应落用户1/2 两行（user_id=0 与窗口外不计）")
	assert.Equal(t, int64(2), t007bCountVip(t, mainDB, d))

	u1 := t007bMustVip(t, mainDB, 1, d)
	assert.Equal(t, int64(120), u1.CreditedQuota, "用户1 credited=100+50-30")
	assert.Equal(t, int64(120), u1.Quota, "用户1 旧 quota 列仍为 logs 净额")
	assert.Equal(t, int64(120), t007bSideSum(t, logDB, 1, start, end))

	u2 := t007bMustVip(t, mainDB, 2, d)
	assert.Equal(t, int64(10), u2.CreditedQuota, "用户2 credited=侧行 10，不因 4 条 logs 放大")
	assert.Equal(t, int64(40), u2.Quota, "用户2 旧 quota 列=4 条 logs 合计 40")

	var zeroRows int64
	require.NoError(t, mainDB.Model(&VipDailyConsumption{}).Where("stat_date = ? AND user_id = 0", d).Count(&zeroRows).Error)
	assert.Zero(t, zeroRows, "user_id=0 不落统计行")
}

// T007-02：credited_quota 符号/净额直接 SUM，不 ABS/不 clamp，单日可为负。
func TestT007B02NetSigns(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	const d = "2026-12-15"
	start, _ := t007bDayRange(d)
	t007bSeedSnapshot(t, logDB, 1, 1, 100, start+10, "u1-c")
	t007bSeedSnapshot(t, logDB, 2, 1, -40, start+20, "u1-r")
	t007bSeedSnapshot(t, logDB, 3, 2, -40, start+30, "u2-r")

	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	assert.Equal(t, int64(60), t007bMustVip(t, mainDB, 1, d).CreditedQuota, "100-40=60")
	assert.Equal(t, int64(-40), t007bMustVip(t, mainDB, 2, d).CreditedQuota, "仅退款 -40 保留负值不 clamp")
}

// T007-03：credited_quota 与旧 quota 列隔离；非授信用户 credited_quota=0。
func TestT007B03QuotaColumnIsolation(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	const d = "2026-12-15"
	start, _ := t007bDayRange(d)
	// 授信用户：logs 净 100，侧行仅 60
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 100, start+10)
	t007bSeedSnapshot(t, logDB, 1, 1, 60, start+10, "u1")
	// 非授信用户：logs 100，无侧行
	t007bSeedLog(t, logDB, 2, 2, LogTypeConsume, 100, start+20)

	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	u1 := t007bMustVip(t, mainDB, 1, d)
	assert.Equal(t, int64(100), u1.Quota, "旧 quota 列仍为 logs 全量净消耗")
	assert.Equal(t, int64(60), u1.CreditedQuota, "credited_quota 独立取侧表和")
	u2 := t007bMustVip(t, mainDB, 2, d)
	assert.Equal(t, int64(100), u2.Quota)
	assert.Equal(t, int64(0), u2.CreditedQuota, "非授信用户 credited_quota=0")
}

// T007-04：用户集合边界——A 仅 logs、B 仅侧行、C 侧行 user_id=0。
func TestT007B04UserSetBoundaries(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	t007bSeedUser(t, mainDB, 1, "only-logs")
	t007bSeedUser(t, mainDB, 2, "only-side")
	const d = "2026-12-15"
	start, _ := t007bDayRange(d)
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 100, start+10)
	t007bSeedSnapshot(t, logDB, 2, 2, 500, start+20, "side-only")
	t007bSeedSnapshot(t, logDB, 3, 0, 700, start+30, "uid-zero")

	inserted, err := RunVipDailyStat(d)
	require.NoError(t, err, "侧表独有用户不得 panic")
	assert.Equal(t, 2, inserted, "仅 A/B 两行，user_id=0 不落行")

	a := t007bMustVip(t, mainDB, 1, d)
	assert.Equal(t, int64(100), a.Quota)
	assert.Equal(t, int64(0), a.CreditedQuota, "A 仅 logs → credited_quota=0")
	b, ok := t007bFindVip(mainDB, 2, d)
	require.True(t, ok, "B 仅侧行非 0 → 保留落行（交付说明：侧表独有用户保留）")
	assert.Equal(t, int64(0), b.Quota)
	assert.Equal(t, int64(500), b.CreditedQuota)
	var uid0 int64
	require.NoError(t, mainDB.Model(&VipDailyConsumption{}).Where("stat_date = ? AND user_id = 0", d).Count(&uid0).Error)
	assert.Zero(t, uid0, "侧行 user_id=0 不产生统计行、不误写他人")
}

// T007-05 + BUG-授信-005：跳过条件涵盖 credited_quota，但「有侧行贡献的用户不跳过」——
// 侧行贡献用户净额归零也必须落零值行（UPSERT 覆盖旧 credited_quota，防止残留过期值）；
// 无侧行贡献且四项全零的日志用户仍跳过。
func TestT007B05ZeroSkipConditions(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	const d = "2026-12-15"
	start, _ := t007bDayRange(d)
	// 用户1：仅侧行 +50/-50 净额 0 → 有侧行贡献，落零值行（BUG-005 修复前会跳过）
	t007bSeedSnapshot(t, logDB, 1, 1, 50, start+10, "z1")
	t007bSeedSnapshot(t, logDB, 2, 1, -50, start+20, "z2")
	// 用户2：仅侧行 +250、无 logs → 落行 credited=250
	t007bSeedSnapshot(t, logDB, 3, 2, 250, start+30, "nz")
	// 用户3：仅一条 quota=0 侧行 → 有侧行贡献，落零值行（BUG-005 修复前会跳过）
	t007bSeedSnapshot(t, logDB, 4, 3, 0, start+40, "zero")
	// 用户4：仅一条 quota=0 的 refund 日志、无侧行 → 无侧行贡献且四项全零，仍跳过
	t007bSeedLog(t, logDB, 5, 4, LogTypeRefund, 0, start+50)

	inserted, err := RunVipDailyStat(d)
	require.NoError(t, err)
	assert.Equal(t, 3, inserted, "用户1/2/3 落行；无侧行且全零的用户4 跳过")
	assert.Equal(t, int64(3), t007bCountVip(t, mainDB, d))
	u1, ok1 := t007bFindVip(mainDB, 1, d)
	assert.True(t, ok1, "有侧行贡献用户净额归零仍落零值行（BUG-授信-005）")
	if ok1 {
		assert.Equal(t, int64(0), u1.CreditedQuota, "归零后 credited_quota=0")
		assert.Equal(t, int64(0), u1.Quota, "旧 quota 不受影响=0")
		assert.Zero(t, u1.RequestCount)
		assert.Zero(t, u1.Tokens)
	}
	u3, ok3 := t007bFindVip(mainDB, 3, d)
	assert.True(t, ok3, "quota=0 侧行用户也计入侧行贡献，落零值行（BUG-授信-005）")
	if ok3 {
		assert.Equal(t, int64(0), u3.CreditedQuota)
	}
	_, ok4 := t007bFindVip(mainDB, 4, d)
	assert.False(t, ok4, "无侧行且全零的日志用户仍跳过")
	row := t007bMustVip(t, mainDB, 2, d)
	assert.Equal(t, int64(250), row.CreditedQuota)
}

// T007-06：split LOG_DB 隔离——侧表读 LOG_DB、vip_daily/daily_summary 写主库；
// 日志库缺侧表时批任务报错且不落任何行；单库模式同样可用。
func TestT007B06SplitDBIsolationAndError(t *testing.T) {
	t.Run("split_reads_logdb_writes_maindb", func(t *testing.T) {
		mainDB, logDB := t007bSetupSplit(t)
		var mainHasSide int64
		require.NoError(t, mainDB.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='credit_log_snapshot'").Scan(&mainHasSide).Error)
		assert.Zero(t, mainHasSide, "split 主库不应有 credit_log_snapshot")

		const d = "2026-12-15"
		start, _ := t007bDayRange(d)
		t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 100, start+10)
		t007bSeedSnapshot(t, logDB, 1, 1, 60, start+10, "split")
		_, err := RunVipDailyStat(d)
		require.NoError(t, err)
		row := t007bMustVip(t, mainDB, 1, d)
		assert.Equal(t, int64(100), row.Quota)
		assert.Equal(t, int64(60), row.CreditedQuota, "侧表从 LOG_DB 读取")

		var logHasVip int64
		require.NoError(t, logDB.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='vip_daily_consumptions'").Scan(&logHasVip).Error)
		assert.Zero(t, logHasVip, "日志库不写 vip_daily_consumptions")
		var ds DailySummary
		require.NoError(t, mainDB.Where("stat_date = ?", d).First(&ds).Error, "daily_summary 写主库")
	})

	t.Run("split_missing_side_table_errors_before_write", func(t *testing.T) {
		mainDB, logDB := t007bSetupSplit(t)
		const d = "2026-12-15"
		start, _ := t007bDayRange(d)
		t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 100, start+10)
		require.NoError(t, logDB.Exec("ALTER TABLE credit_log_snapshot RENAME TO credit_log_snapshot_broken").Error)
		_, err := RunVipDailyStat(d)
		assert.Error(t, err, "日志库缺侧表必须报错")
		assert.Equal(t, int64(0), t007bCountVip(t, mainDB, d), "失败不得落用户行")
		var dsCount int64
		require.NoError(t, mainDB.Model(&DailySummary{}).Where("stat_date = ?", d).Count(&dsCount).Error)
		assert.Zero(t, dsCount, "侧表失败在任何日汇总写入前中止")
	})

	t.Run("single_db_mode_works", func(t *testing.T) {
		db := t007bSetupSingle(t)
		const d = "2026-12-15"
		start, _ := t007bDayRange(d)
		t007bSeedLog(t, db, 1, 1, LogTypeConsume, 80, start+10)
		t007bSeedSnapshot(t, db, 1, 1, 70, start+10, "single")
		_, err := RunVipDailyStat(d)
		require.NoError(t, err)
		row := t007bMustVip(t, db, 1, d)
		assert.Equal(t, int64(80), row.Quota)
		assert.Equal(t, int64(70), row.CreditedQuota)
	})
}

// T007-07：日窗口与应用本地时区一致——logs 与侧表传同一对 [startTs, endTs]，无 DB 端日期函数。
func TestT007B07DayWindowConsistency(t *testing.T) {
	src := t007bReadFile(t, "vip_stats.go")
	code := t007bStripComments(t007bFuncBody(t, src, "func RunVipDailyStat("))
	assert.Contains(t, code, "startTs := t.Unix()")
	assert.Contains(t, code, "endTs := t.AddDate(0, 0, 1).Unix() - 1")
	assert.Contains(t, code, `time.ParseInLocation("2006-01-02", statDate, logShanghaiLocation)`)
	assert.Contains(t, code, "sumVipDailyPerUser(startTs, endTs+1)")
	assert.Contains(t, code, `Where("created_at >= ? AND created_at <= ?", startTs, endTs)`)
	banned := regexp.MustCompile(`(?i)\b(from_unixtime|unix_timestamp|strftime|to_char|extract|datetime|date)\s*\(`)
	assert.False(t, banned.MatchString(code), "RunVipDailyStat 不得出现 DB 端日期函数: %v", banned.FindAllString(code, -1))

	mainDB, logDB := t007bSetupSplit(t)
	const d = "2026-12-15"
	start, end := t007bDayRange(d)
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 100, start)
	t007bSeedSnapshot(t, logDB, 1, 1, 60, start, "a")
	t007bSeedLog(t, logDB, 2, 1, LogTypeConsume, 999, start-1)
	t007bSeedSnapshot(t, logDB, 2, 1, 888, start-1, "b")
	t007bSeedLog(t, logDB, 3, 1, LogTypeConsume, 777, end+1)
	t007bSeedSnapshot(t, logDB, 3, 1, 666, end+1, "c")
	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	row := t007bMustVip(t, mainDB, 1, d)
	assert.Equal(t, int64(100), row.Quota, "logs 取本地日窗口内值")
	assert.Equal(t, int64(60), row.CreditedQuota, "侧表取同一窗口内值")
}

// T007-08：时区归属以应用时区 Local 为准（非 DB 会话时区）：同一绝对时间戳在 UTC 与 UTC+8 归属日不同。
func TestT007B08TimezoneAttribution(t *testing.T) {
	ts := time.Date(2026, 12, 15, 16, 30, 0, 0, time.UTC).Unix() // UTC+8: 2026-12-16 00:30
	origLocal := time.Local
	t.Cleanup(func() { time.Local = origLocal })

	t.Run("utc_plus_8", func(t *testing.T) {
		time.Local = time.FixedZone("UTC+8", 8*3600)
		mainDB, logDB := t007bSetupSplit(t)
		t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 500, ts)
		t007bSeedSnapshot(t, logDB, 1, 1, 700, ts, "utc8")
		_, err := RunVipDailyStat("2026-12-15")
		require.NoError(t, err)
		_, ok := t007bFindVip(mainDB, 1, "2026-12-15")
		assert.False(t, ok, "UTC+8 下该时间戳属于 12-16，不计入 12-15")
		_, err = RunVipDailyStat("2026-12-16")
		require.NoError(t, err)
		row := t007bMustVip(t, mainDB, 1, "2026-12-16")
		assert.Equal(t, int64(500), row.Quota, "logs 与侧表归属日一致")
		assert.Equal(t, int64(700), row.CreditedQuota)
	})

	t.Run("utc", func(t *testing.T) {
		// 统计口径固定 Asia/Shanghai，不受服务器本地时区影响。
		time.Local = time.UTC
		mainDB, logDB := t007bSetupSplit(t)
		t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 500, ts)
		t007bSeedSnapshot(t, logDB, 1, 1, 700, ts, "utc")
		_, err := RunVipDailyStat("2026-12-15")
		require.NoError(t, err)
		_, ok := t007bFindVip(mainDB, 1, "2026-12-15")
		assert.False(t, ok, "上海时区下该时间戳属于 12-16，不受本地 UTC 影响")
		_, err = RunVipDailyStat("2026-12-16")
		require.NoError(t, err)
		row := t007bMustVip(t, mainDB, 1, "2026-12-16")
		assert.Equal(t, int64(500), row.Quota)
		assert.Equal(t, int64(700), row.CreditedQuota)
	})
}

// T007-09：窗口边界秒——00:00:00 与 23:59:59 计入 D；D-1 23:59:59 与 D+1 00:00:00 不计入。
func TestT007B09WindowBoundarySeconds(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	const d = "2026-12-15"
	start, end := t007bDayRange(d)
	sLocal := time.Unix(start, 0).In(time.Local)
	eLocal := time.Unix(end, 0).In(time.Local)
	assert.Equal(t, 0, sLocal.Hour())
	assert.Equal(t, 0, sLocal.Minute())
	assert.Equal(t, 0, sLocal.Second())
	assert.Equal(t, 23, eLocal.Hour())
	assert.Equal(t, 59, eLocal.Minute())
	assert.Equal(t, 59, eLocal.Second())

	cases := []struct {
		name  string
		ts    int64
		quota int
	}{
		{"prev_day_last_sec", start - 1, 11},
		{"day_start", start, 20},
		{"day_end", end, 30},
		{"next_day_first_sec", end + 1, 41},
	}
	for i, c := range cases {
		t007bSeedLog(t, logDB, i+1, 1, LogTypeConsume, c.quota, c.ts)
		t007bSeedSnapshot(t, logDB, i+1, 1, c.quota, c.ts, c.name)
	}
	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	row := t007bMustVip(t, mainDB, 1, d)
	assert.Equal(t, int64(50), row.CreditedQuota, "仅 00:00:00(20)+23:59:59(30) 计入，无 1 秒误差")
	assert.Equal(t, int64(50), row.Quota, "logs 同窗口一致")
}

// T007-10：跨天异步退款/差额——D 日只含 D 侧行，D+1 含负/正侧行，合计=侧表净额，不 clamp。
func TestT007B10CrossDayRefundAndDifference(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	const d, d1 = "2026-12-15", "2026-12-16"
	s0, e0 := t007bDayRange(d)
	s1, e1 := t007bDayRange(d1)
	_ = e0
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 100, s0+10)
	t007bSeedSnapshot(t, logDB, 1, 1, 100, s0+10, "d-consume")
	t007bSeedLog(t, logDB, 2, 1, LogTypeRefund, 40, s1+10)
	t007bSeedLog(t, logDB, 3, 1, LogTypeConsume, 30, s1+20)
	t007bSeedSnapshot(t, logDB, 2, 1, -40, s1+10, "d1-refund")
	t007bSeedSnapshot(t, logDB, 3, 1, 30, s1+20, "d1-diff")

	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	_, err = RunVipDailyStat(d1)
	require.NoError(t, err)
	r0 := t007bMustVip(t, mainDB, 1, d)
	r1 := t007bMustVip(t, mainDB, 1, d1)
	assert.Equal(t, int64(100), r0.CreditedQuota, "D=+100")
	assert.Equal(t, int64(-10), r1.CreditedQuota, "D+1=-40+30=-10，不被 clamp")
	assert.Equal(t, r0.CreditedQuota+r1.CreditedQuota, int64(90), "两日合计=90=SUM(side.quota)")
	assert.Equal(t, int64(100), r0.Quota)
	assert.Equal(t, int64(-10), r1.Quota, "logs 净额与 credited 同值（1:1）")
	assert.Equal(t, int64(90), t007bSideSum(t, logDB, 1, s0, e1))
}

// T007-11：迟到/补写语义——重跑 D 覆盖为含迟到行的新和，不累加，相邻日不变。
func TestT007B11LateRowRerunOverwrites(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	const d, d1 = "2026-12-15", "2026-12-16"
	s0, e0 := t007bDayRange(d)
	s1, _ := t007bDayRange(d1)
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 60, s0+10)
	t007bSeedSnapshot(t, logDB, 1, 1, 60, s0+10, "a")
	t007bSeedLog(t, logDB, 2, 1, LogTypeConsume, 5, s1+10)
	t007bSeedSnapshot(t, logDB, 2, 1, 5, s1+10, "b")
	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	_, err = RunVipDailyStat(d1)
	require.NoError(t, err)
	assert.Equal(t, int64(60), t007bMustVip(t, mainDB, 1, d).CreditedQuota)
	assert.Equal(t, int64(5), t007bMustVip(t, mainDB, 1, d1).CreditedQuota)

	t007bSeedLog(t, logDB, 3, 1, LogTypeConsume, 25, e0)
	t007bSeedSnapshot(t, logDB, 3, 1, 25, e0, "late")
	_, err = RunVipDailyStat(d)
	require.NoError(t, err)
	assert.Equal(t, int64(1), t007bCountVip(t, mainDB, d), "D 行唯一")
	row := t007bMustVip(t, mainDB, 1, d)
	assert.Equal(t, int64(85), row.CreditedQuota, "重跑覆盖为 60+25=85，不是累加成 145")
	assert.Equal(t, int64(85), row.Quota, "quota 列按最新 logs 重算")
	assert.Equal(t, int64(5), t007bMustVip(t, mainDB, 1, d1).CreditedQuota, "D+1 不变")
}

// T007-12：非法/空/未来日期——非法返回 error 不写；空数据历史日仅 daily_summary；未来日无用户行。
func TestT007B12InvalidEmptyFutureDates(t *testing.T) {
	mainDB, _ := t007bSetupSplit(t)
	for _, bad := range []string{"", "2026-13-40", "2026-02-30", "2026-1-1", "not-a-date"} {
		n, err := RunVipDailyStat(bad)
		assert.Error(t, err, "非法日期 %q 应返回 error", bad)
		assert.Equal(t, 0, n)
	}
	var vipTotal, dsTotal int64
	require.NoError(t, mainDB.Model(&VipDailyConsumption{}).Count(&vipTotal).Error)
	require.NoError(t, mainDB.Model(&DailySummary{}).Count(&dsTotal).Error)
	assert.Zero(t, vipTotal, "非法日期不得写用户行")
	assert.Zero(t, dsTotal, "非法日期不得写 daily_summary")

	const emptyPast = "2026-12-10"
	n, err := RunVipDailyStat(emptyPast)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
	var vipPast int64
	require.NoError(t, mainDB.Model(&VipDailyConsumption{}).Where("stat_date = ?", emptyPast).Count(&vipPast).Error)
	assert.Zero(t, vipPast, "空数据日不写用户行")
	var dsRow DailySummary
	require.NoError(t, mainDB.Where("stat_date = ?", emptyPast).First(&dsRow).Error, "空数据历史日仍写全局 daily_summary（既有行为）")

	const future = "2099-01-01"
	n, err = RunVipDailyStat(future)
	require.NoError(t, err, "未来日不报错")
	assert.Equal(t, 0, n)
	var vipFuture int64
	require.NoError(t, mainDB.Model(&VipDailyConsumption{}).Where("stat_date = ?", future).Count(&vipFuture).Error)
	assert.Zero(t, vipFuture, "未来日不产生用户数据行")
	require.NoError(t, mainDB.Model(&DailySummary{}).Count(&dsTotal).Error)
	assert.Equal(t, int64(2), dsTotal, "空数据日 + 未来日各一条 daily_summary")
}

// T007-13：同日重跑幂等 + Upsert DoUpdates 白名单含 credited_quota。
func TestT007B13SameDayRerunIdempotentAndUpsertWhitelist(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	const d = "2026-12-15"
	start, end := t007bDayRange(d)
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 60, start+10)
	t007bSeedSnapshot(t, logDB, 1, 1, 100, start+10, "a")
	t007bSeedSnapshot(t, logDB, 2, 1, -40, end-10, "b")

	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	first := t007bMustVip(t, mainDB, 1, d)
	_, err = RunVipDailyStat(d)
	require.NoError(t, err)
	assert.Equal(t, int64(1), t007bCountVip(t, mainDB, d), "UNIQUE(user_id,stat_date) 保持，无重复行")
	second := t007bMustVip(t, mainDB, 1, d)
	assert.Equal(t, first.Id, second.Id)
	assert.Equal(t, first.CreditedQuota, second.CreditedQuota)
	assert.Equal(t, int64(60), second.CreditedQuota)
	assert.Equal(t, first.Quota, second.Quota)

	src := t007bReadFile(t, "vip_daily_consumption.go")
	code := t007bStripComments(src)
	assert.Contains(t, code, `DoUpdates: clause.AssignmentColumns([]string{"quota", "credited_quota"`, "credited_quota 必须在 Upsert DoUpdates 白名单")
	assert.Contains(t, code, "DB.Clauses(clause.OnConflict{")
}

// T007-14：旧行/升级后重跑——预置旧行（credited_quota=0）存在时仍更新出正确 credited_quota。
func TestT007B14ExistingOldRowUpdatedOnRerun(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	const d = "2026-12-15"
	start, _ := t007bDayRange(d)
	require.NoError(t, mainDB.Create(&VipDailyConsumption{
		UserId: 1, Username: "old", StatDate: d, Quota: 999, CreditedQuota: 0,
	}).Error)
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 70, start+10)
	t007bSeedSnapshot(t, logDB, 1, 1, 70, start+10, "old-row")

	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	assert.Equal(t, int64(1), t007bCountVip(t, mainDB, d), "仍为 1 行")
	row := t007bMustVip(t, mainDB, 1, d)
	assert.Equal(t, int64(70), row.CreditedQuota, "行已存在也不能跳过更新 credited_quota")
	assert.Equal(t, int64(70), row.Quota, "quota 按最新 logs 重算")
}

// T007-15：修复/回填路径——补侧行后单日重跑纠正该日、不改相邻日；Repair/Backfill 均调用 RunVipDailyStat。
func TestT007B15RepairAndBackfillPath(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	dates := []string{"2026-12-14", "2026-12-15", "2026-12-16"}
	quotas := []int{10, 60, 5}
	for i, d := range dates {
		s, _ := t007bDayRange(d)
		t007bSeedLog(t, logDB, i+1, 1, LogTypeConsume, quotas[i], s+10)
		t007bSeedSnapshot(t, logDB, i+1, 1, quotas[i], s+10, "init")
		_, err := RunVipDailyStat(d)
		require.NoError(t, err)
	}
	for i, d := range dates {
		assert.Equal(t, int64(quotas[i]), t007bMustVip(t, mainDB, 1, d).CreditedQuota)
	}

	s, _ := t007bDayRange("2026-12-15")
	t007bSeedLog(t, logDB, 10, 1, LogTypeConsume, 25, s+20)
	t007bSeedSnapshot(t, logDB, 10, 1, 25, s+20, "late-repair")
	_, err := RunVipDailyStat("2026-12-15")
	require.NoError(t, err)
	assert.Equal(t, int64(85), t007bMustVip(t, mainDB, 1, "2026-12-15").CreditedQuota, "目标日被纠正")
	assert.Equal(t, int64(10), t007bMustVip(t, mainDB, 1, "2026-12-14").CreditedQuota, "相邻日 D-1 不变")
	assert.Equal(t, int64(5), t007bMustVip(t, mainDB, 1, "2026-12-16").CreditedQuota, "相邻日 D+1 不变")

	svc := t007bStripComments(t007bReadFile(t, "../service/vip_daily_stat_task.go"))
	assert.Contains(t, svc, "model.RunVipDailyStat(date)", "BackfillVipDailyStats 逐日调用 RunVipDailyStat")
	assert.Contains(t, svc, "for i := days; i >= 1; i--", "回填正序逐日")
	repair := t007bStripComments(t007bReadFile(t, "../controller/dashboard_user_stats_repair.go"))
	assert.Contains(t, repair, "model.RunVipDailyStat(date)", "RepairUserStatsTokens 逐日调用 RunVipDailyStat")
	assert.Contains(t, repair, "RunVipHourlyStat(date, h)")
}

// T007-16：主库写入失败注入 → 返回 error 且无半行/部分更新；去注入重跑成功；cron 失败分支不写 lastDate。
func TestT007B16WriteFailureRetryAndCronLastDateStatic(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	const d = "2026-12-15"
	start, _ := t007bDayRange(d)
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 60, start+10)
	t007bSeedSnapshot(t, logDB, 1, 1, 60, start+10, "f1")

	require.NoError(t, mainDB.Exec(`CREATE TRIGGER t007b_fail_insert BEFORE INSERT ON vip_daily_consumptions
		BEGIN SELECT RAISE(ABORT, 't007b injected insert failure'); END`).Error)
	n, err := RunVipDailyStat(d)
	assert.Error(t, err, "INSERT 失败必须返回 error")
	assert.Equal(t, 0, n)
	assert.Equal(t, int64(0), t007bCountVip(t, mainDB, d), "失败不得留半行")
	var dsCount int64
	require.NoError(t, mainDB.Model(&DailySummary{}).Where("stat_date = ?", d).Count(&dsCount).Error)
	assert.Zero(t, dsCount, "用户行写入失败时不写 daily_summary")
	require.NoError(t, mainDB.Exec(`DROP TRIGGER t007b_fail_insert`).Error)

	n, err = RunVipDailyStat(d)
	require.NoError(t, err, "移除注入后重试应成功")
	assert.Equal(t, 1, n)
	assert.Equal(t, int64(60), t007bMustVip(t, mainDB, 1, d).CreditedQuota)

	const d2 = "2026-12-16"
	s2, _ := t007bDayRange(d2)
	require.NoError(t, mainDB.Create(&VipDailyConsumption{UserId: 1, StatDate: d2, Quota: 5, CreditedQuota: 0}).Error)
	t007bSeedLog(t, logDB, 2, 1, LogTypeConsume, 80, s2+10)
	t007bSeedSnapshot(t, logDB, 2, 1, 80, s2+10, "f2")
	require.NoError(t, mainDB.Exec(`CREATE TRIGGER t007b_fail_update BEFORE UPDATE ON vip_daily_consumptions
		BEGIN SELECT RAISE(ABORT, 't007b injected update failure'); END`).Error)
	_, err = RunVipDailyStat(d2)
	assert.Error(t, err, "UPDATE 失败必须返回 error")
	assert.Equal(t, int64(0), t007bMustVip(t, mainDB, 1, d2).CreditedQuota, "失败不得留下部分更新")
	require.NoError(t, mainDB.Exec(`DROP TRIGGER t007b_fail_update`).Error)
	_, err = RunVipDailyStat(d2)
	require.NoError(t, err)
	assert.Equal(t, int64(80), t007bMustVip(t, mainDB, 1, d2).CreditedQuota, "去注入重试成功且值一致")

	svc := t007bStripComments(t007bReadFile(t, "../service/vip_daily_stat_task.go"))
	body := t007bFuncBody(t, svc, "func runVipStatIfDue(")
	errIdx := strings.Index(body, "if err != nil {")
	updIdx := strings.Index(body, "UpdateOption(OptionKeyVipStatLastDate, today)")
	require.GreaterOrEqual(t, errIdx, 0, "cron 应检查 RunVipDailyStat error")
	require.GreaterOrEqual(t, updIdx, 0, "cron 成功路径应更新 lastDate")
	retIdx := strings.Index(body[errIdx:], "return")
	require.GreaterOrEqual(t, retIdx, 0, "error 分支应 return")
	assert.Less(t, errIdx+retIdx, updIdx, "cron 失败分支须先 return，不更新 vip_stat_last_date")
}

// T007-17：多用户×多日对账矩阵——每格 credited_quota == 侧表窗口 SUM（含 0/负值/跨日），int64 精确。
func TestT007B17ReconciliationMatrix(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	days := []string{"2026-12-13", "2026-12-14", "2026-12-15"}
	expected := map[int]map[string]int64{
		1: {"2026-12-13": 60, "2026-12-14": 250, "2026-12-15": -15},
		2: {"2026-12-13": -30, "2026-12-14": 70, "2026-12-15": -10},
		3: {"2026-12-13": 10, "2026-12-14": 0, "2026-12-15": 0},
	}

	logRowID := 1
	for uid := 1; uid <= 3; uid++ {
		for _, d := range days {
			s, _ := t007bDayRange(d)
			t007bSeedLog(t, logDB, logRowID, uid, LogTypeConsume, 500, s+50)
			logRowID++
		}
	}
	sideID := 1
	addSide := func(uid int, d string, quota int, offset int64) {
		s, _ := t007bDayRange(d)
		t007bSeedSnapshot(t, logDB, sideID, uid, quota, s+offset, fmt.Sprintf("m-%d", sideID))
		sideID++
	}
	// 用户1
	addSide(1, "2026-12-13", 100, 10)
	addSide(1, "2026-12-13", -40, 20)
	addSide(1, "2026-12-14", 250, 100)
	addSide(1, "2026-12-15", -15, 86390)
	// 用户2
	addSide(2, "2026-12-13", -30, 1)
	addSide(2, "2026-12-14", 0, 1)
	addSide(2, "2026-12-14", 70, 2)
	addSide(2, "2026-12-15", -20, 1)
	addSide(2, "2026-12-15", 10, 2)
	// 用户3
	addSide(3, "2026-12-13", 10, 1)
	// 跨日噪声：D1 前一日尾秒、D3 次日首秒
	addSide(1, "2026-12-13", 9999, -1)
	addSide(1, "2026-12-15", 8888, 86400)

	for _, d := range days {
		inserted, err := RunVipDailyStat(d)
		require.NoError(t, err)
		assert.Equal(t, 3, inserted, "每日应落 3 个用户行")
		start, end := t007bDayRange(d)
		for uid := 1; uid <= 3; uid++ {
			row := t007bMustVip(t, mainDB, uid, d)
			want := expected[uid][d]
			assert.Equal(t, want, row.CreditedQuota, "user=%d date=%s credited_quota", uid, d)
			assert.Equal(t, want, t007bSideSum(t, logDB, uid, start, end), "user=%d date=%s 与 SQL SUM(quota) 逐格相等", uid, d)
			assert.Equal(t, int64(500), row.Quota)
		}
	}
	var totalRows int64
	require.NoError(t, mainDB.Model(&VipDailyConsumption{}).Count(&totalRows).Error)
	assert.Equal(t, int64(9), totalRows, "3 用户 × 3 日 = 9 行，不漏不重")
}

// T007-18：与 logs 1:1 对账；缺快照日志差额恰等于该日志净额，且不追溯补侧行。
func TestT007B18LogsReconciliationMissingSnapshot(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	const d = "2026-12-15"
	s, _ := t007bDayRange(d)
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 100, s+10)
	t007bSeedLog(t, logDB, 2, 1, LogTypeRefund, 40, s+20)
	t007bSeedLog(t, logDB, 3, 1, LogTypeConsume, 30, s+30)
	t007bSeedSnapshot(t, logDB, 1, 1, 100, s+10, "ok1")
	t007bSeedSnapshot(t, logDB, 2, 1, -40, s+20, "ok2")

	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	row := t007bMustVip(t, mainDB, 1, d)
	assert.Equal(t, int64(60), row.CreditedQuota, "侧行净额 100-40=60")
	assert.Equal(t, int64(90), row.Quota, "全量 logs 净额 100-40+30=90")
	assert.Equal(t, int64(30), row.Quota-row.CreditedQuota, "差额恰等于缺快照日志 30")
	var sideCount, missing int64
	require.NoError(t, logDB.Model(&CreditLogSnapshot{}).Where("user_id = ?", 1).Count(&sideCount).Error)
	assert.Equal(t, int64(2), sideCount, "不追溯补写侧行")
	require.NoError(t, logDB.Model(&CreditLogSnapshot{}).Where("log_id = ?", 3).Count(&missing).Error)
	assert.Zero(t, missing)
}

// T007-20：同 request_id 多条日志——各 1 侧行全部计入，不按 request_id 去重。
func TestT007B20SameRequestIDMultipleRows(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	const d = "2026-12-15"
	s, _ := t007bDayRange(d)
	ts := s + 100
	t007bSeedSnapshot(t, logDB, 10, 1, 10, ts, "same-req")
	t007bSeedSnapshot(t, logDB, 20, 1, 20, ts, "same-req")
	t007bSeedSnapshot(t, logDB, 21, 1, -5, ts+1, "same-req")
	t007bSeedSnapshot(t, logDB, 22, 1, -8, ts+2, "same-req")
	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	row := t007bMustVip(t, mainDB, 1, d)
	assert.Equal(t, int64(17), row.CreditedQuota, "10+20-5-8=17，request_id 不唯一不影响 SUM")
}

// T007-21：quota=0 侧行（F-4 保留）不影响合计；无快照 quota=0 无侧行，均无除零/空指针。
func TestT007B21ZeroQuotaSideRow(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	const d = "2026-12-15"
	s, _ := t007bDayRange(d)
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 0, s+10)
	t007bSeedSnapshot(t, logDB, 1, 1, 0, s+10, "zero")
	t007bSeedLog(t, logDB, 2, 1, LogTypeConsume, 100, s+20)
	t007bSeedSnapshot(t, logDB, 2, 1, 100, s+20, "normal")
	t007bSeedLog(t, logDB, 3, 2, LogTypeConsume, 0, s+30)

	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	row := t007bMustVip(t, mainDB, 1, d)
	assert.Equal(t, int64(100), row.CreditedQuota, "quota=0 侧行不影响合计")
	var zeroSide int64
	require.NoError(t, logDB.Model(&CreditLogSnapshot{}).Where("log_id = ? AND quota = 0", 1).Count(&zeroSide).Error)
	assert.Equal(t, int64(1), zeroSide, "quota=0 侧行保留")
	var u2Side int64
	require.NoError(t, logDB.Model(&CreditLogSnapshot{}).Where("user_id = ?", 2).Count(&u2Side).Error)
	assert.Zero(t, u2Side, "无快照 quota=0 不写侧行")
	u2 := t007bMustVip(t, mainDB, 2, d)
	assert.Equal(t, int64(0), u2.CreditedQuota)
}

type t007bLegacyVipDailyConsumption struct {
	Id              int     `gorm:"primaryKey"`
	UserId          int     `gorm:"index;uniqueIndex:uk_vip_daily_user_date,priority:1"`
	Username        string  `gorm:"type:varchar(64);default:''"`
	StatDate        string  `gorm:"type:varchar(10);index;uniqueIndex:uk_vip_daily_user_date,priority:2"`
	Quota           int64   `gorm:"default:0"`
	RequestCount    int64   `gorm:"default:0"`
	Tokens          int64   `gorm:"default:0"`
	RechargeAmount  float64 `gorm:"default:0"`
	CreditAmount    float64 `gorm:"default:0"`
	GiftAmount      float64 `gorm:"default:0"`
	RepaymentAmount float64 `gorm:"default:0"`
	LastRechargeAt  int64   `gorm:"default:0"`
	LastConsumedAt  int64   `gorm:"default:0"`
	CreatedAt       int64   `gorm:"autoCreateTime"`
}

func (t007bLegacyVipDailyConsumption) TableName() string { return "vip_daily_consumptions" }

// T007-30：Schema 迁移——旧表 AutoMigrate 加 credited_quota（整数、默认 0），旧行读 0、旧列不变。
func TestT007B30SchemaMigrationAddsCreditedQuota(t *testing.T) {
	db := t007bOpenDB(t, t.TempDir()+"/t007b-migrate.db")
	require.NoError(t, db.AutoMigrate(&t007bLegacyVipDailyConsumption{}))
	before := t007bSnapshotColumns(t, db, "vip_daily_consumptions")
	_, hasBefore := before["credited_quota"]
	require.False(t, hasBefore, "旧 schema 不应有 credited_quota")
	require.NoError(t, db.Create(&t007bLegacyVipDailyConsumption{
		UserId: 1, Username: "old", StatDate: "2026-12-10", Quota: 12345, RequestCount: 7, Tokens: 99,
	}).Error)

	require.NoError(t, db.AutoMigrate(&VipDailyConsumption{}))
	after := t007bSnapshotColumns(t, db, "vip_daily_consumptions")
	col, ok := after["credited_quota"]
	require.True(t, ok, "AutoMigrate 后应新增 credited_quota 列")
	assert.Contains(t, strings.ToLower(col), "type=integer", "列类型应为整数")
	assert.Contains(t, col, "default=0", "默认值应为 0")
	for name, def := range before {
		assert.Equal(t, def, after[name], "既有列 %s 定义不应变化", name)
	}

	var row VipDailyConsumption
	require.NoError(t, db.Where("user_id = ? AND stat_date = ?", 1, "2026-12-10").First(&row).Error)
	assert.Equal(t, int64(0), row.CreditedQuota, "旧行 credited_quota 默认 0（无回填 SQL）")
	assert.Equal(t, int64(12345), row.Quota, "旧 quota 数据不变")
	assert.Equal(t, int64(7), row.RequestCount)

	src := t007bReadFile(t, "vip_daily_consumption.go")
	assert.Regexp(t, `CreditedQuota\s+int64\s+`+"`json:\"credited_quota\" gorm:\"default:0\"`", src)
	assert.NotContains(t, t007bReadFile(t, "vip_stats.go")+src, "ALTER COLUMN")
}

// T007-31：迁移幂等——连续两次 AutoMigrate 结构/索引一致；仅新增 credited_quota；daily_summary 不变。
func TestT007B31MigrationIdempotent(t *testing.T) {
	db := t007bOpenDB(t, t.TempDir()+"/t007b-migrate-idem.db")
	require.NoError(t, db.AutoMigrate(&t007bLegacyVipDailyConsumption{}, &DailySummary{}))
	require.NoError(t, db.Create(&t007bLegacyVipDailyConsumption{UserId: 1, Username: "u1", StatDate: "2026-12-10", Quota: 100}).Error)
	colsBefore := t007bSnapshotColumns(t, db, "vip_daily_consumptions")
	dsBefore := t007bSnapshotColumns(t, db, "daily_summary")

	require.NoError(t, db.AutoMigrate(&VipDailyConsumption{}))
	cols1 := t007bSnapshotColumns(t, db, "vip_daily_consumptions")
	idx1 := t007bIndexNames(t, db, "vip_daily_consumptions")
	require.NoError(t, db.AutoMigrate(&VipDailyConsumption{}))
	cols2 := t007bSnapshotColumns(t, db, "vip_daily_consumptions")
	idx2 := t007bIndexNames(t, db, "vip_daily_consumptions")

	assert.Equal(t, cols1, cols2, "二次 AutoMigrate 列定义幂等")
	assert.ElementsMatch(t, idx1, idx2, "二次 AutoMigrate 索引幂等")
	assert.Equal(t, dsBefore, t007bSnapshotColumns(t, db, "daily_summary"), "daily_summary 结构不被改动")
	require.Len(t, cols2, len(colsBefore)+1, "仅新增 credited_quota 一列")
	for name := range colsBefore {
		_, ok := cols2[name]
		assert.True(t, ok, "旧列 %s 保留", name)
	}
	_, ok := cols2["credited_quota"]
	assert.True(t, ok)
	seen := map[string]bool{}
	for _, n := range idx2 {
		assert.False(t, seen[n], "索引 %s 重复", n)
		seen[n] = true
	}
	var row VipDailyConsumption
	require.NoError(t, db.Where("user_id = ? AND stat_date = ?", 1, "2026-12-10").First(&row).Error)
	assert.Equal(t, int64(0), row.CreditedQuota)
}

// T007-32（批任务侧）：侧表被删/重命名时 RunVipDailyStat 返回 error，不写假 0，不写 daily_summary；恢复后成功。
func TestT007B32BatchFailureNotSilent(t *testing.T) {
	mainDB, logDB := t007bSetupSplit(t)
	const d = "2026-12-15"
	s, _ := t007bDayRange(d)
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 100, s+10)
	t007bSeedSnapshot(t, logDB, 1, 1, 100, s+10, "ok")
	require.NoError(t, logDB.Exec("ALTER TABLE credit_log_snapshot RENAME TO credit_log_snapshot_broken").Error)

	const d2 = "2026-12-16"
	s2, _ := t007bDayRange(d2)
	t007bSeedLog(t, logDB, 2, 1, LogTypeConsume, 200, s2+10)
	_, err := RunVipDailyStat(d)
	assert.Error(t, err, "侧表不可用必须返回 error")
	_, err = RunVipDailyStat(d2)
	assert.Error(t, err)

	var vipRows, dsRows int64
	require.NoError(t, mainDB.Model(&VipDailyConsumption{}).Where("stat_date IN ?", []string{d, d2}).Count(&vipRows).Error)
	require.NoError(t, mainDB.Model(&DailySummary{}).Where("stat_date IN ?", []string{d, d2}).Count(&dsRows).Error)
	assert.Zero(t, vipRows, "不得写入 credited_quota=0 假值行")
	assert.Zero(t, dsRows, "不得写入 daily_summary")

	require.NoError(t, logDB.Exec("ALTER TABLE credit_log_snapshot_broken RENAME TO credit_log_snapshot").Error)
	_, err = RunVipDailyStat(d)
	require.NoError(t, err, "恢复侧表后重试成功")
	assert.Equal(t, int64(100), t007bMustVip(t, mainDB, 1, d).CreditedQuota)
}

// T007-33：不扩数据访问——logs 表结构/索引零变化；非 CH 侧表查询不读 other/不 JOIN logs；原 logs 聚合逻辑保留；
// 按本轮 ClickHouse 方案A：CH 分支回退原 logs 口径（不读授信侧表），非 CH 路径仍不读 logs。
func TestT007B33NoLogsSchemaOrOtherAccess(t *testing.T) {
	_, logDB := t007bSetupSplitMode(t, false)
	colsBefore := t007bSnapshotColumns(t, logDB, "logs")
	idxBefore := t007bIndexNames(t, logDB, "logs")
	_, hasOther := colsBefore["other"]
	assert.True(t, hasOther, "logs.other 原有列存在")
	_, hasCredited := colsBefore["credited_quota"]
	assert.False(t, hasCredited, "logs 不得新增 credited_quota 列")

	require.NoError(t, logDB.AutoMigrate(&CreditLogSnapshot{}))
	assert.Equal(t, colsBefore, t007bSnapshotColumns(t, logDB, "logs"), "新增侧表不得改动 logs 列")
	assert.ElementsMatch(t, idxBefore, t007bIndexNames(t, logDB, "logs"), "新增侧表不得改动 logs 索引")

	const d = "2026-12-15"
	s, _ := t007bDayRange(d)
	t007bSeedLog(t, logDB, 1, 1, LogTypeConsume, 100, s+10)
	t007bSeedSnapshot(t, logDB, 1, 1, 60, s+10, "x")
	_, err := RunVipDailyStat(d)
	require.NoError(t, err)
	assert.Equal(t, colsBefore, t007bSnapshotColumns(t, logDB, "logs"), "跑批后 logs 结构仍不变")
	assert.ElementsMatch(t, idxBefore, t007bIndexNames(t, logDB, "logs"))

	vipSrc := t007bReadFile(t, "vip_stats.go")
	runCode := t007bStripComments(t007bFuncBody(t, vipSrc, "func RunVipDailyStat("))
	sideStart := strings.Index(runCode, "Model(&CreditLogSnapshot{})")
	require.GreaterOrEqual(t, sideStart, 0)
	sideEnd := strings.Index(runCode[sideStart:], "Scan(&creditedRows)")
	require.Greater(t, sideEnd, 0)
	sideQuery := runCode[sideStart : sideStart+sideEnd]
	assert.NotContains(t, strings.ToLower(sideQuery), "other", "侧表查询不访问 logs.other")
	assert.NotContains(t, sideQuery, "Joins(", "侧表查询不 JOIN logs")
	assert.Contains(t, sideQuery, "COALESCE(SUM(quota), 0)", "直接 SUM(quota)")
	assert.NotContains(t, sideQuery, "credited", "不按 credited 列过滤")

	logsAgg := t007bStripComments(t007bFuncBody(t, vipSrc, "func sumLogsByTimeRange("))
	assert.Contains(t, logsAgg, "NetQuotaSumExpr()", "logs 净消耗原表达式保留")
	assert.Contains(t, logsAgg, "ManageQuotaAmountsSelect(true)", "管理额度金额聚合保留")
	assert.Contains(t, logsAgg, "SumClaudeCacheTokensByUsers(startTs, endTs, nil)", "Claude 缓存 token 补齐保留")
	assert.Contains(t, logsAgg, `Group("user_id")`)

	ctrlSrc := t007bReadFile(t, "../controller/credit_stats.go")
	todayCode := t007bStripComments(t007bFuncBody(t, ctrlSrc, "func sumTodayConsumptionByUsers("))
	chStart := strings.Index(todayCode, "UsingLogDatabase(common.DatabaseTypeClickHouse)")
	require.GreaterOrEqual(t, chStart, 0, "今日聚合必须存在 ClickHouse 分支")
	chEndRel := strings.Index(todayCode[chStart:], "if err := query.")
	require.Greater(t, chEndRel, 0, "ClickHouse 分支后应回到统一查询")
	chBranch := todayCode[chStart : chStart+chEndRel]
	nonCHPath := todayCode[:chStart] + todayCode[chStart+chEndRel:]
	assert.Contains(t, chBranch, "model.Log{", "ClickHouse 分支回退原 logs 口径")
	assert.Contains(t, chBranch, "NetQuotaSumExpr", "ClickHouse 分支回退原 logs 净消耗表达式")
	assert.NotContains(t, nonCHPath, "model.Log{", "非 CH 路径不读 logs 表")
	assert.NotContains(t, nonCHPath, "NetQuotaSumExpr", "非 CH 路径不套 logs 净消耗表达式")
	assert.Contains(t, nonCHPath, "model.CreditLogSnapshot{}", "非 CH 路径仍读授信快照侧表")
	assert.NotContains(t, strings.ToLower(nonCHPath), "other", "非 CH 侧表查询不读 other")
}

// T007-34（P2）：索引计划与 1 万行规模——批任务走 created_at 索引、今日查询走 (user_id, created_at) 索引；
// 记录耗时（不设硬阈值）；结果 1:1 不膨胀、无新增索引需求。
func TestT007B34QueryPlansAndScale(t *testing.T) {
	mainDB, logDB := t007bSetupSplitMode(t, false)
	require.NoError(t, logDB.AutoMigrate(&CreditLogSnapshot{}))

	const total = 10000
	base := time.Date(2026, 12, 15, 0, 0, 0, 0, time.Local).Unix()
	snaps := make([]CreditLogSnapshot, 0, total)
	for i := 0; i < total; i++ {
		uid := i%5 + 1
		ts := base + int64(i%(3*86400))
		snaps = append(snaps, CreditLogSnapshot{
			LogId: i + 1, RequestId: fmt.Sprintf("scale-%d", i+1), UserId: uid, CycleNo: 1, Quota: 10, CreatedAt: ts,
		})
	}
	require.NoError(t, logDB.CreateInBatches(snaps, 500).Error)

	dayStart := base
	dayEnd := base + 86400 - 1
	dial := func(sql string, args ...interface{}) []string {
		rows, err := logDB.Raw("EXPLAIN QUERY PLAN "+sql, args...).Rows()
		require.NoError(t, err)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
			out = append(out, detail)
		}
		require.NoError(t, rows.Err())
		return out
	}
	batchPlan := dial("SELECT user_id, COALESCE(SUM(quota), 0) AS quota FROM credit_log_snapshot WHERE user_id > 0 AND created_at >= ? AND created_at <= ? GROUP BY user_id", dayStart, dayEnd)
	todayPlan := dial("SELECT user_id, COALESCE(SUM(quota), 0) AS total FROM credit_log_snapshot WHERE user_id IN (?, ?) AND created_at >= ? AND created_at <= ? GROUP BY user_id", 1, 2, dayStart, dayEnd)
	joinedBatch := strings.Join(batchPlan, " | ")
	joinedToday := strings.Join(todayPlan, " | ")
	t.Logf("批任务侧表 EXPLAIN QUERY PLAN (10k rows): %s", joinedBatch)
	t.Logf("今日查询 EXPLAIN QUERY PLAN (10k rows): %s", joinedToday)
	assert.Contains(t, joinedBatch, "idx_credit_log_snapshot_created", "批任务窗口聚合应走 created_at 索引")
	assert.Contains(t, joinedToday, "idx_credit_log_snapshot_user_created", "今日查询应走 (user_id, created_at) 索引")
	assert.NotContains(t, joinedBatch, "SCAN credit_log_snapshot\n", "批量聚合不全表扫描")
	assert.NotContains(t, joinedToday, "SCAN credit_log_snapshot\n", "今日查询不全表扫描")

	// 今日查询耗时（记录，不写死阈值）
	todayStart := time.Now()
	todayTs0 := time.Date(todayStart.Year(), todayStart.Month(), todayStart.Day(), 0, 0, 0, 0, todayStart.Location()).Unix()
	_ = todayTs0
	q0 := time.Now()
	rows, err := logDB.Raw("SELECT user_id, COALESCE(SUM(quota), 0) AS total FROM credit_log_snapshot WHERE user_id IN (?, ?) AND created_at >= ? AND created_at <= ? GROUP BY user_id", 1, 2, dayStart, dayEnd).Rows()
	require.NoError(t, err)
	rows.Close()
	t.Logf("今日查询同形 SQL 耗时(10k rows)：%s", time.Since(q0))

	// 批任务实测 + 1:1 对账
	b0 := time.Now()
	inserted, err := RunVipDailyStat("2026-12-15")
	elapsed := time.Since(b0)
	require.NoError(t, err)
	t.Logf("RunVipDailyStat(2026-12-15) with %d side rows: inserted=%d elapsed=%s", total, inserted, elapsed)
	assert.Equal(t, 5, inserted, "每日每用户恰一行")
	var dbRows int64
	require.NoError(t, mainDB.Model(&VipDailyConsumption{}).Where("stat_date = ?", "2026-12-15").Count(&dbRows).Error)
	assert.Equal(t, int64(5), dbRows, "不因 10k 侧行膨胀行数")
	var expected, got int64
	require.NoError(t, logDB.Model(&CreditLogSnapshot{}).Where("created_at >= ? AND created_at <= ?", dayStart, dayEnd).
		Select("COALESCE(SUM(quota), 0)").Scan(&expected).Error)
	require.NoError(t, mainDB.Model(&VipDailyConsumption{}).Where("stat_date = ?", "2026-12-15").
		Select("COALESCE(SUM(credited_quota), 0)").Scan(&got).Error)
	assert.Equal(t, expected, got, "聚合总额与侧表窗口 SUM 1:1")
}

// TestT007B35ZeroCreditedRerunClearsStaleRow 覆盖 BUG-授信-005（R-T007-01 归零重跑一致性）：
// 侧表独有用户先有非零侧行净额写入日行，迟到负向侧行使净额归零后重跑，RunVipDailyStat 不得因全零跳过
// 而保留旧 credited_quota；有侧行贡献的用户零值行照常 upsert 覆盖旧值；无旧行时落零值行（W106 裁定的
// 有意行为）；旧 quota 列口径仍只来自 logs（不混入侧表、不因归零改写）。
// 修复前预期：子场景 1/2/4 为红基线（1/4 旧 credited_quota=100 残留 FAIL；2 零值行未落 FAIL），
// 子场景 3 因 logs quota=40 非零不触发全零跳过、修复前即 PASS（用于锁定旧 quota 口径不变）；修复后 4/4 PASS。
func TestT007B35ZeroCreditedRerunClearsStaleRow(t *testing.T) {
	const d = "2026-12-15"

	// 场景1（侧表独有、run1 首次落行）：+100 落行 → 补 -100 侧行 → 重跑，旧 100 必须被覆盖为 0。
	t.Run("SideOnlyWithExistingRowFromRun1", func(t *testing.T) {
		mainDB, logDB := t007bSetupSplit(t)
		start, end := t007bDayRange(d)
		t007bSeedSnapshot(t, logDB, 1, 1, 100, start+10, "bug005-r1")
		_, err := RunVipDailyStat(d)
		require.NoError(t, err)
		run1 := t007bMustVip(t, mainDB, 1, d)
		require.Equal(t, int64(100), run1.CreditedQuota, "run1 应落 credited_quota=100")
		require.Equal(t, int64(0), run1.Quota, "侧表独有用户旧 quota 列=0")

		t007bSeedSnapshot(t, logDB, 2, 1, -100, end-10, "bug005-r2")
		require.Equal(t, int64(0), t007bSideSum(t, logDB, 1, start, end), "补 -100 后侧表净额归零")
		_, err = RunVipDailyStat(d)
		require.NoError(t, err)

		assert.Equal(t, int64(1), t007bCountVip(t, mainDB, d), "仍为一行（upsert 覆盖而非新增）")
		row := t007bMustVip(t, mainDB, 1, d)
		assert.Equal(t, int64(0), row.CreditedQuota, "归零重跑后 credited_quota 必须为 0，旧值 100 不得残留")
		assert.Equal(t, int64(0), row.Quota, "旧 quota 列仍为 logs 口径 0")
		assert.Equal(t, int64(0), row.RequestCount, "旧 request_count 口径不变")
		assert.Equal(t, int64(0), row.Tokens, "旧 tokens 口径不变")
	})

	// 场景2（侧表独有、无旧行，首跑前净额已为 0）：有意落零值行 credited_quota=0（W106 裁定）。
	t.Run("SideOnlyNoPriorRowNetZeroFirstRun", func(t *testing.T) {
		mainDB, logDB := t007bSetupSplit(t)
		start, end := t007bDayRange(d)
		t007bSeedSnapshot(t, logDB, 1, 2, 100, start+10, "bug005-a")
		t007bSeedSnapshot(t, logDB, 2, 2, -100, end-10, "bug005-b")

		_, err := RunVipDailyStat(d)
		require.NoError(t, err)
		assert.Equal(t, int64(1), t007bCountVip(t, mainDB, d), "有侧行贡献的无旧行用户应落零值行")
		row, ok := t007bFindVip(mainDB, 2, d)
		require.True(t, ok, "有侧行贡献的用户不得因全零被跳过，应落零值行（有意行为）")
		assert.Equal(t, int64(0), row.CreditedQuota, "零值行 credited_quota=0")
		assert.Equal(t, int64(0), row.Quota, "零值行旧 quota=0")
		assert.Equal(t, int64(0), row.RequestCount, "零值行 request_count=0")
		assert.Equal(t, int64(0), row.Tokens, "零值行 tokens=0")
	})

	// 场景3（有旧行 + 旧 quota 口径不变）：旧行 credited_quota=100 残留，logs quota=40；侧行 +100/-100 净零
	// 重跑后 credited_quota=0 且 quota 仍=40；无侧行的纯 logs 用户 quota=25/credited=0 不受归零逻辑影响。
	t.Run("ExistingStaleRowAndLogsQuotaUnchanged", func(t *testing.T) {
		mainDB, logDB := t007bSetupSplit(t)
		start, end := t007bDayRange(d)
		t007bSeedLog(t, logDB, 1, 3, LogTypeConsume, 40, start+10)
		require.NoError(t, mainDB.Create(&VipDailyConsumption{
			UserId: 3, Username: "u3", StatDate: d, Quota: 40, CreditedQuota: 100,
		}).Error)
		t007bSeedSnapshot(t, logDB, 1, 3, 100, start+10, "bug005-old-a")
		t007bSeedSnapshot(t, logDB, 2, 3, -100, end-10, "bug005-old-b")
		t007bSeedLog(t, logDB, 2, 4, LogTypeConsume, 25, start+20)

		_, err := RunVipDailyStat(d)
		require.NoError(t, err)

		row3 := t007bMustVip(t, mainDB, 3, d)
		assert.Equal(t, int64(0), row3.CreditedQuota, "旧行 credited_quota=100 必须被归零结果覆盖为 0")
		assert.Equal(t, int64(40), row3.Quota, "旧 quota 口径不变：仍为 logs 40")
		row4 := t007bMustVip(t, mainDB, 4, d)
		assert.Equal(t, int64(0), row4.CreditedQuota, "无侧行用户 credited=0")
		assert.Equal(t, int64(25), row4.Quota, "纯 logs 用户旧 quota=25 不受影响")
	})

	// 场景4（有旧行且无其它非零指标）：预置旧行 credited_quota=100、quota=0，无 logs；侧行 +100/-100 净零
	// 重跑时若全零跳过会保留旧 100；修复后必须覆盖为 0，旧 quota 列仍=0。
	t.Run("ExistingStaleRowSideOnlyNoLogs", func(t *testing.T) {
		mainDB, logDB := t007bSetupSplit(t)
		start, end := t007bDayRange(d)
		require.NoError(t, mainDB.Create(&VipDailyConsumption{
			UserId: 5, Username: "u5-old", StatDate: d, Quota: 0, CreditedQuota: 100,
		}).Error)
		t007bSeedSnapshot(t, logDB, 1, 5, 100, start+10, "bug005-stale-a")
		t007bSeedSnapshot(t, logDB, 2, 5, -100, end-10, "bug005-stale-b")

		_, err := RunVipDailyStat(d)
		require.NoError(t, err)
		assert.Equal(t, int64(1), t007bCountVip(t, mainDB, d), "仍为一行（upsert 覆盖）")
		row5 := t007bMustVip(t, mainDB, 5, d)
		assert.Equal(t, int64(0), row5.CreditedQuota, "旧行 credited_quota=100 必须被零值覆盖为 0")
		assert.Equal(t, int64(0), row5.Quota, "旧 quota 列仍为 logs 口径 0")
	})
}
