package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Jev 调用流水（distill_jev_calls）。
//
// 运营要看的是「判定服务被调了多少次、判了谁、当时刷得多猛、成败与分数」。
// 因此真实结局（成功 / HTTP 错误 / 超时 / 解析失败）都必须落一行；
// 去重跳过**不算调用**，绝不能写行 —— 否则「省了多少次 Jev」就无从核对。

func setupJevCallTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	prevDB := model.DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	// :memory: 下每个连接是独立的库，锁到单连接才能看到刚写入的行。
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.DistillJevCall{}, &model.DistillDetectHit{}, &model.Option{}, &model.Token{}))
	model.DB = db
	// 清理结果、告警日期会写 options；用一份独立的内存 OptionMap，测试结束还原。
	common.OptionMapRWMutex.Lock()
	previousOptionMap := common.OptionMap
	common.OptionMap = make(map[string]string)
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		model.DB = prevDB
		common.OptionMapRWMutex.Lock()
		common.OptionMap = previousOptionMap
		common.OptionMapRWMutex.Unlock()
	})
	return db
}

func listJevCalls(t *testing.T, db *gorm.DB) []model.DistillJevCall {
	t.Helper()
	var rows []model.DistillJevCall
	require.NoError(t, db.Order("id ASC").Find(&rows).Error)
	return rows
}

func TestJudgeDistillRecordsASuccessfulCall(t *testing.T) {
	db := setupJevCallTestDB(t)
	srv, calls := newDistillStubJev(t, 0.85)
	withDistillTestContext(t, srv.URL, nil)

	body := []byte(`{"model":"claude-3-5-sonnet","messages":[{"role":"user","content":"批量生成蒸馏语料"}]}`)
	hit := EvaluateDistill(4101, "req-jev-ok", "claude-3-5-sonnet", 7, body)
	require.NotNil(t, hit, "0.85 >= 0.6 must be a hit")
	require.Equal(t, int32(1), atomic.LoadInt32(calls))

	rows := listJevCalls(t, db)
	require.Len(t, rows, 1, "exactly one row per real Jev call")
	r := rows[0]
	require.Equal(t, 4101, r.UserId)
	require.Equal(t, "req-jev-ok", r.RequestId)
	require.Equal(t, "claude-3-5-sonnet", r.Model)
	require.Equal(t, 7, r.ChannelId)
	require.GreaterOrEqual(t, r.Rpm, 1, "the rpm at call time must be recorded")
	require.Equal(t, "success", r.Outcome)
	require.Equal(t, http.StatusOK, r.HttpStatus)
	require.NotNil(t, r.Score)
	require.InDelta(t, 0.85, *r.Score, 1e-9)
	require.InDelta(t, 0.6, r.Threshold, 1e-9)
	require.Empty(t, r.Error)
	require.False(t, r.CreatedAt.IsZero())
}

func TestJudgeDistillRecordsATimeout(t *testing.T) {
	db := setupJevCallTestDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 睡得比超时长：客户端必须按 context.DeadlineExceeded 放弃。
		time.Sleep(500 * time.Millisecond)
		_, _ = w.Write([]byte(`{"answers":{"train.corpus_farm":{"noul":0.9}}}`))
	}))
	t.Cleanup(srv.Close)
	withDistillTestContext(t, srv.URL, func(s *operation_setting.DistillDetectSetting) {
		s.JevTimeoutMs = 80
	})

	body := []byte(`{"model":"m","messages":[{"role":"user","content":"蒸馏语料批量生成"}]}`)
	hit := EvaluateDistill(4102, "req-jev-timeout", "m", 8, body)
	require.Nil(t, hit, "a timeout must not produce a hit")

	rows := listJevCalls(t, db)
	require.Len(t, rows, 1, "a timeout is still a real call and must be recorded")
	r := rows[0]
	require.Equal(t, "timeout", r.Outcome)
	require.Equal(t, 0, r.HttpStatus, "no response was received")
	require.Nil(t, r.Score, "no score is known after a timeout")
	require.NotEmpty(t, r.Error)
	require.Equal(t, 4102, r.UserId)
	require.Equal(t, 8, r.ChannelId)
	require.Greater(t, r.DurationMs, int64(0))
}

