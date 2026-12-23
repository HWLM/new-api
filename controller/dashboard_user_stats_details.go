/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

For commercial licensing, please contact support@quantumnous.com
*/
package controller

// 「数据看板 -> 新用户统计」明细数据表 + 单用户趋势对比接口（admin only）。
//
//   GET /api/user_stats/details     —— 明细数据表（带分页、独立筛选）
//   GET /api/user_stats/user_trend  —— 单用户两周期趋势对比（admin 版本，无密码门）
//
// 单位约定：
//   total_consumed_usd / remaining_usd / quota → USD = quota / QuotaPerUnit
//   total_recharge_cny → 人民币 ¥（管理员页面录入即是 ¥）
//
// 字段语义提示：
//   表头「归属渠道」「归属销售」对应 users.inviter 的 business_channel / display_name；
//   子筛选区的「渠道」「销售」也按此语义筛 —— 即筛"邀请人是某销售/属某渠道"，
//   而非筛用户本人的 business_channel。

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// =========================================================
// 明细数据表
// =========================================================

type detailsFilter struct {
	username            string   // 模糊匹配 username 或 display_name
	channels            []string // 归属渠道（inviter.business_channel）IN
	sales               []string // 归属销售（inviter.display_name）IN
	userGroups          []string // users.group IN
	isVip               *bool
	isCredited          *bool  // 是否授信客户：credit_records 中有授信记录
	lastConsumeDateFrom string // YYYY-MM-DD, 用户最后一次消耗日期 >= 这一天
	page                int
	pageSize            int
	sortBy              string // username / display_name / last_consume / consumed / recharge / remaining / created
	sortDir             string // asc / desc
}

type detailsRow struct {
	UserId             int     `json:"user_id"`
	Username           string  `json:"username"`
	DisplayName        string  `json:"display_name"`
	IsVipCustomer      bool    `json:"is_vip_customer"`
	IsOfficial         bool    `json:"is_official"` // group ∈ OfficialUserGroups
	IsCredited         bool    `json:"is_credited"` // credit_records 中有授信记录
	BusinessChannel    string  `json:"business_channel"`
	InviterDisplayName string  `json:"inviter_display_name"`
	UserGroup          string  `json:"user_group"`
	LastConsumeAt      int64   `json:"last_consume_at"` // unix 秒；0 表示无
	LastRechargeAt     int64   `json:"last_recharge_at"`
	TotalRequests      int64   `json:"total_requests"`
	TotalTokens        int64   `json:"total_tokens"`
	TotalRechargeCny   float64 `json:"total_recharge_cny"`
	TotalCreditCny     float64 `json:"total_credit_cny"`
	TotalRepaymentCny  float64 `json:"total_repayment_cny"`
	TotalConsumedUsd   float64 `json:"total_consumed_usd"`
	RemainingUsd       float64 `json:"remaining_usd"`
}

type detailsResp struct {
	Rows     []detailsRow `json:"rows"`
	Total    int64        `json:"total"`
	Page     int          `json:"page"`
	PageSize int          `json:"page_size"`
}

func parseDetailsFilter(c *gin.Context) *detailsFilter {
	f := &detailsFilter{
		username:            strings.TrimSpace(c.Query("username")),
		channels:            splitCSV(c.Query("channel")),
		sales:               splitCSV(c.Query("sales")),
		userGroups:          splitCSV(c.Query("user_group")),
		lastConsumeDateFrom: strings.TrimSpace(c.Query("last_consume_date_from")),
		sortBy:              strings.TrimSpace(c.Query("sort_by")),
		sortDir:             strings.ToLower(strings.TrimSpace(c.Query("sort_dir"))),
	}
	if v := c.Query("is_vip"); v != "" {
		b, e := strconv.ParseBool(v)
		if e == nil {
			f.isVip = &b
		}
	}
	if v := c.Query("is_credited"); v != "" {
		b, e := strconv.ParseBool(v)
		if e == nil {
			f.isCredited = &b
		}
	}
	if p, err := strconv.Atoi(c.Query("page")); err == nil && p > 0 {
		f.page = p
	} else {
		f.page = 1
	}
	if ps, err := strconv.Atoi(c.Query("page_size")); err == nil && ps > 0 && ps <= 200 {
		f.pageSize = ps
	} else {
		f.pageSize = 20
	}
	if f.sortDir != "asc" && f.sortDir != "desc" {
		f.sortDir = "desc"
	}
	return f
}

// detailsSortColumn 把 sortBy 映射到 users 表 / 聚合后字段。
// 对于 logs 聚合字段（last_consume / consumed / recharge / requests / tokens），无法在 users 表层 ORDER BY，
// 需要先聚合再排序 —— 这里仅返回 users 表能直接 ORDER BY 的列；其余在内存中排序。
func detailsSortColumnUserTable(sortBy string) string {
	switch sortBy {
	case "username":
		return "username"
	case "display_name":
		return "display_name"
	case "remaining":
		return "quota"
	case "created":
		return "created_at"
	case "":
		return "id"
	}
	return "" // 聚合字段，需要内存排序
}

