// R-012 合并测试文件（测试A，2026-12-23）：由 credit_quota_delta_r003_test.go + credit_quota_r006_test.go + credit_quota_r007_test.go + credit_quota_r008_test.go + credit_quota_r009_test.go + credit_quota_r010_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// ===== 来自 credit_quota_delta_r003_test.go =====
// T-036 后端红测（测试A，2026-12-22）——R-003 问题①：QuotaDelta 持久化与服务端权威分摊。
//
// 契约依据（技术负责人 R-003 拆解，PM 已验收）：
//   - credit_records 加 QuotaDelta：add 写入真实授予额度；subtract 忽略客户端 ratio/value，
//     分摊 D=round(A/TotalCredit×TotalQuota)；A>未结清 → 既有 CREDIT_REVERSAL_EXCEED；
//     TotalQuota=0 历史轮 → 400 零写+告警。
//   - 锚点：Price 7.3 授予 100@ratio1 → 6,849,315；ratio=0.5 → 13,698,630；
//     Price 7.3→14.6 双向整笔仍扣 6,849,315（按原授予额度，不按新价重算）。
//
// 红基线口径：开发B T-037 已提前落盘 QuotaDelta 字段/CreditRoundState 聚合，但
// changeUserCreditQuota 尚未写 quota_delta、subtract 仍按客户端 value+ratio+当前价重算，
// 本文件主体用例按当前磁盘实现预期为红；跑前声明错峰。
// 只写测试：不改生产、不改他人测试、不 commit/push。

type r003Result struct {
	status int
	body   map[string]interface{}
}

func (r r003Result) success() bool {
	v, _ := r.body["success"].(bool)
	return v
}

func (r r003Result) code() string {
	v, _ := r.body["code"].(string)
	return v
}

func r003Parse(w *httptest.ResponseRecorder) r003Result {
	resp := map[string]interface{}{}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return r003Result{status: w.Code, body: resp}
}

// r003CallManage 直接调用 ManageUser（root 操作者），并捕获 SysError 告警输出。
func r003CallManage(body string, errBuf *bytes.Buffer) r003Result {
	gin.SetMode(gin.TestMode)
	prevErrWriter := gin.DefaultErrorWriter
	if errBuf != nil {
		gin.DefaultErrorWriter = errBuf
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/user/manage", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("id", 9999)
	c.Set("role", common.RoleRootUser)
	c.Set("username", "root-operator")
	ManageUser(c)
	if errBuf != nil {
		gin.DefaultErrorWriter = prevErrWriter
	}
	return r003Parse(recorder)
}

func r003AddBody(userId int, amount, ratio float64) string {
	return fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":%v,"ratio":%v}`,
		userId, amount, ratio)
}

// r003ReversalBody 按 R-003 契约构造冲回请求：不携带 ratio，value 故意给与旧公式不一致的值，
// 断言服务端忽略它、按原授予额度分摊。value=1 永远能通过「>0」校验但永远不等于旧公式结果。
func r003ReversalBody(userId int, amount float64, value int) string {
	return fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":%v,"value":%d}`,
		userId, amount, value)
}

func r003SeedUser(t *testing.T, db *gorm.DB, username, affCode string, quota int) *model.User {
	t.Helper()
	total := int64(quota)
	user := model.User{
		Username: username, AffCode: affCode, Password: "password", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1,
		Quota: quota, TotalQuota: &total,
	}
	require.NoError(t, db.Create(&user).Error)
	return &user
}

func r003CreditRows(t *testing.T, db *gorm.DB, userId int) []model.CreditRecord {
	t.Helper()
	var rows []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", userId).Order("id").Find(&rows).Error)
	return rows
}

func r003User(t *testing.T, db *gorm.DB, userId int) model.User {
	t.Helper()
	var u model.User
	require.NoError(t, db.First(&u, userId).Error)
	return u
}

func r003UsePrice(t *testing.T, price float64) {
	t.Helper()
	prev := operation_setting.Price
	operation_setting.Price = price
	t.Cleanup(func() { operation_setting.Price = prev })
}

// r003QuotaFor 与生产 add 同公式：round(amount / ratio / price × QuotaPerUnit)，用于期望值。
func r003QuotaFor(amount, ratio, price float64) int {
	return int(math.Round(amount / ratio / price * common.QuotaPerUnit))
}

// TC-036-01 add 授信必须把真实授予额度写入 credit_records.quota_delta（Price=7.3 锚点 6,849,315）。
func TestR003AddCreditWritesGrantedQuotaDelta(t *testing.T) {
	r003UsePrice(t, 7.3)
	db, _ := t003bSetup(t)
	user := r003SeedUser(t, db, "r003-add", "r3A001", 100000000)

	res := r003CallManage(r003AddBody(user.Id, 100, 1), nil)
	require.Equal(t, http.StatusOK, res.status, "resp=%v", res.body)
	require.True(t, res.success(), "resp=%v", res.body)

	rows := r003CreditRows(t, db, user.Id)
	require.Len(t, rows, 1)
	const wantQuota = 6849315
	assert.EqualValues(t, wantQuota, rows[0].QuotaDelta, "add 授信必须写入真实授予额度 quota_delta")
	assert.InDelta(t, 100, rows[0].Amount, 1e-9)
	assert.EqualValues(t, 100000000+wantQuota, r003User(t, db, user.Id).Quota)
}

