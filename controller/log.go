package controller

import (
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
)

// defaultLogTimeWindow 给统计与列表接口补默认时间窗：start 缺省取「今天 00:00」，
// end 缺省取「现在」（默认时间窗起点统一按业务时区 Asia/Shanghai 计算）。
//
// 不做这层兜底，start/end 都为 0 的 count 与聚合等于全表扫描：
// 线上单条 logs count 因此跑到 63 秒，统计卡 152 秒。
//
// 第三个返回值 realtimeWindow 表示这是不是「实时窗口」：end 没传、或者落在现在及以后
// 都算——前端日志页的默认参数会显式带 end = now + 1h，只看 end == 0 会永远判不成实时窗口，
// 分钟桶缓存就永远命中不了。只有实时窗口才允许统计缓存做分钟桶对齐；
// 显式历史 end（早于现在）必须用精确边界，否则会把 end 之后到分钟末的数据算进来。
func defaultLogTimeWindow(startTimestamp, endTimestamp int64) (int64, int64, bool) {
	now := time.Now()
	if startTimestamp == 0 {
		// 统一按业务时区 Asia/Shanghai 取「今天 00:00」，不依赖服务器本地时区。
		startTimestamp = model.LogDayStartUnix(now.Unix())
	}
	realtimeWindow := endTimestamp == 0 || endTimestamp >= now.Unix()
	if endTimestamp == 0 {
		endTimestamp = now.Unix()
	}
	return startTimestamp, endTimestamp, realtimeWindow
}

// logListCursorResponse 是日志列表游标分页的响应 data。
// 保留 PageInfo 的 page/page_size/total/items 字段（旧前端兼容），并追加
// has_more / next_cursor / prev_cursor（方案 §9）。
type logListCursorResponse struct {
	*common.PageInfo
	HasMore               bool             `json:"has_more"`
	NextCursor            *model.LogCursor `json:"next_cursor"`
	PrevCursor            *model.LogCursor `json:"prev_cursor,omitempty"`
	CursorPagingSupported bool             `json:"cursor_paging_supported"`
}

// logListPageResponse 是旧 page/page_size 分页的响应结构，保留 PageInfo 原字段并附带能力标识。
type logListPageResponse struct {
	*common.PageInfo
	CursorPagingSupported bool `json:"cursor_paging_supported"`
}

// parseLogCursorQuery 解析游标分页参数：cursor_created_at + cursor_id + direction。
// 任一游标字段缺失（或非法）都视为第一页（返回 nil）。
func parseLogCursorQuery(c *gin.Context) (*model.LogCursor, string) {
	createdAt, _ := strconv.ParseInt(c.Query("cursor_created_at"), 10, 64)
	cursorID, _ := strconv.Atoi(c.Query("cursor_id"))
	if createdAt <= 0 || cursorID <= 0 {
		return nil, ""
	}
	return &model.LogCursor{CreatedAt: createdAt, ID: cursorID}, c.Query("direction")
}

// respondUserLogsCursor 输出游标分页结果（结算汇率换算与 respondUserLogs 一致）。
func respondUserLogsCursor(c *gin.Context, page *model.LogListPage, pageInfo *common.PageInfo) {
	pageInfo.SetTotal(int(page.Total))
	if active, rate := settlementUSDRate(c); active {
		pageInfo.SetItems(convertLogsForSettlement(page.Items, rate))
	} else {
		pageInfo.SetItems(page.Items)
	}
	common.ApiSuccess(c, &logListCursorResponse{
		PageInfo:              pageInfo,
		HasMore:               page.HasMore,
		NextCursor:            page.NextCursor,
		PrevCursor:            page.PrevCursor,
		CursorPagingSupported: model.LogCursorPagingSupported(),
	})
}

