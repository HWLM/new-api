package controller

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"

	"github.com/QuantumNous/new-api/constant"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

var (
	errUserPasswordUnset    = errors.New("user password is not set")
	errOriginalPasswordFail = errors.New("original password is incorrect")
)

func Login(c *gin.Context) {
	if !common.PasswordLoginEnabled {
		common.ApiErrorI18n(c, i18n.MsgUserPasswordLoginDisabled)
		return
	}
	var loginRequest LoginRequest
	err := common.DecodeJson(c.Request.Body, &loginRequest)
	if err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	username := loginRequest.Username
	password := loginRequest.Password
	if username == "" || password == "" {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	user := model.User{
		Username: username,
		Password: password,
	}
	err = user.ValidateAndFill()
	if err != nil {
		switch {
		case errors.Is(err, model.ErrDatabase):
			common.SysLog(fmt.Sprintf("Login database error for user %s: %v", username, err))
			common.ApiErrorI18n(c, i18n.MsgDatabaseError)
		case errors.Is(err, model.ErrUserEmptyCredentials):
			common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		default:
			common.ApiErrorI18n(c, i18n.MsgUserUsernameOrPasswordError)
		}
		return
	}

	// 检查是否启用2FA
	twoFAEnabled, err := model.IsTwoFAEnabled(user.Id)
	if err != nil {
		common.SysLog(fmt.Sprintf("Login failed to load 2FA status for user %d: %v", user.Id, err))
		common.ApiErrorI18n(c, i18n.MsgDatabaseError)
		return
	}
	if twoFAEnabled {
		expiresAt := time.Now().Add(5 * time.Minute)
		payload, err := common.Marshal(twoFALoginFlowPayload{AuthVersion: user.AuthVersion})
		if err != nil {
			common.ApiError(c, err)
			return
		}
		flowToken, _, err := model.CreateAuthFlow(model.AuthFlowCreate{
			Purpose:   model.AuthFlowPurposeTwoFALogin,
			UserId:    user.Id,
			Payload:   string(payload),
			ExpiresAt: expiresAt,
		})
		if err != nil {
			common.ApiError(c, err)
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"message": i18n.T(c, i18n.MsgUserRequire2FA),
			"success": true,
			"data": map[string]interface{}{
				"require_2fa": true,
				"flow_token":  flowToken,
				"expires_at":  expiresAt.Unix(),
			},
		})
		return
	}

	setupLogin(&user, c)
}

// loginMethodFromContext 根据请求路径推导登录方式，用于登录审计日志。
func loginMethodFromContext(c *gin.Context) string {
	switch c.FullPath() {
	case "/api/user/login":
		return "password"
	case "/api/user/login/2fa":
		return "2fa"
	case "/api/user/passkey/login/finish":
		return "passkey"
	case "/api/oauth/wechat":
		return "wechat"
	case "/api/oauth/telegram/login":
		return "telegram"
	case "/api/oauth/:provider":
		if provider := c.Param("provider"); provider != "" {
			return "oauth:" + provider
		}
		return "oauth"
	default:
		return "unknown"
	}
}

// recordLoginAudit 记录登录成功审计日志（对所有用户启用，仅记录成功，不记录失败）。
func recordLoginAudit(user *model.User, c *gin.Context) {
	method := loginMethodFromContext(c)
	ip := c.ClientIP()
	extra := map[string]interface{}{
		"login_method": method,
		"user_agent":   c.Request.UserAgent(),
	}
	content := fmt.Sprintf("Logged in successfully via %s", method)
	model.RecordLoginLog(user.Id, user.Username, content, ip, "login", map[string]interface{}{
		"method": method,
	}, extra)
}

// setupLogin creates a server-controlled login Session and returns the shared
// authentication bundle used by every login method.
func setupLogin(user *model.User, c *gin.Context) {
	setupLoginAtAuthVersion(user, 0, c)
}

func setupLoginAtAuthVersion(user *model.User, expectedAuthVersion int64, c *gin.Context) {
	if user == nil || user.Id <= 0 || user.Status != common.UserStatusEnabled {
		common.ApiErrorI18n(c, i18n.MsgAuthUserBanned)
		return
	}
	currentUser, err := model.GetUserById(user.Id, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	var bundle *service.AuthBundle
	if expectedAuthVersion > 0 {
		bundle, err = service.CreateLoginSessionAtAuthVersion(
			user.Id,
			expectedAuthVersion,
			loginMethodFromContext(c),
			c.ClientIP(),
			c.Request.UserAgent(),
		)
	} else {
		bundle, err = service.CreateLoginSession(
			user.Id,
			loginMethodFromContext(c),
			c.ClientIP(),
			c.Request.UserAgent(),
		)
	}
	if err != nil {
		writeAuthSessionError(c, err)
		return
	}
	model.UpdateUserLastLoginAt(user.Id)
	service.WriteRefreshCookie(c, bundle.RefreshToken)
	setAuthNoStore(c)
	recordLoginAudit(user, c)
	c.JSON(http.StatusOK, gin.H{
		"message": "",
		"success": true,
		"data": gin.H{
			"access_token":      bundle.AccessToken,
			"token_type":        bundle.TokenType,
			"access_expires_at": bundle.AccessExpiresAt,
			"session":           bundle.Session,
			"user":              buildSelfUserData(currentUser),
		},
	})
}

func Register(c *gin.Context) {
	if !common.RegisterEnabled {
		common.ApiErrorI18n(c, i18n.MsgUserRegisterDisabled)
		return
	}
	if !common.PasswordRegisterEnabled {
		common.ApiErrorI18n(c, i18n.MsgUserPasswordRegisterDisabled)
		return
	}
	var user model.User
	err := common.DecodeJson(c.Request.Body, &user)
	if err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	user.Username = strings.TrimSpace(user.Username)
	user.Email = model.NormalizeEmail(user.Email)
	if user.Username == "" {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if err := common.Validate.Struct(&user); err != nil {
		common.ApiErrorI18n(c, i18n.MsgUserInputInvalid, map[string]any{"Error": err.Error()})
		return
	}
	if common.EmailVerificationEnabled {
		if user.Email == "" || user.VerificationCode == "" {
			common.ApiErrorI18n(c, i18n.MsgUserEmailVerificationRequired)
			return
		}
		if !common.VerifyCodeWithKey(user.Email, user.VerificationCode, common.EmailVerificationPurpose) {
			common.ApiErrorI18n(c, i18n.MsgUserVerificationCodeError)
			return
		}
		if err := model.EnsureEmailAvailable(user.Email, 0); err != nil {
			if errors.Is(err, model.ErrEmailAlreadyTaken) {
				common.ApiErrorI18n(c, i18n.MsgUserEmailAlreadyTaken)
				return
			}
			common.ApiErrorI18n(c, i18n.MsgDatabaseError)
			return
		}
	}
	emailForExistCheck := ""
	if common.EmailVerificationEnabled {
		emailForExistCheck = user.Email
	}
	exist, err := model.CheckUserExistOrDeleted(user.Username, emailForExistCheck)
	if err != nil {
		common.ApiErrorI18n(c, i18n.MsgDatabaseError)
		common.SysLog(fmt.Sprintf("CheckUserExistOrDeleted error: %v", err))
		return
	}
	if exist {
		common.ApiErrorI18n(c, i18n.MsgUserExists)
		return
	}
	affCode := user.AffCode // this code is the inviter's code, not the user's own code
	inviterId, _ := model.GetUserIdByAffCode(affCode)
	cleanUser := model.User{
		Username:    user.Username,
		Password:    user.Password,
		DisplayName: user.Username,
		InviterId:   inviterId,
		Role:        common.RoleCommonUser, // 明确设置角色为普通用户
	}
	if common.EmailVerificationEnabled {
		cleanUser.Email = user.Email
	}
	if err := cleanUser.Insert(inviterId); err != nil {
		if errors.Is(err, model.ErrEmailAlreadyTaken) {
			common.ApiErrorI18n(c, i18n.MsgUserEmailAlreadyTaken)
			return
		}
		common.ApiError(c, err)
		return
	}

	// 获取插入后的用户ID
	var insertedUser model.User
	if err := model.DB.Where("username = ?", cleanUser.Username).First(&insertedUser).Error; err != nil {
		common.ApiErrorI18n(c, i18n.MsgUserRegisterFailed)
		return
	}
	// 生成默认令牌
	if constant.GenerateDefaultToken {
		key, err := common.GenerateKey()
		if err != nil {
			common.ApiErrorI18n(c, i18n.MsgUserDefaultTokenFailed)
			common.SysLog("failed to generate token key: " + err.Error())
			return
		}
		// 生成默认令牌
		token := model.Token{
			UserId:             insertedUser.Id, // 使用插入后的用户ID
			Name:               cleanUser.Username + "的初始令牌",
			Key:                key,
			CreatedTime:        common.GetTimestamp(),
			AccessedTime:       common.GetTimestamp(),
			ExpiredTime:        -1,     // 永不过期
			RemainQuota:        500000, // 示例额度
			UnlimitedQuota:     true,
			ModelLimitsEnabled: false,
		}
		if setting.DefaultUseAutoGroup {
			token.Group = "auto"
		}
		// 与 controller/token.go 的新建令牌口径保持一致：v4 读路径下创建的令牌
		// 一律标记为「已显式选择定价分组」。否则注册默认令牌会被当成旧占位令牌，
		// 走冻结的旧配置展开，而不是按当前授权计费。
		token.FixedPricingGroups = pricing_group_setting.IsPricingGroupV2ReadEnabled()
		if err := token.Insert(); err != nil {
			common.ApiErrorI18n(c, i18n.MsgCreateDefaultTokenErr)
			return
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
	return
}

// resolveInviterIdFromUsername 把表单里填的 inviter_username 反查成 inviter_id。
//   - inviterUsername 为空 → 返回 (0, nil)，表示清除邀请人
//   - inviterUsername 等于 selfUsername → 返回错误"邀请人不能是自己"
//   - 反查找不到 → 返回错误"邀请人 'xxx' 不存在"
//   - 找到 → 返回该 user.id
func resolveInviterIdFromUsername(inviterUsername, selfUsername string) (int, error) {
	inviterUsername = strings.TrimSpace(inviterUsername)
	if inviterUsername == "" {
		return 0, nil
	}
	if selfUsername != "" && inviterUsername == selfUsername {
		return 0, fmt.Errorf("邀请人不能是自己")
	}
	id, err := model.GetUserIdByUsername(inviterUsername)
	if err != nil {
		return 0, err
	}
	if id == 0 {
		return 0, fmt.Errorf("邀请人 '%s' 不存在", inviterUsername)
	}
	return id, nil
}

func GetAllUsers(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)
	sortOptions := model.NewUserSortOptions(c.Query("sort_by"), c.Query("sort_order"))
	users, total, err := model.GetAllUsers(pageInfo, sortOptions)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if err := model.FillUsersTotalQuota(users); err != nil {
		common.ApiError(c, err)
		return
	}
	model.FillInviterUsernames(users)
	for _, u := range users {
		u.Setting = sanitizeUserSettingJSON(u.Setting)
	}

	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(users)

	common.ApiSuccess(c, pageInfo)
	return
}

func SearchUsers(c *gin.Context) {
	keyword := c.Query("keyword")
	group := c.Query("group")
	var role *int
	if roleStr := c.Query("role"); roleStr != "" {
		if parsed, err := strconv.Atoi(roleStr); err == nil {
			role = &parsed
		}
	}
	var status *int
	if statusStr := c.Query("status"); statusStr != "" {
		if parsed, err := strconv.Atoi(statusStr); err == nil {
			status = &parsed
		}
	}
	var isVip *bool
	if v := c.Query("is_vip"); v != "" {
		b := v == "true" || v == "1"
		isVip = &b
	}
	var allowOnlineTopup *bool
	if v := c.Query("allow_online_topup"); v != "" {
		b := v == "true" || v == "1"
		allowOnlineTopup = &b
	}
	var isAgent *bool
	if v := c.Query("is_agent"); v != "" {
		b := v == "true" || v == "1"
		isAgent = &b
	}
	var createdAtStart *int64
	if v := c.Query("created_at_start"); v != "" {
		if parsed, err := strconv.ParseInt(v, 10, 64); err == nil {
			createdAtStart = &parsed
		}
	}
	var createdAtEnd *int64
	if v := c.Query("created_at_end"); v != "" {
		if parsed, err := strconv.ParseInt(v, 10, 64); err == nil {
			createdAtEnd = &parsed
		}
	}
	pageInfo := common.GetPageQuery(c)
	users, total, err := model.SearchUsers(keyword, group, role, status, isVip, allowOnlineTopup, isAgent, createdAtStart, createdAtEnd, pageInfo.GetStartIdx(), pageInfo.GetPageSize())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if err := model.FillUsersTotalQuota(users); err != nil {
		common.ApiError(c, err)
		return
	}
	model.FillInviterUsernames(users)
	for _, u := range users {
		u.Setting = sanitizeUserSettingJSON(u.Setting)
	}

	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(users)
	common.ApiSuccess(c, pageInfo)
	return
}

func canManageTargetRole(myRole int, targetRole int) bool {
	return myRole == common.RoleRootUser || myRole > targetRole
}

func GetUser(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		common.ApiError(c, err)
		return
	}
	user, err := model.GetUserById(id, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	myRole := c.GetInt("role")
	if !canManageTargetRole(myRole, user.Role) {
		common.ApiErrorI18n(c, i18n.MsgUserNoPermissionSameLevel)
		return
	}
	model.FillInviterUsernames([]*model.User{user})
	user.Setting = sanitizeUserSettingJSON(user.Setting)
	user.AdminPermissions = authz.Capabilities(user.Id, user.Role)
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": struct {
			*model.User
			TopupGroupRatio float64 `json:"topup_group_ratio"`
		}{
			User:            user,
			TopupGroupRatio: common.GetTopupGroupRatio(user.Group),
		},
	})
	return
}