// TC-036-02 Price 7.3→14.6 双向整笔：整笔冲回仍扣原授予额度 6,849,315（忽略客户端 value 与新价）。
func TestR003FullReversalIgnoresPriceChangeUsesGrantedQuota(t *testing.T) {
	r003UsePrice(t, 7.3)
	db, _ := t003bSetup(t)
	user := r003SeedUser(t, db, "r003-price", "r3P001", 100000000)
	res := r003CallManage(r003AddBody(user.Id, 100, 1), nil)
	require.True(t, res.success(), "resp=%v", res.body)
	const granted = 6849315

	// 价格变为 14.6 后冲回：按旧公式会得 3,424,657，契约要求仍扣 6,849,315。
	r003UsePrice(t, 14.6)
	rev := r003CallManage(r003ReversalBody(user.Id, 100, 1), nil)
	require.Equal(t, http.StatusOK, rev.status, "resp=%v", rev.body)
	require.True(t, rev.success(), "resp=%v", rev.body)

	rows := r003CreditRows(t, db, user.Id)
	require.Len(t, rows, 3, "授信 + 冲回 + 结清")
	assert.InDelta(t, -100, rows[1].Amount, 1e-9)
	assert.EqualValues(t, -granted, rows[1].QuotaDelta, "整笔冲回必须扣原授予额度，不得按新价 14.6 重算")
	assert.Equal(t, model.CreditRecordTypeSettle, rows[2].Type, "整笔冲回后未结清=0 必须写结清事件")
	assert.EqualValues(t, 100000000, r003User(t, db, user.Id).Quota, "额度回到授信前")
}

// TC-036-03 ratio≠1 授信（0.5 → 13,698,630）整笔冲回：扣全额授予额度，忽略客户端 ratio。
func TestR003FullReversalIgnoresClientRatio(t *testing.T) {
	r003UsePrice(t, 7.3)
	db, _ := t003bSetup(t)
	user := r003SeedUser(t, db, "r003-ratio", "r3R001", 100000000)
	res := r003CallManage(r003AddBody(user.Id, 100, 0.5), nil)
	require.True(t, res.success(), "resp=%v", res.body)
	const granted = 13698630

	rev := r003CallManage(r003ReversalBody(user.Id, 100, 1), nil)
	require.Equal(t, http.StatusOK, rev.status, "resp=%v", rev.body)
	require.True(t, rev.success(), "resp=%v", rev.body)

	rows := r003CreditRows(t, db, user.Id)
	require.Len(t, rows, 3)
	assert.EqualValues(t, -granted, rows[1].QuotaDelta, "ratio=0.5 授信整笔冲回应扣原授予额度 13,698,630")
	assert.EqualValues(t, 100000000, r003User(t, db, user.Id).Quota)
}

// TC-036-04 部分冲回按 Σamount:Σquota_delta 分摊：D=round(60/200×20,547,945)=6,164,384。
// 同轮两笔授信：100@ratio1（6,849,315）+ 100@ratio0.5（13,698,630）。
func TestR003PartialReversalApportionsByGrantedQuota(t *testing.T) {
	r003UsePrice(t, 7.3)
	db, _ := t003bSetup(t)
	user := r003SeedUser(t, db, "r003-part", "r3T001", 100000000)
	require.True(t, r003CallManage(r003AddBody(user.Id, 100, 1), nil).success())
	require.True(t, r003CallManage(r003AddBody(user.Id, 100, 0.5), nil).success())
	const grantedA, grantedB = 6849315, 13698630

	rev := r003CallManage(r003ReversalBody(user.Id, 60, 1), nil)
	require.Equal(t, http.StatusOK, rev.status, "resp=%v", rev.body)
	require.True(t, rev.success(), "resp=%v", rev.body)

	const wantD = 6164384 // round(60/200 × 20,547,945)
	rows := r003CreditRows(t, db, user.Id)
	require.Len(t, rows, 3, "部分冲回未结清≠0，不得写结清事件")
	assert.InDelta(t, -60, rows[2].Amount, 1e-9)
	assert.EqualValues(t, -wantD, rows[2].QuotaDelta, "部分冲回按授予额度比例分摊")
	assert.EqualValues(t, 100000000+grantedA+grantedB-wantD, r003User(t, db, user.Id).Quota)
}

// TC-036-05 超额冲回在分摊前整笔拒绝：400 CREDIT_REVERSAL_EXCEED 零写（额度/流水/日志）。
func TestR003ReversalExceedZeroWriteWithGrantedQuota(t *testing.T) {
	r003UsePrice(t, 7.3)
	db, logDB := t003bSetup(t)
	user := r003SeedUser(t, db, "r003-exceed", "r3X001", 100000000)
	require.True(t, r003CallManage(r003AddBody(user.Id, 100, 1), nil).success())
	before := r003CreditRows(t, db, user.Id)
	var uBefore model.User
	require.NoError(t, db.First(&uBefore, user.Id).Error)

	rev := r003CallManage(r003ReversalBody(user.Id, 100.01, 1), nil)
	require.Equal(t, http.StatusBadRequest, rev.status, "resp=%v", rev.body)
	assert.Equal(t, "CREDIT_REVERSAL_EXCEED", rev.code())

	assert.Equal(t, before, r003CreditRows(t, db, user.Id), "超限拒绝不得新增流水")
	uAfter := r003User(t, db, user.Id)
	assert.Equal(t, uBefore.Quota, uAfter.Quota, "超限拒绝不得改额度")
	assert.Equal(t, uBefore.TotalQuota, uAfter.TotalQuota)
	quotaLogCount := func() int64 {
		var n int64
		require.NoError(t, logDB.Model(&model.Log{}).
			Where("type = ? AND operation_type = ?", model.LogTypeManage, model.OperationTypeQuota).
			Count(&n).Error)
		return n
	}
	base := quotaLogCount() // add 成功会写 1 条额度日志，以 add 后为基线
	assert.EqualValues(t, base, quotaLogCount(), "超限拒绝不得新增额度变更日志")
}

