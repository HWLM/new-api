package controller

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"

	"github.com/gin-gonic/gin"
)

// validateAndNormalizeTokenGroups 校验 token 提交的分组列表,并把规整后的逗号分隔字符串写回 token.Group。
// 返回非 nil 错误时,调用方应直接终止请求(错误已通过 i18n 翻译输出)。
func validateAndNormalizeTokenGroups(c *gin.Context, token *model.Token) error {
	// v4 是全局开关，直接定值即可：为了这个字段先查一次用户分组，会让
	// 「创建空分组令牌」多一条 DB 依赖，查询抖动时连建令牌都会失败。
	token.FixedPricingGroups = pricing_group_setting.IsPricingGroupV2ReadEnabled()
	groups := token.GetGroups()
	if len(groups) == 0 {
		token.Group = ""
		return nil
	}
	userId := c.GetInt("id")
	userGroup, err := model.GetUserGroup(userId, false)
	if err != nil {
		common.ApiError(c, err)
		return err
	}
	usableGroups := service.GetUserUsableGroups(userId, userGroup, c.GetInt("role"))
	v4 := token.FixedPricingGroups
	for _, g := range groups {
		if _, ok := usableGroups[g]; !ok {
			common.ApiErrorI18n(c, i18n.MsgTokenGroupUnauthorized, map[string]any{"Group": g})
			return fmt.Errorf("group unauthorized: %s", g)
		}
		if !service.IsBillingGroupAvailable(g, v4) {
			common.ApiErrorI18n(c, i18n.MsgTokenGroupDeprecated, map[string]any{"Group": g})
			return fmt.Errorf("group deprecated: %s", g)
		}
		if !service.CanUseBillingGroup(usableGroups, g, v4) {
			common.ApiErrorI18n(c, i18n.MsgTokenGroupUnauthorized, map[string]any{"Group": g})
			return fmt.Errorf("group unauthorized: %s", g)
		}
	}
	token.Group = strings.Join(groups, ",")
	return nil
}

func buildMaskedTokenResponse(token *model.Token) *model.Token {
	if token == nil {
		return nil
	}
	maskedToken := *token
	maskedToken.Key = token.GetMaskedKey()
	return &maskedToken
}

func buildMaskedTokenResponses(tokens []*model.Token) []*model.Token {
	maskedTokens := make([]*model.Token, 0, len(tokens))
	for _, token := range tokens {
		maskedTokens = append(maskedTokens, buildMaskedTokenResponse(token))
	}
	return maskedTokens
}

func enrichTokenPeriodUsage(tokens []*model.Token) error {
	if len(tokens) == 0 {
		return nil
	}

	tokenIds := make([]int, 0, len(tokens))
	for _, token := range tokens {
		if token != nil && token.Id > 0 {
			tokenIds = append(tokenIds, token.Id)
		}
	}
	if len(tokenIds) == 0 {
		return nil
	}

	dailyUsedMap, weeklyUsedMap, err := model.GetTokenPeriodUsageMap(tokenIds, time.Now())
	if err != nil {
		return nil
	}

	for _, token := range tokens {
		if token == nil {
			continue
		}
		token.DailyUsed = dailyUsedMap[token.Id]
		token.WeeklyUsed = weeklyUsedMap[token.Id]
	}
	return nil
}

func GetAllTokens(c *gin.Context) {
	userId := c.GetInt("id")
	pageInfo := common.GetPageQuery(c)
	tokens, err := model.GetAllUserTokens(userId, pageInfo.GetStartIdx(), pageInfo.GetPageSize())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if err := enrichTokenPeriodUsage(tokens); err != nil {
		common.ApiError(c, err)
		return
	}
	total, _ := model.CountUserTokens(userId)
	pageInfo.SetTotal(int(total))
	if active, rate := settlementUSDRate(c); active {
		pageInfo.SetItems(convertTokensForSettlement(buildMaskedTokenResponses(tokens), rate))
	} else {
		pageInfo.SetItems(buildMaskedTokenResponses(tokens))
	}
	common.ApiSuccess(c, pageInfo)
}