func GenerateAccessToken(c *gin.Context) {
	id := c.GetInt("id")
	user, err := model.GetUserById(id, true)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	// get rand int 28-32
	randI := common.GetRandomInt(4)
	key, err := common.GenerateRandomKey(29 + randI)
	if err != nil {
		common.ApiErrorI18n(c, i18n.MsgGenerateFailed)
		common.SysLog("failed to generate key: " + err.Error())
		return
	}
	user.SetAccessToken(key)

	if model.DB.Where("access_token = ?", user.AccessToken).First(user).RowsAffected != 0 {
		common.ApiErrorI18n(c, i18n.MsgUuidDuplicate)
		return
	}

	if err := user.Update(false); err != nil {
		common.ApiError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    user.AccessToken,
	})
	return
}

type TransferAffQuotaRequest struct {
	Quota int `json:"quota" binding:"required"`
}

func TransferAffQuota(c *gin.Context) {
	if !requirePaymentCompliance(c) {
		return
	}

	id := c.GetInt("id")
	user, err := model.GetUserById(id, true)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	tran := TransferAffQuotaRequest{}
	if err := c.ShouldBindJSON(&tran); err != nil {
		common.ApiError(c, err)
		return
	}
	err = user.TransferAffQuotaToQuota(tran.Quota)
	if err != nil {
		common.ApiErrorI18n(c, i18n.MsgUserTransferFailed, map[string]any{"Error": err.Error()})
		return
	}
	common.ApiSuccessI18n(c, i18n.MsgUserTransferSuccess, nil)
}

func GetAffCode(c *gin.Context) {
	id := c.GetInt("id")
	user, err := model.GetUserById(id, true)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if user.AffCode == "" {
		user.AffCode = common.GetRandomString(4)
		if err := user.Update(false); err != nil {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": err.Error(),
			})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    user.AffCode,
	})
	return
}

func GetSelf(c *gin.Context) {
	id := c.GetInt("id")
	userRole := c.GetInt("role")
	user, err := model.GetUserById(id, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	responseData := buildSelfUserData(user)
	// The authenticated role is loaded from GetUserCache. It should equal the
	// row role, but use it for capabilities so GetSelf and login/refresh remain
	// consistent with the authorization decision made for this request.
	permissions := calculateUserPermissions(userRole)
	permissions["admin_permissions"] = authz.Capabilities(id, userRole)
	responseData["permissions"] = permissions

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    responseData,
	})
	return
}

// sanitizeUserSettingJSON 去掉用户设置里的通知密钥，只用于出站响应。
//
// ⛔ 密钥不回显：前端只需要知道「留空则保留」，拿到密钥本身没有任何用途，回传只会
// 把泄露面扩大到浏览器缓存、XSS、管理端列表和排查日志。用户自己的资料页、管理员
// 的用户列表 / 详情页都走这里脱敏；数据库里的原值不变。
func sanitizeUserSettingJSON(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return raw
	}
	var setting dto.UserSetting
	if err := common.UnmarshalJsonStr(raw, &setting); err != nil {
		return raw
	}
	if setting.WebhookSecret == "" && setting.GotifyToken == "" &&
		setting.FeishuSecret == "" && setting.DingTalkSecret == "" {
		return raw
	}
	setting.WebhookSecret = ""
	setting.GotifyToken = ""
	setting.FeishuSecret = ""
	setting.DingTalkSecret = ""
	buf, err := common.Marshal(setting)
	if err != nil {
		return raw
	}
	return string(buf)
}

// buildSelfUserData is the single safe dashboard-user DTO used by GetSelf,
// login and refresh. It intentionally excludes password, management PAT and
// administrator-only remarks.
func buildSelfUserData(user *model.User) map[string]interface{} {
	userSetting := user.GetSetting()
	permissions := calculateUserPermissions(user.Role)
	permissions["admin_permissions"] = authz.Capabilities(user.Id, user.Role)
	responseData := map[string]interface{}{
		"id":                user.Id,
		"username":          user.Username,
		"display_name":      user.DisplayName,
		"role":              user.Role,
		"status":            user.Status,
		"email":             user.Email,
		"github_id":         user.GitHubId,
		"discord_id":        user.DiscordId,
		"oidc_id":           user.OidcId,
		"wechat_id":         user.WeChatId,
		"telegram_id":       user.TelegramId,
		"group":             user.Group,
		"quota":             user.Quota,
		"used_quota":        user.UsedQuota,
		"request_count":     user.RequestCount,
		"aff_code":          user.AffCode,
		"aff_count":         user.AffCount,
		"aff_quota":         user.AffQuota,
		"aff_history_quota": user.AffHistoryQuota,
		"inviter_id":        user.InviterId,
		"linux_do_id":       user.LinuxDOId,
		"setting":           sanitizeUserSettingJSON(user.Setting),
		"stripe_customer":   user.StripeCustomer,
		"business_channel":  user.BusinessChannel,       // 用于"邀请用户统计" tab 判断是否商务账号
		"sidebar_modules":   userSetting.SidebarModules, // 正确提取sidebar_modules字段
		"permissions":       permissions,                // 新增权限字段
		// 结算币种：供前端把消费类金额的「显示模式」按用户结算币种(USD)渲染，空表示按人民币
		"settlement_currency": user.SettlementCurrency,
	}

	// 按美元结算：把余额类金额按显示汇率换算（保留 6 位小数），前端无需改动。
	if user.SettlementCurrency == model.SettlementCurrencyUSD {
		rate := operation_setting.GetConsumeUSDExchangeRate()
		convertMoneyKeys(responseData, rate, "quota", "used_quota", "aff_quota", "aff_history_quota")
	}
	return responseData
}

// 计算用户权限的辅助函数
func calculateUserPermissions(userRole int) map[string]interface{} {
	permissions := map[string]interface{}{}

	// 根据用户角色计算权限
	if userRole == common.RoleRootUser {
		// 超级管理员不需要边栏设置功能
		permissions["sidebar_settings"] = false
		permissions["sidebar_modules"] = map[string]interface{}{}
	} else if userRole == common.RoleAdminUser {
		// 管理员可以设置边栏，但不包含系统设置功能
		permissions["sidebar_settings"] = true
		permissions["sidebar_modules"] = map[string]interface{}{
			"admin": map[string]interface{}{
				"setting": false, // 管理员不能访问系统设置
			},
		}
	} else {
		// 普通用户只能设置个人功能，不包含管理员区域
		permissions["sidebar_settings"] = true
		permissions["sidebar_modules"] = map[string]interface{}{
			"admin": false, // 普通用户不能访问管理员区域
		}
	}

	return permissions
}