func GetAllLogs(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)
	logType, _ := strconv.Atoi(c.Query("type"))
	startTimestamp, _ := strconv.ParseInt(c.Query("start_timestamp"), 10, 64)
	endTimestamp, _ := strconv.ParseInt(c.Query("end_timestamp"), 10, 64)
	startTimestamp, endTimestamp, _ = defaultLogTimeWindow(startTimestamp, endTimestamp)
	username := c.Query("username")
	tokenName := c.Query("token_name")
	modelName := c.Query("model_name")
	channel, _ := strconv.Atoi(c.Query("channel"))
	group := c.Query("group")
	requestId := c.Query("request_id")
	upstreamRequestId := c.Query("upstream_request_id")
	cursor, direction := parseLogCursorQuery(c)
	// 新游标参数（或第一页）走游标分页；旧 page/page_size 深页仍走原 OFFSET 逻辑。
	if cursor != nil || pageInfo.GetPage() <= 1 {
		page, err := model.GetAllLogsByCursor(logType, startTimestamp, endTimestamp, modelName, username, tokenName, channel, group, requestId, upstreamRequestId, cursor, direction, pageInfo.GetPageSize())
		if err != nil {
			common.ApiError(c, err)
			return
		}
		respondUserLogsCursor(c, page, pageInfo)
		return
	}
	logs, total, err := model.GetAllLogs(logType, startTimestamp, endTimestamp, modelName, username, tokenName, pageInfo.GetStartIdx(), pageInfo.GetPageSize(), channel, group, requestId, upstreamRequestId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	pageInfo.SetTotal(int(total))
	respondUserLogs(c, pageInfo, logs)
	return
}

func GetUserLogs(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)
	userId := c.GetInt("id")
	logType, _ := strconv.Atoi(c.Query("type"))
	isAdmin := c.GetInt("role") >= common.RoleAdminUser
	// 管理类日志（type=3）属于管理员审计数据，仅管理员可通过 self 接口查看；
	// 普通用户即使在 URL 上手动拼接 type=3，也直接返回空结果，避免泄露管理员操作记录。
	if logType == model.LogTypeManage && !isAdmin {
		pageInfo.SetTotal(0)
		pageInfo.SetItems([]*model.Log{})
		common.ApiSuccess(c, pageInfo)
		return
	}
	userIds := []int{userId}
	if !isAdmin {
		var err error
		userIds, err = model.GetUserLogScopeIDs(userId)
		if err != nil {
			common.ApiError(c, err)
			return
		}
	}
	startTimestamp, _ := strconv.ParseInt(c.Query("start_timestamp"), 10, 64)
	endTimestamp, _ := strconv.ParseInt(c.Query("end_timestamp"), 10, 64)
	startTimestamp, endTimestamp, _ = defaultLogTimeWindow(startTimestamp, endTimestamp)
	username := c.Query("username")
	tokenName := c.Query("token_name")
	modelName := c.Query("model_name")
	group := c.Query("group")
	requestId := c.Query("request_id")
	upstreamRequestId := c.Query("upstream_request_id")
	cursor, direction := parseLogCursorQuery(c)
	// 新游标参数（或第一页）走游标分页；旧 page/page_size 深页仍走原 OFFSET 逻辑。
	if cursor != nil || pageInfo.GetPage() <= 1 {
		page, err := model.GetUserLogsByCursor(userIds, logType, startTimestamp, endTimestamp, modelName, username, tokenName, group, requestId, upstreamRequestId, !isAdmin, cursor, direction, pageInfo.GetPageSize())
		if err != nil {
			common.ApiError(c, err)
			return
		}
		respondUserLogsCursor(c, page, pageInfo)
		return
	}
	logs, total, err := model.GetUserLogs(userIds, logType, startTimestamp, endTimestamp, modelName, username, tokenName, pageInfo.GetStartIdx(), pageInfo.GetPageSize(), group, requestId, upstreamRequestId, !isAdmin)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	pageInfo.SetTotal(int(total))
	respondUserLogs(c, pageInfo, logs)
	return
}

// Deprecated: SearchAllLogs 已废弃，前端未使用该接口。
func SearchAllLogs(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"success": false,
		"message": "该接口已废弃",
	})
}

// Deprecated: SearchUserLogs 已废弃，前端未使用该接口。
func SearchUserLogs(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"success": false,
		"message": "该接口已废弃",
	})
}