// GetUserStatsDetails 明细数据列表。
//
// 数据流：
//  1. 用 users 表先过滤（username/inviter/user_group/is_vip）→ 候选 user_id
//  2. 如果有 last_consume_date_from → logs 子查询过滤
//  3. count + 分页（users 表层能 ORDER BY 的字段直接走 SQL；聚合字段走内存排序）
//  4. 当前页 user_ids 反查 logs 聚合拿展示字段
func GetUserStatsDetails(c *gin.Context) {
	f := parseDetailsFilter(c)

	// 1. 「归属」过滤需要先查出 inviter 候选 ids
	var inviterIds []int
	needInviterFilter := len(f.channels) > 0 || len(f.sales) > 0
	if needInviterFilter {
		tx := model.DB.Model(&model.User{}).Where("business_channel <> ''")
		if len(f.channels) > 0 {
			tx = tx.Where("business_channel IN ?", f.channels)
		}
		if len(f.sales) > 0 {
			tx = tx.Where("display_name IN ?", f.sales)
		}
		if err := tx.Pluck("id", &inviterIds).Error; err != nil {
			common.ApiError(c, err)
			return
		}
		if len(inviterIds) == 0 {
			c.JSON(http.StatusOK, gin.H{
				"success": true,
				"data":    detailsResp{Rows: []detailsRow{}, Total: 0, Page: f.page, PageSize: f.pageSize},
			})
			return
		}
	}

	// 2. 拼 users WHERE
	userTx := model.DB.Model(&model.User{})
	if f.username != "" {
		userTx = userTx.Where("username LIKE ? OR display_name LIKE ?",
			"%"+f.username+"%", "%"+f.username+"%")
	}
	if needInviterFilter {
		userTx = userTx.Where("inviter_id IN ?", inviterIds)
	}
	if len(f.userGroups) > 0 {
		userTx = userTx.Where(commonUserGroupCol()+" IN ?", f.userGroups)
	}
	if f.isVip != nil {
		userTx = userTx.Where("is_vip_customer = ?", *f.isVip)
	}
	{
		tx, hasAny, err := applyCreditedUserFilter(userTx, f.isCredited)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		if !hasAny {
			c.JSON(http.StatusOK, gin.H{
				"success": true,
				"data":    detailsResp{Rows: []detailsRow{}, Total: 0, Page: f.page, PageSize: f.pageSize},
			})
			return
		}
		userTx = tx
	}

	// 3. last_consume_date_from：拿到最后消费日期 >= X 的 user_ids
	//   为避免全表扫 logs，优先用 vip_daily_consumptions.stat_date（写入即"当天有消费"），
	//   阈值 <= 昨天时结果全部来自汇总表；阈值涉及今天时再补一次今天的 logs（时间窗内走 created_at 索引）。
	if f.lastConsumeDateFrom != "" {
		loc := time.Now().Location()
		if _, err := time.ParseInLocation("2006-01-02", f.lastConsumeDateFrom, loc); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "invalid last_consume_date_from"})
			return
		}
		now := time.Now()
		todayStr := now.Format("2006-01-02")
		idSet := map[int]struct{}{}

		// 汇总表：stat_date >= 阈值 且 <= 昨天
		if f.lastConsumeDateFrom < todayStr {
			var histIds []int
			if err := model.DB.Model(&model.VipDailyConsumption{}).
				Where("stat_date >= ? AND stat_date < ?", f.lastConsumeDateFrom, todayStr).
				Distinct("user_id").
				Pluck("user_id", &histIds).Error; err != nil {
				common.ApiError(c, err)
				return
			}
			for _, id := range histIds {
				idSet[id] = struct{}{}
			}
		}

		// 今天段：阈值 <= 今天 时都需要补今天 logs
		if f.lastConsumeDateFrom <= todayStr {
			todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).Unix()
			todayEnd := now.Unix()
			var todayIds []int
			if err := model.LOG_DB.Model(&model.Log{}).
				Where("type = ?", model.LogTypeConsume).
				Where("user_id > 0").
				Where("created_at >= ? AND created_at <= ?", todayStart, todayEnd).
				Distinct("user_id").
				Pluck("user_id", &todayIds).Error; err != nil {
				common.ApiError(c, err)
				return
			}
			for _, id := range todayIds {
				idSet[id] = struct{}{}
			}
		}

		if len(idSet) == 0 {
			c.JSON(http.StatusOK, gin.H{
				"success": true,
				"data":    detailsResp{Rows: []detailsRow{}, Total: 0, Page: f.page, PageSize: f.pageSize},
			})
			return
		}
		matchingIds := make([]int, 0, len(idSet))
		for id := range idSet {
			matchingIds = append(matchingIds, id)
		}
		userTx = userTx.Where("id IN ?", matchingIds)
	}

	// 4. count total
	var total int64
	if err := userTx.Count(&total).Error; err != nil {
		common.ApiError(c, err)
		return
	}

	// 5. 用户表层能 ORDER BY 的字段直接 SQL 分页；聚合字段走"先全量取候选 ids 再内存排序"
	sortCol := detailsSortColumnUserTable(f.sortBy)
	type userBrief struct {
		Id              int
		Username        string
		DisplayName     string
		IsVipCustomer   bool
		BusinessChannel string
		InviterId       int
		Quota           int64
		UserGroup       string
	}
	var users []userBrief
	userSelect := "id, username, display_name, is_vip_customer, business_channel, inviter_id, quota, " +
		commonUserGroupCol() + " AS user_group"
	if sortCol != "" {
		// 直接 SQL 分页
		offset := (f.page - 1) * f.pageSize
		if err := userTx.
			Select(userSelect).
			Order(sortCol + " " + f.sortDir).
			Limit(f.pageSize).
			Offset(offset).
			Scan(&users).Error; err != nil {
			common.ApiError(c, err)
			return
		}
	} else {
		// 聚合字段排序：先取出所有候选用户的 id（仅基本字段），再聚合排序，最后分页
		if err := userTx.
			Select(userSelect).
			Scan(&users).Error; err != nil {
			common.ApiError(c, err)
			return
		}
	}
	if len(users) == 0 {
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"data":    detailsResp{Rows: []detailsRow{}, Total: total, Page: f.page, PageSize: f.pageSize},
		})
		return
	}

	// 6. consume 聚合（quota/请求数/tokens/最后消费时间）
	//   历史段（<= 昨天）读 vip_daily_consumptions —— tokens 已含 Claude 缓存补偿，
	//   quota 走净口径（写入时已扣除退款），一次 GROUP BY user_id 完成，避免全量扫 logs；
	//   今天段实时聚合 logs（时间窗小，命中 created_at 索引），并单独补加当天 Claude 缓存 token。
	//   last_consume_at 用今天 logs 的 MAX(created_at)，若没有则回退取历史段的 MAX(stat_date)。
	userIds := make([]int, 0, len(users))
	for _, u := range users {
		userIds = append(userIds, u.Id)
	}
	type consumeAgg struct {
		UserId         int
		TotalQuota     int64
		RequestCount   int64
		TotalTokens    int64
		LastConsumedAt int64
	}
	consumeMap := map[int]consumeAgg{}

	now := time.Now()
	loc := now.Location()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).Unix()
	todayEnd := now.Unix()

	// 6a. 历史段（<= 昨天）：从 vip_daily_consumptions 一次 GROUP BY 拿到 quota/requests/tokens + MAX(last_consumed_at)
	{
		type histRow struct {
			UserId         int
			TotalQuota     int64
			RequestCount   int64
			TotalTokens    int64
			LastConsumedAt int64
		}
		var rows []histRow
		yesterdayStr := now.AddDate(0, 0, -1).Format("2006-01-02")
		if err := model.DB.Model(&model.VipDailyConsumption{}).
			Where("user_id IN ?", userIds).
			Where("stat_date <= ?", yesterdayStr).
			Select("user_id, " +
				"COALESCE(SUM(quota), 0) AS total_quota, " +
				"COALESCE(SUM(request_count), 0) AS request_count, " +
				"COALESCE(SUM(tokens), 0) AS total_tokens, " +
				"COALESCE(MAX(last_consumed_at), 0) AS last_consumed_at").
			Group("user_id").
			Scan(&rows).Error; err != nil {
			common.ApiError(c, err)
			return
		}
		for _, r := range rows {
			consumeMap[r.UserId] = consumeAgg{
				UserId:         r.UserId,
				TotalQuota:     r.TotalQuota,
				RequestCount:   r.RequestCount,
				TotalTokens:    r.TotalTokens,
				LastConsumedAt: r.LastConsumedAt,
			}
		}
	}

	// 6b. 今天段：实时聚合 logs（净口径，与 vip_daily_consumption.quota 一致）
	{
		type todayRow struct {
			UserId         int
			TotalQuota     int64
			RequestCount   int64
			TotalTokens    int64
			LastConsumedAt int64
		}
		var rows []todayRow
		if err := model.LOG_DB.Model(&model.Log{}).
			Where("type IN ?", model.NetQuotaSumTypes()).
			Where("user_id IN ?", userIds).
			Where("created_at >= ? AND created_at <= ?", todayStart, todayEnd).
			Select(fmt.Sprintf(
				"user_id, %s AS total_quota, "+
					"COUNT(CASE WHEN type = %d THEN 1 END) AS request_count, "+
					"COALESCE(SUM(CASE WHEN type = %d THEN prompt_tokens + completion_tokens ELSE 0 END), 0) AS total_tokens, "+
					"COALESCE(MAX(CASE WHEN type = %d THEN created_at END), 0) AS last_consumed_at",
				model.NetQuotaSumExpr(), model.LogTypeConsume, model.LogTypeConsume, model.LogTypeConsume)).
			Group("user_id").
			Scan(&rows).Error; err != nil {
			common.ApiError(c, err)
			return
		}
		for _, r := range rows {
			agg := consumeMap[r.UserId]
			agg.UserId = r.UserId
			agg.TotalQuota += r.TotalQuota
			agg.RequestCount += r.RequestCount
			agg.TotalTokens += r.TotalTokens
			if r.LastConsumedAt > agg.LastConsumedAt {
				agg.LastConsumedAt = r.LastConsumedAt
			}
			consumeMap[r.UserId] = agg
		}
	}

	// 6c. 今天段：Claude 语义 prompt_tokens 是净输入，需要补加当天的 cache_tokens + cache_creation_tokens。
	// 时间窗只有当天，捞回的 other 行数远小于历史全量扫描。
	claudeExtra, err := model.SumClaudeCacheTokensByUsers(todayStart, todayEnd, userIds)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	for uid, extra := range claudeExtra {
		agg := consumeMap[uid]
		agg.UserId = uid
		agg.TotalTokens += extra
		consumeMap[uid] = agg
	}

	// 7. recharge 聚合：历史段读 vip_daily_consumptions.recharge_amount + last_recharge_at，
	//    今天段读 logs。避免对 logs 无时间窗全表 GROUP BY。
	//    授信不在这里：它只认 credit_records（见第 7c 步），与「充值-授信统计」页同源。
	type rechargeAgg struct {
		UserId         int
		TotalRecharge  float64
		LastRechargeAt int64
	}
	rechargeMap := map[int]rechargeAgg{}
	yesterdayStr := now.AddDate(0, 0, -1).Format("2006-01-02")

	// 7a. 历史段：vip_daily_consumptions（一次 GROUP BY user_id）
	{
		type histRow struct {
			UserId         int
			TotalRecharge  float64
			LastRechargeAt int64
		}
		var rows []histRow
		if err := model.DB.Model(&model.VipDailyConsumption{}).
			Where("user_id IN ?", userIds).
			Where("stat_date <= ?", yesterdayStr).
			Select("user_id, " +
				"COALESCE(SUM(recharge_amount), 0) AS total_recharge, " +
				"COALESCE(MAX(last_recharge_at), 0) AS last_recharge_at").
			Group("user_id").
			Scan(&rows).Error; err != nil {
			common.ApiError(c, err)
			return
		}
		for _, r := range rows {
			rechargeMap[r.UserId] = rechargeAgg{
				UserId:         r.UserId,
				TotalRecharge:  r.TotalRecharge,
				LastRechargeAt: r.LastRechargeAt,
			}
		}
	}

	// 7b. 今天段：logs today window
	{
		type todayRow struct {
			UserId         int
			TotalRecharge  float64
			LastRechargeAt int64
		}
		var rows []todayRow
		selectExpr, selectArgs := model.ManageQuotaAmountsSelect(true)
		if err := model.LOG_DB.Model(&model.Log{}).
			Where("type = ?", model.LogTypeManage).
			Where("operation_type = ?", model.OperationTypeQuota).
			Where("quota_type IN ?", model.ManageQuotaAmountTypes()).
			Where("user_id IN ?", userIds).
			Where("created_at >= ? AND created_at <= ?", todayStart, todayEnd).
			Select(selectExpr, selectArgs...).
			Group("user_id").
			Scan(&rows).Error; err != nil {
			common.ApiError(c, err)
			return
		}
		for _, r := range rows {
			agg := rechargeMap[r.UserId]
			agg.UserId = r.UserId
			agg.TotalRecharge += r.TotalRecharge
			if r.LastRechargeAt > agg.LastRechargeAt {
				agg.LastRechargeAt = r.LastRechargeAt
			}
			rechargeMap[r.UserId] = agg
		}
	}

	// 7c. 总授信：全时间口径，只读 credit_records。
	// 不走「汇总表 + 今天 logs」那条路，因为历史补录的授信只写这张表（不改额度、不写 logs），
	// 走旧路径会漏掉补录数据，也会与「充值-授信统计」页的总授信金额对不上账。
	creditAggMap, err := model.SumCreditByUsers(userIds)
	if err != nil {
		common.ApiError(c, err)
		return
	}

	// 8. inviter display_name / business_channel 反查
	inviterDisplayMap := map[int]string{}
	inviterChannelMap := map[int]string{}
	{
		inviterIdSet := map[int]struct{}{}
		for _, u := range users {
			if u.InviterId > 0 {
				inviterIdSet[u.InviterId] = struct{}{}
			}
		}
		if len(inviterIdSet) > 0 {
			ids := make([]int, 0, len(inviterIdSet))
			for id := range inviterIdSet {
				ids = append(ids, id)
			}
			type row struct {
				Id              int
				DisplayName     string
				BusinessChannel string
			}
			var inv []row
			if err := model.DB.Model(&model.User{}).
				Select("id, display_name, business_channel").
				Where("id IN ?", ids).
				Scan(&inv).Error; err != nil {
				common.ApiError(c, err)
				return
			}
			for _, r := range inv {
				// 「归属销售」语义：邀请人 business_channel 非空才算销售；
				// 否则可能是普通客户邀请普通客户，display_name 不参与展示。
				inviterChannelMap[r.Id] = r.BusinessChannel
				if r.BusinessChannel != "" {
					inviterDisplayMap[r.Id] = r.DisplayName
				}
			}
		}
	}

	// 9. 正式用户判定：使用现有 GetOfficialUserIds，返回所有正式用户 id 集合
	officialSet := map[int]struct{}{}
	{
		ids, err := model.GetOfficialUserIds()
		if err == nil {
			for _, id := range ids {
				officialSet[id] = struct{}{}
			}
		}
	}

	// 10. 拼装 detailsRow
	creditedSet := loadCreditedUserSet()
	rows := make([]detailsRow, 0, len(users))
	for _, u := range users {
		ca := consumeMap[u.Id]
		ra := rechargeMap[u.Id]
		_, isOfficial := officialSet[u.Id]
		_, isCredited := creditedSet[u.Id]
		rows = append(rows, detailsRow{
			UserId:             u.Id,
			Username:           u.Username,
			DisplayName:        u.DisplayName,
			IsVipCustomer:      u.IsVipCustomer,
			IsOfficial:         isOfficial,
			IsCredited:         isCredited,
			BusinessChannel:    inviterChannelMap[u.InviterId],
			InviterDisplayName: inviterDisplayMap[u.InviterId],
			UserGroup:          u.UserGroup,
			LastConsumeAt:      ca.LastConsumedAt,
			LastRechargeAt:     ra.LastRechargeAt,
			TotalRequests:      ca.RequestCount,
			TotalTokens:        ca.TotalTokens,
			TotalRechargeCny:   ra.TotalRecharge,
			TotalCreditCny:     creditAggMap[u.Id].TotalCredit,
			TotalRepaymentCny:  creditAggMap[u.Id].TotalRepayment,
			TotalConsumedUsd:   quotaToUSD(ca.TotalQuota),
			RemainingUsd:       quotaToUSD(u.Quota),
		})
	}

	// 11. 聚合字段排序 + 分页（仅当 sortCol == "" 时走这里；SQL 分页那条已经返回）
	if sortCol == "" {
		sortRowsByAggregate(rows, f.sortBy, f.sortDir)
		offset := (f.page - 1) * f.pageSize
		end := offset + f.pageSize
		if offset > len(rows) {
			rows = []detailsRow{}
		} else {
			if end > len(rows) {
				end = len(rows)
			}
			rows = rows[offset:end]
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    detailsResp{Rows: rows, Total: total, Page: f.page, PageSize: f.pageSize},
	})
}