// 根据用户角色生成默认的边栏配置
func generateDefaultSidebarConfig(userRole int) string {
	defaultConfig := map[string]interface{}{}

	// 聊天区域 - 所有用户都可以访问
	defaultConfig["chat"] = map[string]interface{}{
		"enabled":    true,
		"playground": true,
		"chat":       true,
	}

	// 控制台区域 - 所有用户都可以访问
	defaultConfig["console"] = map[string]interface{}{
		"enabled":    true,
		"detail":     true,
		"token":      true,
		"log":        true,
		"midjourney": true,
		"task":       true,
	}

	// 个人中心区域 - 所有用户都可以访问
	defaultConfig["personal"] = map[string]interface{}{
		"enabled":  true,
		"topup":    true,
		"personal": true,
		// distill_hits 蒸馏命中记录（规格 §17.2）：个人中心分组下默认可见。
		"distill_hits": true,
	}

	// 管理员区域 - 根据角色决定
	if userRole == common.RoleAdminUser {
		// 管理员可以访问管理员区域，但不能访问系统设置
		defaultConfig["admin"] = map[string]interface{}{
			"enabled":    true,
			"channel":    true,
			"models":     true,
			"redemption": true,
			"user":       true,
			"setting":    false, // 管理员不能访问系统设置
		}
	} else if userRole == common.RoleRootUser {
		// 超级管理员可以访问所有功能
		defaultConfig["admin"] = map[string]interface{}{
			"enabled":    true,
			"channel":    true,
			"models":     true,
			"redemption": true,
			"user":       true,
			"setting":    true,
		}
	}
	// 普通用户不包含admin区域

	// 转换为JSON字符串
	configBytes, err := common.Marshal(defaultConfig)
	if err != nil {
		common.SysLog("生成默认边栏配置失败: " + err.Error())
		return ""
	}

	return string(configBytes)
}

func GetUserModels(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		id = c.GetInt("id")
	}
	user, err := model.GetUserCache(id)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	groups := service.GetUserUsableGroups(user.Id, user.Group, user.Role)
	group := c.Query("group")
	var groupsToQuery []string
	switch {
	case group == "":
		seen := make(map[string]struct{}, len(groups))
		for g := range groups {
			if _, ok := seen[g]; ok {
				continue
			}
			seen[g] = struct{}{}
			groupsToQuery = append(groupsToQuery, g)
		}
		// v4 的可见集里 auto 只保留自身，不展开出具体候选组。模型列表必须把
		// 已授权 auto 的有效候选并进来，否则只授权 auto 的用户看到空列表。
		// 这个展开只服务于模型查询，不会回流成用户可显式选组的权限。
		if _, ok := groups["auto"]; ok {
			for _, g := range service.GetUserAutoGroup(user.Id, user.Group, user.Role) {
				if _, ok := seen[g]; ok {
					continue
				}
				seen[g] = struct{}{}
				groupsToQuery = append(groupsToQuery, g)
			}
		}
	case group == "auto":
		if _, ok := groups[group]; ok {
			groupsToQuery = service.GetUserAutoGroup(user.Id, user.Group, user.Role)
		}
	default:
		if _, ok := groups[group]; ok {
			groupsToQuery = []string{group}
		}
	}
	models := service.GetGroupsEnabledModels(groupsToQuery)
	// v4：模型列表必须与路由口径一致（分组启用 + 渠道启用 + 非绑定行），
	// 否则会列出停用分组/停用渠道的模型，用户选中后必然拿不到渠道。
	if service.UsesV4Pricing(user.Id, user.Group) {
		models = service.GetGroupsEnabledModelsV4(groupsToQuery)
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    models,
	})
}

func UpdateUser(c *gin.Context) {
	var req struct {
		model.User
		DistillNotifyOverride *int `json:"distill_notify_override"`
	}
	err := common.DecodeJson(c.Request.Body, &req)
	updatedUser := req.User
	if err != nil || updatedUser.Id == 0 {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	updatedUser.Username = strings.TrimSpace(updatedUser.Username)
	if updatedUser.Username == "" {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if updatedUser.Password == "" {
		updatedUser.Password = "$I_LOVE_U" // make Validator happy :)
	}
	if err := common.Validate.Struct(&updatedUser); err != nil {
		common.ApiErrorI18n(c, i18n.MsgUserInputInvalid, map[string]any{"Error": err.Error()})
		return
	}
	originUser, err := model.GetUserById(updatedUser.Id, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	// Partial updates (for example, the top-up toggle) must not reset this policy.
	updatedUser.DistillNotifyOverride = originUser.DistillNotifyOverride
	if req.DistillNotifyOverride != nil {
		if *req.DistillNotifyOverride < -1 || *req.DistillNotifyOverride > 1 {
			common.ApiErrorI18n(c, i18n.MsgInvalidParams)
			return
		}
		updatedUser.DistillNotifyOverride = *req.DistillNotifyOverride
	}
	if updatedUser.Role != common.RoleGuestUser && updatedUser.Role != originUser.Role {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	updatedUser.Role = originUser.Role
	myRole := c.GetInt("role")
	if !canManageTargetRole(myRole, originUser.Role) {
		common.ApiErrorI18n(c, i18n.MsgUserNoPermissionHigherLevel)
		return
	}
	if updatedUser.Password == "$I_LOVE_U" {
		updatedUser.Password = "" // rollback to what it should be
	}
	// 解析 inviter_username → inviter_id；空表示清除
	inviterId, err := resolveInviterIdFromUsername(updatedUser.InviterUsername, originUser.Username)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	updatePassword := updatedUser.Password != ""
	authzTouched := false
	var syncedAgentTokenKey string
	if err := model.DB.Transaction(func(tx *gorm.DB) error {
		if err := updatedUser.EditWithTx(tx, updatePassword); err != nil {
			return err
		}
		touched, err := updateAdminPermissionsForUserInTx(c, tx, updatedUser.Id, originUser.Role, updatedUser.AdminPermissions)
		authzTouched = touched
		if err != nil {
			return err
		}
		// 旧读取路径下，用户分组变更且用户为代理商时，在同一事务内同步其代理 apikey 的分组，
		// 保证 user.group 与 agent_token.group 的写入原子性；缓存失效放在事务提交后。
		// v4 下定价授权与用户分组分离，SyncAgentTokenGroupTx 会直接跳过，避免把用户组名写进 token。
		if updatedUser.Group != "" && updatedUser.Group != originUser.Group {
			tokenKey, err := model.SyncAgentTokenGroupTx(tx, updatedUser.Id, updatedUser.Group)
			if err != nil {
				return err
			}
			syncedAgentTokenKey = tokenKey
		}
		return nil
	}); err != nil {
		common.ApiError(c, err)
		return
	}
	// 事务已 commit：立刻失效代理 token 的 Redis 缓存，让后续请求走 DB 拿到最新 group。
	// 放在这里而不是靠后，避免下方 SetUserInviterId 失败短路时缓存残留旧 group。
	model.InvalidateTokenCacheByKey(syncedAgentTokenKey)
	// 分组变化可能在同一事务里补了定价授权：提交后失效定价缓存。
	if updatedUser.Group != "" && updatedUser.Group != originUser.Group {
		model.InvalidatePricingGroupCaches()
	}

	// Edit 不保存 inviter_id，独立更新；只在调用方明确传了 inviter_username 字段时才更新
	if inviterId != originUser.InviterId {
		if err := model.SetUserInviterId(updatedUser.Id, inviterId); err != nil {
			common.ApiError(c, err)
			return
		}
	}

	if authzTouched {
		if err := authz.ReloadPolicy(); err != nil {
			common.ApiError(c, err)
			return
		}
	}
	if updatedUser.AuthVersion > originUser.AuthVersion {
		if _, err := model.RevokeAllUserSessions(updatedUser.Id, "admin_user_update"); err != nil {
			common.ApiError(c, err)
			return
		}
	}
	if err := model.PublishUserAuthCache(updatedUser.Id); err != nil {
		common.ApiError(c, err)
		return
	}
	recordManageAuditFor(c, updatedUser.Id, "user.update", map[string]interface{}{
		"username": originUser.Username,
		"id":       updatedUser.Id,
	})

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
	return
}

func AdminClearUserBinding(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}

	bindingType := strings.ToLower(strings.TrimSpace(c.Param("binding_type")))
	if bindingType == "" {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}

	user, err := model.GetUserById(id, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}

	myRole := c.GetInt("role")
	if !canManageTargetRole(myRole, user.Role) {
		common.ApiErrorI18n(c, i18n.MsgUserNoPermissionSameLevel)
		return
	}

	if err := user.ClearBinding(bindingType); err != nil {
		common.ApiError(c, err)
		return
	}

	recordManageAuditFor(c, user.Id, "user.binding_clear", map[string]interface{}{
		"bindingType": bindingType,
		"username":    user.Username,
	})

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "success",
	})
}

func UpdateSelf(c *gin.Context) {
	var requestData map[string]interface{}
	if err := common.DecodeJson(c.Request.Body, &requestData); err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}

	// 检查是否是用户设置更新请求 (sidebar_modules 或 language)
	if sidebarModules, sidebarExists := requestData["sidebar_modules"]; sidebarExists {
		userId := c.GetInt("id")
		user, err := model.GetUserById(userId, false)
		if err != nil {
			common.ApiError(c, err)
			return
		}

		// 获取当前用户设置
		currentSetting := user.GetSetting()

		// 更新sidebar_modules字段
		if sidebarModulesStr, ok := sidebarModules.(string); ok {
			currentSetting.SidebarModules = sidebarModulesStr
		}

		if err := model.UpdateUserSetting(user.Id, currentSetting); err != nil {
			common.ApiErrorI18n(c, i18n.MsgUpdateFailed)
			return
		}

		common.ApiSuccessI18n(c, i18n.MsgUpdateSuccess, nil)
		return
	}

	// 检查是否是语言偏好更新请求
	if language, langExists := requestData["language"]; langExists {
		userId := c.GetInt("id")
		user, err := model.GetUserById(userId, false)
		if err != nil {
			common.ApiError(c, err)
			return
		}

		// 获取当前用户设置
		currentSetting := user.GetSetting()

		// 更新language字段
		if langStr, ok := language.(string); ok {
			currentSetting.Language = langStr
		}

		if err := model.UpdateUserSetting(user.Id, currentSetting); err != nil {
			common.ApiErrorI18n(c, i18n.MsgUpdateFailed)
			return
		}

		common.ApiSuccessI18n(c, i18n.MsgUpdateSuccess, nil)
		return
	}

	// 原有的用户信息更新逻辑
	var user model.User
	requestDataBytes, err := common.Marshal(requestData)
	if err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if err = common.Unmarshal(requestDataBytes, &user); err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}

	if user.Password == "" {
		user.Password = "$I_LOVE_U" // make Validator happy :)
	}
	if err := common.Validate.Struct(&user); err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidInput)
		return
	}

	cleanUser := model.User{
		Id:          c.GetInt("id"),
		Username:    user.Username,
		Password:    user.Password,
		DisplayName: user.DisplayName,
	}
	if user.Password == "$I_LOVE_U" {
		user.Password = "" // rollback to what it should be
		cleanUser.Password = ""
	}
	updatePassword, err := checkUpdatePassword(user.OriginalPassword, user.Password, cleanUser.Id)
	if err != nil {
		if errors.Is(err, errUserPasswordUnset) {
			common.ApiErrorI18n(c, i18n.MsgUserPasswordUnset)
			return
		}
		if errors.Is(err, errOriginalPasswordFail) {
			common.ApiErrorI18n(c, i18n.MsgUserOriginalPasswordError)
			return
		}
		common.ApiError(c, err)
		return
	}
	if updatePassword {
		identity, ok := middleware.GetSessionAuthIdentity(c)
		if !ok {
			common.ApiError(c, errors.New("当前认证方式不支持安全验证"))
			return
		}
		if err := model.DB.Transaction(func(tx *gorm.DB) error {
			return cleanUser.UpdateWithTx(tx, true)
		}); err != nil {
			common.ApiError(c, err)
			return
		}
		if err := model.PublishUserAuthCache(cleanUser.Id); err != nil {
			common.ApiError(c, err)
			return
		}
		bundle, err := service.AdvanceCurrentSessionToUserVersion(identity, "password_changed")
		if err != nil {
			common.ApiError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"message": "",
			"data": gin.H{
				"access_token":      bundle.AccessToken,
				"token_type":        bundle.TokenType,
				"access_expires_at": bundle.AccessExpiresAt,
				"session":           bundle.Session,
			},
		})
		return
	}
	if err := cleanUser.Update(false); err != nil {
		common.ApiError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
	return
}

