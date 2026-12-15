package controller

// BUG-056 独立红队复核（测试B，2026-12-12）。
//
// 主用例（全成/非法回滚/RootAuth/幂等）由测试A 的
// controller/pricing_group_batch_test.go 持有；本文件只覆盖攻击面，独立夹具、
// 独立 helper，不修改测试A 文件与生产代码：
//   a) 字段类型混淆（数字/数组/null/超长/非法 JSON）→ 400 且四键全不动；
//   b) 事务中途失败注入（逐键 SQLite trigger 注入）→ 500 且四键整体回滚；
//   c) 并发两批不同快照 → 最终必须是一整批，不允许两批混合；
//   d) 请求形状：空 body/缺键/未知键/重复键名/缺 Content-Type，按实现契约断言；
//   e) RootAuth 旁路：伪造 Bearer、cookie、X-Access-Token、双 header、禁用/降级 root。
//
// 被测契约（读代码确认，不猜）：
//   - 路由 PUT /api/option/legacy-group-batch + middleware.RootAuth（只读 Authorization）。
//   - controller/pricing_group_batch.go: 四字段 binding:"required"，随后
//     CheckGroupRatio（可反序列化且 >=0）→ UserUsableGroups 可反序列化 map[string]string
//     → TopupGroupRatio 可反序列化 map[string]float64 → CheckUserGroupVisibleGroups
//     （键非空、组名非空、组内去重）→ model.UpdateOptionsBulk（单事务 + 提交后逐键派发）。
//   - model.UpdateOptionsBulk: 事务失败则整体回滚且不触碰内存；事务成功后逐键
//     updateOptionMap（逐键加锁，非整体原子）。

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	rtKeyGroupRatio    = "GroupRatio"
	rtKeyUsableGroups  = "UserUsableGroups"
	rtKeyTopupRatio    = "TopupGroupRatio"
	rtKeyVisibleGroups = "group_ratio_setting.user_group_visible_groups"
)

var rtAllKeys = []string{rtKeyGroupRatio, rtKeyUsableGroups, rtKeyTopupRatio, rtKeyVisibleGroups}

// rtOldValues 是每个用例的基线四键值；所有「拒绝/回滚」断言都要求读回这份全等。
var rtOldValues = map[string]string{
	rtKeyGroupRatio:    `{"default":1}`,
	rtKeyUsableGroups:  `{"default":"默认"}`,
	rtKeyTopupRatio:    `{"default":1}`,
	rtKeyVisibleGroups: `{"default":["default"]}`,
}

// rtSnapshot 是四份旧运行时配置的结构化快照，用于深比较内存是否被部分派发。
type rtSnapshot struct {
	GroupRatio map[string]float64
	Usable     map[string]string
	Topup      map[string]float64
	Visible    map[string][]string
}

// setupRedTeamBatchDB 独立内存 SQLite 夹具（users/options/logs 三表），
// 并保存/恢复全局运行时状态，保证与测试A 的用例互不串扰。
func setupRedTeamBatchDB(t *testing.T) *gorm.DB {
	t.Helper()

	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousMainType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	previousRedis := common.RedisEnabled
	previousOptionMap := common.OptionMap
	previousGroupRatio := ratio_setting.GroupRatio2JSONString()
	previousUsableGroups := setting.UserUsableGroups2JSONString()
	previousTopupRatio := common.TopupGroupRatio2JSONString()
	previousVisibleGroups := ratio_setting.UserGroupVisibleGroups2JSONString()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMainType, previousLogType)
		common.RedisEnabled = previousRedis
		common.OptionMapRWMutex.Lock()
		common.OptionMap = previousOptionMap
		common.OptionMapRWMutex.Unlock()
		_ = ratio_setting.UpdateGroupRatioByJSONString(previousGroupRatio)
		_ = setting.UpdateUserUsableGroupsByJSONString(previousUsableGroups)
		_ = common.UpdateTopupGroupRatioByJSONString(previousTopupRatio)
		_ = ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(previousVisibleGroups)
		model.InitColumnRefs()
		model.InvalidatePricingCache()
	})
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	model.InitColumnRefs()

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared&_pragma=busy_timeout(5000)",
		strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	// SQLite 内存 shared-cache 多连接并发写会直接报 SQLITE_DEADLOCK（不是接口缺陷）。
	// 并发用例改为单连接串行化 DB 写：仍保留「事务提交后逐键派发内存」的交错窗口，
	// 但不可验证 DB 级并发写交错（生产 MySQL/PG 未验，见交付限制）。
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	model.DB = db
	model.LOG_DB = db

	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Option{}, &model.Log{}, &model.PricingGroup{}, &model.UserPricingGroup{}))
	model.InitOptionMap()
	model.InvalidatePricingCache()

	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func rtSeedOptionRows(t *testing.T, db *gorm.DB, values map[string]string) {
	t.Helper()
	for key, value := range values {
		require.NoError(t, db.Create(&model.Option{Key: key, Value: value}).Error)
	}
}