func sortRowsByAggregate(rows []detailsRow, sortBy, sortDir string) {
	less := func(i, j int) bool { return rows[i].UserId < rows[j].UserId }
	switch sortBy {
	case "last_consume":
		less = func(i, j int) bool { return rows[i].LastConsumeAt < rows[j].LastConsumeAt }
	case "last_recharge":
		less = func(i, j int) bool { return rows[i].LastRechargeAt < rows[j].LastRechargeAt }
	case "consumed":
		less = func(i, j int) bool { return rows[i].TotalConsumedUsd < rows[j].TotalConsumedUsd }
	case "recharge":
		less = func(i, j int) bool { return rows[i].TotalRechargeCny < rows[j].TotalRechargeCny }
	case "credit":
		less = func(i, j int) bool { return rows[i].TotalCreditCny < rows[j].TotalCreditCny }
	case "repayment":
		less = func(i, j int) bool { return rows[i].TotalRepaymentCny < rows[j].TotalRepaymentCny }
	case "requests":
		less = func(i, j int) bool { return rows[i].TotalRequests < rows[j].TotalRequests }
	case "tokens":
		less = func(i, j int) bool { return rows[i].TotalTokens < rows[j].TotalTokens }
	}
	if sortDir == "desc" {
		orig := less
		less = func(i, j int) bool { return orig(j, i) }
	}
	sort.SliceStable(rows, less)
}