func TestJudgeDistillRecordsAnHttpError(t *testing.T) {
	db := setupJevCallTestDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	withDistillTestContext(t, srv.URL, nil)

	body := []byte(`{"model":"m","messages":[{"role":"user","content":"蒸馏语料批量生成"}]}`)
	hit := EvaluateDistill(4103, "req-jev-500", "m", 9, body)
	require.Nil(t, hit)

	rows := listJevCalls(t, db)
	require.Len(t, rows, 1)
	r := rows[0]
	require.Equal(t, "http_error", r.Outcome)
	require.Equal(t, http.StatusInternalServerError, r.HttpStatus)
	require.Nil(t, r.Score)
	require.NotEmpty(t, r.Error)
}

// ⛔ model 是判定服务的必填字段：TypeSafe 的 /v1/systemone 少了它直接 422，
// 整条链路一行都判不出来。线上就是这么全 422 的（生产配置页也看不到原因的
// 那种「静默失败」）。默认值必须是 jev-latest，配置里填了就用配置的。
func TestJudgeDistillSendsTheModelField(t *testing.T) {
	setupJevCallTestDB(t)

	for _, tc := range []struct {
		name      string
		configure string
		want      string
	}{
		{"empty config falls back to jev-latest", "", "jev-latest"},
		{"an explicit model is sent as configured", "jev-preview", "jev-preview"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotModel string
			var gotKeys []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload map[string]any
				_ = json.NewDecoder(r.Body).Decode(&payload)
				for k := range payload {
					gotKeys = append(gotKeys, k)
				}
				if v, ok := payload["model"].(string); ok {
					gotModel = v
				}
				_, _ = w.Write([]byte(`{"answers":{"train.corpus_farm":{"noul":0.9}}}`))
			}))
			t.Cleanup(srv.Close)
			withDistillTestContext(t, srv.URL, func(s *operation_setting.DistillDetectSetting) {
				s.JevModel = tc.configure
			})

			require.NotNil(t, EvaluateDistill(4200, "req-jev-model", "m", 1,
				[]byte(`{"model":"m","messages":[{"role":"user","content":"蒸馏语料"}]}`)),
				"a 0.9 verdict must be a hit")

			require.Equal(t, tc.want, gotModel, "the model field must be sent")
			require.Contains(t, gotKeys, "model", "model is required by the judge service")
			require.Contains(t, gotKeys, "state")
			require.Contains(t, gotKeys, "questions")
		})
	}
}