func SearchTokens(c *gin.Context) {
	userId := c.GetInt("id")
	keyword := c.Query("keyword")
	token := c.Query("token")

	pageInfo := common.GetPageQuery(c)

	tokens, total, err := model.SearchUserTokens(userId, keyword, token, pageInfo.GetStartIdx(), pageInfo.GetPageSize())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if err := enrichTokenPeriodUsage(tokens); err != nil {
		common.ApiError(c, err)
		return
	}
	pageInfo.SetTotal(int(total))
	if active, rate := settlementUSDRate(c); active {
		pageInfo.SetItems(convertTokensForSettlement(buildMaskedTokenResponses(tokens), rate))
	} else {
		pageInfo.SetItems(buildMaskedTokenResponses(tokens))
	}
	common.ApiSuccess(c, pageInfo)
}

func GetToken(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	userId := c.GetInt("id")
	if err != nil {
		common.ApiError(c, err)
		return
	}
	token, err := model.GetTokenByIds(id, userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	masked := buildMaskedTokenResponse(token)
	if active, rate := settlementUSDRate(c); active {
		common.ApiSuccess(c, convertTokenForSettlement(masked, rate))
		return
	}
	common.ApiSuccess(c, masked)
}

func GetTokenKey(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	userId := c.GetInt("id")
	if err != nil {
		common.ApiError(c, err)
		return
	}
	token, err := model.GetTokenByIds(id, userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{
		"key": token.GetFullKey(),
	})
}

func GetTokenStatus(c *gin.Context) {
	tokenId := c.GetInt("token_id")
	userId := c.GetInt("id")
	token, err := model.GetTokenByIds(tokenId, userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	expiredAt := token.ExpiredTime
	if expiredAt == -1 {
		expiredAt = 0
	}
	c.JSON(http.StatusOK, gin.H{
		"object":          "credit_summary",
		"total_granted":   token.RemainQuota,
		"total_used":      0, // not supported currently
		"total_available": token.RemainQuota,
		"expires_at":      expiredAt * 1000,
	})
}

func GetTokenUsage(c *gin.Context) {
	authHeader := c.GetHeader("Authorization")
	if authHeader == "" {
		c.JSON(http.StatusUnauthorized, gin.H{
			"success": false,
			"message": "No Authorization header",
		})
		return
	}

	parts := strings.Split(authHeader, " ")
	if len(parts) != 2 || strings.ToLower(parts[0]) != "bearer" {
		c.JSON(http.StatusUnauthorized, gin.H{
			"success": false,
			"message": "Invalid Bearer token",
		})
		return
	}
	tokenKey := parts[1]

	token, err := model.GetTokenByKey(strings.TrimPrefix(tokenKey, "sk-"), false)
	if err != nil {
		common.SysError("failed to get token by key: " + err.Error())
		common.ApiErrorI18n(c, i18n.MsgTokenGetInfoFailed)
		return
	}

	expiredAt := token.ExpiredTime
	if expiredAt == -1 {
		expiredAt = 0
	}

	dailyUsed, weeklyUsed, err := model.GetTokenPeriodUsage(token.Id, time.Now())
	if err != nil {
		common.SysError("failed to get token period usage: " + err.Error())
		common.ApiErrorI18n(c, i18n.MsgTokenGetInfoFailed)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"code":    true,
		"message": "ok",
		"data": gin.H{
			"object":               "token_usage",
			"name":                 token.Name,
			"total_granted":        token.RemainQuota + token.UsedQuota,
			"total_used":           token.UsedQuota,
			"total_available":      token.RemainQuota,
			"unlimited_quota":      token.UnlimitedQuota,
			"daily_quota":          token.DailyQuota,
			"weekly_quota":         token.WeeklyQuota,
			"daily_used":           dailyUsed,
			"weekly_used":          weeklyUsed,
			"model_limits":         token.GetModelLimitsMap(),
			"model_limits_enabled": token.ModelLimitsEnabled,
			"expires_at":           expiredAt,
		},
	})
}

func AddToken(c *gin.Context) {
	token := model.Token{}
	err := c.ShouldBindJSON(&token)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if len(token.Name) > 50 {
		common.ApiErrorI18n(c, i18n.MsgTokenNameTooLong)
		return
	}
	// 按美元结算的用户提交的额度是「显示汇率换算后」的值，落库前需乘回汇率还原为底层额度，
	// 且在后续负值/上限校验之前完成，使校验作用于真实存储额度。
	applyTokenSettlementToStorage(c, &token)
	if token.DailyQuota < 0 || token.WeeklyQuota < 0 {
		common.ApiErrorMsg(c, "daily_quota and weekly_quota must be zero or greater")
		return
	}
	if err := validateAndNormalizeTokenGroups(c, &token); err != nil {
		return
	}
	// 非无限额度时，检查额度值是否超出有效范围
	if !token.UnlimitedQuota {
		if token.RemainQuota < 0 {
			common.ApiErrorI18n(c, i18n.MsgTokenQuotaNegative)
			return
		}
		maxQuotaValue := int((1000000000 * common.QuotaPerUnit))
		if token.RemainQuota > maxQuotaValue {
			common.ApiErrorI18n(c, i18n.MsgTokenQuotaExceedMax, map[string]any{"Max": maxQuotaValue})
			return
		}
	}
	// 检查用户令牌数量是否已达上限
	maxTokens := operation_setting.GetMaxUserTokens()
	count, err := model.CountUserTokens(c.GetInt("id"))
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if int(count) >= maxTokens {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"message": fmt.Sprintf("已达到最大令牌数量限制 (%d)", maxTokens),
		})
		return
	}
	key, err := common.GenerateKey()
	if err != nil {
		common.ApiErrorI18n(c, i18n.MsgTokenGenerateFailed)
		common.SysLog("failed to generate token key: " + err.Error())
		return
	}
	cleanToken := model.Token{
		UserId:             c.GetInt("id"),
		Name:               token.Name,
		Key:                key,
		CreatedTime:        common.GetTimestamp(),
		AccessedTime:       common.GetTimestamp(),
		ExpiredTime:        token.ExpiredTime,
		RemainQuota:        token.RemainQuota,
		UnlimitedQuota:     token.UnlimitedQuota,
		DailyQuota:         token.DailyQuota,
		WeeklyQuota:        token.WeeklyQuota,
		ModelLimitsEnabled: token.ModelLimitsEnabled,
		ModelLimits:        token.ModelLimits,
		AllowIps:           token.AllowIps,
		Group:              token.Group,
		FixedPricingGroups: token.FixedPricingGroups,
		CrossGroupRetry:    token.CrossGroupRetry,
	}
	err = cleanToken.Insert()
	if err != nil {
		var notFound *model.PricingGroupNotFoundError
		if errors.As(err, &notFound) {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": i18n.T(c, i18n.MsgPricingGroupChangedRefresh),
			})
			return
		}
		common.ApiError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
}

