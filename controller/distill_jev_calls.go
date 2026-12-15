package controller

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// ListDistillJevCalls 是 Jev 判定服务调用记录的只读查询（**管理员专用**）。
//
// 用途：运营要看「判定服务到底调了多少次、判了谁的请求、当时那个用户刷得多猛
// （rpm）、成功还是失败、分数多少」——命中记录只覆盖「判中了」的那几条，
// 未命中与失败的调用只有这张表能看到。
//
// 权限：AdminAuth。**不保留**「普通用户只看自己」的分支 —— 这是排查判定
// 服务的运营工具，不是个人中心功能；管理员可以按 user_id 筛选。
type DistillJevCallView struct {
	Id         int64    `json:"id"`
	UserId     int      `json:"user_id"`
	Username   string   `json:"username,omitempty"`
	// TokenId 被检测请求所用令牌（API key）的 id；0 = 老数据。
	TokenId int `json:"token_id"`
	// TokenName 令牌名（实时反查）；查不到为空，前端显示 #id 或 -。
	TokenName  string   `json:"token_name,omitempty"`
	RequestId  string   `json:"request_id"`
	Model      string   `json:"model"`
	ChannelId  int      `json:"channel_id"`
	Rpm        int      `json:"rpm"`
	Outcome    string   `json:"outcome"`
	HttpStatus int      `json:"http_status"`
	Score      *float64 `json:"score"`
	Threshold  float64  `json:"threshold"`
	DurationMs int64    `json:"duration_ms"`
	Error      string   `json:"error"`
	CreatedAt  string   `json:"created_at"`
	// Jev 检测成本：失败调用与老记录为 null，前端显示「—」。
	JevModel     string   `json:"jev_model"`
	InputTokens  *int     `json:"input_tokens"`
	OutputTokens *int     `json:"output_tokens"`
	CostUsd      *float64 `json:"cost_usd"`
	InputPrice   *float64 `json:"input_price"`
	OutputPrice  *float64 `json:"output_price"`
}

// DistillJevCallSummary 是顶部汇总卡片；口径与列表相同的筛选条件。
//
// TotalCostUsd 只累加有花费记录的行（SUM 忽略 NULL）：失败调用与改造前的
// 老记录不计入。没有任何计费行时为 0。
//
// UnbilledTimeout / UnbilledOther 是「没有用量数据、未计入花费」的调用次数，
// 前端在花费卡片下提示，避免运营把 TotalCostUsd 当成全部成本：
//   - UnbilledTimeout：超时 —— Jev 那边可能已经处理并计费，我们拿不到用量；
//   - UnbilledOther：其余没有用量的调用（网络错误 / HTTP 错误 / 改造前的老记录）。
type DistillJevCallSummary struct {
	Total           int64    `json:"total"`
	Success         int64    `json:"success"`
	Failed          int64    `json:"failed"`
	AvgScore        *float64 `json:"avg_score"`
	AvgDurationMs   *float64 `json:"avg_duration_ms"`
	TotalCostUsd    float64  `json:"total_cost_usd"`
	UnbilledTimeout int64    `json:"unbilled_timeout"`
	UnbilledOther   int64    `json:"unbilled_other"`
	// FailedBilled「失败」里已经产生花费的次数（Jev 返回了结果但没有可用分数）。
	FailedBilled int64 `json:"failed_billed"`
}