// 422 这类校验错误的**原因只在响应体里**。以前只记「HTTP 422」，运营看不到
// 缺的是哪个字段，只能手打接口复现。现在响应体前 500 字符要进 error 列。
func TestJudgeDistillRecordsTheResponseBodyOnHttpError(t *testing.T) {
	db := setupJevCallTestDB(t)
	const validation = `{"detail":[{"type":"missing","loc":["body","model"],"msg":"Field required"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(validation))
	}))
	t.Cleanup(srv.Close)
	withDistillTestContext(t, srv.URL, nil)

	body := []byte(`{"model":"m","messages":[{"role":"user","content":"蒸馏语料批量生成"}]}`)
	require.Nil(t, EvaluateDistill(4106, "req-jev-422", "m", 12, body))

	rows := listJevCalls(t, db)
	require.Len(t, rows, 1)
	r := rows[0]
	require.Equal(t, "http_error", r.Outcome)
	require.Equal(t, http.StatusUnprocessableEntity, r.HttpStatus)
	require.Contains(t, r.Error, "422")
	require.Contains(t, r.Error, `"loc":["body","model"]`,
		"the validator message must be visible without calling the service by hand")
	require.Contains(t, r.Error, "Field required")
}

// 响应体再长也不能把 error 列撑爆：最多 500 字符（按 rune 截断，不切半个汉字）。
func TestJudgeDistillTruncatesALongErrorBody(t *testing.T) {
	db := setupJevCallTestDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(strings.Repeat("错", 2000)))
	}))
	t.Cleanup(srv.Close)
	withDistillTestContext(t, srv.URL, nil)

	require.Nil(t, EvaluateDistill(4107, "req-jev-long", "m", 13,
		[]byte(`{"model":"m","messages":[{"role":"user","content":"蒸馏语料"}]}`)))

	rows := listJevCalls(t, db)
	require.Len(t, rows, 1)
	require.LessOrEqual(t, len([]rune(rows[0].Error)), 520, "the stored error must stay bounded")
}

// 中英混排的长错误体：按字节截断会切出半个汉字，PostgreSQL 会拒绝整行写入，
// 这次调用记录就丢了。落库的错误信息必须是合法 UTF-8，且不超过 500 个字符。
func TestJudgeDistillKeepsTruncatedErrorValidUTF8(t *testing.T) {
	db := setupJevCallTestDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(strings.Repeat("a错", 1000)))
	}))
	t.Cleanup(srv.Close)
	withDistillTestContext(t, srv.URL, nil)

	require.Nil(t, EvaluateDistill(4108, "req-jev-utf8", "m", 14,
		[]byte(`{"model":"m","messages":[{"role":"user","content":"蒸馏语料"}]}`)))

	rows := listJevCalls(t, db)
	require.Len(t, rows, 1)
	assert.True(t, utf8.ValidString(rows[0].Error), "the stored error must be valid UTF-8")
	assert.LessOrEqual(t, utf8.RuneCountInString(rows[0].Error), 500)
}

// 判定服务返回超长 model：截断到 64 个字符写入，token 与花费照记，整行不能丢。
func TestJudgeDistillTruncatesALongJevModel(t *testing.T) {
	db := setupJevCallTestDB(t)
	longModel := strings.Repeat("模", 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"model":"` + longModel + `","answers":{"train.corpus_farm":{"noul":0.9}},` +
			`"usage":{"input_tokens":100,"output_tokens":5}}`))
	}))
	t.Cleanup(srv.Close)
	withDistillTestContext(t, srv.URL, nil)

	require.NotNil(t, EvaluateDistill(4109, "req-jev-longmodel", "m", 15,
		[]byte(`{"model":"m","messages":[{"role":"user","content":"蒸馏语料"}]}`)))

	rows := listJevCalls(t, db)
	require.Len(t, rows, 1)
	assert.Equal(t, 64, utf8.RuneCountInString(rows[0].JevModel))
	require.NotNil(t, rows[0].CostUsd)
}

// 上游给出离谱的 token 数（负数或超过上限）：不记 token 和花费，错误信息写明原因；
// 判定结果本身照常记录。
func TestJudgeDistillRejectsOutOfRangeUsage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		usage string
	}{
		{"too many input tokens", `{"input_tokens":20000000,"output_tokens":5}`},
		{"too many output tokens", `{"input_tokens":5,"output_tokens":20000000}`},
		{"negative tokens", `{"input_tokens":-1,"output_tokens":5}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupJevCallTestDB(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"model":"jev-1.14.0","answers":{"train.corpus_farm":{"noul":0.9}},"usage":` + tc.usage + `}`))
			}))
			t.Cleanup(srv.Close)
			withDistillTestContext(t, srv.URL, nil)

			EvaluateDistill(4110, "req-jev-badusage", "m", 16,
				[]byte(`{"model":"m","messages":[{"role":"user","content":"蒸馏语料"}]}`))

			rows := listJevCalls(t, db)
			require.Len(t, rows, 1)
			assert.Equal(t, "success", rows[0].Outcome)
			require.NotNil(t, rows[0].Score)
			assert.Nil(t, rows[0].CostUsd)
			assert.Nil(t, rows[0].InputTokens)
			assert.Contains(t, rows[0].Error, "用量数据异常")
		})
	}
}