// rtResetOptionRows 把四键覆盖回指定值（并发用例每轮复位）。
func rtResetOptionRows(t *testing.T, db *gorm.DB, values map[string]string) {
	t.Helper()
	for key, value := range values {
		require.NoError(t, db.Model(&model.Option{}).Where("key = ?", key).Update("value", value).Error)
	}
	rtResetRuntime(t, values)
}

// rtResetRuntime 重置四份旧运行时 map，避免用例间残留。
func rtResetRuntime(t *testing.T, values map[string]string) {
	t.Helper()
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(values[rtKeyGroupRatio]))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(values[rtKeyUsableGroups]))
	require.NoError(t, common.UpdateTopupGroupRatioByJSONString(values[rtKeyTopupRatio]))
	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(values[rtKeyVisibleGroups]))
}

// rtOptionValues 返回四键当前 DB 值（不存在记 ""）。
func rtOptionValues(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	result := make(map[string]string, len(rtAllKeys))
	for _, key := range rtAllKeys {
		var option model.Option
		err := db.Where("key = ?", key).First(&option).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			result[key] = ""
			continue
		}
		require.NoError(t, err)
		result[key] = option.Value
	}
	return result
}

func rtOptionRowCount(t *testing.T, db *gorm.DB, key string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, db.Model(&model.Option{}).Where("key = ?", key).Count(&count).Error)
	return count
}

func rtSeedUser(t *testing.T, db *gorm.DB, id int, username string, status int, role int, token string) {
	t.Helper()
	require.NoError(t, db.Create(&model.User{
		Id:          id,
		Username:    username,
		Role:        role,
		Status:      status,
		AccessToken: &token,
	}).Error)
}

func rtNewRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.PUT("/api/option/legacy-group-batch", middleware.RootAuth(), BatchUpdateLegacyGroupOptions)
	return router
}

// rtDoBatchRaw 走真实路由发一次批量保存请求；不依赖 *testing.T，可在 goroutine 中调用。
func rtDoBatchRaw(router *gin.Engine, accessToken, body string) (int, []byte) {
	req := httptest.NewRequest(http.MethodPut, "/api/option/legacy-group-batch", strings.NewReader(body))
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w.Code, w.Body.Bytes()
}