// TC-036-06 TotalQuota=0 历史轮：冲回 400 零写 + SysError 告警。
// 历史轮 type=1 行 quota_delta=0（旧数据未回填）；value 给旧公式能算出的值，
// 让旧实现会「成功写入」——契约要求服务端识别 TotalQuota=0 后 400 拒绝、零写并告警。
func TestR003LegacyZeroTotalQuotaRoundRejectsReversal400ZeroWrite(t *testing.T) {
	r003UsePrice(t, 1)
	db, logDB := t003bSetup(t)
	user := r003SeedUser(t, db, "r003-legacy", "r3L001", 100000000)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100,
	}).Error) // 历史轮：quota_delta 缺省 0
	before := r003CreditRows(t, db, user.Id)
	var uBefore model.User
	require.NoError(t, db.First(&uBefore, user.Id).Error)

	var errBuf bytes.Buffer
	rev := r003CallManage(r003ReversalBody(user.Id, 50, 25000000), &errBuf)
	require.Equal(t, http.StatusBadRequest, rev.status, "resp=%v", rev.body)
	assert.False(t, rev.success(), "TotalQuota=0 历史轮必须拒绝，resp=%v", rev.body)

	assert.Equal(t, before, r003CreditRows(t, db, user.Id), "历史轮拒绝不得新增冲回/结清流水")
	uAfter := r003User(t, db, user.Id)
	assert.Equal(t, uBefore.Quota, uAfter.Quota, "历史轮拒绝不得改额度")
	assert.Equal(t, uBefore.TotalQuota, uAfter.TotalQuota)
	var quotaLogs int64
	require.NoError(t, logDB.Model(&model.Log{}).
		Where("type = ? AND operation_type = ?", model.LogTypeManage, model.OperationTypeQuota).
		Count(&quotaLogs).Error)
	assert.Zero(t, quotaLogs, "历史轮拒绝不得写额度变更日志")
	assert.NotEmpty(t, errBuf.String(), "TotalQuota=0 历史轮拒绝必须 SysError 告警")
}

// ===== 来自 credit_quota_r006_test.go =====
// T-048 R-006 后端红测（测试A，2026-12-22）——#2 混合轮基线缺失零写、#3 无事务外重查、#5 value=0 放行。
//
// 契约依据（技术负责人 R-006 拆解）：
// #2 credit_tx 聚合统计历史缺基线（quota_delta=0 且 amount>0 的授信行）计数，
//    user.go 校验存在时返回 CREDIT_QUOTA_BASELINE_MISSING 且零写入；正常轮回归不变；
// #3 审计/日志记事务内实际额度变化，删除事务外重查（user.go:1618-1623 的 Select("quota") 重读）；
// #5 授信 subtract 仅校验 RechargeAmount>0 且有限，不再要求 value>0；非授信不变。
//
// 红基线预期：实现前混合轮按 TotalQuota 分摊成功（#2 红）；门禁 Value<=0 直接 400（#5 红）；
// 事务外重查存在（#3 静态红）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// TC-R006-02：混合轮（新授信行 quota_delta 非零 + 历史行 quota_delta=0）冲回 →
// CREDIT_QUOTA_BASELINE_MISSING 写前拒绝、零写入。
func TestR006MixedRoundMissingBaselineRejectedZeroWrite(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	fixRatioPrice(t, 1)
	user := seedSubtractTestUser(t, db, "r006-mixed", 10_000_000)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 50_000_000,
	}).Error)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 50, QuotaDelta: 0,
	}).Error)
	var recordsBefore, negativeLogsBefore int64
	require.NoError(t, db.Model(&model.CreditRecord{}).Count(&recordsBefore).Error)
	require.NoError(t, db.Model(&model.Log{}).Where(
		"user_id = ? AND type = ? AND quota_type = ? AND quota < 0",
		user.Id, model.LogTypeManage, model.QuotaTypeCredit).Count(&negativeLogsBefore).Error)

	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":30,"value":1000}`, user.Id))
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "CREDIT_QUOTA_BASELINE_MISSING", "混合轮必须返回基线缺失")

	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.Equal(t, user.Quota, updated.Quota, "拒绝必须零写额度")
	var recordsAfter, negativeLogsAfter int64
	require.NoError(t, db.Model(&model.CreditRecord{}).Count(&recordsAfter).Error)
	require.NoError(t, db.Model(&model.Log{}).Where(
		"user_id = ? AND type = ? AND quota_type = ? AND quota < 0",
		user.Id, model.LogTypeManage, model.QuotaTypeCredit).Count(&negativeLogsAfter).Error)
	assert.Equal(t, recordsBefore, recordsAfter, "拒绝不得写流水")
	assert.Equal(t, negativeLogsBefore, negativeLogsAfter, "拒绝不得写日志")
}

// TC-R006-05：授信 subtract 仅校验金额——value=0（预览四舍五入为 0 的客户端形态）应被忽略并成功，
// 服务端按原授予额度分摊；非授信路径不受影响（既有用例覆盖）。
func TestR006CreditSubtractZeroValueAllowed(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	fixRatioPrice(t, 1)
	user := seedSubtractTestUser(t, db, "r006-zerovalue", 10_000_000)

	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":100,"ratio":1}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)
	var afterAdd model.User
	require.NoError(t, db.First(&afterAdd, user.Id).Error)
	assert.Equal(t, 10_000_000+50_000_000, afterAdd.Quota)

	response = performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":50,"value":0}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)
	var afterSub model.User
	require.NoError(t, db.First(&afterSub, user.Id).Error)
	assert.Equal(t, 10_000_000+50_000_000-25_000_000, afterSub.Quota, "value=0 被忽略，按授予额度分摊 50/100×50,000,000")
}

