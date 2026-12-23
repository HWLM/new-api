// R-012 合并测试文件（测试A，2026-12-23）：由 credit_statement_r005_test.go + credit_statement_r006_test.go 合并而来。
// 两源文件均为外部测试包 controller_test（引用 router），保持外部包避免 import 环；只合并未改断言语义。
package controller_test

import (
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/router"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ===== 来自 credit_statement_r005_test.go =====
// T-043 R-005 后端红测先行（测试A，2026-12-22）：
// GET /api/user/credit/statement —— 授信客户在钱包页自助查看本人账期（只读）。
//
// 契约依据：TASKS-授信.md「R-005 拆解」：
//   - 挂 selfRoute 组（UserAuth），无任何参数、不受理 user_id，userId 取登录身份 → 天然免疫越权；
//   - 响应 {current:{cycle_no,credit,repayment,outstanding}|null, history:[{cycle_no,credit,repayment,outstanding,settled}], has_any}；
//   - 口径=管理员端同套：credit=Σtype1 净授信；repayment=Σtype2 COALESCE(applied_amount,amount)（核销口径）；
//     outstanding<0 钳 0（R-004-4 口径B）；settled=该轮有 type=3；current=未结清且 cycle 最大轮，无则 null；
//     history=全部轮含结清标记；从未授信→空态不报错（has_any=false）。
//
// 实现方式：外部测试包（package controller_test）+ 真实生产路由链（router.SetApiRouter + middleware.UserAuth），
// 不引用尚未实现的 handler 符号（编译安全）；身份=User.access_token 行 + Bearer 头（PAT 路径）。
// 红基线预期：实现前路由不存在 → 全部请求 404（预期红：401/200 断言必失败）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

func r005Setup(t *testing.T) (*gorm.DB, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevMain, prevLog := common.MainDatabaseType(), common.LogDatabaseType()
	prevRedis := common.RedisEnabled
	common.RedisEnabled = false
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	model.DB, model.LOG_DB = db, db

	require.NoError(t, db.AutoMigrate(
		&model.User{}, &model.CreditRecord{}, &model.Log{}, &model.CreditLogSnapshot{},
		&model.VipDailyConsumption{}, &model.Option{},
	))
	engine := gin.New()
	router.SetApiRouter(engine)

	t.Cleanup(func() {
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLog)
		common.RedisEnabled = prevRedis
		_ = sqlDB.Close()
	})
	return db, engine
}

func r005User(t *testing.T, db *gorm.DB, id int, token string) {
	t.Helper()
	at := token
	require.NoError(t, db.Create(&model.User{
		Id: id, Username: fmt.Sprintf("r005-u%d", id), Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AccessToken: &at,
		AffCode: fmt.Sprintf("r005-aff-%d", id),
	}).Error)
}

// r005Credit 种一条授信流水；credit 行补 quota_delta（Price=1 口径），settled 附带结清事件。
func r005Credit(t *testing.T, db *gorm.DB, uid, typ, cycle int, amount float64, applied *float64, settled bool) {
	t.Helper()
	rec := &model.CreditRecord{UserId: uid, Type: typ, CycleNo: cycle, Amount: amount}
	if typ == model.CreditRecordTypeCredit {
		rec.QuotaDelta = int64(amount * 500000)
	}
	if applied != nil {
		rec.AppliedAmount = applied
	}
	require.NoError(t, db.Create(rec).Error)
	if settled {
		k := cycle
		require.NoError(t, db.Create(&model.CreditRecord{
			UserId: uid, Type: model.CreditRecordTypeSettle, CycleNo: cycle, SettleKey: &k,
		}).Error)
	}
}

func r005Get(t *testing.T, engine *gin.Engine, token, query string) (int, map[string]interface{}) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/user/credit/statement"+query, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	var body map[string]interface{}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body), "响应应为 JSON: %s", w.Body.String())
	return w.Code, body
}

// r005Data 取响应中的 data 段（selfRoute 常见包裹为 {success,data}；无则取顶层）。
func r005Data(t *testing.T, body map[string]interface{}) map[string]interface{} {
	t.Helper()
	if d, ok := body["data"].(map[string]interface{}); ok {
		return d
	}
	return body
}

// TC-R005-01：未登录 401（路由挂 UserAuth；实现前 404=红）。
func TestR005CreditStatementUnauthenticated401(t *testing.T) {
	_, engine := r005Setup(t)
	code, _ := r005Get(t, engine, "", "")
	assert.Equal(t, http.StatusUnauthorized, code, "未登录必须 401")
}