func DeleteToken(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	userId := c.GetInt("id")
	// 代理身份 apikey 只能通过取消代理身份来清理，禁止直接删除
	if existing, err := model.GetTokenByIds(id, userId); err == nil && existing.IsAgentToken {
		common.ApiErrorMsg(c, "代理身份 apikey 不可删除，请先取消该用户的代理身份")
		return
	}
	err := model.DeleteTokenById(id, userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
}

func UpdateToken(c *gin.Context) {
	userId := c.GetInt("id")
	statusOnly := c.Query("status_only")
	token := model.Token{}
	err := c.ShouldBindJSON(&token)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if len(token.Name) > 50 {
		common.ApiErrorI18n(c, i18n.MsgTokenNameTooLong)
		return
	}
	// 按美元结算的用户提交的额度是「显示汇率换算后」的值，落库前需乘回汇率还原为底层额度。
	applyTokenSettlementToStorage(c, &token)
	if token.DailyQuota < 0 || token.WeeklyQuota < 0 {
		common.ApiErrorMsg(c, "daily_quota and weekly_quota must be zero or greater")
		return
	}
	if err := validateAndNormalizeTokenGroups(c, &token); err != nil {
		return
	}
	if !token.UnlimitedQuota {
		if token.RemainQuota < 0 {
			common.ApiErrorI18n(c, i18n.MsgTokenQuotaNegative)
			return
		}
		maxQuotaValue := int((1000000000 * common.QuotaPerUnit))
		if token.RemainQuota > maxQuotaValue {
			common.ApiErrorI18n(c, i18n.MsgTokenQuotaExceedMax, map[string]any{"Max": maxQuotaValue})
			return
		}
	}
	cleanToken, err := model.GetTokenByIds(token.Id, userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	baselineGroup := cleanToken.Group
	// 代理身份 apikey 只允许启停状态修改，其他字段（额度/有效期/分组/名称/IP 白名单/模型限制/跨分组重试）
	// 均由代理身份逻辑维护，禁止在 token 页面直接改动。
	if cleanToken.IsAgentToken && statusOnly == "" {
		common.ApiErrorMsg(c, "代理身份 apikey 仅可启用/禁用，其他字段请通过代理身份管理修改")
		return
	}
	if token.Status == common.TokenStatusEnabled {
		if cleanToken.Status == common.TokenStatusExpired && cleanToken.ExpiredTime <= common.GetTimestamp() && cleanToken.ExpiredTime != -1 {
			common.ApiErrorI18n(c, i18n.MsgTokenExpiredCannotEnable)
			return
		}
		if cleanToken.Status == common.TokenStatusExhausted && cleanToken.RemainQuota <= 0 && !cleanToken.UnlimitedQuota {
			common.ApiErrorI18n(c, i18n.MsgTokenExhaustedCannotEable)
			return
		}
	}
	groupChanged := false
	if statusOnly != "" {
		cleanToken.Status = token.Status
	} else {
		// If you add more fields, please also update token.Update()
		cleanToken.Name = token.Name
		cleanToken.ExpiredTime = token.ExpiredTime
		cleanToken.RemainQuota = token.RemainQuota
		cleanToken.UnlimitedQuota = token.UnlimitedQuota
		cleanToken.DailyQuota = token.DailyQuota
		cleanToken.WeeklyQuota = token.WeeklyQuota
		cleanToken.ModelLimitsEnabled = token.ModelLimitsEnabled
		cleanToken.ModelLimits = token.ModelLimits
		cleanToken.AllowIps = token.AllowIps
		if cleanToken.Group != token.Group {
			groupChanged = true
			cleanToken.FixedPricingGroups = token.FixedPricingGroups
			cleanToken.LegacyGroupCandidates = nil
			cleanToken.LegacyGroupPlaceholder = nil
		}
		cleanToken.Group = token.Group
		cleanToken.CrossGroupRetry = token.CrossGroupRetry
	}
	err = cleanToken.UpdateWithGroupBaseline(groupChanged, baselineGroup)
	if err != nil {
		var notFound *model.PricingGroupNotFoundError
		if errors.Is(err, model.ErrTokenGroupConflict) || errors.As(err, &notFound) {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": i18n.T(c, i18n.MsgPricingGroupChangedRefresh),
			})
			return
		}
		common.ApiError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    buildMaskedTokenResponse(cleanToken),
	})
}

type TokenBatch struct {
	Ids []int `json:"ids"`
}

func DeleteTokenBatch(c *gin.Context) {
	tokenBatch := TokenBatch{}
	if err := c.ShouldBindJSON(&tokenBatch); err != nil || len(tokenBatch.Ids) == 0 {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	userId := c.GetInt("id")
	count, skippedAgent, err := model.BatchDeleteTokens(tokenBatch.Ids, userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success":       true,
		"message":       "",
		"data":          count,
		"count":         count,
		"skipped_agent": skippedAgent,
	})
}

func GetTokenKeysBatch(c *gin.Context) {
	tokenBatch := TokenBatch{}
	if err := c.ShouldBindJSON(&tokenBatch); err != nil || len(tokenBatch.Ids) == 0 {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if len(tokenBatch.Ids) > 100 {
		common.ApiErrorI18n(c, i18n.MsgBatchTooMany, map[string]any{"Max": 100})
		return
	}
	userId := c.GetInt("id")
	tokens, err := model.GetTokenKeysByIds(tokenBatch.Ids, userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	keysMap := make(map[int]string)
	for _, t := range tokens {
		keysMap[t.Id] = t.GetFullKey()
	}
	common.ApiSuccess(c, gin.H{"keys": keysMap})
}