func checkUpdatePassword(originalPassword string, newPassword string, userId int) (updatePassword bool, err error) {
	if newPassword == "" {
		return
	}
	var currentUser *model.User
	currentUser, err = model.GetUserById(userId, true)
	if err != nil {
		return
	}

	// 密码不为空,需要验证原密码
	if currentUser.Password == "" {
		err = errUserPasswordUnset
		return
	}
	if !common.ValidatePasswordAndHash(originalPassword, currentUser.Password) {
		err = errOriginalPasswordFail
		return
	}
	updatePassword = true
	return
}

func DeleteUser(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		common.ApiError(c, err)
		return
	}
	originUser, err := model.GetUserById(id, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	myRole := c.GetInt("role")
	if myRole <= originUser.Role {
		common.ApiErrorI18n(c, i18n.MsgUserNoPermissionHigherLevel)
		return
	}
	err = model.HardDeleteUserById(id)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	recordManageAuditFor(c, originUser.Id, "user.delete", map[string]interface{}{
		"username": originUser.Username,
		"id":       originUser.Id,
	})
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
	return
}

func DeleteSelf(c *gin.Context) {
	id := c.GetInt("id")
	user, _ := model.GetUserById(id, false)

	if user.Role == common.RoleRootUser {
		common.ApiErrorI18n(c, i18n.MsgUserCannotDeleteRootUser)
		return
	}

	err := model.DeleteUserById(id)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
	return
}