// TC-R005-02：本人当前账期与历史账期每轮汇总（口径=管理员端同套）。
// A：轮1 未结清（授信100/回款80 核销→剩余20）；轮2 已结清（授信50/回款50+结清事件）。
// current=轮1（未结清最大轮）；history=两轮含 settled 标记。
func TestR005CreditStatementOwnCurrentAndHistory(t *testing.T) {
	db, engine := r005Setup(t)
	r005User(t, db, 1, "r005-token-a")
	ap80, ap50 := 80.0, 50.0
	r005Credit(t, db, 1, model.CreditRecordTypeCredit, 1, 100, nil, false)
	r005Credit(t, db, 1, model.CreditRecordTypeRepayment, 1, 80, &ap80, false)
	r005Credit(t, db, 1, model.CreditRecordTypeCredit, 2, 50, nil, false)
	r005Credit(t, db, 1, model.CreditRecordTypeRepayment, 2, 50, &ap50, true)

	code, body := r005Get(t, engine, "r005-token-a", "")
	require.Equal(t, http.StatusOK, code, body)
	data := r005Data(t, body)
	assert.EqualValues(t, true, data["has_any"])

	current, ok := data["current"].(map[string]interface{})
	require.True(t, ok, "未结清轮必须存在 current")
	assert.EqualValues(t, 1, current["cycle_no"], "未结清最大轮为 current")
	assert.EqualValues(t, 100, current["credit"])
	assert.EqualValues(t, 80, current["repayment"])
	assert.EqualValues(t, 20, current["outstanding"])

	history, ok := data["history"].([]interface{})
	require.True(t, ok, "history 必须存在")
	require.Len(t, history, 2, "历史账期=全部轮次")
	byCycle := map[float64]map[string]interface{}{}
	for _, h := range history {
		row, _ := h.(map[string]interface{})
		byCycle[row["cycle_no"].(float64)] = row
	}
	r1 := byCycle[1]
	assert.EqualValues(t, 100, r1["credit"])
	assert.EqualValues(t, 80, r1["repayment"])
	assert.EqualValues(t, 20, r1["outstanding"])
	assert.EqualValues(t, false, r1["settled"])
	r2 := byCycle[2]
	assert.EqualValues(t, 50, r2["credit"])
	assert.EqualValues(t, 50, r2["repayment"])
	assert.EqualValues(t, 0, r2["outstanding"])
	assert.EqualValues(t, true, r2["settled"], "结清轮 settled=true 且保留在 history")
}

// TC-R005-03：结清后 current=null、history 保留。
func TestR005CreditStatementSettledOnlyCurrentNull(t *testing.T) {
	db, engine := r005Setup(t)
	r005User(t, db, 1, "r005-token-d")
	ap100 := 100.0
	r005Credit(t, db, 1, model.CreditRecordTypeCredit, 1, 100, nil, false)
	r005Credit(t, db, 1, model.CreditRecordTypeRepayment, 1, 100, &ap100, true)

	code, body := r005Get(t, engine, "r005-token-d", "")
	require.Equal(t, http.StatusOK, code, body)
	data := r005Data(t, body)
	assert.EqualValues(t, true, data["has_any"])
	assert.Nil(t, data["current"], "全部轮已结清 → current=null")
	history, _ := data["history"].([]interface{})
	require.Len(t, history, 1)
	assert.EqualValues(t, true, history[0].(map[string]interface{})["settled"])
}

// TC-R005-04：越权免疫——不受理 user_id 参数，带他人 id 仍返回本人数据。
func TestR005CreditStatementIgnoresUserIdParam(t *testing.T) {
	db, engine := r005Setup(t)
	r005User(t, db, 1, "r005-token-a")
	r005User(t, db, 2, "r005-token-b")
	r005Credit(t, db, 1, model.CreditRecordTypeCredit, 1, 100, nil, false)

	code, body := r005Get(t, engine, "r005-token-a", "?user_id=2")
	require.Equal(t, http.StatusOK, code, body)
	data := r005Data(t, body)
	current, _ := data["current"].(map[string]interface{})
	require.NotNil(t, current, "返回登录人自己的账期，不受 user_id 参数影响")
	assert.EqualValues(t, 1, current["cycle_no"])
	assert.EqualValues(t, 100, current["credit"])
}

// TC-R005-05：从未授信 → 空态不报错（has_any=false、current=null、history 空）。
func TestR005CreditStatementEmptyState(t *testing.T) {
	db, engine := r005Setup(t)
	r005User(t, db, 2, "r005-token-b")

	code, body := r005Get(t, engine, "r005-token-b", "")
	require.Equal(t, http.StatusOK, code, body)
	data := r005Data(t, body)
	assert.EqualValues(t, false, data["has_any"])
	assert.Nil(t, data["current"])
	history, _ := data["history"].([]interface{})
	assert.Empty(t, history)
}