// commonUserGroupCol 返回 users 表 "group" 列的安全引用（与 model/main.go 的命名一致）。
// group 是 SQL 保留字，PG 用 "group"，MySQL/SQLite 用 `group`。
func commonUserGroupCol() string {
	// 复用 model 层暴露的列引用变量（commonGroupCol 是 logs/users 共用的 group 列引用）
	return model.UsersGroupCol()
}

// loadCreditedUserSet 返回「授信客户」user_id 集合（credit_records 中有 type=授信 的记录）。
// 查询失败时返回空集合并吞掉错误 —— 这个标签只影响展示，不该让整张明细表加载失败。
func loadCreditedUserSet() map[int]struct{} {
	set := map[int]struct{}{}
	ids, err := model.GetCreditedUserIds()
	if err != nil {
		common.SysError("failed to load credited user ids: " + err.Error())
		return set
	}
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// applyCreditedUserFilter 按「是否授信客户」过滤 users 查询。
// 授信客户集合存在 credit_records 而非 users 表，无法直接 WHERE，只能先取 id 再 IN / NOT IN。
// 第二个返回值为 false 表示该条件下不可能有任何用户命中，调用方应直接返回空结果。
func applyCreditedUserFilter(tx *gorm.DB, isCredited *bool) (*gorm.DB, bool, error) {
	if isCredited == nil {
		return tx, true, nil
	}
	ids, err := model.GetCreditedUserIds()
	if err != nil {
		return nil, false, err
	}
	if *isCredited {
		// 要求是授信客户，但一个授信记录都没有 → 必然空结果
		if len(ids) == 0 {
			return tx, false, nil
		}
		return tx.Where("id IN ?", ids), true, nil
	}
	// 要求非授信客户：没有任何授信用户时所有人都符合，不必加条件
	if len(ids) == 0 {
		return tx, true, nil
	}
	return tx.Where("id NOT IN ?", ids), true, nil
}

// =========================================================
// 单用户趋势对比（admin 版，复用 model.GetVipStatsTrend）
// =========================================================

// GetUserStatsUserTrend GET /api/user_stats/user_trend
// 与 /api/vip_stats/trend 同样的 model 逻辑，但用 admin auth 替代 password gate。
func GetUserStatsUserTrend(c *gin.Context) {
	userId, _ := strconv.Atoi(c.Query("user_id"))
	if userId <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "user_id required"})
		return
	}
	granularity := c.Query("granularity")
	if granularity == "" {
		granularity = "day"
	}
	currStart := c.Query("current_start")
	currEnd := c.Query("current_end")
	compStart := c.Query("compare_start")
	compEnd := c.Query("compare_end")
	if currStart == "" || currEnd == "" || compStart == "" || compEnd == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "current_start/current_end/compare_start/compare_end required",
		})
		return
	}
	currStartHour, _ := strconv.Atoi(c.DefaultQuery("current_start_hour", "0"))
	currEndHour, _ := strconv.Atoi(c.DefaultQuery("current_end_hour", "23"))
	compStartHour, _ := strconv.Atoi(c.DefaultQuery("compare_start_hour", "0"))
	compEndHour, _ := strconv.Atoi(c.DefaultQuery("compare_end_hour", "23"))

	currQ := model.TrendQuery{
		UserId:      userId,
		Granularity: granularity,
		StartDate:   currStart,
		EndDate:     currEnd,
		StartHour:   currStartHour,
		EndHour:     currEndHour,
	}
	compQ := model.TrendQuery{
		UserId:      userId,
		Granularity: granularity,
		StartDate:   compStart,
		EndDate:     compEnd,
		StartHour:   compStartHour,
		EndHour:     compEndHour,
	}
	resp, err := model.GetVipStatsTrend(currQ, compQ)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": resp})
}

// =========================================================
// 明细数据「按天统计」tab
// =========================================================

type detailsDailyFilter struct {
	startDate  string // YYYY-MM-DD（必填）
	endDate    string // YYYY-MM-DD（必填）
	username   string
	channels   []string
	sales      []string
	userGroups []string
	isVip      *bool
	isCredited *bool // 是否授信客户：credit_records 中有授信记录
	page       int
	pageSize   int
	sortBy     string // date / username / display_name / requests / consumed / tokens
	sortDir    string
}

type detailsDailyRow struct {
	Date               string  `json:"date"` // YYYY-MM-DD
	UserId             int     `json:"user_id"`
	Username           string  `json:"username"`
	DisplayName        string  `json:"display_name"`
	IsVipCustomer      bool    `json:"is_vip_customer"`
	IsOfficial         bool    `json:"is_official"`
	IsCredited         bool    `json:"is_credited"` // credit_records 中有授信记录
	BusinessChannel    string  `json:"business_channel"`
	InviterDisplayName string  `json:"inviter_display_name"`
	UserGroup          string  `json:"user_group"`
	DailyRequests      int64   `json:"daily_requests"`
	DailyConsumedUsd   float64 `json:"daily_consumed_usd"`
	DailyTokens        int64   `json:"daily_tokens"`
	// 当日统计专用：用户实时余额（与查询日期无关）；daily 接口不填该字段，omitempty 不输出
	RemainingUsd *float64 `json:"remaining_usd,omitempty"`
	// 当日统计专用：当天管理员"调整额度-充值"录入的金额（人民币 ¥）；daily 接口不填，omitempty 不输出
	DailyRechargeCny *float64 `json:"daily_recharge_cny,omitempty"`
	// 当天管理员"调整额度-授信"录入的金额（人民币 ¥）；无授信时不输出
	DailyCreditCny *float64 `json:"daily_credit_cny,omitempty"`
	// 授信回款实收：type=2 Amount，按登记日统计，不扣核销或处置。
	DailyRepaymentCny *float64 `json:"daily_repayment_cny,omitempty"`
}

type detailsDailyResp struct {
	Rows     []detailsDailyRow `json:"rows"`
	Total    int64             `json:"total"`
	Page     int               `json:"page"`
	PageSize int               `json:"page_size"`
	// 整个查询范围（未分页）内的汇总；用于表格顶部展示"充值总计 / 消耗总计"。
	TotalConsumedUsd  float64 `json:"total_consumed_usd"`
	TotalRechargeCny  float64 `json:"total_recharge_cny"`
	TotalCreditCny    float64 `json:"total_credit_cny"`
	TotalRepaymentCny float64 `json:"total_repayment_cny"`
}

// parseDetailsDailyFilter 与 parseDetailsFilter 共享了大部分字段，但 date 维度强制传入。
func parseDetailsDailyFilter(c *gin.Context) (*detailsDailyFilter, error) {
	f := &detailsDailyFilter{
		startDate:  strings.TrimSpace(c.Query("start_date")),
		endDate:    strings.TrimSpace(c.Query("end_date")),
		username:   strings.TrimSpace(c.Query("username")),
		channels:   splitCSV(c.Query("channel")),
		sales:      splitCSV(c.Query("sales")),
		userGroups: splitCSV(c.Query("user_group")),
		sortBy:     strings.TrimSpace(c.Query("sort_by")),
		sortDir:    strings.ToLower(strings.TrimSpace(c.Query("sort_dir"))),
	}
	if v := c.Query("is_vip"); v != "" {
		b, e := strconv.ParseBool(v)
		if e == nil {
			f.isVip = &b
		}
	}
	if v := c.Query("is_credited"); v != "" {
		b, e := strconv.ParseBool(v)
		if e == nil {
			f.isCredited = &b
		}
	}
	if p, err := strconv.Atoi(c.Query("page")); err == nil && p > 0 {
		f.page = p
	} else {
		f.page = 1
	}
	if ps, err := strconv.Atoi(c.Query("page_size")); err == nil && ps > 0 && ps <= 200 {
		f.pageSize = ps
	} else {
		f.pageSize = 20
	}
	if f.sortDir != "asc" && f.sortDir != "desc" {
		f.sortDir = "desc"
	}
	// 默认排序：按日期倒序，同日期内 user_id asc 稳定
	if f.sortBy == "" {
		f.sortBy = "date"
		f.sortDir = "desc"
	}
	if f.startDate == "" || f.endDate == "" {
		return nil, fmt.Errorf("start_date / end_date required")
	}
	return f, nil
}

