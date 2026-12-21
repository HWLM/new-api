package model

// R001-T1 模型层实跑（测试B，2026-12-12）。
//
// 被测：model/ability.go:77-93 ListPricingGroupsWithRoutableModels() (map[string]bool, error)
// 设计：D:\test\r001\test-design-T1.md（TC-R001-T1-01~20）
//
// 覆盖：七必过因子、混合行/因子隔离、source=NULL、孤儿渠道、精确键集、
// 同组多行去重、组名边界字符、auto 不进集合、DB 错误返回、逐组旧语义等价矩阵、
// 幂等、2000 组下 SELECT=1；另加 SQL 形态与 commonGroupCol 三态引号模拟。
//
// 只写测试：不改生产、不 commit/push、不切分支、不动任务板。

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// r001SQLLogger 统计 SELECT 次数并保留实际 SQL（用于 SELECT=1 与方言形态断言）。
type r001SQLLogger struct {
	mu      sync.Mutex
	selects int
	sqls    []string
}

func (l *r001SQLLogger) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *r001SQLLogger) Info(context.Context, string, ...interface{}) {
}
func (l *r001SQLLogger) Warn(context.Context, string, ...interface{}) {
}
func (l *r001SQLLogger) Error(context.Context, string, ...interface{}) {
}
func (l *r001SQLLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	s := strings.TrimSpace(sql)
	if strings.HasPrefix(strings.ToUpper(s), "SELECT") {
		l.mu.Lock()
		l.selects++
		l.sqls = append(l.sqls, s)
		l.mu.Unlock()
	}
}

func (l *r001SQLLogger) reset() {
	l.mu.Lock()
	l.selects, l.sqls = 0, nil
	l.mu.Unlock()
}

func (l *r001SQLLogger) snapshot() (int, []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.selects, append([]string(nil), l.sqls...)
}

type r001ModelFixture struct {
	db  *gorm.DB
	sql *r001SQLLogger
}

// setupR001ModelDB 内存 SQLite 最小夹具：pricing_groups/channels/abilities 三表。
// 保存并恢复全局 DB/LOG_DB、库类型、Redis、内存缓存；禁止 t.Parallel()。
func setupR001ModelDB(t *testing.T) *r001ModelFixture {
	t.Helper()

	prevDB, prevLogDB := DB, LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	prevRedis, prevRDB := common.RedisEnabled, common.RDB
	prevMemCache := common.MemoryCacheEnabled
	t.Cleanup(func() {
		InvalidatePricingGroupCaches()
		DB, LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
		common.RedisEnabled, common.RDB = prevRedis, prevRDB
		common.MemoryCacheEnabled = prevMemCache
		InitColumnRefs()
	})

	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled, common.RDB = false, nil
	common.MemoryCacheEnabled = false

	sink := &r001SQLLogger{}
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: sink})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	DB, LOG_DB = db, db
	InitColumnRefs()
	require.NoError(t, db.AutoMigrate(&PricingGroup{}, &Channel{}, &Ability{}))
	return &r001ModelFixture{db: db, sql: sink}
}

func r001SeedPricingGroup(t *testing.T, db *gorm.DB, name string, status int) {
	t.Helper()
	require.NoError(t, db.Create(&PricingGroup{Name: name, Status: status, DefaultRatio: 1}).Error)
}

func r001SeedChannel(t *testing.T, db *gorm.DB, id, status int) {
	t.Helper()
	// Channel.Status 带 gorm 默认值 1：结构体 Create 传 0 会被 DB 默认覆盖，
	// 这里显式列 INSERT 才能构造真正的停用渠道。
	require.NoError(t, db.Exec(
		"INSERT INTO channels (id, name, "+commonKeyCol+", status) VALUES (?, ?, ?, ?)",
		id, fmt.Sprintf("ch-%d", id), fmt.Sprintf("sk-%d", id), status,
	).Error)
}

func r001SeedAbility(t *testing.T, db *gorm.DB, group, modelName string, channelId int, enabled bool, source string) {
	t.Helper()
	require.NoError(t, db.Create(&Ability{
		Group: group, Model: modelName, ChannelId: channelId, Enabled: enabled, Source: source,
	}).Error)
}