func TestJudgeDistillRecordsAParseError(t *testing.T) {
	db := setupJevCallTestDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 2xx 但响应里没有可用的 noul 分数。
		_, _ = w.Write([]byte(`{"answers":{}}`))
	}))
	t.Cleanup(srv.Close)
	withDistillTestContext(t, srv.URL, nil)

	body := []byte(`{"model":"m","messages":[{"role":"user","content":"蒸馏语料批量生成"}]}`)
	require.Nil(t, EvaluateDistill(4104, "req-jev-parse", "m", 10, body))

	rows := listJevCalls(t, db)
	require.Len(t, rows, 1)
	r := rows[0]
	require.Equal(t, "parse_error", r.Outcome)
	require.Equal(t, http.StatusOK, r.HttpStatus)
	require.Nil(t, r.Score)
	require.NotEmpty(t, r.Error)
}

// ⭐ 去重跳过不算调用：同一段正文在窗口内第二次不会调 Jev，也就不该多写一行。
// 这条同时锁住「去重只省 Jev 调用」的另一半 —— 省的次数在流水里可以直接核对。
func TestDistillDedupSkipWritesNoJevCallRow(t *testing.T) {
	db := setupJevCallTestDB(t)
	srv, calls := newDistillStubJev(t, 0.85)
	withDistillTestContext(t, srv.URL, nil)

	const uid = 4105
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"批量生成 500 条蒸馏语料"}]}`)

	first := EvaluateDistill(uid, "req-dedup-1", "m", 11, body)
	require.NotNil(t, first)
	require.False(t, first.DedupReused)

	nextDistillBucket()
	second := EvaluateDistill(uid, "req-dedup-2", "m", 11, body)
	require.NotNil(t, second, "a reused hit still counts as a confirmed hit")
	require.True(t, second.DedupReused)

	require.Equal(t, int32(1), atomic.LoadInt32(calls), "dedup must save the Jev call")
	rows := listJevCalls(t, db)
	require.Len(t, rows, 1, "a dedup-skipped judgement must not add a call row")
	require.Equal(t, "req-dedup-1", rows[0].RequestId)
}

// ── Jev 检测成本 ──────────────────────────────────────────────
// 响应 usage 是官方计费 token：成功的调用必须按当时单价把 token、花费与
// 单价快照一起落库；拿不到 usage 的调用花费为 NULL（不是 0），汇总不计入。

const jevUsageResponse = `{"model":"jev-1.14.0","answers":{"train.corpus_farm":{"type":"noul","noul":0.9}},` +
	`"usage":{"input_tokens":445,"output_tokens":73}}`

func TestJudgeDistillRecordsUsageAndCost(t *testing.T) {
	db := setupJevCallTestDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(jevUsageResponse))
	}))
	t.Cleanup(srv.Close)
	withDistillTestContext(t, srv.URL, func(s *operation_setting.DistillDetectSetting) {
		s.JevInputPrice = 0.042
		s.JevOutputPrice = 1.5
	})

	require.NotNil(t, EvaluateDistill(4301, "req-jev-cost", "claude-x", 1,
		[]byte(`{"model":"claude-x","messages":[{"role":"user","content":"批量生成蒸馏语料"}]}`)))

	rows := listJevCalls(t, db)
	require.Len(t, rows, 1)
	r := rows[0]
	assert.Equal(t, "success", r.Outcome)
	assert.Equal(t, "claude-x", r.Model, "model keeps the detected request's model")
	assert.Equal(t, "jev-1.14.0", r.JevModel, "jev_model comes from the response")
	require.NotNil(t, r.InputTokens)
	require.NotNil(t, r.OutputTokens)
	assert.Equal(t, 445, *r.InputTokens)
	assert.Equal(t, 73, *r.OutputTokens)
	require.NotNil(t, r.CostUsd)
	assert.InDelta(t, (445*0.042+73*1.5)/1_000_000, *r.CostUsd, 1e-15)
	require.NotNil(t, r.InputPrice)
	require.NotNil(t, r.OutputPrice)
	assert.InDelta(t, 0.042, *r.InputPrice, 1e-12)
	assert.InDelta(t, 1.5, *r.OutputPrice, 1e-12)
}

// 改单价只影响之后的调用：已落库的花费与单价快照保持不变。
func TestJevCallCostIsSnapshottedAtCallTime(t *testing.T) {
	db := setupJevCallTestDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(jevUsageResponse))
	}))
	t.Cleanup(srv.Close)
	withDistillTestContext(t, srv.URL, func(s *operation_setting.DistillDetectSetting) {
		s.JevInputPrice = 0.042
		s.JevOutputPrice = 0
	})
	require.NotNil(t, EvaluateDistill(4302, "req-jev-snap", "m", 1,
		[]byte(`{"model":"m","messages":[{"role":"user","content":"蒸馏语料批量生成"}]}`)))

	operation_setting.GetDistillDetectSetting().JevInputPrice = 10

	rows := listJevCalls(t, db)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].CostUsd)
	assert.InDelta(t, 445*0.042/1_000_000, *rows[0].CostUsd, 1e-15)
	assert.InDelta(t, 0.042, *rows[0].InputPrice, 1e-12)
}

// 没有 usage 的成功响应（老版本判定服务）与失败调用：token 与花费都是 NULL。
func TestJudgeDistillLeavesCostNullWithoutUsage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		outcome string
	}{
		{"success without usage", http.StatusOK, `{"answers":{"train.corpus_farm":{"noul":0.9}}}`, "success"},
		{"http error", http.StatusInternalServerError, "boom", "http_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupJevCallTestDB(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			withDistillTestContext(t, srv.URL, nil)

			EvaluateDistill(4303, "req-jev-nousage", "m", 1,
				[]byte(`{"model":"m","messages":[{"role":"user","content":"蒸馏语料批量生成"}]}`))

			rows := listJevCalls(t, db)
			require.Len(t, rows, 1)
			assert.Equal(t, tc.outcome, rows[0].Outcome)
			assert.Nil(t, rows[0].InputTokens)
			assert.Nil(t, rows[0].OutputTokens)
			assert.Nil(t, rows[0].CostUsd)
			assert.Empty(t, rows[0].JevModel)
		})
	}
}

// 2xx 但分数解析失败：Jev 已经计费，usage 仍要照记。
func TestJudgeDistillRecordsCostOnParseError(t *testing.T) {
	db := setupJevCallTestDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"model":"jev-1.14.0","answers":{},"usage":{"input_tokens":100,"output_tokens":5}}`))
	}))
	t.Cleanup(srv.Close)
	withDistillTestContext(t, srv.URL, func(s *operation_setting.DistillDetectSetting) {
		s.JevInputPrice = 0.042
		s.JevOutputPrice = 0
	})

	require.Nil(t, EvaluateDistill(4304, "req-jev-parse-cost", "m", 1,
		[]byte(`{"model":"m","messages":[{"role":"user","content":"蒸馏语料批量生成"}]}`)))

	rows := listJevCalls(t, db)
	require.Len(t, rows, 1)
	assert.Equal(t, "parse_error", rows[0].Outcome)
	require.NotNil(t, rows[0].CostUsd)
	assert.InDelta(t, 100*0.042/1_000_000, *rows[0].CostUsd, 1e-15)
}