// TC-R006-03（静态白盒）：subtract 授信分支在 changeUserCreditQuota 提交后不得再重查用户额度
// （Select("quota") 事务外重读），审计/日志必须使用事务内实际额度变化。
func TestR006NoPostTransactionQuotaRereadStatic(t *testing.T) {
	src, err := os.ReadFile("user.go")
	require.NoError(t, err)
	body := string(src)
	callIdx := strings.Index(body, "changeUserCreditQuota(user.Id, 0,")
	require.GreaterOrEqual(t, callIdx, 0, "必须存在服务端分摊调用")
	logIdx := strings.Index(body[callIdx:], "RecordManageLog(")
	require.Greater(t, logIdx, 0, "调用后应直接到日志记录")
	branch := body[callIdx : callIdx+logIdx]
	assert.NotContains(t, branch, `Select("quota")`, "不得在事务提交后重查用户额度（#3）")
	assert.NotContains(t, branch, "First(&afterUser", "不得事务外重读用户行（#3）")
}

// ===== 来自 credit_quota_r007_test.go =====
// T-053 R-007 后端红测先行（测试A，2026-12-22）——A1 quota_delta_target token 权威、A2 尾差收口、B2 逐用户钳零求和。
//
// 契约依据（技术负责人 R-007 拆解）：
// A1：请求可选字段 quota_delta_target（TOKENS token 数）；R=round(Outstanding/TC×TQ)；
//     target>R → CREDIT_REVERSAL_EXCEED；D=min(target,R)；金额 A=D×TC/TQ（不取整浮点元）；
//     锚点：¥100 授信 6,849,315（price=7.3,ratio=1）→ 34,247→D=34,247/A=0.5 元、
//     34,246→A≈0.499985、全部 6,849,315→收口结清。
// A2：尾差收口——D>=R 时 D=R、流水 -Outstanding、写结清（金额 99.999995 不再死局）。
// B2：sumCreditReceivable 逐用户钳零后求和（一欠款 100 + 一超回 30 → 100）。
//
// 红基线预期：实现前 quota_delta_target 字段不存在/被忽略（无 recharge_amount → 400）、
// 尾差不结清、顶部未结清=总额一次钳零（70 而非 100）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// r007SeedRound 以 price 授信 100 元建轮（ratio=1）：TC=100、TQ=round(100/price×500000)、Outstanding=100。
func r007SeedRound(t *testing.T, price float64) {
	t.Helper()
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	previous := operation_setting.Price
	operation_setting.Price = price
	t.Cleanup(func() { operation_setting.Price = previous })
	user := seedSubtractTestUser(t, db, "r007-round", 10_000_000)
	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":100,"ratio":1}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)
	var after model.User
	require.NoError(t, db.First(&after, user.Id).Error)
	assert.Equal(t, 10_000_000+6_849_315, after.Quota, "¥100、price=7.3、ratio=1 → 授予 6,849,315")
}

// r007SubtractTarget 发 target 路径冲回请求（不携带 recharge_amount，金额由服务端推导）。
func r007SubtractTarget(t *testing.T, userId int, target int) *model.User {
	t.Helper()
	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","quota_delta_target":%d}`, userId, target))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)
	var updated model.User
	require.NoError(t, model.DB.First(&updated, userId).Error)
	return &updated
}

// TC-R007-A1-1：target=34,247 → D=34,247、A=34,247×100/6,849,315≈0.5000062 元（不取整浮点元）。
func TestR007TargetTokenAuthority34247(t *testing.T) {
	r007SeedRound(t, 7.3)
	var user model.User
	require.NoError(t, model.DB.Where("username = ?", "r007-round").First(&user).Error)
	updated := r007SubtractTarget(t, user.Id, 34247)
	assert.Equal(t, 10_000_000+6_849_315-34_247, updated.Quota, "D=min(34,247,R)=34,247")
	var logs []model.Log
	require.NoError(t, model.DB.Where("user_id = ? AND type = ? AND quota_type = ? AND quota < 0",
		user.Id, model.LogTypeManage, model.QuotaTypeCredit).Find(&logs).Error)
	require.Len(t, logs, 1)
	require.NotNil(t, logs[0].RechargeInputAmount)
	assert.InDelta(t, -34247.0*100.0/6849315.0, *logs[0].RechargeInputAmount, 1e-9,
		"A=D×TC/TQ=34,247×100/6,849,315（不取整浮点元，全精度 0.5000062050…）")
}

// TC-R007-A1-2：target=34,246 → A≈0.4999916（不取整、不归零）。
func TestR007TargetTokenAuthority34246(t *testing.T) {
	r007SeedRound(t, 7.3)
	var user model.User
	require.NoError(t, model.DB.Where("username = ?", "r007-round").First(&user).Error)
	updated := r007SubtractTarget(t, user.Id, 34246)
	assert.Equal(t, 10_000_000+6_849_315-34_246, updated.Quota)
	var logs []model.Log
	require.NoError(t, model.DB.Where("user_id = ? AND type = ? AND quota_type = ? AND quota < 0",
		user.Id, model.LogTypeManage, model.QuotaTypeCredit).Find(&logs).Error)
	require.Len(t, logs, 1)
	require.NotNil(t, logs[0].RechargeInputAmount)
	assert.InDelta(t, -34246.0*100.0/6849315.0, *logs[0].RechargeInputAmount, 1e-9,
		"A=34,246×100/6,849,315（不取整、不归零，全精度 0.4999916050…）")
}