// GetUserStatsDetailsDaily 「按天统计」明细：每用户每天一行（仅当天有数据才出现）。
//
// 数据流：
//  1. 按 filter 拿候选 user_ids（与 details 接口同样的过滤逻辑）
//  2. 历史段 [start, min(end, yesterday)] 从 vip_daily_consumptions 读
//  3. 含今天 → 今天那天实时聚合 logs
//  4. 用候选 user_ids IN 限定；某用户某天三项全 0 不入库 → 也不出现在结果
//  5. 内存合并、排序、分页
func GetUserStatsDetailsDaily(c *gin.Context) {
	f, err := parseDetailsDailyFilter(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": err.Error()})
		return
	}

	// 1. 候选 user_ids（与 details 接口对齐：username / channel / sales / user_group / is_vip）
	candidateIds, ok, err := resolveDailyCandidateUserIds(f)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if !ok {
		// 过滤命中 0 用户，直接空返回
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"data":    detailsDailyResp{Rows: []detailsDailyRow{}, Total: 0, Page: f.page, PageSize: f.pageSize},
		})
		return
	}

	// 2. 历史段：vip_daily_consumptions（[start, min(end, yesterday)]）
	now := time.Now()
	loc := now.Location()
	todayStr := now.Format("2006-01-02")
	histEnd := f.endDate
	if histEnd >= todayStr {
		histEnd = now.AddDate(0, 0, -1).Format("2006-01-02")
	}

	type aggRow struct {
		UserId       int
		Date         string
		Quota        int64
		RequestCount int64
		Tokens       int64
		Recharge     float64
		Credit       float64
		Repayment    float64
	}
	aggMap := make(map[string]aggRow) // key = userId#date

	if f.startDate <= histEnd {
		tx := model.DB.Model(&model.VipDailyConsumption{}).
			Where("stat_date >= ? AND stat_date <= ?", f.startDate, histEnd)
		if candidateIds != nil {
			tx = tx.Where("user_id IN ?", candidateIds)
		}
		type row struct {
			UserId         int
			StatDate       string
			Quota          int64
			RequestCount   int64
			Tokens         int64
			RechargeAmount float64
		}
		var rows []row
		if err := tx.
			Select("user_id, stat_date, quota, request_count, tokens, recharge_amount").
			Scan(&rows).Error; err != nil {
			common.ApiError(c, err)
			return
		}
		for _, r := range rows {
			k := fmt.Sprintf("%d#%s", r.UserId, r.StatDate)
			aggMap[k] = aggRow{
				UserId:       r.UserId,
				Date:         r.StatDate,
				Quota:        r.Quota,
				RequestCount: r.RequestCount,
				Tokens:       r.Tokens,
				Recharge:     r.RechargeAmount,
			}
		}
	}

	// 3. 含今天 → 实时聚合 logs（净口径：与 vip_daily_consumption.quota 保持一致）
	if f.startDate <= todayStr && f.endDate >= todayStr {
		todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).Unix()
		todayEnd := now.Unix()
		tx := model.LOG_DB.Model(&model.Log{}).
			Where("type IN ?", model.NetQuotaSumTypes()).
			Where("user_id > 0").
			Where("created_at >= ? AND created_at <= ?", todayStart, todayEnd)
		if candidateIds != nil {
			tx = tx.Where("user_id IN ?", candidateIds)
		}
		type row struct {
			UserId       int
			TotalQuota   int64
			RequestCount int64
			TotalTokens  int64
		}
		var rows []row
		if err := tx.
			Select(fmt.Sprintf(
				"user_id, %s AS total_quota, "+
					"COUNT(CASE WHEN type = %d THEN 1 END) AS request_count, "+
					"COALESCE(SUM(CASE WHEN type = %d THEN prompt_tokens + completion_tokens ELSE 0 END), 0) AS total_tokens",
				model.NetQuotaSumExpr(), model.LogTypeConsume, model.LogTypeConsume)).
			Group("user_id").
			Scan(&rows).Error; err != nil {
			common.ApiError(c, err)
			return
		}
		for _, r := range rows {
			// 跳过三项全 0 的（极少出现，但保险一下）
			if r.TotalQuota == 0 && r.RequestCount == 0 && r.TotalTokens == 0 {
				continue
			}
			k := fmt.Sprintf("%d#%s", r.UserId, todayStr)
			// 保留可能已经写入的 Recharge / Credit（下一步单独聚合）
			existing := aggMap[k]
			aggMap[k] = aggRow{
				UserId:       r.UserId,
				Date:         todayStr,
				Quota:        r.TotalQuota,
				RequestCount: r.RequestCount,
				Tokens:       r.TotalTokens,
				Recharge:     existing.Recharge,
				Credit:       existing.Credit,
			}
		} // Claude 语义请求补加缓存 token，口径与 vip_daily_consumption 落盘一致。
		claudeExtra, err := model.SumClaudeCacheTokensByUsers(todayStart, todayEnd, candidateIds)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		for uid, extra := range claudeExtra {
			k := fmt.Sprintf("%d#%s", uid, todayStr)
			a := aggMap[k]
			a.Tokens += extra
			aggMap[k] = a
		}

		// 今天的充值：logs 表实时聚合，口径与 vip_daily_consumption.recharge_amount 一致（¥）。
		// 授信不在这里：它按天读 credit_records（见下一步）。
		rechargeTx := model.LOG_DB.Model(&model.Log{}).
			Where("type = ?", model.LogTypeManage).
			Where("operation_type = ?", model.OperationTypeQuota).
			Where("quota_type IN ?", model.ManageQuotaAmountTypes()).
			Where("user_id > 0").
			Where("created_at >= ? AND created_at <= ?", todayStart, todayEnd)
		if candidateIds != nil {
			rechargeTx = rechargeTx.Where("user_id IN ?", candidateIds)
		}
		type rechargeRow struct {
			UserId        int
			TotalRecharge float64
		}
		var rechargeRows []rechargeRow
		selectExpr, selectArgs := model.ManageQuotaAmountsSelect(false)
		if err := rechargeTx.
			Select(selectExpr, selectArgs...).
			Group("user_id").
			Scan(&rechargeRows).Error; err != nil {
			common.ApiError(c, err)
			return
		}
		for _, r := range rechargeRows {
			if r.TotalRecharge == 0 {
				continue
			}
			k := fmt.Sprintf("%d#%s", r.UserId, todayStr)
			a := aggMap[k]
			// 补齐 UserId/Date（此前若无消费日志，a 是零值）
			a.UserId = r.UserId
			a.Date = todayStr
			a.Recharge += r.TotalRecharge
			aggMap[k] = a
		}
	}

	// 3b. 授信：按 (用户, 天) 读 credit_records，覆盖整个查询区间（含今天）。
	// 与「充值-授信统计」页同源，历史补录的授信会落在补录时填写的那一天。
	{
		rangeStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
		if start, err := time.ParseInLocation("2006-01-02", f.startDate, loc); err == nil {
			rangeStart = start
		}
		rangeEnd := now
		if end, err := time.ParseInLocation("2006-01-02", f.endDate, loc); err == nil {
			rangeEnd = end.AddDate(0, 0, 1).Add(-time.Second)
		}
		creditRows, err := model.SumCreditByUserDay(rangeStart.Unix(), rangeEnd.Unix(), candidateIds)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		for _, r := range creditRows {
			if r.TotalCredit == 0 && r.TotalRepayment == 0 {
				continue
			}
			k := fmt.Sprintf("%d#%s", r.UserId, r.Day)
			a := aggMap[k]
			// 该用户那天可能既无消费也无充值，a 是零值，需要补齐 UserId/Date
			a.UserId = r.UserId
			a.Date = r.Day
			a.Credit += r.TotalCredit
			a.Repayment += r.TotalRepayment
			aggMap[k] = a
		}
	}

	if len(aggMap) == 0 {
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"data":    detailsDailyResp{Rows: []detailsDailyRow{}, Total: 0, Page: f.page, PageSize: f.pageSize},
		})
		return
	}

	// 4. 收集出现的 user_id，反查 users 拿展示字段
	idSet := map[int]struct{}{}
	for _, a := range aggMap {
		idSet[a.UserId] = struct{}{}
	}
	ids := make([]int, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}
	type userBrief struct {
		Id              int
		Username        string
		DisplayName     string
		IsVipCustomer   bool
		BusinessChannel string
		InviterId       int
		UserGroup       string
	}
	var users []userBrief
	if err := model.DB.Model(&model.User{}).
		Select("id, username, display_name, is_vip_customer, business_channel, inviter_id, "+
			commonUserGroupCol()+" AS user_group").
		Where("id IN ?", ids).
		Scan(&users).Error; err != nil {
		common.ApiError(c, err)
		return
	}
	userMap := make(map[int]userBrief, len(users))
	for _, u := range users {
		userMap[u.Id] = u
	}

	// 5. inviter display_name / business_channel 反查
	inviterDisplayMap := map[int]string{}
	inviterChannelMap := map[int]string{}
	{
		inviterIdSet := map[int]struct{}{}
		for _, u := range users {
			if u.InviterId > 0 {
				inviterIdSet[u.InviterId] = struct{}{}
			}
		}
		if len(inviterIdSet) > 0 {
			invIds := make([]int, 0, len(inviterIdSet))
			for id := range inviterIdSet {
				invIds = append(invIds, id)
			}
			type row struct {
				Id              int
				DisplayName     string
				BusinessChannel string
			}
			var inv []row
			if err := model.DB.Model(&model.User{}).
				Select("id, display_name, business_channel").
				Where("id IN ?", invIds).
				Scan(&inv).Error; err == nil {
				for _, r := range inv {
					// 「归属销售」语义：邀请人 business_channel 非空才算销售。
					inviterChannelMap[r.Id] = r.BusinessChannel
					if r.BusinessChannel != "" {
						inviterDisplayMap[r.Id] = r.DisplayName
					}
				}
			}
		}
	}

	// 6. 正式用户判定
	officialSet := map[int]struct{}{}
	if oids, err := model.GetOfficialUserIds(); err == nil {
		for _, id := range oids {
			officialSet[id] = struct{}{}
		}
	}

	// 7. 拼装所有 detailsDailyRow（一行 = 一用户一天）
	creditedSet := loadCreditedUserSet()
	all := make([]detailsDailyRow, 0, len(aggMap))
	var totalConsumedUsd float64
	var totalRechargeCny float64
	var totalCreditCny float64
	var totalRepaymentCny float64
	for _, a := range aggMap {
		u, ok := userMap[a.UserId]
		if !ok {
			continue // 用户已删除等异常
		}
		_, isOfficial := officialSet[a.UserId]
		_, isCredited := creditedSet[a.UserId]
		dailyConsumedUsd := quotaToUSD(a.Quota)
		row := detailsDailyRow{
			Date:               a.Date,
			UserId:             a.UserId,
			Username:           u.Username,
			DisplayName:        u.DisplayName,
			IsVipCustomer:      u.IsVipCustomer,
			IsOfficial:         isOfficial,
			IsCredited:         isCredited,
			BusinessChannel:    inviterChannelMap[u.InviterId],
			InviterDisplayName: inviterDisplayMap[u.InviterId],
			UserGroup:          u.UserGroup,
			DailyRequests:      a.RequestCount,
			DailyConsumedUsd:   dailyConsumedUsd,
			DailyTokens:        a.Tokens,
		}
		// 只有充值 / 授信 > 0 时才落对应字段，避免所有行都强行输出 ¥0.00
		if a.Recharge != 0 {
			rc := a.Recharge
			row.DailyRechargeCny = &rc
		}
		if a.Credit != 0 {
			cr := a.Credit
			row.DailyCreditCny = &cr
		}
		if a.Repayment != 0 {
			rp := a.Repayment
			row.DailyRepaymentCny = &rp
		}
		all = append(all, row)
		totalConsumedUsd += dailyConsumedUsd
		totalRechargeCny += a.Recharge
		totalCreditCny += a.Credit
		totalRepaymentCny += a.Repayment
	}

	// 8. 排序
	sortDailyRows(all, f.sortBy, f.sortDir)

	total := int64(len(all))
	// 9. 分页
	offset := (f.page - 1) * f.pageSize
	end := offset + f.pageSize
	var pageRows []detailsDailyRow
	if offset >= len(all) {
		pageRows = []detailsDailyRow{}
	} else {
		if end > len(all) {
			end = len(all)
		}
		pageRows = all[offset:end]
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": detailsDailyResp{
			Rows:              pageRows,
			Total:             total,
			Page:              f.page,
			PageSize:          f.pageSize,
			TotalConsumedUsd:  totalConsumedUsd,
			TotalRechargeCny:  totalRechargeCny,
			TotalCreditCny:    totalCreditCny,
			TotalRepaymentCny: totalRepaymentCny,
		},
	})
}