// distillJevCallsFilter 解析列表与按用户汇总共用的筛选条件，返回一个每次都从新
// Session 起步的查询构造器。
//
// ⛔ 时间格式错误、开始晚于结束都直接报错，不能静默忽略：忽略后会退化成「全部历史」，
// 汇总花费看上去仍像正常数据，问题很难被发现。
//
// source：""=全部，"auto"=自动检测，"manual"=设置页手工试判。试判记录不经过分发，
// channel_id 恒为 0；真实检测一定落在某个检测渠道上（channel_id > 0）。
func distillJevCallsFilter(c *gin.Context) (func() *gorm.DB, error) {
	scopeUserID := 0
	if raw := strings.TrimSpace(c.Query("user_id")); raw != "" {
		id, err := strconv.Atoi(raw)
		if err != nil {
			return nil, errors.New("user_id 不是数字")
		}
		scopeUserID = id
	}
	var from, to time.Time
	if raw := strings.TrimSpace(c.Query("from")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, errors.New("开始时间格式不正确，应为 RFC3339（如 2026-11-30T00:00:00+08:00）")
		}
		from = t
	}
	if raw := strings.TrimSpace(c.Query("to")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, errors.New("结束时间格式不正确，应为 RFC3339（如 2026-11-30T23:59:59+08:00）")
		}
		to = t
	}
	if !from.IsZero() && !to.IsZero() && from.After(to) {
		return nil, errors.New("开始时间不能晚于结束时间")
	}
	// ⛔ 统一换算到服务器本地时区再比较：SQLite 把时间存成带偏移的字符串、按字符串
	// 比较，浏览器偏移（如 +00:00）和库里偏移（如 +08:00）不同时会静默算错。
	// PostgreSQL 按绝对时刻比较，换算不改变结果。
	if !from.IsZero() {
		from = from.Local()
	}
	// ⛔ 结束时间包含这一整秒：前端只精确到秒，写入时间带毫秒，用 <= 23:59:59
	// 会漏掉 23:59:59.400 这类记录；改成 < 下一秒的开始。
	var toExclusive time.Time
	if !to.IsZero() {
		toExclusive = to.Local().Truncate(time.Second).Add(time.Second)
	}
	outcome := strings.TrimSpace(c.Query("outcome"))
	source := strings.TrimSpace(c.Query("source"))
	if source != "" && source != "auto" && source != "manual" {
		return nil, errors.New("source 只能是 auto 或 manual")
	}

	// 每次 finisher（Count / Scan / Find）都从 Session 重新起飞：GORM 复用同一个
	// Statement 做多次终结会把上一次的 SELECT/ORDER 带进下一次，这里显式隔离。
	return func() *gorm.DB {
		q := model.DB.Session(&gorm.Session{}).Model(&model.DistillJevCall{})
		if scopeUserID > 0 {
			q = q.Where("user_id = ?", scopeUserID)
		}
		if outcome != "" {
			q = q.Where("outcome = ?", outcome)
		}
		if !from.IsZero() {
			q = q.Where("created_at >= ?", from)
		}
		if !toExclusive.IsZero() {
			q = q.Where("created_at < ?", toExclusive)
		}
		switch source {
		case "auto":
			q = q.Where("channel_id > 0")
		case "manual":
			q = q.Where("channel_id = 0")
		}
		return q
	}, nil
}

// distillJevUsernames 一次查出这一页的用户名；查询失败时返回空表，页面显示「-」，
// 不因为用户名查不到让整个列表报错。
func distillJevUsernames(userIDs []int) map[int]string {
	names, err := model.DistillJevCallUsernames(userIDs)
	if err != nil {
		common.SysError("distill jev calls: load usernames failed: " + err.Error())
		return map[int]string{}
	}
	return names
}

// distillJevTokenNames 一次查出这一页的令牌名；查询失败/已删令牌返回空，页面显示
// #id 或 -。
func distillJevTokenNames(tokenIDs []int) map[int]string {
	names, err := model.GetTokenNamesByIds(tokenIDs)
	if err != nil {
		common.SysError("distill jev calls: load token names failed: " + err.Error())
		return map[int]string{}
	}
	return names
}

func ListDistillJevCalls(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("p", "1"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if pageSize < 1 || pageSize > 200 {
		pageSize = 20
	}

	base, err := distillJevCallsFilter(c)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}

	var total int64
	if err := base().Count(&total).Error; err != nil {
		common.ApiError(c, err)
		return
	}

	// 汇总与列表同一套筛选，不受分页影响。
	var summary DistillJevCallSummary
	if err := base().Select(
		"COALESCE(SUM(CASE WHEN outcome = 'success' THEN 1 ELSE 0 END), 0) AS success, " +
			"COALESCE(SUM(CASE WHEN outcome <> 'success' THEN 1 ELSE 0 END), 0) AS failed, " +
			"AVG(score) AS avg_score, AVG(duration_ms) AS avg_duration_ms, " +
			"COALESCE(SUM(cost_usd), 0) AS total_cost_usd, " +
			"COALESCE(SUM(CASE WHEN cost_usd IS NULL AND outcome = 'timeout' THEN 1 ELSE 0 END), 0) AS unbilled_timeout, " +
			"COALESCE(SUM(CASE WHEN cost_usd IS NULL AND outcome <> 'timeout' THEN 1 ELSE 0 END), 0) AS unbilled_other, " +
			"COALESCE(SUM(CASE WHEN cost_usd IS NOT NULL AND outcome <> 'success' THEN 1 ELSE 0 END), 0) AS failed_billed",
	).Scan(&summary).Error; err != nil {
		common.ApiError(c, err)
		return
	}
	summary.Total = total

	var rows []model.DistillJevCall
	if err := base().Order("created_at DESC, id DESC").
		Offset((page - 1) * pageSize).Limit(pageSize).
		Find(&rows).Error; err != nil {
		common.ApiError(c, err)
		return
	}

	userIDs := make([]int, 0, len(rows))
	tokenIDs := make([]int, 0, len(rows))
	for _, r := range rows {
		userIDs = append(userIDs, r.UserId)
		if r.TokenId > 0 {
			tokenIDs = append(tokenIDs, r.TokenId)
		}
	}
	usernames := distillJevUsernames(userIDs)
	tokenNames := distillJevTokenNames(tokenIDs)

	items := make([]any, 0, len(rows))
	for _, r := range rows {
		view := DistillJevCallView{
			Id:         r.Id,
			UserId:     r.UserId,
			TokenId:    r.TokenId,
			TokenName:  tokenNames[r.TokenId],
			RequestId:  r.RequestId,
			Model:      r.Model,
			ChannelId:  r.ChannelId,
			Rpm:        r.Rpm,
			Outcome:    r.Outcome,
			HttpStatus: r.HttpStatus,
			Score:      r.Score,
			Threshold:  r.Threshold,
			DurationMs: r.DurationMs,
			Error:      r.Error,
			CreatedAt:  r.CreatedAt.Format(time.RFC3339),
			// Jev 检测成本（失败与老记录为 nil）
			JevModel:     r.JevModel,
			InputTokens:  r.InputTokens,
			OutputTokens: r.OutputTokens,
			CostUsd:      r.CostUsd,
			InputPrice:   r.InputPrice,
			OutputPrice:  r.OutputPrice,
			Username:     usernames[r.UserId],
		}
		items = append(items, view)
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"items":   items,
			"total":   total,
			"page":    page,
			"summary": summary,
		},
	})
}