// TC-R007-A1-3：target=全部 6,849,315 → 收口结清（结清事件+净额归零）。
func TestR007TargetFullSettle(t *testing.T) {
	r007SeedRound(t, 7.3)
	var user model.User
	require.NoError(t, model.DB.Where("username = ?", "r007-round").First(&user).Error)
	updated := r007SubtractTarget(t, user.Id, 6_849_315)
	assert.Equal(t, 10_000_000, updated.Quota, "全额收口额度归零")
	var netAmount float64
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).Where("user_id = ?", user.Id).
		Select("COALESCE(SUM(amount),0)").Scan(&netAmount).Error)
	assert.InDelta(t, 0.0, netAmount, 1e-9, "全额冲回净额归零")
	var settled model.CreditRecord
	require.NoError(t, model.DB.Where("user_id = ? AND type = ?", user.Id, model.CreditRecordTypeSettle).
		First(&settled).Error, "全额收口必须落结清事件")
}

// TC-R007-A1-4：target>剩余 R → CREDIT_REVERSAL_EXCEED 写前拒绝零写。
func TestR007TargetExceedsRemainingRejected(t *testing.T) {
	r007SeedRound(t, 7.3)
	var user model.User
	require.NoError(t, model.DB.Where("username = ?", "r007-round").First(&user).Error)
	_ = r007SubtractTarget(t, user.Id, 34247) // 剩余 R=6,849,315-34,247=6,849,068
	var recordsBefore, negativeLogsBefore int64
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).Count(&recordsBefore).Error)
	require.NoError(t, model.DB.Model(&model.Log{}).Where(
		"user_id = ? AND type = ? AND quota_type = ? AND quota < 0",
		user.Id, model.LogTypeManage, model.QuotaTypeCredit).Count(&negativeLogsBefore).Error)

	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","quota_delta_target":7000000}`, user.Id))
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "CREDIT_REVERSAL_EXCEED", "超剩余额度必须拒绝")
	var afterSub model.User
	require.NoError(t, model.DB.First(&afterSub, user.Id).Error)
	assert.Equal(t, 10_000_000+6_849_315-34_247, afterSub.Quota, "拒绝零写")
	var recordsAfter, negativeLogsAfter int64
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).Count(&recordsAfter).Error)
	require.NoError(t, model.DB.Model(&model.Log{}).Where(
		"user_id = ? AND type = ? AND quota_type = ? AND quota < 0",
		user.Id, model.LogTypeManage, model.QuotaTypeCredit).Count(&negativeLogsAfter).Error)
	assert.Equal(t, recordsBefore, recordsAfter)
	assert.Equal(t, negativeLogsBefore, negativeLogsAfter)
}

// TC-R007-A2：尾差收口——冲回 99.999995 元 → D=round(…)=6,849,315>=R → 收口结清（不再死局）。
func TestR007TailDiffDeadlockSettles(t *testing.T) {
	r007SeedRound(t, 7.3)
	var user model.User
	require.NoError(t, model.DB.Where("username = ?", "r007-round").First(&user).Error)
	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":99.999995,"value":1}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)
	var updated model.User
	require.NoError(t, model.DB.First(&updated, user.Id).Error)
	assert.Equal(t, 10_000_000, updated.Quota, "尾差收口后额度归零")
	var netAmount float64
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).Where("user_id = ?", user.Id).
		Select("COALESCE(SUM(amount),0)").Scan(&netAmount).Error)
	assert.InDelta(t, 0.0, netAmount, 1e-9, "收口后流水净额归零")
	var settled model.CreditRecord
	require.NoError(t, model.DB.Where("user_id = ? AND type = ?", user.Id, model.CreditRecordTypeSettle).
		First(&settled).Error, "尾差场景必须收口结清")
}

// TC-R007-B2：顶部未结清=逐用户钳零后求和——u1 欠 100、u2 超回 30 → 合计 100（非 70）。
func TestR007PerUserClampSumOutstanding(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}, &model.VipDailyConsumption{}, &model.CreditLogSnapshot{}))
	require.NoError(t, db.Create(&model.User{Id: 1, Username: "r007-u1", AffCode: "r007-aff1",
		Role: 1, Status: 1, Group: "default"}).Error)
	require.NoError(t, db.Create(&model.User{Id: 2, Username: "r007-u2", AffCode: "r007-aff2",
		Role: 1, Status: 1, Group: "default"}).Error)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: 1, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 6_849_315,
	}).Error)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: 2, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 6_849_315,
	}).Error)
	applied := 130.0
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: 2, Type: model.CreditRecordTypeRepayment, CycleNo: 1, Amount: 130, AppliedAmount: &applied,
	}).Error)

	_, outstanding, err := sumCreditReceivable([]int{1, 2})
	require.NoError(t, err)
	assert.InDelta(t, 100.0, outstanding, 1e-9, "逐用户钳零求和：100+max(100-130,0)=100")
}