// r001SeedValid 建「组启用 + 渠道 1 启用 + 能力有效」的最小可用行集。
func r001SeedValid(t *testing.T, db *gorm.DB, group string) {
	t.Helper()
	r001SeedPricingGroup(t, db, group, PricingGroupStatusEnabled)
	r001SeedAbility(t, db, group, "m", 1, true, "")
}

func r001KeySet(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func r001AssertExactKeys(t *testing.T, got map[string]bool, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	sort.Strings(want)
	assert.Equal(t, want, r001KeySet(got), "键集必须精确一致")
	for k, v := range got {
		assert.True(t, v, "键 %s 的值必须为 true（不接受 false 键）", k)
	}
}

func r001Call(t *testing.T) map[string]bool {
	t.Helper()
	got, err := ListPricingGroupsWithRoutableModels()
	require.NoError(t, err, "本用例期望查询成功")
	return got
}

// TC-01~07：七个必过因子，每因子独立库，断言键存在/缺失且无 false 键。
func TestR001ModelRequiredFactors(t *testing.T) {
	cases := []struct {
		name string
		seed func(t *testing.T, db *gorm.DB)
		want []string
	}{
		{
			name: "TC01_分组不存在",
			seed: func(t *testing.T, db *gorm.DB) {
				r001SeedChannel(t, db, 1, common.ChannelStatusEnabled)
				r001SeedAbility(t, db, "g-missing", "m", 1, true, "")
			},
			want: nil,
		},
		{
			name: "TC02_分组停用",
			seed: func(t *testing.T, db *gorm.DB) {
				r001SeedPricingGroup(t, db, "g-off", PricingGroupStatusDisabled)
				r001SeedChannel(t, db, 1, common.ChannelStatusEnabled)
				r001SeedAbility(t, db, "g-off", "m", 1, true, "")
			},
			want: nil,
		},
		{
			name: "TC03_能力停用",
			seed: func(t *testing.T, db *gorm.DB) {
				r001SeedPricingGroup(t, db, "g-dis", PricingGroupStatusEnabled)
				r001SeedChannel(t, db, 1, common.ChannelStatusEnabled)
				r001SeedAbility(t, db, "g-dis", "m", 1, false, "")
			},
			want: nil,
		},
		{
			name: "TC04_模型为空",
			seed: func(t *testing.T, db *gorm.DB) {
				r001SeedPricingGroup(t, db, "g-empty", PricingGroupStatusEnabled)
				r001SeedChannel(t, db, 1, common.ChannelStatusEnabled)
				r001SeedAbility(t, db, "g-empty", "", 1, true, "")
			},
			want: nil,
		},
		{
			name: "TC05_source非空",
			seed: func(t *testing.T, db *gorm.DB) {
				r001SeedPricingGroup(t, db, "g-src", PricingGroupStatusEnabled)
				r001SeedChannel(t, db, 1, common.ChannelStatusEnabled)
				r001SeedAbility(t, db, "g-src", "m", 1, true, "legacy")
			},
			want: nil,
		},
		{
			name: "TC06_关联渠道停用",
			seed: func(t *testing.T, db *gorm.DB) {
				r001SeedPricingGroup(t, db, "g-choff", PricingGroupStatusEnabled)
				r001SeedChannel(t, db, 2, 0)
				r001SeedAbility(t, db, "g-choff", "m", 2, true, "")
			},
			want: nil,
		},
		{
			name: "TC07_全满足",
			seed: func(t *testing.T, db *gorm.DB) {
				r001SeedChannel(t, db, 1, common.ChannelStatusEnabled)
				r001SeedValid(t, db, "g-ok")
			},
			want: []string{"g-ok"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := setupR001ModelDB(t)
			tc.seed(t, fx.db)
			InvalidatePricingGroupCaches()
			r001AssertExactKeys(t, r001Call(t), tc.want...)
		})
	}
}

// TC-08：空库 → 空集合、nil 安全、无错误（契约允许 nil 或空 map，不锁实现细节）。
func TestR001ModelEmptyDB(t *testing.T) {
	_ = setupR001ModelDB(t)
	got, err := ListPricingGroupsWithRoutableModels()
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Empty(t, r001KeySet(got))
	_, ok := got["not-exist"]
	assert.False(t, ok, "读空/ nil map 不得 panic 或误判")
	t.Logf("TC08: empty DB map_nil=%v len=%d", got == nil, len(got))
}

// TC-09/14：同组一行无效一行有效 → true；同组多模型 → 仅 1 个键。
func TestR001ModelSameGroupRows(t *testing.T) {
	t.Run("TC09_一行无效一行有效", func(t *testing.T) {
		fx := setupR001ModelDB(t)
		r001SeedPricingGroup(t, fx.db, "g-mix", PricingGroupStatusEnabled)
		r001SeedChannel(t, fx.db, 1, common.ChannelStatusEnabled)
		r001SeedAbility(t, fx.db, "g-mix", "m-off", 1, false, "")
		r001SeedAbility(t, fx.db, "g-mix", "m-on", 1, true, "")
		r001AssertExactKeys(t, r001Call(t), "g-mix")
	})

	t.Run("TC14_同组多模型去重", func(t *testing.T) {
		fx := setupR001ModelDB(t)
		r001SeedPricingGroup(t, fx.db, "g-dup", PricingGroupStatusEnabled)
		r001SeedChannel(t, fx.db, 1, common.ChannelStatusEnabled)
		r001SeedAbility(t, fx.db, "g-dup", "m1", 1, true, "")
		r001SeedAbility(t, fx.db, "g-dup", "m2", 1, true, "")
		got := r001Call(t)
		r001AssertExactKeys(t, got, "g-dup")
		assert.Len(t, got, 1, "同组只出现一个键")
	})
}

// TC-10：五个失败因子各建一组，互相不得掩盖。
func TestR001ModelFactorIsolation(t *testing.T) {
	fx := setupR001ModelDB(t)
	db := fx.db
	r001SeedChannel(t, db, 1, common.ChannelStatusEnabled)
	r001SeedChannel(t, db, 2, 0)

	// g-bad1 能力停用
	r001SeedPricingGroup(t, db, "g-bad1", PricingGroupStatusEnabled)
	r001SeedAbility(t, db, "g-bad1", "m", 1, false, "")
	// g-bad2 空模型
	r001SeedPricingGroup(t, db, "g-bad2", PricingGroupStatusEnabled)
	r001SeedAbility(t, db, "g-bad2", "", 1, true, "")
	// g-bad3 source 非空
	r001SeedPricingGroup(t, db, "g-bad3", PricingGroupStatusEnabled)
	r001SeedAbility(t, db, "g-bad3", "m", 1, true, "legacy")
	// g-bad4 渠道停用
	r001SeedPricingGroup(t, db, "g-bad4", PricingGroupStatusEnabled)
	r001SeedAbility(t, db, "g-bad4", "m", 2, true, "")
	// g-bad5 组停用
	r001SeedPricingGroup(t, db, "g-bad5", PricingGroupStatusDisabled)
	r001SeedAbility(t, db, "g-bad5", "m", 1, true, "")

	r001AssertExactKeys(t, r001Call(t))
}

// TC-11：source=NULL（老库迁移窗口）必须仍视为渠道配置来源。
func TestR001ModelSourceNull(t *testing.T) {
	fx := setupR001ModelDB(t)
	r001SeedPricingGroup(t, fx.db, "g-null", PricingGroupStatusEnabled)
	r001SeedChannel(t, fx.db, 1, common.ChannelStatusEnabled)
	require.NoError(t, fx.db.Exec(
		"INSERT INTO abilities ("+commonGroupCol+", model, channel_id, enabled, source) VALUES (?, ?, ?, ?, NULL)",
		"g-null", "m", 1, 1,
	).Error)
	r001AssertExactKeys(t, r001Call(t), "g-null")
}

// TC-12/16：孤儿渠道、auto 虚拟组（无 pricing_groups 行）都不得进集合。
func TestR001ModelOrphanChannelAndAuto(t *testing.T) {
	t.Run("TC12_孤儿渠道", func(t *testing.T) {
		fx := setupR001ModelDB(t)
		r001SeedPricingGroup(t, fx.db, "g-orphan", PricingGroupStatusEnabled)
		// 不建 channels 行，ability 指向 999
		r001SeedAbility(t, fx.db, "g-orphan", "m", 999, true, "")
		r001AssertExactKeys(t, r001Call(t))
	})

	t.Run("TC16_auto无分组行", func(t *testing.T) {
		fx := setupR001ModelDB(t)
		r001SeedChannel(t, fx.db, 1, common.ChannelStatusEnabled)
		r001SeedAbility(t, fx.db, "auto", "m", 1, true, "")
		got := r001Call(t)
		r001AssertExactKeys(t, got)
		_, ok := got["auto"]
		assert.False(t, ok, "auto 不是 pricing_groups 行，不得进入集合")
	})
}

// TC-15：组名边界字符按原样返回（等值匹配，非 LIKE/前缀）。
func TestR001ModelGroupNameBoundary(t *testing.T) {
	fx := setupR001ModelDB(t)
	r001SeedChannel(t, fx.db, 1, common.ChannelStatusEnabled)
	names := []string{"Group-A", "分组_中文", "g a"}
	for _, name := range names {
		r001SeedPricingGroup(t, fx.db, name, PricingGroupStatusEnabled)
		r001SeedAbility(t, fx.db, name, "m", 1, true, "")
	}
	r001AssertExactKeys(t, r001Call(t), names...)
}

// TC-13：多分组精确键集（不多少）。
func TestR001ModelExactKeySet(t *testing.T) {
	fx := setupR001ModelDB(t)
	db := fx.db
	r001SeedChannel(t, db, 1, common.ChannelStatusEnabled)
	r001SeedValid(t, db, "gA")
	r001SeedPricingGroup(t, db, "gB", PricingGroupStatusDisabled)
	r001SeedAbility(t, db, "gB", "m", 1, true, "")
	r001SeedPricingGroup(t, db, "gC", PricingGroupStatusEnabled)
	r001SeedAbility(t, db, "gC", "", 1, true, "")
	r001SeedValid(t, db, "gD")
	r001AssertExactKeys(t, r001Call(t), "gA", "gD")
}

// TC-17：查询失败原样返回 error，不 panic（不吞错）。
func TestR001ModelQueryError(t *testing.T) {
	fx := setupR001ModelDB(t)
	require.NoError(t, fx.db.Migrator().DropTable(&Ability{}))
	got, err := ListPricingGroupsWithRoutableModels()
	require.Error(t, err, "abilities 表缺失必须返回 error")
	assert.Nil(t, got, "错误路径返回 nil map")
}

// TC-18：12 组全量逐组等价矩阵——新 map 键集与旧 ListRoutablePricingGroupModels oracle 精确一致。
func TestR001ModelEquivalenceMatrix(t *testing.T) {
	fx := setupR001ModelDB(t)
	db := fx.db
	r001SeedChannel(t, db, 1, common.ChannelStatusEnabled)
	r001SeedChannel(t, db, 2, 0)

	r001SeedValid(t, db, "g-eq-ok1")

	r001SeedPricingGroup(t, db, "g-eq-ok2", PricingGroupStatusEnabled)
	r001SeedAbility(t, db, "g-eq-ok2", "m1", 1, true, "")
	r001SeedAbility(t, db, "g-eq-ok2", "m2", 1, true, "")

	r001SeedPricingGroup(t, db, "g-eq-group-off", PricingGroupStatusDisabled)
	r001SeedAbility(t, db, "g-eq-group-off", "m", 1, true, "")

	r001SeedPricingGroup(t, db, "g-eq-ability-off", PricingGroupStatusEnabled)
	r001SeedAbility(t, db, "g-eq-ability-off", "m", 1, false, "")

	r001SeedPricingGroup(t, db, "g-eq-empty-model", PricingGroupStatusEnabled)
	r001SeedAbility(t, db, "g-eq-empty-model", "", 1, true, "")

	r001SeedPricingGroup(t, db, "g-eq-source", PricingGroupStatusEnabled)
	r001SeedAbility(t, db, "g-eq-source", "m", 1, true, "legacy")

	r001SeedPricingGroup(t, db, "g-eq-channel-off", PricingGroupStatusEnabled)
	r001SeedAbility(t, db, "g-eq-channel-off", "m", 2, true, "")

	r001SeedPricingGroup(t, db, "g-eq-orphan", PricingGroupStatusEnabled)
	r001SeedAbility(t, db, "g-eq-orphan", "m", 999, true, "")

	r001SeedPricingGroup(t, db, "g-eq-mixed", PricingGroupStatusEnabled)
	r001SeedAbility(t, db, "g-eq-mixed", "m-off", 1, false, "")
	r001SeedAbility(t, db, "g-eq-mixed", "m-on", 1, true, "")

	r001SeedPricingGroup(t, db, "g-eq-null-source", PricingGroupStatusEnabled)
	require.NoError(t, db.Exec(
		"INSERT INTO abilities ("+commonGroupCol+", model, channel_id, enabled, source) VALUES (?, ?, ?, ?, NULL)",
		"g-eq-null-source", "m", 1, 1,
	).Error)

	r001SeedValid(t, db, "g-eq-ok3")
	r001SeedAbility(t, db, "auto", "m", 1, true, "") // 无 pricing_groups 行

	InvalidatePricingGroupCaches()

	// 旧 oracle：对每个 pricing_groups 行逐组调用旧函数。
	var groups []PricingGroup
	require.NoError(t, db.Find(&groups).Error)
	oracle := map[string]bool{}
	for _, pg := range groups {
		models, err := ListRoutablePricingGroupModels(pg.Name)
		require.NoError(t, err, "旧 oracle 查询 %s", pg.Name)
		if len(models) > 0 {
			oracle[pg.Name] = true
		}
	}

	got := r001Call(t)
	assert.Equal(t, r001KeySet(oracle), r001KeySet(got), "新函数键集必须与旧逐组语义精确相等")
	for k, v := range got {
		assert.True(t, v, "键 %s 值必须为 true", k)
	}
	_, hasAuto := got["auto"]
	assert.False(t, hasAuto, "auto 不得进入集合")
}

// TC-19：2000 组 × 2 行能力——结果精确且 SELECT 次数 = 1（无 N+1）；耗时仅记录。
func TestR001ModelScaleQueryCount(t *testing.T) {
	fx := setupR001ModelDB(t)
	db := fx.db
	r001SeedChannel(t, db, 1, common.ChannelStatusEnabled)
	r001SeedChannel(t, db, 2, 0)

	const total = 2000
	const valid = 1000
	groups := make([]PricingGroup, 0, total)
	abilities := make([]Ability, 0, total*2)
	want := map[string]bool{}

	for i := 0; i < total; i++ {
		name := fmt.Sprintf("g-scale-%04d", i)
		status := PricingGroupStatusEnabled
		if i >= valid && i%5 == 4 {
			status = PricingGroupStatusDisabled // 因子 5：组停用
		}
		groups = append(groups, PricingGroup{Name: name, Status: status, DefaultRatio: 1})

		if i < valid {
			want[name] = true
			abilities = append(abilities,
				Ability{Group: name, Model: "m1", ChannelId: 1, Enabled: true, Source: ""},
				Ability{Group: name, Model: "m2", ChannelId: 1, Enabled: true, Source: ""},
			)
			continue
		}

		// 无效组：两行各自命中失败因子，避免单行偶然有效。
		switch i % 5 {
		case 0: // 能力停用
			abilities = append(abilities, Ability{Group: name, Model: "m1", ChannelId: 1, Enabled: false, Source: ""})
		case 1: // 空模型
			abilities = append(abilities, Ability{Group: name, Model: "", ChannelId: 1, Enabled: true, Source: ""})
		case 2: // source 非空
			abilities = append(abilities, Ability{Group: name, Model: "m1", ChannelId: 1, Enabled: true, Source: "legacy"})
		case 3: // 渠道停用
			abilities = append(abilities, Ability{Group: name, Model: "m1", ChannelId: 2, Enabled: true, Source: ""})
		case 4: // 组停用（status 已在上面置 0）
			abilities = append(abilities, Ability{Group: name, Model: "m1", ChannelId: 1, Enabled: true, Source: ""})
		}
		abilities = append(abilities, Ability{Group: name, Model: "m-extra-fail", ChannelId: 1, Enabled: false, Source: ""})
	}

	require.NoError(t, db.CreateInBatches(&groups, 250).Error)
	require.NoError(t, db.CreateInBatches(&abilities, 250).Error)
	InvalidatePricingGroupCaches()

	fx.sql.reset()
	start := time.Now()
	got, err := ListPricingGroupsWithRoutableModels()
	elapsed := time.Since(start)
	require.NoError(t, err)
	selects, sqls := fx.sql.snapshot()

	assert.Equal(t, 1, selects, "2000 组必须一次查询完成（无 N+1），实际 SELECT=%d", selects)
	assert.Equal(t, want, got, "2000 组结果必须与构造的 1000 个有效组精确一致")
	if len(sqls) == 1 {
		assert.Contains(t, sqls[0], "DISTINCT", "实际 SQL 应为 DISTINCT 聚合")
	}
	t.Logf("TC19: groups=%d abilities=%d selects=%d elapsed=%s", total, len(abilities), selects, elapsed)
}

// TC-20：同库连续两次调用，结果完全相等（无缓存脏读/无副作用）。
func TestR001ModelIdempotent(t *testing.T) {
	fx := setupR001ModelDB(t)
	r001SeedChannel(t, fx.db, 1, common.ChannelStatusEnabled)
	r001SeedValid(t, fx.db, "g-idem-1")
	r001SeedValid(t, fx.db, "g-idem-2")
	InvalidatePricingGroupCaches()

	first := r001Call(t)
	second := r001Call(t)
	assert.Equal(t, first, second, "两次调用结果必须完全一致")
	assert.Len(t, first, 2)
}

// SQL 形态 + commonGroupCol 三态引号模拟：
// SQLite/MySQL 反引号实跑；PG 双引号通过切换 commonGroupCol 模拟（SQLite 接受标准双引号），
// 证明实现动态使用 commonGroupCol、无硬编码方言；MySQL/PG 真实实例未起。
func TestR001ModelSQLShapeAndQuoting(t *testing.T) {
	fx := setupR001ModelDB(t)
	r001SeedChannel(t, fx.db, 1, common.ChannelStatusEnabled)
	r001SeedValid(t, fx.db, "g-sql")
	InvalidatePricingGroupCaches()

	fx.sql.reset()
	got := r001Call(t)
	require.True(t, got["g-sql"])
	selects, sqls := fx.sql.snapshot()
	require.Equal(t, 1, selects, "应只有一条 SELECT")
	require.Len(t, sqls, 1)
	sql := sqls[0]

	assert.True(t, strings.HasPrefix(strings.ToUpper(sql), "SELECT DISTINCT"), "应为 SELECT DISTINCT: %s", sql)
	for _, want := range []string{"EXISTS", "pricing_groups", "channels", "model", "source", "enabled"} {
		assert.Contains(t, sql, want, "SQL 缺少 %s", want)
	}
	assert.Contains(t, sql, commonGroupCol, "group 列必须使用 commonGroupCol 引用")
	t.Logf("SQLITE_SQL: %s", sql)
	assert.NotContains(t, sql, "abilities.abilities.", "不得出现重复表前缀")
	assert.NotContains(t, sql, "abilities.group", "group 不得裸引用（应带 commonGroupCol 引号）")
	for _, forbidden := range []string{"::", "ILIKE", "DISTINCT ON", "ON CONFLICT", "LIMIT"} {
		assert.NotContains(t, sql, forbidden, "SQL 不得含方言专属片段 %q", forbidden)
	}

	// PG 引号模拟：切到 "group"（标准 SQL 双引号，SQLite 同样接受标识符），验证实现无硬编码。
	oldCol := commonGroupCol
	commonGroupCol = `"group"`
	t.Cleanup(func() { commonGroupCol = oldCol })
	fx.sql.reset()
	gotPG := r001Call(t)
	require.True(t, gotPG["g-sql"], "双引号列名模拟下仍应查询成功")
	selectsPG, sqlsPG := fx.sql.snapshot()
	require.Equal(t, 1, selectsPG)
	require.Len(t, sqlsPG, 1)
	assert.Contains(t, sqlsPG[0], `"group"`, "应使用动态 commonGroupCol 双引号形态")
	assert.NotContains(t, sqlsPG[0], "`group`", "双引号形态下不得残留反引号")
	t.Logf("PG_SIM_SQL: %s", sqlsPG[0])
}