// resolveDailyCandidateUserIds 解析 daily 接口的用户过滤参数 → 候选 user_ids。
//
// 返回 (ids, ok, err)：
//
//	ok == false: 过滤明确命中 0 用户（如 channel/sales 匹配空、或 user 表过滤空）
//	ids == nil:  没有任何用户维度过滤（不需要 user_id IN）
//	ids 非空:    有匹配的 user_id 子集
func resolveDailyCandidateUserIds(f *detailsDailyFilter) ([]int, bool, error) {
	// inviter 过滤
	var inviterIds []int
	needInviterFilter := len(f.channels) > 0 || len(f.sales) > 0
	if needInviterFilter {
		tx := model.DB.Model(&model.User{}).Where("business_channel <> ''")
		if len(f.channels) > 0 {
			tx = tx.Where("business_channel IN ?", f.channels)
		}
		if len(f.sales) > 0 {
			tx = tx.Where("display_name IN ?", f.sales)
		}
		if err := tx.Pluck("id", &inviterIds).Error; err != nil {
			return nil, false, err
		}
		if len(inviterIds) == 0 {
			return nil, false, nil
		}
	}

	hasUserLevelFilter := f.username != "" || needInviterFilter || len(f.userGroups) > 0 ||
		f.isVip != nil || f.isCredited != nil
	if !hasUserLevelFilter {
		return nil, true, nil
	}

	tx := model.DB.Model(&model.User{})
	if f.username != "" {
		tx = tx.Where("username LIKE ? OR display_name LIKE ?",
			"%"+f.username+"%", "%"+f.username+"%")
	}
	if needInviterFilter {
		tx = tx.Where("inviter_id IN ?", inviterIds)
	}
	if len(f.userGroups) > 0 {
		tx = tx.Where(commonUserGroupCol()+" IN ?", f.userGroups)
	}
	if f.isVip != nil {
		tx = tx.Where("is_vip_customer = ?", *f.isVip)
	}
	{
		filtered, hasAny, err := applyCreditedUserFilter(tx, f.isCredited)
		if err != nil {
			return nil, false, err
		}
		if !hasAny {
			return nil, false, nil
		}
		tx = filtered
	}
	var ids []int
	if err := tx.Pluck("id", &ids).Error; err != nil {
		return nil, false, err
	}
	if len(ids) == 0 {
		return nil, false, nil
	}
	return ids, true, nil
}