// TC-R005-06：PM 最终裁定（12-22 方案A，与管理员端一致）——current=未结清（无 type3）且
// outstanding>0 的最大轮；超回未结清轮（授信100/回款130，净额≤0、outstanding 钳 0）
// 不进 current（返回 null），仍保留在 history 且 outstanding=0。
func TestR005CreditStatementOverRepaymentClampedZero(t *testing.T) {
	db, engine := r005Setup(t)
	r005User(t, db, 3, "r005-token-c")
	ap130 := 130.0
	r005Credit(t, db, 3, model.CreditRecordTypeCredit, 1, 100, nil, false)
	r005Credit(t, db, 3, model.CreditRecordTypeRepayment, 1, 130, &ap130, false)

	code, body := r005Get(t, engine, "r005-token-c", "")
	require.Equal(t, http.StatusOK, code, body)
	data := r005Data(t, body)
	assert.EqualValues(t, true, data["has_any"])
	assert.Nil(t, data["current"], "超回未结清轮（净额≤0）不进 current（方案A）")
	history, _ := data["history"].([]interface{})
	require.Len(t, history, 1)
	row := history[0].(map[string]interface{})
	assert.EqualValues(t, 100, row["credit"])
	assert.EqualValues(t, 130, row["repayment"])
	assert.EqualValues(t, 0, row["outstanding"], "超回未结清按口径B 钳 0 展示，不得为负")
	assert.EqualValues(t, false, row["settled"])
}

// TC-R005-07：他人数据不可取——B 的响应不出现 A 的账期数据（history 空）。
func TestR005CreditStatementNoCrossUserLeak(t *testing.T) {
	db, engine := r005Setup(t)
	r005User(t, db, 1, "r005-token-a")
	r005User(t, db, 2, "r005-token-b")
	r005Credit(t, db, 1, model.CreditRecordTypeCredit, 1, 100, nil, false)

	code, body := r005Get(t, engine, "r005-token-b", "")
	require.Equal(t, http.StatusOK, code, body)
	data := r005Data(t, body)
	assert.EqualValues(t, false, data["has_any"], "B 无授信，不得看到 A 的数据")
	history, _ := data["history"].([]interface{})
	assert.Empty(t, history)
}

// ===== 来自 credit_statement_r006_test.go =====
// T-048 R-006 后端红测（测试A，2026-12-22）——#6 授信账期历史过滤 cycle_no=0。
//
// 契约依据（技术负责人 R-006 拆解）：model/credit_statement.go 历史账期过滤
// cycle_no=0（v4 之前未归轮行），不再显示「第 0 期」；current 口径不变（方案A）。
//
// 红基线预期：实现前 history 包含 cycle_no=0 行（预期红）。
// 复用 credit_statement_r005_test.go 的 r005* harness（同 package controller_test）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// TC-R006-06a：混合用户（cycle0 历史行 + cycle1 当前轮）→ history 只含 cycle1，无「第 0 期」。
func TestR006StatementFiltersCycleZeroHistory(t *testing.T) {
	db, engine := r005Setup(t)
	r005User(t, db, 1, "r006-token-a")
	r005Credit(t, db, 1, model.CreditRecordTypeCredit, 0, 100, nil, false)
	r005Credit(t, db, 1, model.CreditRecordTypeCredit, 1, 100, nil, false)
	ap20 := 20.0
	r005Credit(t, db, 1, model.CreditRecordTypeRepayment, 1, 20, &ap20, false)

	code, body := r005Get(t, engine, "r006-token-a", "")
	require.Equal(t, http.StatusOK, code, body)
	data := r005Data(t, body)
	assert.EqualValues(t, true, data["has_any"])
	current, _ := data["current"].(map[string]interface{})
	require.NotNil(t, current)
	assert.EqualValues(t, 1, current["cycle_no"])
	history, _ := data["history"].([]interface{})
	require.Len(t, history, 1, "历史账期必须过滤 cycle_no=0 行")
	assert.EqualValues(t, 1, history[0].(map[string]interface{})["cycle_no"])
	assert.EqualValues(t, 80, history[0].(map[string]interface{})["outstanding"])
}

// TC-R006-06b：仅 cycle0 历史行的用户 → history 空、current=null（has_any 仍 true）。
func TestR006StatementCycleZeroOnlyUser(t *testing.T) {
	db, engine := r005Setup(t)
	r005User(t, db, 2, "r006-token-b")
	r005Credit(t, db, 2, model.CreditRecordTypeCredit, 0, 100, nil, false)

	code, body := r005Get(t, engine, "r006-token-b", "")
	require.Equal(t, http.StatusOK, code, body)
	data := r005Data(t, body)
	assert.EqualValues(t, true, data["has_any"], "存在授信行则 has_any=true（空态口径不变）")
	assert.Nil(t, data["current"], "仅 cycle0 行无当前轮")
	history, _ := data["history"].([]interface{})
	assert.Empty(t, history, "历史账期不得包含第 0 期")
}