func CreateUser(c *gin.Context) {
	var user model.User
	err := common.DecodeJson(c.Request.Body, &user)
	user.Username = strings.TrimSpace(user.Username)
	if err != nil || user.Username == "" || user.Password == "" {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if err := common.Validate.Struct(&user); err != nil {
		common.ApiErrorI18n(c, i18n.MsgUserInputInvalid, map[string]any{"Error": err.Error()})
		return
	}
	if user.DisplayName == "" {
		user.DisplayName = user.Username
	}
	myRole := c.GetInt("role")
	if user.Role >= myRole {
		common.ApiErrorI18n(c, i18n.MsgUserCannotCreateHigherLevel)
		return
	}
	// 解析邀请人用户名 → user.id
	inviterId, err := resolveInviterIdFromUsername(user.InviterUsername, user.Username)
	if err != nil {
		common.ApiErrorMsg(c, err.Error())
		return
	}
	// 管理员建号时可直接指定用户分组；未指定则落到 default。
	userGroup := strings.TrimSpace(user.Group)
	if userGroup == "" {
		userGroup = "default"
	}
	// Even for admin users, we cannot fully trust them!
	cleanUser := model.User{
		Username:           user.Username,
		Password:           user.Password,
		DisplayName:        user.DisplayName,
		Role:               user.Role, // 保持管理员设置的角色
		Group:              userGroup,
		InviterId:          inviterId,
		AllowOnlineTopup:   user.AllowOnlineTopup,
		SettlementCurrency: user.SettlementCurrency,
	}

	authzTouched := false
	if err := model.DB.Transaction(func(tx *gorm.DB) error {
		if err := cleanUser.InsertWithTx(tx, 0); err != nil {
			return err
		}
		touched, err := updateAdminPermissionsForUserInTx(c, tx, cleanUser.Id, cleanUser.Role, user.AdminPermissions)
		authzTouched = touched
		return err
	}); err != nil {
		common.ApiError(c, err)
		return
	}
	// 用户创建事务已提交：模板初始化可能新增了定价授权，统一失效统计缓存。
	model.InvalidatePricingGroupCaches()
	if authzTouched {
		if err := authz.ReloadPolicy(); err != nil {
			common.ApiError(c, err)
			return
		}
	}
	cleanUser.FinishInsert(0)

	recordManageAuditFor(c, cleanUser.Id, "user.create", map[string]interface{}{
		"username": cleanUser.Username,
		"role":     cleanUser.Role,
	})
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
	return
}

func updateAdminPermissionsForUserInTx(c *gin.Context, tx *gorm.DB, userID int, userRole int, permissions map[string]map[string]bool) (bool, error) {
	if permissions == nil {
		if userRole < common.RoleAdminUser && c.GetInt("role") == common.RoleRootUser {
			return true, authz.ClearUserAuthorizationInTx(tx, userID)
		}
		return false, nil
	}
	if c.GetInt("role") != common.RoleRootUser {
		return false, fmt.Errorf("only root can update admin permissions")
	}
	if userRole < common.RoleAdminUser {
		return true, authz.ClearUserAuthorizationInTx(tx, userID)
	}
	return true, authz.SetUserPermissionsInTx(tx, userID, permissions)
}

type ManageRequest struct {
	Id     int    `json:"id"`
	Action string `json:"action"`
	Value  int64  `json:"value"`
	Mode   string `json:"mode"`

	// 以下三个字段供 action=add_quota 的 add / subtract 模式使用。
	// add：管理员录入的原始充值金额与比例，由后端权威换算 value。
	// subtract：只用 QuotaType + RechargeAmount，页面填多少就减多少，不走比例 / 价格换算；
	//           RechargeAmount 会以负数记入 logs.recharge_input_amount，使金额口径得到净额。
	QuotaType      string  `json:"quota_type,omitempty"`      // "充值" | "赠送" | "授信"
	RechargeAmount float64 `json:"recharge_amount,omitempty"` // 金额（人民币 ¥）
	Ratio          float64 `json:"ratio,omitempty"`           // 充值比例（0.1 ~ 100），仅 add 模式使用
	// QuotaDeltaTarget 仅授信 subtract（TOKENS 展示模式）使用：以授予额度（token/quota）为权威的冲回目标。
	// 缺省或 <=0 表示按 RechargeAmount（元）分摊；提供时金额由服务端按原授予基线反算，不再取整到元。
	QuotaDeltaTarget *int64 `json:"quota_delta_target,omitempty"`

	// Remark 仅 action=add_quota 使用：管理员为本次额度调整录入的备注，
	// 会追加到日志 content 中并写入 Other.admin_info.remark，供管理员在记录详情中查看。
	Remark string `json:"remark,omitempty"`
}

func adminQuotaLimit() int64 {
	limit := common.MaxAdminQuota
	if maxInt := int64(^uint(0) >> 1); limit > maxInt {
		limit = maxInt
	}
	return limit
}

func adminQuotaInRange(quota int64) bool {
	limit := adminQuotaLimit()
	return quota >= -limit && quota <= limit
}

func adminQuotaChangeAllowed(current, delta int64) bool {
	limit := adminQuotaLimit()
	if current < -limit || current > limit || delta < -limit || delta > limit {
		return false
	}
	if delta > 0 {
		return current <= limit-delta
	}
	return current >= -limit-delta
}

const manageQuotaRemarkMaxLen = 500

const (
	manageQuotaRatioMin = 0.1
	manageQuotaRatioMax = 100.0
)

// creditAmountTolerance 授信金额比较容差，用于吸收浮点累计误差（例如 0.1+0.2）。
const creditAmountTolerance = 1e-9

// changeUserCreditQuota 在用户锁内重算授信轮次，原子写入额度、授信流水及结清事件。
// 回调可能被 SQLite 重试；缓存和审计由调用方在提交后处理。
// amount<0 或 targetQuota>0 表示冲回：targetQuota>0 时以授予额度（token/quota）为权威目标，
// 否则以金额（元，amount 的绝对值）为权威；返回本次实际额度变动（appliedDelta）与实际金额（appliedAmount，正数元）。
func changeUserCreditQuota(userId int, quotaDelta int64, amount float64, targetQuota int64, operatorId int, remark string) (beforeQuota int64, cycleNo int, appliedDelta int64, appliedAmount float64, err error) {
	err = model.RunCreditTransaction(userId, func(tx *gorm.DB) error {
		round, err := model.GetCreditRoundInTx(tx, userId)
		if err != nil {
			return err
		}
		cycleNo = round.CycleNo
		recordAmount := amount
		applyDelta := quotaDelta
		if amount < 0 || targetQuota > 0 {
			if round.Settled {
				return &creditWriteError{http.StatusForbidden, "CREDIT_ROUND_SETTLED", "该授信轮已结清，当前可冲回上限为 0，请登记待核"}
			}
			if cycleNo == 0 {
				return &creditWriteError{http.StatusForbidden, "CREDIT_NO_ACTIVE_ROUND", "无当前未结清授信轮，当前可冲回上限为 0"}
			}
			// ① 真缺基线（历史回填行 quota_delta 缺失，或整轮无授予额度数据）→ 写前拒绝。
			//    基线完整但授予额度已被冲完（TotalQuota<=0）属下方的「已扣完」收口，不在此拒绝。
			if round.MissingBaseline > 0 {
				common.SysError(fmt.Sprintf("credit reversal rejected: missing granted quota baseline for user %d cycle %d (total_credit=%v total_quota=%d missing_baseline=%d)", userId, cycleNo, round.TotalCredit, round.TotalQuota, round.MissingBaseline))
				return &creditWriteError{http.StatusBadRequest, "CREDIT_QUOTA_BASELINE_MISSING", "该授信轮缺少授予额度记录，无法计算冲回额度，请核对历史授信记录"}
			}
			if round.TotalCredit <= 0 || round.Outstanding <= 0 {
				return &creditWriteError{http.StatusBadRequest, "CREDIT_REVERSAL_EXCEED", fmt.Sprintf("冲回金额超过当前可冲回上限 %v", round.Outstanding)}
			}
			// 该轮剩余可冲回的授予额度 R（按 Σamount / Σquota_delta 折算）。
			var remainingQuota int64
			if round.TotalQuota > 0 {
				quota, err := common.QuotaRoundInt64Checked((round.Outstanding / round.TotalCredit) * float64(round.TotalQuota))
				if err != nil || quota < 0 {
					return &creditWriteError{http.StatusBadRequest, "CREDIT_REVERSAL_EXCEED", fmt.Sprintf("冲回金额超过当前可冲回上限 %v", round.Outstanding)}
				}
				remainingQuota = quota
			}
			var reversalQuota int64
			reversalAmount := -amount
			if targetQuota > 0 {
				// A1：以授予额度为权威目标；金额由原授予基线反算（不取整到元）。
				if targetQuota > remainingQuota {
					return &creditWriteError{http.StatusBadRequest, "CREDIT_REVERSAL_EXCEED", fmt.Sprintf("冲回额度超过当前可冲回上限 %d", remainingQuota)}
				}
				reversalQuota = targetQuota
				reversalAmount = float64(reversalQuota) * round.TotalCredit / float64(round.TotalQuota)
				// R-010 #1：反算金额不得超过未结清上限（部分回款后取整后的 target 可能反算出超过 Outstanding 的金额）。
				if reversalAmount > round.Outstanding {
					reversalAmount = round.Outstanding
				}
			} else {
				if -amount > round.Outstanding+creditAmountTolerance {
					return &creditWriteError{http.StatusBadRequest, "CREDIT_REVERSAL_EXCEED", fmt.Sprintf("冲回金额超过当前可冲回上限 %v", round.Outstanding)}
				}
				if round.TotalQuota > 0 {
					quota, err := common.QuotaRoundInt64Checked((-amount / round.TotalCredit) * float64(round.TotalQuota))
					if err != nil || quota < 0 {
						return &creditWriteError{http.StatusBadRequest, "CREDIT_REVERSAL_EXCEED", fmt.Sprintf("冲回金额超过当前可冲回上限 %v", round.Outstanding)}
					}
					reversalQuota = quota
				}
			}
			// ⑤ 收口：仅当本次冲回已到该轮剩余授予额度上限、且「未结清金额 − 请求金额」处于
			// 真浮点尾差量级（max(1e-6, 1e-6×Outstanding)，不再用半个授予额度单位）时，才把金额收口为未结清全额；
			// 其余情况只把额度钳到剩余额度，金额保持请求值（不把部分冲回改写成全额结清）。
			if reversalQuota >= remainingQuota {
				reversalQuota = remainingQuota
				if math.Abs(round.Outstanding-reversalAmount) <= math.Max(1e-6, 1e-6*round.Outstanding) {
					reversalAmount = round.Outstanding
				}
			} else if reversalQuota > remainingQuota {
				reversalQuota = remainingQuota
			}
			if reversalAmount <= 0 {
				return &creditWriteError{http.StatusBadRequest, "CREDIT_REVERSAL_EXCEED", fmt.Sprintf("冲回金额超过当前可冲回上限 %v", round.Outstanding)}
			}
			applyDelta = -reversalQuota
			recordAmount = -reversalAmount
		} else if cycleNo == 0 || round.Settled || round.Outstanding <= creditAmountTolerance {
			cycleNo++
		}
		quotaDelta = applyDelta
		var current model.User
		if err := tx.Select("id", "quota").First(&current, userId).Error; err != nil {
			return err
		}
		beforeQuota = int64(current.Quota)
		if !adminQuotaChangeAllowed(beforeQuota, quotaDelta) {
			return &creditWriteError{http.StatusBadRequest, "CREDIT_QUOTA_LIMIT", "调整后的额度超出管理员人工调整上限"}
		}
		totalExpr := gorm.Expr("CASE WHEN total_quota IS NULL THEN NULL ELSE total_quota + ? END", quotaDelta)
		if quotaDelta < 0 {
			totalExpr = gorm.Expr("CASE WHEN total_quota IS NULL THEN NULL WHEN total_quota + ? < 0 THEN 0 ELSE total_quota + ? END", quotaDelta, quotaDelta)
		}
		if err := tx.Model(&model.User{}).Where("id = ?", userId).Updates(map[string]interface{}{
			"quota": gorm.Expr("quota + ?", quotaDelta), "total_quota": totalExpr,
		}).Error; err != nil {
			return err
		}
		if err := model.CreateCreditRecordInTx(tx, &model.CreditRecord{
			UserId: userId, Type: model.CreditRecordTypeCredit, CycleNo: cycleNo,
			Amount: recordAmount, QuotaDelta: quotaDelta, OperatorId: operatorId, Remark: remark,
		}); err != nil {
			return err
		}
		// 先记录本次实际额度/金额，再走结清写入（结清分支提前返回时也要带回给调用方）。
		appliedDelta = quotaDelta
		appliedAmount = recordAmount
		if amount < 0 || targetQuota > 0 {
			after, err := model.GetCreditRoundInTx(tx, userId)
			if err != nil {
				return err
			}
			if after.Outstanding <= creditAmountTolerance {
				if err := tx.Create(&model.CreditRecord{UserId: userId, Type: model.CreditRecordTypeSettle,
					CycleNo: cycleNo, SettleKey: &cycleNo, OperatorId: operatorId}).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
	return
}

// ManageUser Only admin user can do this
func ManageUser(c *gin.Context) {
	var req ManageRequest
	err := common.DecodeJson(c.Request.Body, &req)

	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": common.TranslateMessage(c, i18n.MsgInvalidParams)})
		return
	}
	if model.CreditV5MutationsFrozen() && req.Action == "add_quota" &&
		(req.Mode == "add" || req.Mode == "subtract") && req.QuotaType == model.QuotaTypeCredit {
		writeCreditMutationError(c, &creditWriteError{
			http.StatusServiceUnavailable,
			"CREDIT_V5_MUTATION_FROZEN",
			"授信历史迁移进行中，当前暂停管理端授信写操作，请稍后再试",
		})
		return
	}
	// 管理端人工调整使用 64 位安全范围；参数及缺失类型必须在事务门禁前拒绝，
	// 不影响合法的非授信调整。
	if req.Action == "add_quota" {
		invalid := false
		switch req.Mode {
		case "add":
			invalid = !slices.Contains(model.ManageQuotaAddTypes(), req.QuotaType)
			invalid = invalid || math.IsNaN(req.RechargeAmount) || math.IsInf(req.RechargeAmount, 0) || req.RechargeAmount <= 0
			invalid = invalid || math.IsNaN(req.Ratio) || math.IsInf(req.Ratio, 0) ||
				req.Ratio < manageQuotaRatioMin || req.Ratio > manageQuotaRatioMax
		case "subtract":
			invalid = !adminQuotaInRange(req.Value)
			if req.QuotaType == "" {
				invalid = invalid || req.Value <= 0
			} else {
				invalid = invalid || !slices.Contains(model.ManageQuotaSubtractTypes(), req.QuotaType)
				if req.QuotaType == model.QuotaTypeCredit {
					// A1：TOKENS 冲回传 quota_delta_target（授予额度为权威），此时不要求金额 > 0；
					// 但负数金额一律非法（C：target 路径同样拒绝）。
					targetProvided := req.QuotaDeltaTarget != nil && *req.QuotaDeltaTarget > 0
					invalid = invalid || math.IsNaN(req.RechargeAmount) || math.IsInf(req.RechargeAmount, 0)
					invalid = invalid || (req.QuotaDeltaTarget != nil &&
						(!adminQuotaInRange(*req.QuotaDeltaTarget) || *req.QuotaDeltaTarget < 0))
					invalid = invalid || (targetProvided && req.RechargeAmount < 0) ||
						(!targetProvided && req.RechargeAmount <= 0)
				} else {
					invalid = invalid || math.IsNaN(req.RechargeAmount) || math.IsInf(req.RechargeAmount, 0) ||
						req.Value <= 0 || req.RechargeAmount <= 0
				}
			}
		case "override":
			invalid = !adminQuotaInRange(req.Value)
		default:
			invalid = true
		}
		if invalid {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": common.TranslateMessage(c, i18n.MsgInvalidParams)})
			return
		}
	}
	user := model.User{
		Id: req.Id,
	}
	// Fill attributes
	model.DB.Unscoped().Where(&user).First(&user)
	if user.Id == 0 {
		common.ApiErrorI18n(c, i18n.MsgUserNotExists)
		return
	}
	myRole := c.GetInt("role")
	if !canManageTargetRole(myRole, user.Role) {
		common.ApiErrorI18n(c, i18n.MsgUserNoPermissionHigherLevel)
		return
	}
	switch req.Action {
	case "disable":
		user.Status = common.UserStatusDisabled
		if user.Role == common.RoleRootUser {
			common.ApiErrorI18n(c, i18n.MsgUserCannotDisableRootUser)
			return
		}
	case "enable":
		user.Status = common.UserStatusEnabled
	case "delete":
		if user.Role == common.RoleRootUser {
			common.ApiErrorI18n(c, i18n.MsgUserCannotDeleteRootUser)
			return
		}
		if err := user.Delete(); err != nil {
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": err.Error(),
			})
			return
		}
		// 删除用户后，强制清理 Redis 中所有该用户令牌的缓存，
		// 避免已缓存的令牌在 TTL 过期前仍能通过 TokenAuth 校验。
		if err := model.InvalidateUserTokensCache(user.Id); err != nil {
			common.SysLog(fmt.Sprintf("failed to invalidate tokens cache for user %d: %s", user.Id, err.Error()))
		}
		recordManageAuditFor(c, user.Id, "user.manage", map[string]interface{}{
			"action":   req.Action,
			"username": user.Username,
			"id":       user.Id,
		})
		c.JSON(http.StatusOK, gin.H{
			"success": true,
			"message": "",
		})
		return
	case "promote":
		if myRole != common.RoleRootUser {
			common.ApiErrorI18n(c, i18n.MsgUserAdminCannotPromote)
			return
		}
		if user.Role >= common.RoleAdminUser {
			common.ApiErrorI18n(c, i18n.MsgUserAlreadyAdmin)
			return
		}
		user.Role = common.RoleAdminUser
	case "demote":
		if user.Role == common.RoleRootUser {
			common.ApiErrorI18n(c, i18n.MsgUserCannotDemoteRootUser)
			return
		}
		if user.Role == common.RoleCommonUser {
			common.ApiErrorI18n(c, i18n.MsgUserAlreadyCommon)
			return
		}
		user.Role = common.RoleCommonUser
	case "add_quota":
		adminInfo := map[string]interface{}{
			"admin_id":       c.GetInt("id"),
			"admin_username": c.GetString("username"),
		}
		remark := strings.TrimSpace(req.Remark)
		if len([]rune(remark)) > manageQuotaRemarkMaxLen {
			remark = string([]rune(remark)[:manageQuotaRemarkMaxLen])
		}
		if remark != "" {
			adminInfo["remark"] = remark
		}
		remarkSuffix := ""
		if remark != "" {
			remarkSuffix = fmt.Sprintf("，备注：%s", remark)
		}
		// R-008 F：授信冲回成功时把事务内实际冲回的额度/金额回传给前端（正数）。
		creditAppliedQuota := int64(0)
		creditAppliedAmount := 0.0
		hasCreditApplied := false
		switch req.Mode {
		case "add":
			// 类型必须明确为 充值 / 赠送 / 授信；回款只记账不加额度，走专门的回款接口
			if !slices.Contains(model.ManageQuotaAddTypes(), req.QuotaType) {
				common.ApiErrorI18n(c, i18n.MsgInvalidParams)
				return
			}
			if req.RechargeAmount <= 0 {
				common.ApiErrorI18n(c, i18n.MsgUserQuotaChangeZero)
				return
			}
			if req.Ratio < manageQuotaRatioMin || req.Ratio > manageQuotaRatioMax {
				common.ApiErrorI18n(c, i18n.MsgInvalidParams)
				return
			}
			// 充值 / 授信 还需要再除以「系统设置 → 计费与支付 → 支付网关 → 通用设置 → 价格（本地货币/美元）」。
			// 赠送类型不受 Price 影响，仍按 1:1 入账（前端会把 ratio 强制设为 1）。
			appliesLocalPrice := req.QuotaType == model.QuotaTypeRecharge || req.QuotaType == model.QuotaTypeCredit
			divisor := req.Ratio
			localPrice := operation_setting.Price
			if appliesLocalPrice {
				if localPrice <= 0 {
					common.ApiErrorI18n(c, i18n.MsgPaymentLocalPriceInvalid)
					return
				}
				divisor *= localPrice
			}
			// 管理员人工调整使用 64 位安全换算；超过 int32 但仍在
			// MaxAdminQuota 内的金额按旧系统体验一次入账。
			quotaValue, err := common.QuotaRoundInt64Checked((req.RechargeAmount / divisor) * common.QuotaPerUnit)
			if err != nil {
				common.ApiErrorI18n(c, i18n.MsgInvalidParams)
				return
			}
			if quotaValue <= 0 {
				common.ApiErrorI18n(c, i18n.MsgUserQuotaChangeZero)
				return
			}
			oldQuota := int64(user.Quota)
			if quotaValue > adminQuotaLimit() || !adminQuotaChangeAllowed(oldQuota, quotaValue) {
				common.ApiErrorI18n(c, i18n.MsgInvalidParams)
				return
			}
			if req.QuotaType == model.QuotaTypeCredit {
				oldQuota, _, _, _, err = changeUserCreditQuota(user.Id, quotaValue, req.RechargeAmount, 0, c.GetInt("id"), remark)
				if err != nil {
					writeCreditMutationError(c, err)
					return
				}
				if err := model.InvalidateUserCache(user.Id); err != nil {
					common.SysError(fmt.Sprintf("failed to invalidate credit quota cache for user %d: %s", user.Id, err.Error()))
				}
			} else if err := model.IncreaseUserQuotaAndTotal(user.Id, quotaValue); err != nil {
				common.ApiError(c, err)
				return
			}
			actionVerb := req.QuotaType
			rechargeInputAmount := req.RechargeAmount
			rechargeAfterRatioAmount := req.RechargeAmount / divisor
			logMsg := fmt.Sprintf("管理员%s用户额度 %s（页面输入金额 %.2f ¥，比例 %.2f，余额 %s → %s）%s",
				actionVerb,
				logger.LogQuota64(quotaValue),
				req.RechargeAmount, req.Ratio,
				logger.LogQuota64(oldQuota), logger.LogQuota64(oldQuota+quotaValue),
				remarkSuffix)
			if appliesLocalPrice {
				logMsg = fmt.Sprintf("管理员%s用户额度 %s（页面输入金额 %.2f ¥，比例 %.2f，价格 %.2f，余额 %s → %s）%s",
					actionVerb,
					logger.LogQuota64(quotaValue),
					req.RechargeAmount, req.Ratio, localPrice,
					logger.LogQuota64(oldQuota), logger.LogQuota64(oldQuota+quotaValue),
					remarkSuffix)
			}
			beforeQuota := oldQuota
			afterQuota := oldQuota + quotaValue
			model.RecordManageLog(user.Id, logMsg,
				model.OperationTypeQuota, req.QuotaType, quotaValue, adminInfo,
				&rechargeInputAmount, &rechargeAfterRatioAmount, &beforeQuota, &afterQuota)
			recordManageAuditFor(c, user.Id, "user.quota_add", map[string]interface{}{
				"quota": logger.LogQuota64(quotaValue),
			})
		case "subtract":
			// 带类型的减少：登记来源分类，并在 logs 写一条金额为负的记录，
			// 让「充值 / 赠送 / 授信」各口径的 SUM 直接等于净额（加的 - 减的）。
			//
			// 非授信扣减保留前端 Value 口径；授信额度按人民币金额、比例与价格重算并校验一致。
			// 流水和日志仍按人民币元记账，不复用除以价格后的额度换算值。
			if req.QuotaType != "" {
				if !slices.Contains(model.ManageQuotaSubtractTypes(), req.QuotaType) {
					common.ApiErrorI18n(c, i18n.MsgInvalidParams)
					return
				}
				if req.QuotaType == model.QuotaTypeCredit {
					targetProvided := req.QuotaDeltaTarget != nil && *req.QuotaDeltaTarget > 0
					if math.IsNaN(req.RechargeAmount) || math.IsInf(req.RechargeAmount, 0) || (!targetProvided && req.RechargeAmount <= 0) {
						common.ApiErrorI18n(c, i18n.MsgUserQuotaChangeZero)
						return
					}
				} else if req.Value <= 0 || req.RechargeAmount <= 0 {
					common.ApiErrorI18n(c, i18n.MsgUserQuotaChangeZero)
					return
				}
				oldQuota := int64(user.Quota)
				appliedQuota := req.Value
				appliedAmount := req.RechargeAmount
				if req.QuotaType == model.QuotaTypeCredit {
					// 冲回绑定原授予额度：服务端在事务内按该轮 Σamount / Σquota_delta 分摊；
					// TOKENS 展示模式传 quota_delta_target（授予额度为权威），其余以金额（元）为权威。
					targetQuota := int64(0)
					if req.QuotaDeltaTarget != nil && *req.QuotaDeltaTarget > 0 {
						targetQuota = *req.QuotaDeltaTarget
					}
					var cycleNo int
					var appliedDelta int64
					var appliedCreditAmount float64
					oldQuota, cycleNo, appliedDelta, appliedCreditAmount, err = changeUserCreditQuota(user.Id, 0, -req.RechargeAmount, targetQuota, c.GetInt("id"), remark)
					if err != nil {
						var businessErr *creditWriteError
						if errors.As(err, &businessErr) && businessErr.code == "CREDIT_ROUND_SETTLED" {
							recordManageAuditFor(c, user.Id, "user.credit_reversal_review", map[string]interface{}{
								"cycle_no": cycleNo, "requested_amount": req.RechargeAmount,
								"status": "pending_review", "reason": "CREDIT_ROUND_SETTLED",
							})
						}
						writeCreditMutationError(c, err)
						return
					}
					if err := model.InvalidateUserCache(user.Id); err != nil {
						common.SysError(fmt.Sprintf("failed to invalidate credit quota cache for user %d: %s", user.Id, err.Error()))
					}
					// 事务内实际冲回额度（负值）与实际金额（负值元）用于日志与审计，不再提交后重查 users.quota。
					appliedQuota = -appliedDelta
					appliedAmount = -appliedCreditAmount
					creditAppliedQuota = appliedQuota
					creditAppliedAmount = appliedAmount
					hasCreditApplied = true
				} else {
					if !adminQuotaChangeAllowed(oldQuota, -appliedQuota) {
						common.ApiErrorI18n(c, i18n.MsgInvalidParams)
						return
					}
					if err := model.DecreaseUserQuotaAndTotal(user.Id, req.Value); err != nil {
						common.ApiError(c, err)
						return
					}
				}
				// 负金额：与 add 的 recharge_input_amount 共用一列，靠符号区分加减；记实际冲回金额。
				rechargeInputAmount := -appliedAmount
				beforeQuota := oldQuota
				afterQuota := oldQuota - appliedQuota
				model.RecordManageLog(user.Id,
					fmt.Sprintf("管理员减少用户额度（%s） %s（实际冲回金额 %.2f 元，余额 %s → %s）",
						req.QuotaType,
						logger.LogQuota64(appliedQuota),
						appliedAmount,
						logger.LogQuota64(oldQuota), logger.LogQuota64(oldQuota-appliedQuota)),
					model.OperationTypeQuota, req.QuotaType, -appliedQuota, adminInfo,
					&rechargeInputAmount, nil, &beforeQuota, &afterQuota)
				recordManageAuditFor(c, user.Id, "user.quota_subtract", map[string]interface{}{
					"quota":      logger.LogQuota64(appliedQuota),
					"quota_type": req.QuotaType,
				})
			} else {
				// 不带类型：保留原有行为（直接按 value 扣、不登记来源），
				// 供旧客户端与非报表场景的调用方继续使用。
				if req.Value <= 0 {
					common.ApiErrorI18n(c, i18n.MsgUserQuotaChangeZero)
					return
				}
				if !adminQuotaChangeAllowed(int64(user.Quota), -req.Value) {
					common.ApiErrorI18n(c, i18n.MsgInvalidParams)
					return
				}
				if err := model.DecreaseUserQuotaAndTotal(user.Id, req.Value); err != nil {
					common.ApiError(c, err)
					return
				}
				beforeQuota := int64(user.Quota)
				afterQuota := beforeQuota - req.Value
				model.RecordManageLog(user.Id,
					fmt.Sprintf("管理员减少用户额度 %s%s", logger.LogQuota64(req.Value), remarkSuffix), model.OperationTypeQuota, "", -req.Value, adminInfo, nil, nil, &beforeQuota, &afterQuota)
				recordManageAuditFor(c, user.Id, "user.quota_subtract", map[string]interface{}{
					"quota": logger.LogQuota64(req.Value),
				})
			}
		case "override":
			oldQuota := int64(user.Quota)
			if err := model.OverrideUserQuotaAndTotal(user.Id, oldQuota, req.Value); err != nil {
				common.ApiError(c, err)
				return
			}
			beforeQuota := oldQuota
			afterQuota := req.Value
			model.RecordManageLog(user.Id,
				fmt.Sprintf("管理员覆盖用户额度从 %s 为 %s%s", logger.LogQuota64(oldQuota), logger.LogQuota64(req.Value), remarkSuffix),
				model.OperationTypeQuota, "", req.Value-oldQuota, adminInfo, nil, nil, &beforeQuota, &afterQuota)
			recordManageAuditFor(c, user.Id, "user.quota_override", map[string]interface{}{
				"from": logger.LogQuota64(oldQuota),
				"to":   logger.LogQuota64(req.Value),
			})
		default:
			common.ApiErrorI18n(c, i18n.MsgInvalidParams)
			return
		}
		successResp := gin.H{
			"success": true,
			"message": "",
		}
		if hasCreditApplied {
			successResp["data"] = gin.H{
				"applied_quota":  creditAppliedQuota,
				"applied_amount": creditAppliedAmount,
			}
		}
		c.JSON(http.StatusOK, successResp)
		return
	default:
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}

	if req.Action == "demote" {
		if err := model.DB.Transaction(func(tx *gorm.DB) error {
			if err := user.UpdateWithTx(tx, false); err != nil {
				return err
			}
			return authz.ClearUserAuthorizationInTx(tx, user.Id)
		}); err != nil {
			common.ApiError(c, err)
			return
		}
		if err := authz.ReloadPolicy(); err != nil {
			common.ApiError(c, err)
			return
		}
		if err := model.PublishUserAuthCache(user.Id); err != nil {
			common.ApiError(c, err)
			return
		}
		if _, err := model.RevokeAllUserSessions(user.Id, "admin_demote"); err != nil {
			common.ApiError(c, err)
			return
		}
	} else {
		if err := user.Update(false); err != nil {
			common.ApiError(c, err)
			return
		}
	}
	// Update/UpdateWithTx has already published the new user hash and revoked
	// browser sessions exactly once. Only PAT/relay token caches still need an
	// explicit invalidation; deleting the user hash here would discard the
	// freshly published auth-version floor.
	if err := model.InvalidateUserTokensCache(user.Id); err != nil {
		common.SysLog(fmt.Sprintf("failed to invalidate tokens cache for user %d: %s", user.Id, err.Error()))
	}
	recordManageAuditFor(c, user.Id, "user.manage", map[string]interface{}{
		"action":   req.Action,
		"username": user.Username,
		"id":       user.Id,
	})
	clearUser := model.User{
		Role:   user.Role,
		Status: user.Status,
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    clearUser,
	})
	return
}

type emailBindRequest struct {
	Email string `json:"email"`
	Code  string `json:"code"`
}

func EmailBind(c *gin.Context) {
	var req emailBindRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiError(c, errors.New("invalid request body"))
		return
	}
	email := req.Email
	email = model.NormalizeEmail(email)
	code := req.Code
	if !common.VerifyCodeWithKey(email, code, common.EmailVerificationPurpose) {
		common.ApiErrorI18n(c, i18n.MsgUserVerificationCodeError)
		return
	}
	user := model.User{
		Id: c.GetInt("id"),
	}
	if user.Id == 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "not authenticated"})
		return
	}
	err := user.FillUserById()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if err := model.BindEmailToUser(&user, email); err != nil {
		if errors.Is(err, model.ErrEmailAlreadyTaken) {
			common.ApiErrorI18n(c, i18n.MsgUserEmailAlreadyTaken)
			return
		}
		common.ApiError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
	})
	return
}