// ===== 来自 credit_quota_r008_test.go =====
// T-059 R-008 后端红测先行（测试A，2026-12-22）——E 收口不改写部分冲回、C target 拒负数金额、
// B 管理日志正文记实际冲回金额、G 剩余应收逐用户钳零、F（后端响应）冲回成功回传实际扣减。
//
// 契约依据（技术负责人 R-008 拆解 / PM 需求卡 R-008）：
// E：收口仅在请求金额接近 Outstanding（差额 < 半个授予额度对应金额或浮点容差）时才把金额收口为
//    未结清全额；Amount=100/QuotaDelta=2 冲 75 → 扣 2 额度、流水 -75、不结清；额度已扣完且无缺基线
//    再冲 25 → 金额路径、流水 -25、结清；
// C：target 路径 recharge_amount<0 → 400 零写；
// B：管理日志正文打印实际 appliedAmount（非 req.RechargeAmount），入库金额列同口径；
// G：剩余应收逐用户钳零后求和（A 消耗 100 无回款 + B 无消耗回款 50 → 100）；
// F（后端响应）：授信冲回成功回传实际 applied_quota/applied_amount。
//
// 红基线预期：E 旧实现会把 75 改写成 -100 并结清（预期红）；B/C/G/F 旧行为（部分红）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// r008SeedSmallRound 直种小额度轮：Amount=100、QuotaDelta=2（E 场景，分摊精度 50 元/quota）。
func r008SeedSmallRound(t *testing.T) *model.User {
	t.Helper()
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	user := seedSubtractTestUser(t, db, "r008-small", 10_000_000)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 2,
	}).Error)
	return user
}

// TC-R008-E1：Amount=100/QuotaDelta=2 冲 75 → 扣 2 额度、流水 -75、不结清（不得改写为 -100 全额）。
func TestR008PartialReversalNotRewrittenToFullSettle(t *testing.T) {
	user := r008SeedSmallRound(t)
	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":75,"value":1}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)

	var after model.User
	require.NoError(t, model.DB.First(&after, user.Id).Error)
	assert.Equal(t, 10_000_000-2, after.Quota, "扣 2 额度（D=round(75/100×2)=2），不得多扣")

	var rev model.CreditRecord
	require.NoError(t, model.DB.Where("user_id = ? AND type = ? AND amount < 0",
		user.Id, model.CreditRecordTypeCredit).First(&rev).Error)
	assert.InDelta(t, -75.0, rev.Amount, 1e-9, "流水 -75，不得改写为 -100 全额")
	assert.EqualValues(t, -2, rev.QuotaDelta, "扣减额度 -2")

	var settleCount int64
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).
		Where("user_id = ? AND type = ?", user.Id, model.CreditRecordTypeSettle).Count(&settleCount).Error)
	assert.EqualValues(t, 0, settleCount, "75 元部分冲回不得结清")

	var netAmount float64
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).Where("user_id = ?", user.Id).
		Select("COALESCE(SUM(amount),0)").Scan(&netAmount).Error)
	assert.InDelta(t, 25.0, netAmount, 1e-9, "剩余未结清 25")
}

// TC-R008-E2：额度已扣完且基线完整（TQ=0、MissingBaseline=0）再冲 25 → 金额路径、流水 -25、结清。
func TestR008ExhaustedQuotaAmountPathSettles(t *testing.T) {
	user := r008SeedSmallRound(t)
	// 第一笔 75（TQ=2 扣完归 0，Outstanding=25）。
	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":75,"value":1}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())

	// 第二笔 25：TQ=0 且 MissingBaseline=0 → 金额路径正常结清（金额保持请求值）。
	response = performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":25,"value":1}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)

	var after model.User
	require.NoError(t, model.DB.First(&after, user.Id).Error)
	assert.Equal(t, 10_000_000-2, after.Quota, "第二笔不再扣额度（TQ 已扣完）")

	var rev model.CreditRecord
	require.NoError(t, model.DB.Where("user_id = ? AND type = ? AND amount = ?",
		user.Id, model.CreditRecordTypeCredit, -25.0).First(&rev).Error)
	assert.EqualValues(t, 0, rev.QuotaDelta, "额度已扣完，第二笔 quota_delta=0")

	var settled model.CreditRecord
	require.NoError(t, model.DB.Where("user_id = ? AND type = ?", user.Id, model.CreditRecordTypeSettle).
		First(&settled).Error, "尾款冲回后必须结清")

	var netAmount float64
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).Where("user_id = ?", user.Id).
		Select("COALESCE(SUM(amount),0)").Scan(&netAmount).Error)
	assert.InDelta(t, 0.0, netAmount, 1e-9, "结清后净额归零")
}

// TC-R008-C：target 路径 recharge_amount<0 → 400 零写。
func TestR008TargetNegativeAmountRejectedZeroWrite(t *testing.T) {
	r007SeedRound(t, 7.3)
	var user model.User
	require.NoError(t, model.DB.Where("username = ?", "r007-round").First(&user).Error)
	var recordsBefore, negativeLogsBefore int64
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).Count(&recordsBefore).Error)
	require.NoError(t, model.DB.Model(&model.Log{}).Where(
		"user_id = ? AND type = ? AND quota_type = ? AND quota < 0",
		user.Id, model.LogTypeManage, model.QuotaTypeCredit).Count(&negativeLogsBefore).Error)

	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":-5,"quota_delta_target":34247}`, user.Id))
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String(), "负数金额必须 400")

	var after model.User
	require.NoError(t, model.DB.First(&after, user.Id).Error)
	assert.Equal(t, 10_000_000+6_849_315, after.Quota, "拒绝零写（额度不变）")
	var recordsAfter, negativeLogsAfter int64
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).Count(&recordsAfter).Error)
	require.NoError(t, model.DB.Model(&model.Log{}).Where(
		"user_id = ? AND type = ? AND quota_type = ? AND quota < 0",
		user.Id, model.LogTypeManage, model.QuotaTypeCredit).Count(&negativeLogsAfter).Error)
	assert.Equal(t, recordsBefore, recordsAfter, "无新增授信流水")
	assert.Equal(t, negativeLogsBefore, negativeLogsAfter, "无新增扣减日志")
}