func sortDailyRows(rows []detailsDailyRow, sortBy, sortDir string) {
	desc := sortDir == "desc"
	var less func(i, j int) bool
	switch sortBy {
	case "date":
		// 同日期内按 user_id asc 稳定输出（避免每次刷新顺序抖动）
		less = func(i, j int) bool {
			if rows[i].Date != rows[j].Date {
				return rows[i].Date < rows[j].Date
			}
			return rows[i].UserId < rows[j].UserId
		}
	case "username":
		less = func(i, j int) bool { return rows[i].Username < rows[j].Username }
	case "display_name":
		less = func(i, j int) bool { return rows[i].DisplayName < rows[j].DisplayName }
	case "requests":
		less = func(i, j int) bool { return rows[i].DailyRequests < rows[j].DailyRequests }
	case "consumed":
		less = func(i, j int) bool { return rows[i].DailyConsumedUsd < rows[j].DailyConsumedUsd }
	case "recharge":
		less = func(i, j int) bool {
			a, b := 0.0, 0.0
			if rows[i].DailyRechargeCny != nil {
				a = *rows[i].DailyRechargeCny
			}
			if rows[j].DailyRechargeCny != nil {
				b = *rows[j].DailyRechargeCny
			}
			return a < b
		}
	case "credit":
		less = func(i, j int) bool {
			a, b := 0.0, 0.0
			if rows[i].DailyCreditCny != nil {
				a = *rows[i].DailyCreditCny
			}
			if rows[j].DailyCreditCny != nil {
				b = *rows[j].DailyCreditCny
			}
			return a < b
		}
	case "repayment":
		less = func(i, j int) bool {
			a, b := 0.0, 0.0
			if rows[i].DailyRepaymentCny != nil {
				a = *rows[i].DailyRepaymentCny
			}
			if rows[j].DailyRepaymentCny != nil {
				b = *rows[j].DailyRepaymentCny
			}
			return a < b
		}
	case "tokens":
		less = func(i, j int) bool { return rows[i].DailyTokens < rows[j].DailyTokens }
	default:
		less = func(i, j int) bool { return rows[i].UserId < rows[j].UserId }
	}
	if desc {
		orig := less
		less = func(i, j int) bool { return orig(j, i) }
	}
	sort.SliceStable(rows, less)
}

// =========================================================
// 明细数据「当日统计」tab
// =========================================================
//
// 与 daily 的关键差异：
//   - 只查单天，不接受日期范围
//   - 展示所有候选用户（默认排除 deleted/disabled），没消耗的补 0
//   - 排序固定为 quota DESC, id ASC

type detailsSingleDayFilter struct {
	date       string // YYYY-MM-DD（必填）
	username   string
	channels   []string
	sales      []string
	userGroups []string
	isVip      *bool
	isCredited *bool // 是否授信客户：credit_records 中有授信记录
	page       int
	pageSize   int
}

type detailsSingleDayResp struct {
	Rows     []detailsDailyRow `json:"rows"`
	Total    int64             `json:"total"`
	Page     int               `json:"page"`
	PageSize int               `json:"page_size"`
}

func parseDetailsSingleDayFilter(c *gin.Context) (*detailsSingleDayFilter, error) {
	f := &detailsSingleDayFilter{
		date:       strings.TrimSpace(c.Query("date")),
		username:   strings.TrimSpace(c.Query("username")),
		channels:   splitCSV(c.Query("channel")),
		sales:      splitCSV(c.Query("sales")),
		userGroups: splitCSV(c.Query("user_group")),
	}
	if f.date == "" {
		return nil, fmt.Errorf("date 必填，格式 YYYY-MM-DD")
	}
	if _, err := time.Parse("2006-01-02", f.date); err != nil {
		return nil, fmt.Errorf("date 格式错误，应为 YYYY-MM-DD")
	}
	if v := c.Query("is_vip"); v != "" {
		if b, e := strconv.ParseBool(v); e == nil {
			f.isVip = &b
		}
	}
	if v := c.Query("is_credited"); v != "" {
		if b, e := strconv.ParseBool(v); e == nil {
			f.isCredited = &b
		}
	}
	if p, e := strconv.Atoi(c.Query("page")); e == nil && p > 0 {
		f.page = p
	} else {
		f.page = 1
	}
	if ps, e := strconv.Atoi(c.Query("page_size")); e == nil && ps > 0 && ps <= 200 {
		f.pageSize = ps
	} else {
		f.pageSize = 20
	}
	return f, nil
}

// GetUserStatsDetailsSingleDay 「当日统计」明细：单天，含所有候选用户（无消耗补 0）。
//
// 数据流：
//  1. 候选用户 = users 表过滤后的全集（默认排除 deleted/disabled）
//  2. 当日聚合：历史日读 vip_daily_consumptions；今天实时聚合 logs
//  3. 内存 LEFT JOIN：用户全集 ⊕ 当日 map（缺失补 0）
//  4. 排序 quota DESC, id ASC；分页
func GetUserStatsDetailsSingleDay(c *gin.Context) {
	f, err := parseDetailsSingleDayFilter(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": err.Error()})
		return
	}

	all, err := loadSingleDayAllRows(f)
	if err != nil {
		common.ApiError(c, err)
		return
	}

	total := int64(len(all))

	// 分页
	offset := (f.page - 1) * f.pageSize
	var rows []detailsDailyRow
	if offset >= len(all) {
		rows = []detailsDailyRow{}
	} else {
		end := offset + f.pageSize
		if end > len(all) {
			end = len(all)
		}
		rows = all[offset:end]
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": detailsSingleDayResp{
			Rows:     rows,
			Total:    total,
			Page:     f.page,
			PageSize: f.pageSize,
		},
	})
}