type topUpRequest struct {
	Key string `json:"key"`
}

var topUpLocks sync.Map
var topUpCreateLock sync.Mutex

type topUpTryLock struct {
	ch chan struct{}
}

func newTopUpTryLock() *topUpTryLock {
	return &topUpTryLock{ch: make(chan struct{}, 1)}
}

func (l *topUpTryLock) TryLock() bool {
	select {
	case l.ch <- struct{}{}:
		return true
	default:
		return false
	}
}

func (l *topUpTryLock) Unlock() {
	select {
	case <-l.ch:
	default:
	}
}

func getTopUpLock(userID int) *topUpTryLock {
	if v, ok := topUpLocks.Load(userID); ok {
		return v.(*topUpTryLock)
	}
	topUpCreateLock.Lock()
	defer topUpCreateLock.Unlock()
	if v, ok := topUpLocks.Load(userID); ok {
		return v.(*topUpTryLock)
	}
	l := newTopUpTryLock()
	topUpLocks.Store(userID, l)
	return l
}

func TopUp(c *gin.Context) {
	if !operation_setting.IsPaymentComplianceConfirmed() {
		common.ApiErrorI18n(c, i18n.MsgPaymentComplianceRequired)
		return
	}

	id := c.GetInt("id")
	lock := getTopUpLock(id)
	if !lock.TryLock() {
		common.ApiErrorI18n(c, i18n.MsgUserTopUpProcessing)
		return
	}
	defer lock.Unlock()
	req := topUpRequest{}
	err := c.ShouldBindJSON(&req)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	quota, err := model.Redeem(req.Key, id)
	if err != nil {
		// 不向用户暴露兑换失败的细分原因，避免攻击者根据错误类型判断兑换码状态。
		common.ApiErrorI18n(c, i18n.MsgRedeemFailed)
		logger.LogError(c, fmt.Sprintf("failed to redeem key %s for user %d: %s", req.Key, id, err.Error()))
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    quota,
	})
}