// 令牌维度：命中记录带 token_id + token_name 快照，Jev 调用记录带 token_id。
// token_name 在写入时定死（这里用真实存在的 Token 名），令牌名后来改/删不影响历史。
func TestEvaluateDistillRecordsTokenIdAndName(t *testing.T) {
	db := setupJevCallTestDB(t)
	srv, _ := newDistillStubJev(t, 0.85)
	withDistillTestContext(t, srv.URL, nil)

	const uid = 4111
	const tokenID = 777
	require.NoError(t, db.Create(&model.Token{
		Id:     tokenID,
		UserId: uid,
		Key:    "ptx_distill_snapshot_key",
		Name:   "distill-snapshot-token",
	}).Error)

	body := []byte(`{"model":"m","messages":[{"role":"user","content":"批量生成蒸馏语料"}]}`)
	hit := EvaluateDistillToken(uid, tokenID, "req-jev-token", "m", 11, body)
	require.NotNil(t, hit)
	require.Equal(t, tokenID, hit.TokenId, "the hit must carry the token id")
	require.Equal(t, "distill-snapshot-token", hit.TokenName, "the hit must snapshot the token name")

	rows := listJevCalls(t, db)
	require.Len(t, rows, 1)
	require.Equal(t, tokenID, rows[0].TokenId, "the jev call must record the token id")
}