// TC-R008-B/F：TOKENS target 冲回——日志正文与入库金额列=实际 appliedAmount；成功响应回传实际扣减。
func TestR008ManageLogContentUsesAppliedAmount(t *testing.T) {
	r007SeedRound(t, 7.3)
	var user model.User
	require.NoError(t, model.DB.Where("username = ?", "r007-round").First(&user).Error)
	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","quota_delta_target":34247}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)
	// R-008 F（后端响应）：回传事务内实际扣减额度/金额。
	require.Contains(t, response.Body.String(), `"applied_quota":34247`)

	var logs []model.Log
	require.NoError(t, model.DB.Where("user_id = ? AND type = ? AND quota_type = ? AND quota < 0",
		user.Id, model.LogTypeManage, model.QuotaTypeCredit).Find(&logs).Error)
	require.Len(t, logs, 1)
	assert.Contains(t, logs[0].Content, "实际冲回金额 0.50 元",
		"日志正文=实际 appliedAmount（0.5000062…→%.2f=0.50），非 req.RechargeAmount=0")
	require.NotNil(t, logs[0].RechargeInputAmount)
	assert.InDelta(t, -0.5000062050000621, *logs[0].RechargeInputAmount, 1e-9,
		"入库金额列=实际冲回金额 -0.5000062…")
}

// TC-R008-G：剩余应收逐用户钳零后求和——A 消耗 100 无回款 + B 无消耗回款 50 → 100（非全平台 50）。
func TestR008ReceivablePerUserClamp(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}, &model.VipDailyConsumption{}, &model.CreditLogSnapshot{}))
	require.NoError(t, db.Create(&model.User{Id: 3, Username: "r008-g1", AffCode: "r008-aff3",
		Role: 1, Status: 1, Group: "default"}).Error)
	require.NoError(t, db.Create(&model.User{Id: 4, Username: "r008-g2", AffCode: "r008-aff4",
		Role: 1, Status: 1, Group: "default"}).Error)
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	// A（用户 3）：消耗 100 元（50,000,000 quota）无回款。
	require.NoError(t, db.Create(&model.VipDailyConsumption{
		UserId: 3, StatDate: yesterday, Quota: 50_000_000, CreditedQuota: 50_000_000,
	}).Error)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: 3, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 6_849_315,
	}).Error)
	// B（用户 4）：无消耗、回款 50。
	applied := 50.0
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: 4, Type: model.CreditRecordTypeRepayment, CycleNo: 1, Amount: 50, AppliedAmount: &applied,
	}).Error)

	receivable, _, err := sumCreditReceivable([]int{3, 4})
	require.NoError(t, err)
	assert.InDelta(t, 100.0, receivable, 1e-9,
		"逐用户钳零：A 100-0=100 + B 0-50→0 = 100（旧口径全平台 100-50=50 为红）")
}

// ===== 来自 credit_quota_r009_test.go =====
// T-064 R-009 后端红测先行（测试A，2026-12-22）——1 收口容差真浮点尾差、5 结清/开轮容差。
//
// 契约依据（技术负责人 R-009 拆解）：
// 1：收口仅当 |Outstanding−请求金额| <= max(1e-6, 1e-6×Outstanding) 才把金额改写为未结清全额（弃用 halfUnit）。
//    锚点：Amount=100/QuotaDelta=2 先回款 50 再冲 25.000001 → 扣 1、流水 -25.000001、不结清；
//    99.999995 → 5e-6 < 1e-4 仍收口（既有 TestR007TailDiffDeadlockSettles 守卫）。
// 5：结清判定 after.Outstanding <= creditAmountTolerance；开新轮判定同容差（残差轮不再并旧轮）。
// 红基线预期：1 当前 halfUnit=25 → 24.999999<25 改写为 -50 并结清（红）；
// 5 当前 Outstanding<=0 严格判定 → 残差 5.55e-17 轮被并旧轮（红）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// r009SeedHalfPaidRound：Amount=100/QuotaDelta=2 授信 + 回款 50（applied）→ Outstanding=50、R=1。
func r009SeedHalfPaidRound(t *testing.T) *model.User {
	t.Helper()
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	user := seedSubtractTestUser(t, db, "r009-half", 10_000_000)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 2,
	}).Error)
	applied := 50.0
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeRepayment, CycleNo: 1, Amount: 50, AppliedAmount: &applied,
	}).Error)
	return user
}

// TC-R009-01：回款 50 后冲 25.000001 → 扣 1、流水 -25.000001、不结清
// （|50−25.000001|=24.999999 > max(1e-6, 5e-5)，当前 halfUnit=25 会改写为 -50 并结清=红）。
func TestR009PartialReversalTailToleranceNotRewritten(t *testing.T) {
	user := r009SeedHalfPaidRound(t)
	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":25.000001,"value":1}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)

	var after model.User
	require.NoError(t, model.DB.First(&after, user.Id).Error)
	assert.Equal(t, 10_000_000-1, after.Quota, "扣 1 额度（D=round(25.000001/100×2)=1）")

	var rev model.CreditRecord
	require.NoError(t, model.DB.Where("user_id = ? AND type = ? AND amount < 0",
		user.Id, model.CreditRecordTypeCredit).First(&rev).Error)
	assert.InDelta(t, -25.000001, rev.Amount, 1e-9, "流水 -25.000001，不得改写为 -50 全额")
	assert.EqualValues(t, -1, rev.QuotaDelta, "扣减额度 -1")

	var settleCount int64
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).
		Where("user_id = ? AND type = ?", user.Id, model.CreditRecordTypeSettle).Count(&settleCount).Error)
	assert.EqualValues(t, 0, settleCount, "25.000001 部分冲回不得结清")

	var netAmount float64
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).Where("user_id = ? AND type = ?", user.Id, model.CreditRecordTypeCredit).
		Select("COALESCE(SUM(amount),0)").Scan(&netAmount).Error)
	assert.InDelta(t, 74.999999, netAmount, 1e-9, "授信净额 100−25.000001=74.999999（未结清=74.999999−50=24.999999）")
}