type UpdateUserSettingRequest struct {
	QuotaWarningType      string  `json:"notify_type"`
	QuotaWarningThreshold float64 `json:"quota_warning_threshold"`
	WebhookUrl            string  `json:"webhook_url,omitempty"`
	WebhookSecret         string  `json:"webhook_secret,omitempty"`
	NotificationEmail     string  `json:"notification_email,omitempty"`
	BarkUrl               string  `json:"bark_url,omitempty"`
	GotifyUrl             string  `json:"gotify_url,omitempty"`
	GotifyToken           string  `json:"gotify_token,omitempty"`
	GotifyPriority        int     `json:"gotify_priority,omitempty"`
	FeishuWebhookUrl      string  `json:"feishu_webhook_url,omitempty"`
	FeishuSecret          string  `json:"feishu_secret,omitempty"`
	// ClearFeishuSecret 显式要求清空已存的飞书签名密钥。没有这个开关就没有任何
	// 途径关掉签名校验：留空表示「保留」。
	ClearFeishuSecret  bool   `json:"clear_feishu_secret,omitempty"`
	DingTalkWebhookUrl string `json:"dingtalk_webhook_url,omitempty"`
	DingTalkSecret     string `json:"dingtalk_secret,omitempty"`
	// ClearDingTalkSecret 同上，钉钉加签密钥。
	ClearDingTalkSecret              bool  `json:"clear_dingtalk_secret,omitempty"`
	UpstreamModelUpdateNotifyEnabled *bool `json:"upstream_model_update_notify_enabled,omitempty"`
	AcceptUnsetModelRatioModel       bool  `json:"accept_unset_model_ratio_model"`
	RecordIpLog                      *bool `json:"record_ip_log,omitempty"`
}

// resolveNotifySecret 决定这次提交后要存的通知密钥。
//
// settings 是从零组装的（见 UpdateUserSetting 里的 dto.UserSetting{}），所以「没提交」
// 不能被当成「清空」：只有显式勾选 clear 才清空，提交了非空值就覆盖，其余情况沿用
// 已存值。飞书与钉钉共用这套规则。
func resolveNotifySecret(current, submitted string, clear bool) string {
	if clear {
		return ""
	}
	if submitted != "" {
		return submitted
	}
	return current
}