// loadSingleDayAllRows 加载「当日统计」全量数据（不分页），按 quota DESC, id ASC 排序。
// 抽出来供导出接口复用。
func loadSingleDayAllRows(f *detailsSingleDayFilter) ([]detailsDailyRow, error) {
	// 1. inviter 过滤（channel / sales 维度按 inviter 语义）
	var inviterIds []int
	needInviterFilter := len(f.channels) > 0 || len(f.sales) > 0
	if needInviterFilter {
		tx := model.DB.Model(&model.User{}).Where("business_channel <> ''")
		if len(f.channels) > 0 {
			tx = tx.Where("business_channel IN ?", f.channels)
		}
		if len(f.sales) > 0 {
			tx = tx.Where("display_name IN ?", f.sales)
		}
		if err := tx.Pluck("id", &inviterIds).Error; err != nil {
			return nil, err
		}
		if len(inviterIds) == 0 {
			return []detailsDailyRow{}, nil
		}
	}

	// 2. users 候选（固定排除 disabled；soft delete 由 gorm.DeletedAt 自动过滤）
	userTx := model.DB.Model(&model.User{}).
		Where("status = ?", common.UserStatusEnabled)
	if f.username != "" {
		userTx = userTx.Where("username LIKE ? OR display_name LIKE ?",
			"%"+f.username+"%", "%"+f.username+"%")
	}
	if needInviterFilter {
		userTx = userTx.Where("inviter_id IN ?", inviterIds)
	}
	if len(f.userGroups) > 0 {
		userTx = userTx.Where(commonUserGroupCol()+" IN ?", f.userGroups)
	}
	if f.isVip != nil {
		userTx = userTx.Where("is_vip_customer = ?", *f.isVip)
	}
	{
		tx, hasAny, err := applyCreditedUserFilter(userTx, f.isCredited)
		if err != nil {
			return nil, err
		}
		if !hasAny {
			return []detailsDailyRow{}, nil
		}
		userTx = tx
	}

	type userBrief struct {
		Id              int
		Username        string
		DisplayName     string
		IsVipCustomer   bool
		BusinessChannel string
		InviterId       int
		UserGroup       string
		Quota           int64
	}
	var users []userBrief
	if err := userTx.
		Select("id, username, display_name, is_vip_customer, business_channel, inviter_id, quota, " +
			commonUserGroupCol() + " AS user_group").
		Scan(&users).Error; err != nil {
		return nil, err
	}
	if len(users) == 0 {
		return []detailsDailyRow{}, nil
	}

	// 3. 当日聚合
	type aggRow struct {
		Quota        int64
		RequestCount int64
		Tokens       int64
	}
	aggMap := map[int]aggRow{}
	now := time.Now()
	todayStr := now.Format("2006-01-02")

	candidateIds := make([]int, 0, len(users))
	for _, u := range users {
		candidateIds = append(candidateIds, u.Id)
	}

	if f.date < todayStr {
		// 历史日：vip_daily_consumptions（00:10 定时任务落盘）
		type row struct {
			UserId       int
			Quota        int64
			RequestCount int64
			Tokens       int64
		}
		var rows []row
		if err := model.DB.Model(&model.VipDailyConsumption{}).
			Where("stat_date = ?", f.date).
			Where("user_id IN ?", candidateIds).
			Select("user_id, quota, request_count, tokens").
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			aggMap[r.UserId] = aggRow{Quota: r.Quota, RequestCount: r.RequestCount, Tokens: r.Tokens}
		}
	} else if f.date == todayStr {
		// 今天：实时聚合 logs
		loc := now.Location()
		todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).Unix()
		todayEnd := now.Unix()
		type row struct {
			UserId       int
			TotalQuota   int64
			RequestCount int64
			TotalTokens  int64
		}
		// 净口径：quota 扣掉视频等异步任务的差额退款；request_count/tokens 仅算 type=LogTypeConsume
		var rows []row
		if err := model.LOG_DB.Model(&model.Log{}).
			Where("type IN ?", model.NetQuotaSumTypes()).
			Where("user_id IN ?", candidateIds).
			Where("created_at >= ? AND created_at <= ?", todayStart, todayEnd).
			Select(fmt.Sprintf(
				"user_id, %s AS total_quota, "+
					"COUNT(CASE WHEN type = %d THEN 1 END) AS request_count, "+
					"COALESCE(SUM(CASE WHEN type = %d THEN prompt_tokens + completion_tokens ELSE 0 END), 0) AS total_tokens",
				model.NetQuotaSumExpr(), model.LogTypeConsume, model.LogTypeConsume)).
			Group("user_id").
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			aggMap[r.UserId] = aggRow{Quota: r.TotalQuota, RequestCount: r.RequestCount, Tokens: r.TotalTokens}
		}
		// Claude 语义请求补加缓存 token，口径与 vip_daily_consumption 落盘一致。
		claudeExtra, err := model.SumClaudeCacheTokensByUsers(todayStart, todayEnd, candidateIds)
		if err != nil {
			return nil, err
		}
		for uid, extra := range claudeExtra {
			agg := aggMap[uid]
			agg.Tokens += extra
			aggMap[uid] = agg
		}
	}
	// f.date > todayStr（未来日）：aggMap 留空，全部展示 0

	// 3b. 当日充值聚合：历史日读 vip_daily_consumptions.recharge_amount；
	//     今天实时查 logs（type=3 + operation_type=额度，按 quota_type 拆分 SUM(recharge_input_amount)）。
	//     单位：人民币 ¥。未来日：留空，全部 0。
	rechargeMap := map[int]float64{}
	if f.date < todayStr {
		type row struct {
			UserId         int
			RechargeAmount float64
		}
		var rows []row
		if err := model.DB.Model(&model.VipDailyConsumption{}).
			Where("stat_date = ?", f.date).
			Where("user_id IN ?", candidateIds).
			Select("user_id, recharge_amount").
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			rechargeMap[r.UserId] = r.RechargeAmount
		}
	} else if f.date == todayStr {
		loc := now.Location()
		todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).Unix()
		todayEnd := now.Unix()
		type row struct {
			UserId        int
			TotalRecharge float64
		}
		var rows []row
		selectExpr, selectArgs := model.ManageQuotaAmountsSelect(false)
		if err := model.LOG_DB.Model(&model.Log{}).
			Where("type = ?", model.LogTypeManage).
			Where("operation_type = ?", model.OperationTypeQuota).
			Where("quota_type IN ?", model.ManageQuotaAmountTypes()).
			Where("user_id IN ?", candidateIds).
			Where("created_at >= ? AND created_at <= ?", todayStart, todayEnd).
			Select(selectExpr, selectArgs...).
			Group("user_id").
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			rechargeMap[r.UserId] = r.TotalRecharge
		}
	}

	// 3c. 当日授信 / 回款：读 credit_records 的当天区间，与「充值-授信统计」页同源。
	// 历史日与今天走同一条路径 —— 这张表是实时写入的，没有「等 cron 落盘」的概念。
	creditMap := map[int]float64{}
	repaymentMap := map[int]float64{}
	{
		loc := now.Location()
		if day, err := time.ParseInLocation("2006-01-02", f.date, loc); err == nil {
			dayStart := day.Unix()
			dayEnd := day.AddDate(0, 0, 1).Add(-time.Second).Unix()
			creditAgg, err := model.SumCreditByUsersInRange(dayStart, dayEnd, candidateIds)
			if err != nil {
				return nil, err
			}
			for uid, agg := range creditAgg {
				creditMap[uid] = agg.TotalCredit
				repaymentMap[uid] = agg.TotalRepayment
			}
		}
	}

	// 4. 反查邀请人 display_name + business_channel
	inviterDisplayMap := map[int]string{}
	inviterChannelMap := map[int]string{}
	{
		inviterIdSet := map[int]struct{}{}
		for _, u := range users {
			if u.InviterId > 0 {
				inviterIdSet[u.InviterId] = struct{}{}
			}
		}
		if len(inviterIdSet) > 0 {
			invIds := make([]int, 0, len(inviterIdSet))
			for id := range inviterIdSet {
				invIds = append(invIds, id)
			}
			type row struct {
				Id              int
				DisplayName     string
				BusinessChannel string
			}
			var inv []row
			if err := model.DB.Model(&model.User{}).
				Select("id, display_name, business_channel").
				Where("id IN ?", invIds).
				Scan(&inv).Error; err == nil {
				for _, r := range inv {
					// 「归属销售」语义：邀请人 business_channel 非空才算销售。
					inviterChannelMap[r.Id] = r.BusinessChannel
					if r.BusinessChannel != "" {
						inviterDisplayMap[r.Id] = r.DisplayName
					}
				}
			}
		}
	}

	// 5. 正式用户
	officialSet := map[int]struct{}{}
	if oids, err := model.GetOfficialUserIds(); err == nil {
		for _, id := range oids {
			officialSet[id] = struct{}{}
		}
	}

	// 6. 排序：quota DESC, id ASC
	sort.SliceStable(users, func(i, j int) bool {
		qi := aggMap[users[i].Id].Quota
		qj := aggMap[users[j].Id].Quota
		if qi != qj {
			return qi > qj
		}
		return users[i].Id < users[j].Id
	})

	// 7. 拼装
	creditedSet := loadCreditedUserSet()
	rows := make([]detailsDailyRow, 0, len(users))
	for _, u := range users {
		a := aggMap[u.Id]
		_, isOfficial := officialSet[u.Id]
		_, isCredited := creditedSet[u.Id]
		remaining := quotaToUSD(u.Quota)
		recharge := rechargeMap[u.Id]
		credit := creditMap[u.Id]
		repayment := repaymentMap[u.Id]
		rows = append(rows, detailsDailyRow{
			Date:               f.date,
			UserId:             u.Id,
			Username:           u.Username,
			DisplayName:        u.DisplayName,
			IsVipCustomer:      u.IsVipCustomer,
			IsOfficial:         isOfficial,
			IsCredited:         isCredited,
			BusinessChannel:    inviterChannelMap[u.InviterId],
			InviterDisplayName: inviterDisplayMap[u.InviterId],
			UserGroup:          u.UserGroup,
			DailyRequests:      a.RequestCount,
			DailyConsumedUsd:   quotaToUSD(a.Quota),
			DailyTokens:        a.Tokens,
			RemainingUsd:       &remaining,
			DailyRechargeCny:   &recharge,
			DailyCreditCny:     &credit,
			DailyRepaymentCny:  &repayment,
		})
	}
	return rows, nil
}