// rtDoBatchWith 允许用例自定义请求头（旁路场景）。
func rtDoBatchWith(router *gin.Engine, body string, configure func(*http.Request)) (int, []byte) {
	req := httptest.NewRequest(http.MethodPut, "/api/option/legacy-group-batch", strings.NewReader(body))
	if configure != nil {
		configure(req)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w.Code, w.Body.Bytes()
}

func rtCall(t *testing.T, router *gin.Engine, accessToken, body string) (int, map[string]interface{}) {
	t.Helper()
	code, raw := rtDoBatchRaw(router, accessToken, body)
	var resp map[string]interface{}
	if len(raw) > 0 {
		require.NoError(t, common.Unmarshal(raw, &resp))
	}
	return code, resp
}

// rtPayload 把四个内层 JSON 字符串组装为请求体。
func rtPayload(groupRatio, usableGroups, topupRatio, visibleGroups string) string {
	encode := func(v string) string {
		raw, err := common.Marshal(v)
		if err != nil {
			panic(err)
		}
		return string(raw)
	}
	return fmt.Sprintf(`{"GroupRatio":%s,"UserUsableGroups":%s,"TopupGroupRatio":%s,"UserGroupVisibleGroups":%s}`,
		encode(groupRatio), encode(usableGroups), encode(topupRatio), encode(visibleGroups))
}

// rtValidPayload 返回一份四字段全部合法的载荷。
func rtValidPayload() string {
	return rtPayload(
		`{"default":1,"vip":1.5}`,
		`{"default":"默认","vip":"VIP"}`,
		`{"default":1.2}`,
		`{"default":["default","vip"]}`,
	)
}

// rtRuntimeSnapshot 读取四份旧运行时 map 的结构化快照。
func rtRuntimeSnapshot(t *testing.T) rtSnapshot {
	t.Helper()
	var snap rtSnapshot
	require.NoError(t, common.UnmarshalJsonStr(ratio_setting.GroupRatio2JSONString(), &snap.GroupRatio))
	require.NoError(t, common.UnmarshalJsonStr(setting.UserUsableGroups2JSONString(), &snap.Usable))
	require.NoError(t, common.UnmarshalJsonStr(common.TopupGroupRatio2JSONString(), &snap.Topup))
	require.NoError(t, common.UnmarshalJsonStr(ratio_setting.UserGroupVisibleGroups2JSONString(), &snap.Visible))
	return snap
}

// rtDBSnapshot 读取四键 DB 值并解析为结构化快照。
func rtDBSnapshot(t *testing.T, db *gorm.DB) rtSnapshot {
	t.Helper()
	values := rtOptionValues(t, db)
	var snap rtSnapshot
	require.NoError(t, common.UnmarshalJsonStr(values[rtKeyGroupRatio], &snap.GroupRatio))
	require.NoError(t, common.UnmarshalJsonStr(values[rtKeyUsableGroups], &snap.Usable))
	require.NoError(t, common.UnmarshalJsonStr(values[rtKeyTopupRatio], &snap.Topup))
	require.NoError(t, common.UnmarshalJsonStr(values[rtKeyVisibleGroups], &snap.Visible))
	return snap
}

func rtSnapshotFromPayload(t *testing.T, groupRatio, usableGroups, topupRatio, visibleGroups string) rtSnapshot {
	t.Helper()
	var snap rtSnapshot
	require.NoError(t, common.UnmarshalJsonStr(groupRatio, &snap.GroupRatio))
	require.NoError(t, common.UnmarshalJsonStr(usableGroups, &snap.Usable))
	require.NoError(t, common.UnmarshalJsonStr(topupRatio, &snap.Topup))
	require.NoError(t, common.UnmarshalJsonStr(visibleGroups, &snap.Visible))
	return snap
}

// rtAssertKeysUntouched 断言四键 DB 值与运行时内存都保持基线，且每键单行。
func rtAssertKeysUntouched(t *testing.T, db *gorm.DB, beforeValues map[string]string, beforeRuntime rtSnapshot) {
	t.Helper()
	got := rtOptionValues(t, db)
	for _, key := range rtAllKeys {
		assert.Equal(t, beforeValues[key], got[key], "键 %s 必须保持基线值（不得部分写入）", key)
		assert.EqualValues(t, 1, rtOptionRowCount(t, db, key), "键 %s 必须保持单行", key)
	}
	assert.Equal(t, beforeRuntime, rtRuntimeSnapshot(t), "运行时四份 map 不得被部分派发")
}

// TestBug056BatchRedTeam 五类攻击面。每个子测试独立建库、独立用户，失败信息带复现输入。
func TestBug056BatchRedTeam(t *testing.T) {
	t.Run("A_TypeConfusion", func(t *testing.T) {
		base := `{"GroupRatio":"{\"default\":1}","UserUsableGroups":"{\"default\":\"默认\"}","TopupGroupRatio":"{\"default\":1}","UserGroupVisibleGroups":"{\"default\":[\"default\"]}"}`
		longIllegal := strings.Repeat("x", 256*1024)
		// 每例只替换一个字段，其余保持合法，确保拒绝原因可归因。
		type tc struct {
			name string
			body string
		}
		cases := []tc{
			{"GroupRatio 数字", `{"GroupRatio":1.5,"UserUsableGroups":"{}","TopupGroupRatio":"{}","UserGroupVisibleGroups":"{}"}`},
			{"GroupRatio 数组", `{"GroupRatio":[1],"UserUsableGroups":"{}","TopupGroupRatio":"{}","UserGroupVisibleGroups":"{}"}`},
			{"GroupRatio null", `{"GroupRatio":null,"UserUsableGroups":"{}","TopupGroupRatio":"{}","UserGroupVisibleGroups":"{}"}`},
			{"GroupRatio 超长非法串", `{"GroupRatio":"` + longIllegal + `","UserUsableGroups":"{}","TopupGroupRatio":"{}","UserGroupVisibleGroups":"{}"}`},
			{"UserUsableGroups 数字", `{"GroupRatio":"{}","UserUsableGroups":2,"TopupGroupRatio":"{}","UserGroupVisibleGroups":"{}"}`},
			{"UserUsableGroups 数组", `{"GroupRatio":"{}","UserUsableGroups":[],"TopupGroupRatio":"{}","UserGroupVisibleGroups":"{}"}`},
			{"UserUsableGroups null", `{"GroupRatio":"{}","UserUsableGroups":null,"TopupGroupRatio":"{}","UserGroupVisibleGroups":"{}"}`},
			{"UserUsableGroups 值为数字", `{"GroupRatio":"{}","UserUsableGroups":"{\"default\":1}","TopupGroupRatio":"{}","UserGroupVisibleGroups":"{}"}`},
			{"UserUsableGroups 超长非法串", `{"GroupRatio":"{}","UserUsableGroups":"` + longIllegal + `","TopupGroupRatio":"{}","UserGroupVisibleGroups":"{}"}`},
			{"TopupGroupRatio 数字", `{"GroupRatio":"{}","UserUsableGroups":"{}","TopupGroupRatio":1,"UserGroupVisibleGroups":"{}"}`},
			{"TopupGroupRatio 数组", `{"GroupRatio":"{}","UserUsableGroups":"{}","TopupGroupRatio":[1],"UserGroupVisibleGroups":"{}"}`},
			{"TopupGroupRatio null", `{"GroupRatio":"{}","UserUsableGroups":"{}","TopupGroupRatio":null,"UserGroupVisibleGroups":"{}"}`},
			{"TopupGroupRatio 值为字符串", `{"GroupRatio":"{}","UserUsableGroups":"{}","TopupGroupRatio":"{\"default\":\"abc\"}","UserGroupVisibleGroups":"{}"}`},
			{"UserGroupVisibleGroups 数字", `{"GroupRatio":"{}","UserUsableGroups":"{}","TopupGroupRatio":"{}","UserGroupVisibleGroups":3}`},
			{"UserGroupVisibleGroups 数组", `{"GroupRatio":"{}","UserUsableGroups":"{}","TopupGroupRatio":"{}","UserGroupVisibleGroups":[]}`},
			{"UserGroupVisibleGroups null", `{"GroupRatio":"{}","UserUsableGroups":"{}","TopupGroupRatio":"{}","UserGroupVisibleGroups":null}`},
			{"UserGroupVisibleGroups 非法 JSON", `{"GroupRatio":"{}","UserUsableGroups":"{}","TopupGroupRatio":"{}","UserGroupVisibleGroups":"not-json"}`},
			{"UserGroupVisibleGroups 重复组", `{"GroupRatio":"{}","UserUsableGroups":"{}","TopupGroupRatio":"{}","UserGroupVisibleGroups":"{\"u\":[\"a\",\"a\"]}"}`},
			{"UserGroupVisibleGroups 空组名", `{"GroupRatio":"{}","UserUsableGroups":"{}","TopupGroupRatio":"{}","UserGroupVisibleGroups":"{\"u\":[\"\"]}"}`},
			{"四字段全非法", `{"GroupRatio":0,"UserUsableGroups":0,"TopupGroupRatio":0,"UserGroupVisibleGroups":0}`},
			{"合法四字段基线对照", base},
		}

		for _, c := range cases {
			c := c
			t.Run(c.name, func(t *testing.T) {
				db := setupRedTeamBatchDB(t)
				router := rtNewRouter()
				rtSeedUser(t, db, 820001, "qa056-rt-root", common.UserStatusEnabled, common.RoleRootUser, "qa056rtpat001")
				rtSeedOptionRows(t, db, rtOldValues)
				beforeRuntime := rtRuntimeSnapshot(t)
				beforeValues := rtOptionValues(t, db)

				code, resp := rtCall(t, router, "qa056rtpat001", c.body)

				if c.name == "合法四字段基线对照" {
					require.Equal(t, http.StatusOK, code, "合法基线应 200：%v", resp)
					return
				}
				require.Equal(t, http.StatusBadRequest, code, "类型混淆/非法值必须 400，而非 %d：%v", code, resp)
				assert.Equal(t, false, resp["success"], "响应应 success=false")
				rtAssertKeysUntouched(t, db, beforeValues, beforeRuntime)
			})
		}
	})

	// b) 事务中途失败注入：对四个键分别制造 UPDATE/INSERT 失败，断言整体回滚。
	t.Run("B_TransactionInjectedFailure", func(t *testing.T) {
		for _, failKey := range rtAllKeys {
			failKey := failKey
			t.Run("注入失败于_"+failKey, func(t *testing.T) {
				db := setupRedTeamBatchDB(t)
				router := rtNewRouter()
				rtSeedUser(t, db, 820002, "qa056-rt-root2", common.UserStatusEnabled, common.RoleRootUser, "qa056rtpat002")
				rtSeedOptionRows(t, db, rtOldValues)
				beforeRuntime := rtRuntimeSnapshot(t)
				beforeValues := rtOptionValues(t, db)

				// SQLite trigger：任意写该键的语句直接 ABORT，模拟事务中途 DB 写失败。
				quoted := strings.ReplaceAll(failKey, "'", "''")
				require.NoError(t, db.Exec(fmt.Sprintf(
					`CREATE TRIGGER rt_inject_upd BEFORE UPDATE OF value ON options WHEN NEW.key = '%s' BEGIN SELECT RAISE(ABORT, 'redteam injected failure'); END;`, quoted)).Error)
				require.NoError(t, db.Exec(fmt.Sprintf(
					`CREATE TRIGGER rt_inject_ins BEFORE INSERT ON options WHEN NEW.key = '%s' BEGIN SELECT RAISE(ABORT, 'redteam injected failure'); END;`, quoted)).Error)
				t.Cleanup(func() {
					_ = db.Exec(`DROP TRIGGER IF EXISTS rt_inject_upd`).Error
					_ = db.Exec(`DROP TRIGGER IF EXISTS rt_inject_ins`).Error
				})

				code, resp := rtCall(t, router, "qa056rtpat002", rtValidPayload())

				require.Equal(t, http.StatusInternalServerError, code, "DB 写失败必须 500，而非 %d：%v", code, resp)
				assert.Equal(t, false, resp["success"], "响应应 success=false")
				rtAssertKeysUntouched(t, db, beforeValues, beforeRuntime)
			})
		}
	})

	// c) 并发两批不同快照：最终必须是完整一批；DB 与运行时必须一致。
	t.Run("C_ConcurrentTwoBatches", func(t *testing.T) {
		db := setupRedTeamBatchDB(t)
		router := rtNewRouter()
		rtSeedUser(t, db, 820003, "qa056-rt-root3", common.UserStatusEnabled, common.RoleRootUser, "qa056rtpat003")
		rtSeedOptionRows(t, db, rtOldValues)
		rtResetRuntime(t, rtOldValues)

		const (
			payloadAGroup   = `{"default":1,"vip":2}`
			payloadAUsable  = `{"default":"默认","vip":"VIP-A"}`
			payloadATopup   = `{"default":2}`
			payloadAVisible = `{"default":["default","vip"]}`
			payloadBGroup   = `{"default":1,"vip":3}`
			payloadBUsable  = `{"default":"默认","vip":"VIP-B"}`
			payloadBTopup   = `{"default":3}`
			payloadBVisible = `{"default":["default","svip"]}`
		)
		payloadA := rtPayload(payloadAGroup, payloadAUsable, payloadATopup, payloadAVisible)
		payloadB := rtPayload(payloadBGroup, payloadBUsable, payloadBTopup, payloadBVisible)
		wantA := rtSnapshotFromPayload(t, payloadAGroup, payloadAUsable, payloadATopup, payloadAVisible)
		wantB := rtSnapshotFromPayload(t, payloadBGroup, payloadBUsable, payloadBTopup, payloadBVisible)

		const rounds = 12
		for i := 0; i < rounds; i++ {
			rtResetOptionRows(t, db, rtOldValues)

			var wg sync.WaitGroup
			var codeA, codeB int
			var bodyA, bodyB []byte
			wg.Add(2)
			go func() {
				defer wg.Done()
				codeA, bodyA = rtDoBatchRaw(router, "qa056rtpat003", payloadA)
			}()
			go func() {
				defer wg.Done()
				codeB, bodyB = rtDoBatchRaw(router, "qa056rtpat003", payloadB)
			}()
			wg.Wait()

			require.Equalf(t, http.StatusOK, codeA, "第 %d 轮 A 请求失败：%s", i, string(bodyA))
			require.Equalf(t, http.StatusOK, codeB, "第 %d 轮 B 请求失败：%s", i, string(bodyB))

			dbSnap := rtDBSnapshot(t, db)
			okA := reflect.DeepEqual(dbSnap, wantA)
			okB := reflect.DeepEqual(dbSnap, wantB)
			require.Truef(t, okA || okB,
				"第 %d 轮最终 DB 必须是完整一批，实际出现混合/缺失：%+v（A=%+v B=%+v）", i, dbSnap, wantA, wantB)

			memSnap := rtRuntimeSnapshot(t)
			assert.Equalf(t, dbSnap, memSnap, "第 %d 轮运行时内存与 DB 必须同批同值（存在 Lost Update/内存混合）", i)
		}
	})

	// d) 请求形状：按 controller 实现读出的契约断言（不猜）。
	t.Run("D_RequestShape", func(t *testing.T) {
		type tc struct {
			name       string
			body       string
			wantCode   int
			checkAfter func(t *testing.T, db *gorm.DB)
		}
		valid := rtValidPayload()
		cases := []tc{
			{"空 body", "", http.StatusBadRequest, nil},
			{"空对象", "{}", http.StatusBadRequest, nil},
			{"顶层数组", "[]", http.StatusBadRequest, nil},
			{"缺 GroupRatio", rtPayload("", `{"default":"默认"}`, `{"default":1}`, `{"default":["default"]}`), http.StatusBadRequest, nil},
			{"缺 UserUsableGroups", rtPayload(`{"default":1}`, "", `{"default":1}`, `{"default":["default"]}`), http.StatusBadRequest, nil},
			{"缺 UserGroupVisibleGroups", rtPayload(`{"default":1}`, `{"default":"默认"}`, `{"default":1}`, ""), http.StatusBadRequest, nil},
			{"多未知键", `{"GroupRatio":"{\"default\":2}","UserUsableGroups":"{\"default\":\"新\"}","TopupGroupRatio":"{\"default\":2}","UserGroupVisibleGroups":"{\"default\":[\"default\"]}","Extra":"x","Nested":{"a":1}}`, http.StatusOK,
				func(t *testing.T, db *gorm.DB) {
					var count int64
					require.NoError(t, db.Model(&model.Option{}).Where("key IN ?", []string{"Extra", "Nested"}).Count(&count).Error)
					assert.Zero(t, count, "未知键不得落库")
					assert.Equal(t, `{"default":2}`, rtOptionValues(t, db)[rtKeyGroupRatio])
				}},
			{"重复键名（后者胜出）", `{"GroupRatio":"{\"default\":1}","GroupRatio":"{\"default\":2}","UserUsableGroups":"{\"default\":\"默认\"}","TopupGroupRatio":"{\"default\":1}","UserGroupVisibleGroups":"{\"default\":[\"default\"]}"}`, http.StatusOK,
				func(t *testing.T, db *gorm.DB) {
					assert.Equal(t, `{"default":2}`, rtOptionValues(t, db)[rtKeyGroupRatio], "Go JSON 后者覆盖：契约应为最后一个值")
				}},
			{"合法但缺 Content-Type", valid, http.StatusOK, nil},
			{"超大非法 body", `{"GroupRatio":"` + strings.Repeat("y", 512*1024) + `","UserUsableGroups":"{}","TopupGroupRatio":"{}","UserGroupVisibleGroups":"{}"}`, http.StatusBadRequest, nil},
		}

		for _, c := range cases {
			c := c
			t.Run(c.name, func(t *testing.T) {
				db := setupRedTeamBatchDB(t)
				router := rtNewRouter()
				rtSeedUser(t, db, 820004, "qa056-rt-root4", common.UserStatusEnabled, common.RoleRootUser, "qa056rtpat004")
				rtSeedOptionRows(t, db, rtOldValues)
				beforeRuntime := rtRuntimeSnapshot(t)
				beforeValues := rtOptionValues(t, db)

				var code int
				var raw []byte
				if c.name == "合法但缺 Content-Type" {
					code, raw = rtDoBatchWith(router, c.body, func(req *http.Request) {
						req.Header.Set("Authorization", "Bearer qa056rtpat004")
					})
				} else {
					code, raw = rtDoBatchRaw(router, "qa056rtpat004", c.body)
				}
				assert.Equalf(t, c.wantCode, code, "响应码不符，响应体=%s", string(raw))

				if c.wantCode != http.StatusOK {
					assert.Equal(t, false, rtDecodeResp(t, raw)["success"], "拒绝响应应 success=false")
					rtAssertKeysUntouched(t, db, beforeValues, beforeRuntime)
					return
				}
				if c.checkAfter != nil {
					c.checkAfter(t, db)
				}
			})
		}

		// 观察项（不判 FAIL）：超长但合法的键名没有长度上限，会被接受并落库。
		t.Run("超长合法键名实际行为", func(t *testing.T) {
			db := setupRedTeamBatchDB(t)
			router := rtNewRouter()
			rtSeedUser(t, db, 820005, "qa056-rt-root5", common.UserStatusEnabled, common.RoleRootUser, "qa056rtpat005")
			rtSeedOptionRows(t, db, rtOldValues)

			hugeKey := strings.Repeat("k", 4096)
			body := rtPayload(`{"`+hugeKey+`":1}`, `{"default":"默认"}`, `{"default":1}`, `{"default":["default"]}`)
			code, raw := rtDoBatchRaw(router, "qa056rtpat005", body)
			t.Logf("超长合法键名（4096 字符）实际行为：code=%d body=%s", code, string(raw))
			assert.Contains(t, []int{http.StatusOK, http.StatusBadRequest}, code)
			if code == http.StatusOK {
				assert.Contains(t, rtOptionValues(t, db)[rtKeyGroupRatio], hugeKey, "200 时应原样落库（无长度上限观察项）")
			}
		})
	})

	// e) RootAuth 旁路：伪造/旁路凭据必须拒绝，且四键不得被改动。
	t.Run("E_RootAuthBypass", func(t *testing.T) {
		body := rtValidPayload()
		type tc struct {
			name       string
			seed       func(t *testing.T, db *gorm.DB) string // 返回可用的合法 token（无则空）
			configure  func(req *http.Request, token string)
			wantCode   int
			skipRepair bool
		}
		cases := []tc{
			{"无任何凭据", func(t *testing.T, db *gorm.DB) string { return "" }, nil, http.StatusUnauthorized, false},
			{"伪造 Bearer token", func(t *testing.T, db *gorm.DB) string { return "" }, func(req *http.Request, _ string) {
				req.Header.Set("Authorization", "Bearer forged-token-000")
			}, http.StatusUnauthorized, false},
			{"超长伪造 Bearer", func(t *testing.T, db *gorm.DB) string { return "" }, func(req *http.Request, _ string) {
				req.Header.Set("Authorization", "Bearer "+strings.Repeat("z", 4*1024))
			}, http.StatusUnauthorized, false},
			{"仅 cookie 无 header", func(t *testing.T, db *gorm.DB) string { return "" }, func(req *http.Request, _ string) {
				req.Header.Set("Cookie", "session=forged-session; token=forged-token")
			}, http.StatusUnauthorized, false},
			{"X-Access-Token 旁路", func(t *testing.T, db *gorm.DB) string {
				rtSeedUser(t, db, 820011, "qa056-rt-root11", common.UserStatusEnabled, common.RoleRootUser, "qa056rtpat011")
				return "qa056rtpat011"
			}, func(req *http.Request, token string) {
				req.Header.Set("X-Access-Token", token)
			}, http.StatusUnauthorized, false},
			{"admin 凭据", func(t *testing.T, db *gorm.DB) string {
				rtSeedUser(t, db, 820012, "qa056-rt-admin", common.UserStatusEnabled, common.RoleAdminUser, "qa056rtpat012")
				return "qa056rtpat012"
			}, nil, http.StatusForbidden, false},
			{"禁用 root 凭据", func(t *testing.T, db *gorm.DB) string {
				rtSeedUser(t, db, 820013, "qa056-rt-disabled", common.UserStatusDisabled, common.RoleRootUser, "qa056rtpat013")
				return "qa056rtpat013"
			}, nil, http.StatusUnauthorized, false},
			{"降级 root 凭据", func(t *testing.T, db *gorm.DB) string {
				rtSeedUser(t, db, 820014, "qa056-rt-demoted", common.UserStatusEnabled, common.RoleAdminUser, "qa056rtpat014")
				return "qa056rtpat014"
			}, nil, http.StatusForbidden, false},
			{"双 Authorization（伪造在前）", func(t *testing.T, db *gorm.DB) string {
				rtSeedUser(t, db, 820015, "qa056-rt-root15", common.UserStatusEnabled, common.RoleRootUser, "qa056rtpat015")
				return "qa056rtpat015"
			}, func(req *http.Request, token string) {
				req.Header.Add("Authorization", "Bearer forged-token-first")
				req.Header.Add("Authorization", "Bearer "+token)
			}, http.StatusUnauthorized, false},
			{"合法 root 大小写 Bearer", func(t *testing.T, db *gorm.DB) string {
				rtSeedUser(t, db, 820016, "qa056-rt-root16", common.UserStatusEnabled, common.RoleRootUser, "qa056rtpat016")
				return "qa056rtpat016"
			}, func(req *http.Request, token string) {
				req.Header.Set("Authorization", "bearer "+token)
			}, http.StatusOK, false},
			{"合法 root 前后空格", func(t *testing.T, db *gorm.DB) string {
				rtSeedUser(t, db, 820017, "qa056-rt-root17", common.UserStatusEnabled, common.RoleRootUser, "qa056rtpat017")
				return "qa056rtpat017"
			}, func(req *http.Request, token string) {
				req.Header.Set("Authorization", "  Bearer   "+token+"  ")
			}, http.StatusOK, false},
		}

		for _, c := range cases {
			c := c
			t.Run(c.name, func(t *testing.T) {
				db := setupRedTeamBatchDB(t)
				router := rtNewRouter()
				rtSeedOptionRows(t, db, rtOldValues)
				beforeRuntime := rtRuntimeSnapshot(t)
				beforeValues := rtOptionValues(t, db)

				token := ""
				if c.seed != nil {
					token = c.seed(t, db)
				}

				code, raw := rtDoBatchWith(router, body, func(req *http.Request) {
					if c.configure != nil {
						c.configure(req, token)
						return
					}
					if token != "" {
						req.Header.Set("Authorization", "Bearer "+token)
					}
				})

				require.Equalf(t, c.wantCode, code, "旁路/合法凭据响应码不符，响应体=%s", string(raw))
				if c.wantCode != http.StatusOK {
					rtAssertKeysUntouched(t, db, beforeValues, beforeRuntime)
				}
			})
		}
	})

	// f) Chief 指出的窗口：CheckUserGroupVisibleGroups 通过、但 DB 已提交后
	// UpdateUserGroupVisibleGroupsByJSONString 失败 → 500 且四键已写。
	// 代码事实（读实现确认）：
	//   - controller 前置 Check 与尾部 Update 都是 common.Unmarshal 到
	//     map[string][]string；types.LoadFromJsonString 只在 unmarshal 出错时返回 error，
	//     因此「Check 通过」⇒「尾部 Update 不会失败」；
	//   - UpdateOptionsBulk 事务提交后逐键 updateOptionMap，四键均不命中唯一 error 分支
	//     （pricing_group_setting.RolloutOption），其余只写 OptionMap/handleConfigUpdate。
	// 下列用例覆盖「Check 能通过但结构最弱」的输入，断言全部 200 且 DB 落库为提交值，
	// 不存在「500 但 DB 已改写」。
	t.Run("F_CommittedButDispatchFailureWindow", func(t *testing.T) {
		cases := []struct{ name, visible string }{
			{"visible 整体 null", `null`},
			{"visible 空对象", `{}`},
			{"组值 null", `{"default":null}`},
			{"组值空数组", `{"default":[]}`},
			{"超长键名", `{"` + strings.Repeat("k", 4096) + `":["default"]}`},
			{"多组配置", `{"default":["default"],"vip":["vip"]}`},
		}
		for _, c := range cases {
			c := c
			t.Run(c.name, func(t *testing.T) {
				db := setupRedTeamBatchDB(t)
				router := rtNewRouter()
				rtSeedUser(t, db, 820006, "qa056-rt-root6", common.UserStatusEnabled, common.RoleRootUser, "qa056rtpat006")
				rtSeedOptionRows(t, db, rtOldValues)

				body := rtPayload(`{"default":1}`, `{"default":"默认"}`, `{"default":1}`, c.visible)
				code, raw := rtDoBatchRaw(router, "qa056rtpat006", body)
				require.Equalf(t, http.StatusOK, code,
					"Check 通过的输入不得返回 500（DB 已提交窗口）；响应=%s", string(raw))

				// 200 必须与 DB 一致：证明不是「报错但已改写」。
				var row model.Option
				require.NoError(t, db.Where("key = ?", rtKeyVisibleGroups).First(&row).Error)
				assert.Equal(t, c.visible, row.Value, "DB 应为提交值（200 与落库一致）")
				// 运行时同步路径不 panic（null/空值语义单独观察）。
				_ = ratio_setting.UserGroupVisibleGroups2JSONString()
			})
		}
	})
}

func rtDecodeResp(t *testing.T, raw []byte) map[string]interface{} {
	t.Helper()
	var resp map[string]interface{}
	if len(raw) > 0 {
		require.NoError(t, common.Unmarshal(raw, &resp))
	}
	return resp
}