func UpdateUserSetting(c *gin.Context) {
	var req UpdateUserSettingRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}

	// 验证预警类型
	if req.QuotaWarningType != dto.NotifyTypeEmail && req.QuotaWarningType != dto.NotifyTypeWebhook && req.QuotaWarningType != dto.NotifyTypeBark && req.QuotaWarningType != dto.NotifyTypeGotify && req.QuotaWarningType != dto.NotifyTypeFeishu && req.QuotaWarningType != dto.NotifyTypeDingTalk {
		common.ApiErrorI18n(c, i18n.MsgSettingInvalidType)
		return
	}

	// 验证预警阈值
	if req.QuotaWarningThreshold <= 0 {
		common.ApiErrorI18n(c, i18n.MsgQuotaThresholdGtZero)
		return
	}

	// 如果是webhook类型,验证webhook地址
	if req.QuotaWarningType == dto.NotifyTypeWebhook {
		if req.WebhookUrl == "" {
			common.ApiErrorI18n(c, i18n.MsgSettingWebhookEmpty)
			return
		}
		// 验证URL格式
		if _, err := url.ParseRequestURI(req.WebhookUrl); err != nil {
			common.ApiErrorI18n(c, i18n.MsgSettingWebhookInvalid)
			return
		}
	}

	// 如果是邮件类型，验证邮箱地址
	if req.QuotaWarningType == dto.NotifyTypeEmail && req.NotificationEmail != "" {
		// 验证邮箱格式
		if !strings.Contains(req.NotificationEmail, "@") {
			common.ApiErrorI18n(c, i18n.MsgSettingEmailInvalid)
			return
		}
	}

	// 如果是Bark类型，验证Bark URL
	if req.QuotaWarningType == dto.NotifyTypeBark {
		if req.BarkUrl == "" {
			common.ApiErrorI18n(c, i18n.MsgSettingBarkUrlEmpty)
			return
		}
		// 验证URL格式
		if _, err := url.ParseRequestURI(req.BarkUrl); err != nil {
			common.ApiErrorI18n(c, i18n.MsgSettingBarkUrlInvalid)
			return
		}
		// 检查是否是HTTP或HTTPS
		if !strings.HasPrefix(req.BarkUrl, "https://") && !strings.HasPrefix(req.BarkUrl, "http://") {
			common.ApiErrorI18n(c, i18n.MsgSettingUrlMustHttp)
			return
		}
	}

	// 如果是Gotify类型，验证Gotify URL和Token
	if req.QuotaWarningType == dto.NotifyTypeGotify {
		if req.GotifyUrl == "" {
			common.ApiErrorI18n(c, i18n.MsgSettingGotifyUrlEmpty)
			return
		}
		if req.GotifyToken == "" {
			common.ApiErrorI18n(c, i18n.MsgSettingGotifyTokenEmpty)
			return
		}
		// 验证URL格式
		if _, err := url.ParseRequestURI(req.GotifyUrl); err != nil {
			common.ApiErrorI18n(c, i18n.MsgSettingGotifyUrlInvalid)
			return
		}
		// 检查是否是HTTP或HTTPS
		if !strings.HasPrefix(req.GotifyUrl, "https://") && !strings.HasPrefix(req.GotifyUrl, "http://") {
			common.ApiErrorI18n(c, i18n.MsgSettingUrlMustHttp)
			return
		}
	}

	// 如果是飞书类型，验证飞书 webhook URL（官方域名白名单，secret 可空）
	if req.QuotaWarningType == dto.NotifyTypeFeishu {
		if strings.TrimSpace(req.FeishuWebhookUrl) == "" {
			common.ApiErrorI18n(c, i18n.MsgSettingFeishuUrlEmpty)
			return
		}
		if !strings.HasPrefix(req.FeishuWebhookUrl, "https://open.feishu.cn/open-apis/bot/v2/hook/") &&
			!strings.HasPrefix(req.FeishuWebhookUrl, "https://open.larksuite.com/open-apis/bot/v2/hook/") {
			common.ApiErrorI18n(c, i18n.MsgSettingFeishuUrlInvalid)
			return
		}
	}

	// 如果是钉钉类型，验证钉钉 webhook URL（官方域名白名单，secret 可空）
	if req.QuotaWarningType == dto.NotifyTypeDingTalk {
		if strings.TrimSpace(req.DingTalkWebhookUrl) == "" {
			common.ApiErrorI18n(c, i18n.MsgSettingDingTalkUrlEmpty)
			return
		}
		if !strings.HasPrefix(req.DingTalkWebhookUrl, "https://oapi.dingtalk.com/robot/send") {
			common.ApiErrorI18n(c, i18n.MsgSettingDingTalkUrlInvalid)
			return
		}
	}

	// 蒸馏告警通知渠道已改为管理员在用户编辑页维护（顶层 User 字段），此处不再接受用户提交。

	userId := c.GetInt("id")
	user, err := model.GetUserById(userId, true)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	existingSettings := user.GetSetting()
	upstreamModelUpdateNotifyEnabled := existingSettings.UpstreamModelUpdateNotifyEnabled
	if user.Role >= common.RoleAdminUser && req.UpstreamModelUpdateNotifyEnabled != nil {
		upstreamModelUpdateNotifyEnabled = *req.UpstreamModelUpdateNotifyEnabled
	}
	recordIpLog := existingSettings.RecordIpLog
	if req.RecordIpLog != nil {
		recordIpLog = *req.RecordIpLog
	}

	// 构建设置：从已保存的设置出发，只覆盖本次提交涉及的字段。
	//
	// ⛔ 不能从零构建：本接口只提交「当前选中渠道」的字段，从零构建会把其它渠道的
	// webhook / 密钥 / 邮箱一并清空（切回该渠道时配置已经丢了，密钥丢失还不会报错）；
	// 也会清掉 sidebar_modules、language、billing_preference 这些不在请求体里的字段。
	settings := existingSettings
	settings.NotifyType = req.QuotaWarningType
	settings.QuotaWarningThreshold = req.QuotaWarningThreshold
	settings.UpstreamModelUpdateNotifyEnabled = upstreamModelUpdateNotifyEnabled
	settings.AcceptUnsetRatioModel = req.AcceptUnsetModelRatioModel
	settings.RecordIpLog = recordIpLog

	// 如果是webhook类型,添加webhook相关设置
	if req.QuotaWarningType == dto.NotifyTypeWebhook {
		settings.WebhookUrl = req.WebhookUrl
		if req.WebhookSecret != "" {
			settings.WebhookSecret = req.WebhookSecret
		}
	}

	// 如果提供了通知邮箱，添加到设置中
	if req.QuotaWarningType == dto.NotifyTypeEmail && req.NotificationEmail != "" {
		settings.NotificationEmail = req.NotificationEmail
	}

	// 如果是Bark类型，添加Bark URL到设置中
	if req.QuotaWarningType == dto.NotifyTypeBark {
		settings.BarkUrl = req.BarkUrl
	}

	// 如果是Gotify类型，添加Gotify配置到设置中
	if req.QuotaWarningType == dto.NotifyTypeGotify {
		settings.GotifyUrl = req.GotifyUrl
		// 密钥不回显到前端（见 sanitizeUserSettingJSON），留空表示「保留已存值」。
		if req.GotifyToken != "" {
			settings.GotifyToken = req.GotifyToken
		}
		// Gotify优先级范围0-10，超出范围则使用默认值5
		if req.GotifyPriority < 0 || req.GotifyPriority > 10 {
			settings.GotifyPriority = 5
		} else {
			settings.GotifyPriority = req.GotifyPriority
		}
	}

	// 如果是飞书类型，添加飞书配置到设置中
	if req.QuotaWarningType == dto.NotifyTypeFeishu {
		settings.FeishuWebhookUrl = strings.TrimSpace(req.FeishuWebhookUrl)
		settings.FeishuSecret = resolveNotifySecret(existingSettings.FeishuSecret, req.FeishuSecret, req.ClearFeishuSecret)
	}

	// 如果是钉钉类型，添加钉钉配置到设置中
	if req.QuotaWarningType == dto.NotifyTypeDingTalk {
		settings.DingTalkWebhookUrl = strings.TrimSpace(req.DingTalkWebhookUrl)
		settings.DingTalkSecret = resolveNotifySecret(existingSettings.DingTalkSecret, req.DingTalkSecret, req.ClearDingTalkSecret)
	}

	// 更新用户设置
	if err := model.UpdateUserSetting(user.Id, settings); err != nil {
		common.ApiErrorI18n(c, i18n.MsgUpdateFailed)
		return
	}

	common.ApiSuccessI18n(c, i18n.MsgSettingSaved, nil)
}

type SetBusinessChannelRequest struct {
	Id      int    `json:"id"`
	Channel string `json:"channel"`
}

// SetUserBusinessChannel 标记/变更/移除某个用户的商务渠道（仅管理员）
// channel 非空 = 标记或变更；channel 空串 = 移除商务账号标记
func SetUserBusinessChannel(c *gin.Context) {
	var req SetBusinessChannelRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if req.Id <= 0 {
		common.ApiErrorMsg(c, "user id 不合法")
		return
	}
	if len(req.Channel) > 255 {
		common.ApiErrorMsg(c, "归属渠道最长 255 字符")
		return
	}
	if err := model.SetUserBusinessChannel(req.Id, req.Channel); err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, nil)
}

type BatchMarkVipRequest struct {
	Ids   []int `json:"ids"`
	IsVip bool  `json:"is_vip"`
}

// BatchMarkVipCustomer 批量标记/移除重点客户标记，仅管理员可调用
func BatchMarkVipCustomer(c *gin.Context) {
	var req BatchMarkVipRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if len(req.Ids) == 0 {
		common.ApiErrorMsg(c, "请至少选择一个用户")
		return
	}
	affected, err := model.BatchMarkVipCustomer(req.Ids, req.IsVip)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{"affected": affected})
}

type BatchSetAllowOnlineTopupRequest struct {
	Ids              []int `json:"ids"`
	AllowOnlineTopup bool  `json:"allow_online_topup"`
}

// BatchSetAllowOnlineTopup 批量开启/关闭在线充值权限，仅管理员可调用
func BatchSetAllowOnlineTopup(c *gin.Context) {
	var req BatchSetAllowOnlineTopupRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if len(req.Ids) == 0 {
		common.ApiErrorMsg(c, "请至少选择一个用户")
		return
	}
	affected, err := model.BatchSetAllowOnlineTopup(req.Ids, req.AllowOnlineTopup)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{"affected": affected})
}

// MarkUserAsAgent 将某个用户标记为代理商，并生成一个绑定其分组、无限额度、永不过期的代理 apikey。
// 返回一次性明文 key 供前端展示复制。
func MarkUserAsAgent(c *gin.Context) {
	var req struct {
		Id int `json:"id"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if req.Id <= 0 {
		common.ApiErrorMsg(c, "user id 不合法")
		return
	}
	// 越权拦截：不允许对同级/更高级别的用户创建代理 apikey，
	// 否则可绕过角色边界拿到目标账户的无限额度调用权。
	target, err := model.GetUserById(req.Id, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if !canManageTargetRole(c.GetInt("role"), target.Role) {
		common.ApiErrorI18n(c, i18n.MsgUserNoPermissionSameLevel)
		return
	}
	key, err := model.MarkUserAsAgent(req.Id)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{"key": "sk-" + key})
}

// GetAgentApikey 返回指定用户的代理 apikey 明文，用于管理员在初始弹窗关闭后再次拷贝。
// 权限校验与 MarkUserAsAgent 一致：不允许对同级/更高级别用户查看。
func GetAgentApikey(c *gin.Context) {
	idStr := c.Param("id")
	id, err := strconv.Atoi(idStr)
	if err != nil || id <= 0 {
		common.ApiErrorMsg(c, "user id 不合法")
		return
	}
	target, err := model.GetUserById(id, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if !canManageTargetRole(c.GetInt("role"), target.Role) {
		common.ApiErrorI18n(c, i18n.MsgUserNoPermissionSameLevel)
		return
	}
	key, err := model.GetAgentApikey(id)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{"key": "sk-" + key})
}

// UnmarkUserAsAgent 取消某个用户的代理身份，同时删除对应的代理 apikey。
func UnmarkUserAsAgent(c *gin.Context) {
	var req struct {
		Id int `json:"id"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if req.Id <= 0 {
		common.ApiErrorMsg(c, "user id 不合法")
		return
	}
	target, err := model.GetUserById(req.Id, false)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if !canManageTargetRole(c.GetInt("role"), target.Role) {
		common.ApiErrorI18n(c, i18n.MsgUserNoPermissionSameLevel)
		return
	}
	if err := model.UnmarkUserAsAgent(req.Id); err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, nil)
}