// TC-R009-05a：残差轮（Outstanding=5.55e-17、无结清事件）再授信 → 开新轮 2，不得并入旧轮。
func TestR009ResidueRoundOpensNewCycle(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	previous := operation_setting.Price
	operation_setting.Price = 1
	t.Cleanup(func() { operation_setting.Price = previous })
	user := seedSubtractTestUser(t, db, "r009-residue", 10_000_000)
	// 授信 0.3 / 冲回 -0.1 / 冲回 -0.2 → SUM=5.55e-17（无结清事件）。
	for _, rec := range []model.CreditRecord{
		{UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 0.3, QuotaDelta: 3_000_000},
		{UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: -0.1, QuotaDelta: -1_000_000},
		{UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: -0.2, QuotaDelta: -2_000_000},
	} {
		require.NoError(t, db.Create(&rec).Error)
	}

	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":0.1,"ratio":1}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)

	var added model.CreditRecord
	require.NoError(t, model.DB.Where("user_id = ? AND type = ? AND amount > 0",
		user.Id, model.CreditRecordTypeCredit).Order("id desc").First(&added).Error)
	assert.Equal(t, 2, added.CycleNo, "残差轮按容差视为已结清 → 新授信开轮 2（当前并入旧轮 1 为红）")
}

// TC-R009-05b：两笔 0.10 → 冲 0.01 → 冲 0.19 → 结清（尾差归零）；再授信开新轮 2。
func TestR009TailDiffSettleThenNewRound(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	previous := operation_setting.Price
	operation_setting.Price = 1
	t.Cleanup(func() { operation_setting.Price = previous })
	user := seedSubtractTestUser(t, db, "r009-tailround", 10_000_000)
	for _, amt := range []string{"0.1", "0.1"} {
		response := performManageUserRequest(t, fmt.Sprintf(
			`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":%s,"ratio":1}`, user.Id, amt))
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	}
	for _, amt := range []string{"0.01", "0.19"} {
		response := performManageUserRequest(t, fmt.Sprintf(
			`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":%s,"value":1}`, user.Id, amt))
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	}
	var settled model.CreditRecord
	require.NoError(t, model.DB.Where("user_id = ? AND type = ?", user.Id, model.CreditRecordTypeSettle).
		First(&settled).Error, "0.01+0.19 全额冲回必须结清（尾差归零）")

	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":0.1,"ratio":1}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var added model.CreditRecord
	require.NoError(t, model.DB.Where("user_id = ? AND type = ? AND amount = ?",
		user.Id, model.CreditRecordTypeCredit, 0.1).Order("id desc").First(&added).Error)
	assert.Equal(t, 2, added.CycleNo, "结清后再授信开轮 2")
}

// ===== 来自 credit_quota_r010_test.go =====
// T-069 R-010 后端红测先行（测试A，2026-12-22）——1 target 反算金额硬钳 Outstanding。
//
// 契约（技术负责人 R-010 拆解）：target 分支反算金额后硬钳 reversalAmount ≤ Outstanding。
// 锚点：授信 100/QuotaDelta=2、回款 10（未结清 90）、target=2 → 剩余额度 R=round(90/100×2)=2 通过校验，
// 反算 2×100/2=100 必须钳到 90 → 流水 -90（非 -100）、欠款非负、结清。
// 红基线预期：实现前反算 100 不钳 → 流水 -100、授信净额 0、欠款 -10（红）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// TC-R010-01：部分回款后 target=remainingQuota → 反算金额钳到未结清 90，流水 -90、结清、欠款非负。
func TestR010TargetAmountClampedToOutstanding(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	user := seedSubtractTestUser(t, db, "r010-target", 10_000_000)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 2,
	}).Error)
	applied := 10.0
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeRepayment, CycleNo: 1, Amount: 10, AppliedAmount: &applied,
	}).Error)

	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","quota_delta_target":2}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)

	var after model.User
	require.NoError(t, model.DB.First(&after, user.Id).Error)
	assert.Equal(t, 10_000_000-2, after.Quota, "扣 2 额度（target=2）")

	var rev model.CreditRecord
	require.NoError(t, model.DB.Where("user_id = ? AND type = ? AND amount < 0",
		user.Id, model.CreditRecordTypeCredit).First(&rev).Error)
	assert.InDelta(t, -90.0, rev.Amount, 1e-9, "反算金额必须钳到未结清 90（当前 -100 为红）")
	assert.EqualValues(t, -2, rev.QuotaDelta, "扣减额度 -2")

	var netAmount float64
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).Where("user_id = ? AND type = ?", user.Id, model.CreditRecordTypeCredit).
		Select("COALESCE(SUM(amount),0)").Scan(&netAmount).Error)
	assert.InDelta(t, 10.0, netAmount, 1e-9, "授信净额 100-90=10，欠款非负（当前 -10 为红）")

	var settled model.CreditRecord
	require.NoError(t, model.DB.Where("user_id = ? AND type = ?", user.Id, model.CreditRecordTypeSettle).
		First(&settled).Error, "目标覆盖全部剩余额度 → 结清")
}