// DistillJevUserCostRow 是「按用户汇总」视图的一行。
type DistillJevUserCostRow struct {
	UserId       int     `json:"user_id"`
	Username     string  `json:"username,omitempty"`
	Calls        int64   `json:"calls"`
	Success      int64   `json:"success"`
	Failed       int64   `json:"failed"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CostUsd      float64 `json:"cost_usd"`
}

// distillJevUserCostSorts 允许的排序字段 → SQL 排序表达式（白名单，防注入）。
// 同值时按 user_id 升序，保证分页稳定。
var distillJevUserCostSorts = map[string]string{
	"cost_desc":   "cost_usd DESC, user_id ASC",
	"cost_asc":    "cost_usd ASC, user_id ASC",
	"calls_desc":  "calls DESC, user_id ASC",
	"calls_asc":   "calls ASC, user_id ASC",
	"tokens_desc": "input_tokens + output_tokens DESC, user_id ASC",
	"tokens_asc":  "input_tokens + output_tokens ASC, user_id ASC",
}

// ListDistillJevCallsByUser 按用户汇总 Jev 调用记录（管理员专用），回答「钱主要花在谁身上」。
// 筛选条件与明细列表完全一致；默认按花费从高到低。
func ListDistillJevCallsByUser(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("p", "1"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if pageSize < 1 || pageSize > 200 {
		pageSize = 20
	}
	order, ok := distillJevUserCostSorts[c.DefaultQuery("sort", "cost_desc")]
	if !ok {
		common.ApiErrorMsg(c, "sort 取值不正确")
		return
	}

	base, err := distillJevCallsFilter(c)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}

	// 用户数：先 GROUP BY 再在外层计数，三种数据库通用。
	var total int64
	if err := model.DB.Table("(?) AS grouped", base().Select("user_id").Group("user_id")).
		Count(&total).Error; err != nil {
		common.ApiError(c, err)
		return
	}

	var rows []DistillJevUserCostRow
	if err := model.DB.Table("(?) AS grouped", base().Select(
		"user_id, "+
			"COUNT(*) AS calls, "+
			"COALESCE(SUM(CASE WHEN outcome = 'success' THEN 1 ELSE 0 END), 0) AS success, "+
			"COALESCE(SUM(CASE WHEN outcome <> 'success' THEN 1 ELSE 0 END), 0) AS failed, "+
			"COALESCE(SUM(input_tokens), 0) AS input_tokens, "+
			"COALESCE(SUM(output_tokens), 0) AS output_tokens, "+
			"COALESCE(SUM(cost_usd), 0) AS cost_usd",
	).Group("user_id")).
		Order(order).
		Offset((page - 1) * pageSize).Limit(pageSize).
		Scan(&rows).Error; err != nil {
		common.ApiError(c, err)
		return
	}

	userIDs := make([]int, 0, len(rows))
	for _, r := range rows {
		userIDs = append(userIDs, r.UserId)
	}
	usernames := distillJevUsernames(userIDs)
	for i := range rows {
		rows[i].Username = usernames[rows[i].UserId]
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"items": rows,
			"total": total,
			"page":  page,
		},
	})
}