func GetLogByKey(c *gin.Context) {
	tokenId := c.GetInt("token_id")
	if tokenId == 0 {
		c.JSON(200, gin.H{
			"success": false,
			"message": "无效的令牌",
		})
		return
	}
	logs, err := model.GetLogByTokenId(tokenId)
	if err != nil {
		c.JSON(200, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	c.JSON(200, gin.H{
		"success": true,
		"message": "",
		"data":    logs,
	})
}

func GetLogsStat(c *gin.Context) {
	logType, _ := strconv.Atoi(c.Query("type"))
	startTimestamp, _ := strconv.ParseInt(c.Query("start_timestamp"), 10, 64)
	endTimestamp, _ := strconv.ParseInt(c.Query("end_timestamp"), 10, 64)
	startTimestamp, endTimestamp, realtimeWindow := defaultLogTimeWindow(startTimestamp, endTimestamp)
	tokenName := c.Query("token_name")
	username := c.Query("username")
	modelName := c.Query("model_name")
	channel, _ := strconv.Atoi(c.Query("channel"))
	group := c.Query("group")
	// 只有 end 由服务端补成 now 的默认实时视图才允许分钟桶对齐；
	// 显式传了 end 的历史窗口必须用精确边界。
	var stat model.Stat
	var err error
	if realtimeWindow {
		stat, err = model.SumUsedQuotaDefaultWindow(nil, logType, startTimestamp, endTimestamp, modelName, username, tokenName, channel, group)
	} else {
		stat, err = model.SumUsedQuota(nil, logType, startTimestamp, endTimestamp, modelName, username, tokenName, channel, group)
	}
	if err != nil {
		common.ApiError(c, err)
		return
	}
	//tokenNum := model.SumUsedToken(logType, startTimestamp, endTimestamp, modelName, username, "")
	data := gin.H{
		"quota":      stat.Quota,
		"sub_quota":  stat.SubQuota,
		"sub_tokens": stat.SubTokens,
		"rpm":        stat.Rpm,
		"tpm":        stat.Tpm,
	}
	if active, rate := settlementUSDRate(c); active {
		convertMoneyKeys(data, rate, "quota", "sub_quota")
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    data,
	})
	return
}

func GetLogsSelfStat(c *gin.Context) {
	logType, _ := strconv.Atoi(c.Query("type"))
	isAdmin := c.GetInt("role") >= common.RoleAdminUser
	// 与 GetUserLogs 保持一致：管理类日志统计仅向管理员开放。
	if logType == model.LogTypeManage && !isAdmin {
		c.JSON(200, gin.H{
			"success": true,
			"message": "",
			"data": gin.H{
				"quota":      0,
				"sub_quota":  0,
				"sub_tokens": 0,
				"rpm":        0,
				"tpm":        0,
			},
		})
		return
	}
	userId := c.GetInt("id")
	userIds := []int{userId}
	if !isAdmin {
		var err error
		userIds, err = model.GetUserLogScopeIDs(userId)
		if err != nil {
			common.ApiError(c, err)
			return
		}
	}
	startTimestamp, _ := strconv.ParseInt(c.Query("start_timestamp"), 10, 64)
	endTimestamp, _ := strconv.ParseInt(c.Query("end_timestamp"), 10, 64)
	startTimestamp, endTimestamp, realtimeWindow := defaultLogTimeWindow(startTimestamp, endTimestamp)
	username := c.Query("username")
	tokenName := c.Query("token_name")
	modelName := c.Query("model_name")
	channel, _ := strconv.Atoi(c.Query("channel"))
	group := c.Query("group")
	var stat model.Stat
	var statErr error
	if realtimeWindow {
		stat, statErr = model.SumUsedQuotaDefaultWindow(userIds, logType, startTimestamp, endTimestamp, modelName, username, tokenName, channel, group)
	} else {
		stat, statErr = model.SumUsedQuota(userIds, logType, startTimestamp, endTimestamp, modelName, username, tokenName, channel, group)
	}
	if statErr != nil {
		common.ApiError(c, statErr)
		return
	}
	//tokenNum := model.SumUsedToken(logType, startTimestamp, endTimestamp, modelName, username, tokenName)
	data := gin.H{
		"quota":      stat.Quota,
		"sub_quota":  stat.SubQuota,
		"sub_tokens": stat.SubTokens,
		"rpm":        stat.Rpm,
		"tpm":        stat.Tpm,
		//"token": tokenNum,
	}
	if active, rate := settlementUSDRate(c); active {
		convertMoneyKeys(data, rate, "quota", "sub_quota")
	}
	c.JSON(200, gin.H{
		"success": true,
		"message": "",
		"data":    data,
	})
	return
}
