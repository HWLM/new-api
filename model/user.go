package model

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"

	"github.com/bytedance/gopkg/util/gopool"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const UserNameMaxLength = 20

var userSortColumns = map[string]string{
	"id":            "id",
	"username":      "username",
	"quota":         "quota",
	"group":         "group",
	"created_at":    "created_at",
	"last_login_at": "last_login_at",
}

type UserSortOptions struct {
	SortBy    string
	SortOrder string
}

func NewUserSortOptions(sortBy string, sortOrder string) UserSortOptions {
	normalizedSortBy := strings.ToLower(strings.TrimSpace(sortBy))
	normalizedSortOrder := strings.ToLower(strings.TrimSpace(sortOrder))
	if _, ok := userSortColumns[normalizedSortBy]; !ok {
		normalizedSortBy = "id"
		normalizedSortOrder = "desc"
	} else if normalizedSortOrder != "asc" {
		normalizedSortOrder = "desc"
	}

	return UserSortOptions{
		SortBy:    normalizedSortBy,
		SortOrder: normalizedSortOrder,
	}
}

func (options UserSortOptions) Apply(query *gorm.DB) *gorm.DB {
	columnName, ok := userSortColumns[options.SortBy]
	if !ok {
		columnName = "id"
	}
	q := query.Order(clause.OrderByColumn{
		Column: clause.Column{Name: columnName},
		Desc:   options.SortOrder != "asc",
	})
	if columnName != "id" {
		q = q.Order(clause.OrderByColumn{
			Column: clause.Column{Name: "id"},
			Desc:   true,
		})
	}
	return q
}

func resolveUserSortOptions(sortOptions []UserSortOptions) UserSortOptions {
	if len(sortOptions) == 0 {
		return NewUserSortOptions("", "")
	}
	return sortOptions[0]
}

// User if you add sensitive fields, don't forget to clean them in setupLogin function.
// Otherwise, the sensitive information will be saved on local storage in plain text!
type User struct {
	Id               int     `json:"id"`
	Username         string  `json:"username" gorm:"unique;index" validate:"max=20"`
	Password         string  `json:"password" gorm:"not null;" validate:"min=8,max=20"`
	OriginalPassword string  `json:"original_password" gorm:"-:all"` // this field is only for Password change verification, don't save it to database!
	DisplayName      string  `json:"display_name" gorm:"index" validate:"max=20"`
	Role             int     `json:"role" gorm:"type:int;default:1"`   // admin, common
	Status           int     `json:"status" gorm:"type:int;default:1"` // enabled, disabled
	Email            string  `json:"email" gorm:"index" validate:"max=50"`
	GitHubId         string  `json:"github_id" gorm:"column:github_id;index"`
	DiscordId        string  `json:"discord_id" gorm:"column:discord_id;index"`
	OidcId           string  `json:"oidc_id" gorm:"column:oidc_id;index"`
	WeChatId         string  `json:"wechat_id" gorm:"column:wechat_id;index"`
	TelegramId       string  `json:"telegram_id" gorm:"column:telegram_id;index"`
	VerificationCode string  `json:"verification_code" gorm:"-:all"`                         // this field is only for Email verification, don't save it to database!
	AccessToken      *string `json:"-" gorm:"type:char(32);column:access_token;uniqueIndex"` // this token is for system management
	Quota            int     `json:"quota" gorm:"type:int;default:0"`
	UsedQuota        int     `json:"used_quota" gorm:"type:int;default:0;column:used_quota"` // used quota
	TotalQuota       *int64  `json:"total_quota,omitempty" gorm:"type:bigint;column:total_quota"`
	RequestCount     int     `json:"request_count" gorm:"type:int;default:0;"` // request number
	Group            string  `json:"group" gorm:"type:varchar(64);default:'default'"`
	MaxConcurrency   int     `json:"max_concurrency" gorm:"type:int;default:0;column:max_concurrency"` // -1 = 不限；0 = 使用系统默认值；>0 = 自定义上限
	// GroupRateLimits 分组并发配置（规格 §21）：`{"vip":{"limit":20,"fallback":true}}`。
	// limit: -1 不限 / 0 不单独限制 / >0 自定义；fallback=false 时到顶直接 429。
	GroupRateLimits string `json:"group_rate_limits" gorm:"type:text"`
	// RefusalDemoteOverride 拒答降级功能的用户级三态开关：
	//   -1  该用户永远不降级
	//    0  跟随全局 refusal_demote_setting.enabled
	//    1  该用户强制启用（即便全局关闭）
	RefusalDemoteOverride int `json:"refusal_demote_override" gorm:"type:int;default:0;column:refusal_demote_override"`
	// DistillDetectOverride 蒸馏检测的用户级三态开关，语义与上面同款：
	//   -1  该用户永不做蒸馏检测（豁免）
	//    0  跟随全局 distill_detect_setting.enabled
	//    1  该用户强制启用（即便全局关闭）
	DistillDetectOverride int `json:"distill_detect_override" gorm:"type:int;default:0;column:distill_detect_override"`
	// DistillNotifyOverride 蒸馏告警「是否通知用户」的用户级三态开关，语义与上面同款：
	//   -1  该用户永不被通知（用于疑似终端蒸馏者，避免打草惊蛇）
	//    0  跟随全局 distill_detect_setting.notify_user_enabled
	//    1  该用户强制通知（用于疑似二级代理，即便全局关闭也通知）
	DistillNotifyOverride int                        `json:"distill_notify_override" gorm:"type:int;default:0;column:distill_notify_override"`
	AffCode               string                     `json:"aff_code" gorm:"type:varchar(32);column:aff_code;uniqueIndex"`
	AffCount              int                        `json:"aff_count" gorm:"type:int;default:0;column:aff_count"`
	AffQuota              int                        `json:"aff_quota" gorm:"type:int;default:0;column:aff_quota"`           // 邀请剩余额度
	AffHistoryQuota       int                        `json:"aff_history_quota" gorm:"type:int;default:0;column:aff_history"` // 邀请历史额度
	InviterId             int                        `json:"inviter_id" gorm:"type:int;column:inviter_id;index"`
	InviterUsername       string                     `json:"inviter_username,omitempty" gorm:"-"` // 非持久化字段：通过 inviter_id 关联查询填充
	DeletedAt             gorm.DeletedAt             `gorm:"index"`
	LinuxDOId             string                     `json:"linux_do_id" gorm:"column:linux_do_id;index"`
	Setting               string                     `json:"setting" gorm:"type:text;column:setting"`
	Remark                string                     `json:"remark,omitempty" gorm:"type:varchar(255)" validate:"max=255"`
	SettlementCurrency    string                     `json:"settlement_currency" gorm:"type:varchar(16);default:'';column:settlement_currency" validate:"omitempty,oneof=CNY USD"`
	StripeCustomer        string                     `json:"stripe_customer" gorm:"type:varchar(64);column:stripe_customer;index"`
	IsVipCustomer         bool                       `json:"is_vip_customer" gorm:"type:bool;default:false;column:is_vip_customer;index"`
	BusinessChannel       string                     `json:"business_channel" gorm:"type:varchar(255);default:'';column:business_channel" validate:"max=255"`
	AllowOnlineTopup      bool                       `json:"allow_online_topup" gorm:"type:bool;default:false;column:allow_online_topup;index"`
	IsAgent               bool                       `json:"is_agent" gorm:"type:bool;default:false;column:is_agent;index"`
	AgentTokenId          int                        `json:"agent_token_id" gorm:"type:int;column:agent_token_id"`
	CreatedAt             int64                      `json:"created_at" gorm:"autoCreateTime;column:created_at"`
	LastLoginAt           int64                      `json:"last_login_at" gorm:"default:0;column:last_login_at"`
	AuthVersion           int64                      `json:"-" gorm:"type:bigint;not null;default:1;column:auth_version"`
	PricingGroupVersion   int64                      `json:"-" gorm:"not null;default:0"` // Positive after a grant save or template initialization, even if grants are empty.
	AdminPermissions      map[string]map[string]bool `json:"admin_permissions,omitempty" gorm:"-:all"`
}

func (user *User) ToBaseUser() *UserBase {
	cache := &UserBase{
		Id:                    user.Id,
		Role:                  user.Role,
		Group:                 user.Group,
		Quota:                 user.Quota,
		Status:                user.Status,
		Username:              user.Username,
		Setting:               user.Setting,
		Email:                 user.Email,
		MaxConcurrency:        user.MaxConcurrency,
		GroupRateLimits:       user.GroupRateLimits,
		RefusalDemoteOverride: user.RefusalDemoteOverride,
		DistillDetectOverride: user.DistillDetectOverride,
		DistillNotifyOverride: user.DistillNotifyOverride,
		AuthVersion:           user.AuthVersion,
		CacheSchema:           userCacheSchemaVersion,
	}
	return cache
}

func (user *User) GetAccessToken() string {
	if user.AccessToken == nil {
		return ""
	}
	return *user.AccessToken
}

func (user *User) SetAccessToken(token string) {
	user.AccessToken = &token
}

func (user *User) GetSetting() dto.UserSetting {
	setting := dto.UserSetting{RecordIpLog: true}
	if user.Setting != "" {
		err := common.Unmarshal([]byte(user.Setting), &setting)
		if err != nil {
			common.SysLog("failed to unmarshal setting: " + err.Error())
		}
	}
	return setting
}

func (user *User) SetSetting(setting dto.UserSetting) {
	settingBytes, err := common.Marshal(setting)
	if err != nil {
		common.SysLog("failed to marshal setting: " + err.Error())
		return
	}
	user.Setting = string(settingBytes)
}

func UpdateUserSetting(userId int, setting dto.UserSetting) error {
	if userId == 0 {
		return errors.New("id 为空！")
	}
	settingBytes, err := common.Marshal(setting)
	if err != nil {
		return err
	}
	settingValue := string(settingBytes)
	if err = DB.Model(&User{}).Where("id = ?", userId).Update("setting", settingValue).Error; err != nil {
		return err
	}
	return updateUserSettingCache(userId, settingValue)
}

// 根据用户角色生成默认的边栏配置
func generateDefaultSidebarConfigForRole(userRole int) string {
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
		// distill_hits 蒸馏命中记录（规格 §17.2）：个人中心分组下，
		// 普通用户默认可见（管理员可以在「侧边栏模块」里关掉）。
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

// CheckUserExistOrDeleted check if user exist or deleted, if not exist, return false, nil, if deleted or exist, return true, nil
func CheckUserExistOrDeleted(username string, email string) (bool, error) {
	var user User

	// err := DB.Unscoped().First(&user, "username = ? or email = ?", username, email).Error
	// check email if empty
	var err error
	email = NormalizeEmail(email)
	if email == "" {
		err = DB.Unscoped().First(&user, "username = ?", username).Error
	} else {
		err = DB.Unscoped().First(&user, "username = ? or LOWER(email) = ?", username, email).Error
	}
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// not exist, return false, nil
			return false, nil
		}
		// other error, return false, err
		return false, err
	}
	// exist, return true, nil
	return true, nil
}

func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func emailQuery(tx *gorm.DB, email string) *gorm.DB {
	if tx == nil {
		tx = DB
	}
	return tx.Unscoped().Model(&User{}).Where("LOWER(email) = ?", NormalizeEmail(email))
}

func CountUsersByEmail(email string) (int64, error) {
	email = NormalizeEmail(email)
	if email == "" {
		return 0, nil
	}
	var count int64
	err := emailQuery(DB, email).Count(&count).Error
	return count, err
}

func IsEmailAvailable(email string, excludeUserID int) (bool, error) {
	email = NormalizeEmail(email)
	if email == "" {
		return true, nil
	}
	query := emailQuery(DB, email)
	if excludeUserID > 0 {
		query = query.Where("id <> ?", excludeUserID)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return false, err
	}
	return count == 0, nil
}

func EnsureEmailAvailable(email string, excludeUserID int) error {
	available, err := IsEmailAvailable(email, excludeUserID)
	if err != nil {
		return err
	}
	if !available {
		return ErrEmailAlreadyTaken
	}
	return nil
}

// withNormalizedEmailLock serializes concurrent writers that target the same
// normalized email inside tx, so a "check then write" sequence cannot be raced
// by two transactions. It must be called inside an active transaction; the lock
// is scoped to that transaction and released on commit/rollback.
//
//   - PostgreSQL: transaction-level advisory lock keyed by the normalized email.
//   - MySQL (default REPEATABLE READ): a locking read that takes a next-key/gap
//     lock on the email index, blocking concurrent inserts of the same value.
//   - SQLite: no explicit lock; the single-writer model already serializes the
//     write, so a racing second write fails instead of duplicating.
//
// An empty email is allowed to repeat and needs no serialization.
func withNormalizedEmailLock(tx *gorm.DB, email string, fn func(tx *gorm.DB) error) error {
	email = NormalizeEmail(email)
	if email == "" {
		return fn(tx)
	}
	switch {
	case common.UsingMainDatabase(common.DatabaseTypePostgreSQL):
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", email).Error; err != nil {
			return err
		}
	case common.UsingMainDatabase(common.DatabaseTypeMySQL):
		var ids []int
		if err := tx.Raw("SELECT id FROM users WHERE email = ? FOR UPDATE", email).Scan(&ids).Error; err != nil {
			return err
		}
	}
	return fn(tx)
}

func GetMaxUserId() int {
	var user User
	DB.Unscoped().Last(&user)
	return user.Id
}

func GetAllUsers(pageInfo *common.PageInfo, sortOptions ...UserSortOptions) (users []*User, total int64, err error) {
	// Start transaction
	tx := DB.Begin()
	if tx.Error != nil {
		return nil, 0, tx.Error
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
		}
	}()

	// Get total count within transaction
	err = tx.Unscoped().Model(&User{}).Count(&total).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	// Get paginated users within same transaction
	order := resolveUserSortOptions(sortOptions)
	err = order.Apply(tx.Unscoped()).Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Omit("password", "access_token").Find(&users).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	// Commit transaction
	if err = tx.Commit().Error; err != nil {
		return nil, 0, err
	}

	return users, total, nil
}

func SearchUsers(keyword string, group string, role *int, status *int, isVip *bool, allowOnlineTopup *bool, isAgent *bool, createdAtStart, createdAtEnd *int64, startIdx int, num int, sortOptions ...UserSortOptions) ([]*User, int64, error) {
	var users []*User
	var total int64
	var err error

	// 开始事务
	tx := DB.Begin()
	if tx.Error != nil {
		return nil, 0, tx.Error
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
		}
	}()

	// 构建基础查询
	query := tx.Unscoped().Model(&User{})

	// 构建搜索条件
	likeCondition := "username LIKE ? OR email LIKE ? OR display_name LIKE ?"
	likeArgs := []interface{}{"%" + keyword + "%", "%" + keyword + "%", "%" + keyword + "%"}

	// 尝试将关键字转换为整数ID
	keywordInt, err := strconv.Atoi(keyword)
	if err == nil {
		// 如果是数字，同时搜索ID和其他字段
		likeCondition = "id = ? OR " + likeCondition
		likeArgs = append([]interface{}{keywordInt}, likeArgs...)
	}

	query = query.Where("("+likeCondition+")", likeArgs...)
	if group != "" {
		query = query.Where(commonGroupCol+" = ?", group)
	}
	if role != nil {
		query = query.Where("role = ?", *role)
	}
	if status != nil {
		if *status == -1 {
			query = query.Where("deleted_at IS NOT NULL")
		} else {
			query = query.Where("deleted_at IS NULL").Where("status = ?", *status)
		}
	}
	if isVip != nil {
		if *isVip {
			query = query.Where("is_vip_customer = ?", commonTrueVal)
		} else {
			query = query.Where("is_vip_customer = ?", commonFalseVal)
		}
	}
	if allowOnlineTopup != nil {
		if *allowOnlineTopup {
			query = query.Where("allow_online_topup = ?", commonTrueVal)
		} else {
			query = query.Where("allow_online_topup = ?", commonFalseVal)
		}
	}
	if isAgent != nil {
		if *isAgent {
			query = query.Where("is_agent = ?", commonTrueVal)
		} else {
			query = query.Where("is_agent = ?", commonFalseVal)
		}
	}
	if createdAtStart != nil {
		query = query.Where("created_at >= ?", *createdAtStart)
	}
	if createdAtEnd != nil {
		query = query.Where("created_at <= ?", *createdAtEnd)
	}

	// 获取总数
	err = query.Count(&total).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	// 获取分页数据
	order := resolveUserSortOptions(sortOptions)
	err = order.Apply(query.Omit("password", "access_token")).Limit(num).Offset(startIdx).Find(&users).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	// 提交事务
	if err = tx.Commit().Error; err != nil {
		return nil, 0, err
	}

	return users, total, nil
}

// Settlement currency values for User.SettlementCurrency. Empty is treated as CNY.
const (
	SettlementCurrencyCNY = "CNY"
	SettlementCurrencyUSD = "USD"
)

// GetUserSettlementCurrency returns the user's settlement currency ("CNY"/"USD").
// It reads only the single column and returns "" on error or missing user, so
// callers fall back to the default (per-RMB) behaviour without conversion.
func GetUserSettlementCurrency(id int) string {
	if id == 0 {
		return ""
	}
	var user User
	if err := DB.Select("settlement_currency").First(&user, "id = ?", id).Error; err != nil {
		return ""
	}
	return user.SettlementCurrency
}

func GetUserById(id int, selectAll bool) (*User, error) {
	if id == 0 {
		return nil, errors.New("id 为空！")
	}
	user := User{Id: id}
	var err error = nil
	if selectAll {
		err = DB.First(&user, "id = ?", id).Error
	} else {
		err = DB.Omit("password", "access_token").First(&user, "id = ?", id).Error
	}
	return &user, err
}

// UserBrief 展示用的最小用户信息（迁移清单等场景）。
type UserBrief struct {
	Id          int    `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Group       string `json:"group"`
}

// GetUserBriefsByIds 按 id 批量取用户名 / 显示名 / 用户分组，不返回敏感字段。
func GetUserBriefsByIds(ids []int) ([]UserBrief, error) {
	if len(ids) == 0 {
		return []UserBrief{}, nil
	}
	rows := make([]UserBrief, 0, len(ids))
	err := DB.Model(&User{}).
		Select([]string{"id", "username", "display_name", "group"}).
		Where("id IN ?", ids).
		Scan(&rows).Error
	return rows, err
}

func GetUserIdByAffCode(affCode string) (int, error) {
	if affCode == "" {
		return 0, errors.New("affCode 为空！")
	}
	var user User
	err := DB.Select("id").First(&user, "aff_code = ?", affCode).Error
	return user.Id, err
}

func DeleteUserById(id int) (err error) {
	if id == 0 {
		return errors.New("id 为空！")
	}
	user := User{Id: id}
	return user.Delete()
}

func HardDeleteUserById(id int) error {
	if id == 0 {
		return errors.New("id 为空！")
	}
	user := User{Id: id}
	return user.HardDelete()
}

// BatchMarkVipCustomer 批量更新用户的重点客户标记
func BatchMarkVipCustomer(ids []int, isVip bool) (int64, error) {
	if len(ids) == 0 {
		return 0, errors.New("ids 为空")
	}
	res := DB.Model(&User{}).Where("id IN ?", ids).Update("is_vip_customer", isVip)
	return res.RowsAffected, res.Error
}

// BatchSetAllowOnlineTopup 批量更新用户的在线充值权限
func BatchSetAllowOnlineTopup(ids []int, allow bool) (int64, error) {
	if len(ids) == 0 {
		return 0, errors.New("ids 为空")
	}
	res := DB.Model(&User{}).Where("id IN ?", ids).Update("allow_online_topup", allow)
	return res.RowsAffected, res.Error
}

// FillInviterUsernames 批量给一组 user 填充 InviterUsername 字段。
// 单次查询：先把所有 inviter_id (去重) 一次性查出来，避免 N+1。
func FillInviterUsernames(users []*User) {
	if len(users) == 0 {
		return
	}
	idSet := make(map[int]struct{})
	for _, u := range users {
		if u.InviterId > 0 {
			idSet[u.InviterId] = struct{}{}
		}
	}
	if len(idSet) == 0 {
		return
	}
	ids := make([]int, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}
	type row struct {
		Id       int
		Username string
	}
	var rows []row
	if err := DB.Model(&User{}).
		Select("id, username").
		Where("id IN ?", ids).
		Find(&rows).Error; err != nil {
		return // 静默失败：InviterUsername 留空即可
	}
	usernameById := make(map[int]string, len(rows))
	for _, r := range rows {
		usernameById[r.Id] = r.Username
	}
	for _, u := range users {
		if u.InviterId > 0 {
			u.InviterUsername = usernameById[u.InviterId]
		}
	}
}

// SetUserInviterId 直接更新某个用户的 inviter_id 字段
func SetUserInviterId(id int, inviterId int) error {
	if id == 0 {
		return errors.New("id 为空")
	}
	return DB.Model(&User{}).Where("id = ?", id).Update("inviter_id", inviterId).Error
}

// GetUserIdByUsername 按 username 反查 user.id。找不到返回 0 + nil。
func GetUserIdByUsername(username string) (int, error) {
	if username == "" {
		return 0, nil
	}
	var user User
	err := DB.Select("id").Where("username = ?", username).First(&user).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil
		}
		return 0, err
	}
	return user.Id, nil
}

// SetUserBusinessChannel 设置用户的商务渠道（空串表示移除商务账号标记）
func SetUserBusinessChannel(id int, channel string) error {
	if id == 0 {
		return errors.New("id 为空")
	}
	return DB.Model(&User{}).Where("id = ?", id).Update("business_channel", channel).Error
}

// MarkUserAsAgent 将用户标记为代理商，同时生成一个绑定其分组的代理 Token。
// 事务内：① 加锁读取 User 校验非已代理；② 生成 sk-key 建 Token（无限额度+永不过期+跟随用户分组，IsAgentToken=true）；
// ③ 回写 user.is_agent 与 agent_token_id。返回明文 key 供前端一次性展示。
func MarkUserAsAgent(userId int) (string, error) {
	if userId == 0 {
		return "", errors.New("id 为空")
	}
	key, err := common.GenerateKey()
	if err != nil {
		return "", fmt.Errorf("failed to generate agent key: %w", err)
	}

	tx := DB.Begin()
	if tx.Error != nil {
		return "", tx.Error
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
		}
	}()

	var user User
	if err := lockForUpdate(tx).First(&user, userId).Error; err != nil {
		tx.Rollback()
		return "", err
	}
	if user.IsAgent {
		tx.Rollback()
		return "", errors.New("该用户已是代理商")
	}

	now := common.GetTimestamp()
	token := Token{
		UserId:         user.Id,
		Name:           fmt.Sprintf("agent-%d", user.Id),
		Key:            key,
		Status:         common.TokenStatusEnabled,
		CreatedTime:    now,
		AccessedTime:   now,
		ExpiredTime:    -1,
		RemainQuota:    0,
		UnlimitedQuota: true,
		IsAgentToken:   true,
	}
	// v4 下 FixedPricingGroups=true 表示「令牌显式选了定价分组」，会拿令牌里的分组名
	// 去撞用户的授权集。user.Group 是**用户分组名**，不是定价分组名：写进去会命中不到
	// 授权，代理 apikey 直接 403。所以 v4 下留空分组，走「默认分组 + 全部授权」；
	// 回滚态保持 HEAD 的用户分组占位语义。
	if pricing_group_setting.IsPricingGroupV2ReadEnabled() {
		token.FixedPricingGroups = true
	} else {
		token.Group = user.Group
	}
	if err := tx.Create(&token).Error; err != nil {
		tx.Rollback()
		return "", err
	}

	if err := tx.Model(&User{}).Where("id = ?", user.Id).
		Updates(map[string]interface{}{
			"is_agent":       true,
			"agent_token_id": token.Id,
		}).Error; err != nil {
		tx.Rollback()
		return "", err
	}

	if err := tx.Commit().Error; err != nil {
		return "", err
	}
	return key, nil
}

// GetAgentApikey 返回用户代理 Token 的明文 key，供管理员在标记之后再次拷贝。
// 依赖 Token.Key 以明文存储；仅当用户仍处于 IsAgent 状态且对应 Token 存在时才返回。
func GetAgentApikey(userId int) (string, error) {
	if userId == 0 {
		return "", errors.New("id 为空")
	}
	var user User
	if err := DB.Select("id", "is_agent", "agent_token_id").First(&user, userId).Error; err != nil {
		return "", err
	}
	if !user.IsAgent || user.AgentTokenId <= 0 {
		return "", errors.New("该用户不是代理商")
	}
	var token Token
	if err := DB.Select("id", "key", "user_id").
		Where("id = ? AND user_id = ?", user.AgentTokenId, user.Id).
		First(&token).Error; err != nil {
		return "", err
	}
	if token.Key == "" {
		return "", errors.New("代理 apikey 不存在")
	}
	return token.Key, nil
}

// UnmarkUserAsAgent 取消用户代理身份：删除其代理 Token 并清除标记。
func UnmarkUserAsAgent(userId int) error {
	if userId == 0 {
		return errors.New("id 为空")
	}

	tx := DB.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
		}
	}()

	var user User
	if err := lockForUpdate(tx).First(&user, userId).Error; err != nil {
		tx.Rollback()
		return err
	}
	if !user.IsAgent {
		tx.Rollback()
		return errors.New("该用户不是代理商")
	}

	var tokenKey string
	if user.AgentTokenId > 0 {
		var token Token
		if err := tx.Where("id = ? AND user_id = ?", user.AgentTokenId, user.Id).First(&token).Error; err == nil {
			tokenKey = token.Key
			if err := tx.Delete(&token).Error; err != nil {
				tx.Rollback()
				return err
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			tx.Rollback()
			return err
		}
	}

	if err := tx.Model(&User{}).Where("id = ?", user.Id).
		Updates(map[string]interface{}{
			"is_agent":       false,
			"agent_token_id": 0,
		}).Error; err != nil {
		tx.Rollback()
		return err
	}

	if err := tx.Commit().Error; err != nil {
		return err
	}

	if tokenKey != "" && common.RedisEnabled {
		gopool.Go(func() {
			if err := cacheDeleteToken(tokenKey); err != nil {
				common.SysLog("failed to delete agent token cache: " + err.Error())
			}
		})
	}
	return nil
}

// SyncAgentTokenGroupTx 在旧读取路径下，于同一事务内把代理 Token 的 Group 同步到新值。
// v4 下 token.group 表示定价分组而不是用户分组，用户组变更不能再覆盖它；
// 此时直接跳过，由 user_pricing_groups 独立决定 token 的定价权限。
// 使用 lockForUpdate 保证与调用方的用户 group 变更原子性，避免并发写入下的 user/token group 撕裂。
// 返回被更新的 token key（用于事务提交后失效缓存），若无变更返回空串。
// 缓存失效由调用方在事务 commit 后完成，避免事务回滚后写入脏缓存。
func SyncAgentTokenGroupTx(tx *gorm.DB, userId int, newGroup string) (string, error) {
	if tx == nil || userId == 0 {
		return "", nil
	}
	if pricing_group_setting.IsPricingGroupV2ReadEnabled() {
		return "", nil
	}
	var user User
	if err := tx.Select("id", "is_agent", "agent_token_id").First(&user, userId).Error; err != nil {
		return "", err
	}
	if !user.IsAgent || user.AgentTokenId <= 0 {
		return "", nil
	}
	var token Token
	if err := lockForUpdate(tx).Where("id = ? AND user_id = ?", user.AgentTokenId, user.Id).First(&token).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil
		}
		return "", err
	}
	if token.Group == newGroup {
		return "", nil
	}
	if err := tx.Model(&Token{}).Where("id = ?", token.Id).Update("group", newGroup).Error; err != nil {
		return "", err
	}
	return token.Key, nil
}

// InvalidateTokenCacheByKey 供 controller 在事务提交后主动失效指定 token 的 Redis 缓存。
// 采用 delete 而非 set，避免与 relay 侧的 cacheIncr/DecrTokenQuota 之间产生"覆盖计数"的竞态。
func InvalidateTokenCacheByKey(key string) {
	if key == "" || !common.RedisEnabled {
		return
	}
	gopool.Go(func() {
		if err := cacheDeleteToken(key); err != nil {
			common.SysLog("failed to invalidate token cache: " + err.Error())
		}
	})
}

// GetUserLogScopeIDs returns the users whose logs are visible through the
// current user's self-log endpoints. Business accounts can also see users
// they directly invited; all other accounts remain limited to themselves.
func GetUserLogScopeIDs(userId int) ([]int, error) {
	if userId == 0 {
		return nil, errors.New("id 为空")
	}

	var current struct {
		BusinessChannel string
	}
	if err := DB.Model(&User{}).
		Select("business_channel").
		Where("id = ?", userId).
		Take(&current).Error; err != nil {
		return nil, err
	}

	userIds := []int{userId}
	if strings.TrimSpace(current.BusinessChannel) == "" {
		return userIds, nil
	}

	var invitedIds []int
	if err := DB.Model(&User{}).
		Where("inviter_id = ?", userId).
		Order("id ASC").
		Pluck("id", &invitedIds).Error; err != nil {
		return nil, err
	}
	return append(userIds, invitedIds...), nil
}

func inviteUser(inviterId int) (err error) {
	user, err := GetUserById(inviterId, true)
	if err != nil {
		return err
	}
	user.AffCount++
	user.AffQuota += common.QuotaForInviter
	user.AffHistoryQuota += common.QuotaForInviter
	return DB.Save(user).Error
}

func (user *User) TransferAffQuotaToQuota(quota int) error {
	// 检查quota是否小于最小额度
	if float64(quota) < common.QuotaPerUnit {
		return fmt.Errorf("转移额度最小为%s！", logger.LogQuota(int(common.QuotaPerUnit)))
	}

	// 开始数据库事务
	tx := DB.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	defer tx.Rollback() // 确保在函数退出时事务能回滚

	// 加锁查询用户以确保数据一致性
	err := lockForUpdate(tx).First(&user, user.Id).Error
	if err != nil {
		return err
	}

	// 再次检查用户的AffQuota是否足够
	if user.AffQuota < quota {
		return errors.New("邀请额度不足！")
	}

	// 更新用户额度
	user.AffQuota -= quota
	user.Quota += quota
	if user.TotalQuota != nil {
		*user.TotalQuota += int64(quota)
	}

	// 保存用户状态
	if err := tx.Save(user).Error; err != nil {
		return err
	}

	// 提交事务
	return tx.Commit().Error
}

func (user *User) prepareForInsert(tx *gorm.DB) error {
	user.Email = NormalizeEmail(user.Email)
	if err := ensureEmailAvailableWithTx(tx, user.Email, 0); err != nil {
		return err
	}
	if user.Password == "" {
		return nil
	}
	var err error
	user.Password, err = common.Password2Hash(user.Password)
	return err
}

// BindEmailToUser atomically checks email availability and assigns it to the
// user, serializing concurrent binds of the same email so two accounts cannot
// end up sharing one address. The email is normalized before check and store.
func BindEmailToUser(user *User, email string) error {
	email = NormalizeEmail(email)
	if err := DB.Transaction(func(tx *gorm.DB) error {
		return withNormalizedEmailLock(tx, email, func(tx *gorm.DB) error {
			if err := ensureEmailAvailableWithTx(tx, email, user.Id); err != nil {
				return err
			}
			user.Email = email
			return user.UpdateWithTx(tx, false)
		})
	}); err != nil {
		return err
	}
	return updateUserCache(*user)
}

func ensureEmailAvailableWithTx(tx *gorm.DB, email string, excludeUserID int) error {
	email = NormalizeEmail(email)
	if email == "" {
		return nil
	}
	query := emailQuery(tx, email)
	if excludeUserID > 0 {
		query = query.Where("id <> ?", excludeUserID)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return ErrEmailAlreadyTaken
	}
	return nil
}

func (user *User) Insert(inviterId int) error {
	if err := DB.Transaction(func(tx *gorm.DB) error {
		return withNormalizedEmailLock(tx, user.Email, func(tx *gorm.DB) error {
			if err := user.prepareForInsert(tx); err != nil {
				return err
			}
			user.Quota = common.QuotaForNewUser
			totalQuota := int64(user.Quota)
			user.TotalQuota = &totalQuota
			user.AffCode = common.GetRandomString(4)

			// 初始化用户设置，包括默认的边栏配置
			if user.Setting == "" {
				defaultSetting := dto.UserSetting{RecordIpLog: true}
				// 这里暂时不设置SidebarModules，因为需要在用户创建后根据角色设置
				user.SetSetting(defaultSetting)
			}

			if err := tx.Create(user).Error; err != nil {
				return err
			}
			return InitializeUserPricingGroupsFromTemplate(tx, user)
		})
	}); err != nil {
		return err
	}

	InvalidatePricingGroupCaches()
	user.finishInsert(inviterId)
	return nil
}

func (user *User) finishInsert(inviterId int) {
	// 用户创建成功后，根据角色初始化边栏配置
	// 需要重新获取用户以确保有正确的ID和Role
	var createdUser User
	if err := DB.Where("username = ?", user.Username).First(&createdUser).Error; err == nil {
		// 生成基于角色的默认边栏配置
		defaultSidebarConfig := generateDefaultSidebarConfigForRole(createdUser.Role)
		if defaultSidebarConfig != "" {
			currentSetting := createdUser.GetSetting()
			currentSetting.SidebarModules = defaultSidebarConfig
			createdUser.SetSetting(currentSetting)
			createdUser.Update(false)
			common.SysLog(fmt.Sprintf("为新用户 %s (角色: %d) 初始化边栏配置", createdUser.Username, createdUser.Role))
		}
	}

	if common.QuotaForNewUser > 0 {
		RecordLog(user.Id, LogTypeSystem, fmt.Sprintf("新用户注册赠送 %s", logger.LogQuota(common.QuotaForNewUser)))
	}
	if inviterId != 0 && operation_setting.IsPaymentComplianceConfirmed() {
		if common.QuotaForInvitee > 0 {
			_ = IncreaseUserQuotaAndTotal(user.Id, int64(common.QuotaForInvitee))
			RecordLog(user.Id, LogTypeSystem, fmt.Sprintf("使用邀请码赠送 %s", logger.LogQuota(common.QuotaForInvitee)))
		}
		if common.QuotaForInviter > 0 {
			//_ = IncreaseUserQuota(inviterId, common.QuotaForInviter)
			RecordLog(inviterId, LogTypeSystem, fmt.Sprintf("邀请用户赠送 %s", logger.LogQuota(common.QuotaForInviter)))
			_ = inviteUser(inviterId)
		}
	}
}

func (user *User) FinishInsert(inviterId int) {
	user.finishInsert(inviterId)
}

// InsertWithTx inserts a new user within an existing transaction.
// This is used for OAuth registration where user creation and binding need to be atomic.
// Post-creation tasks (sidebar config, logs, inviter rewards) are handled after the transaction commits.
func (user *User) InsertWithTx(tx *gorm.DB, inviterId int) error {
	return withNormalizedEmailLock(tx, user.Email, func(tx *gorm.DB) error {
		if err := user.prepareForInsert(tx); err != nil {
			return err
		}
		user.Quota = common.QuotaForNewUser
		totalQuota := int64(user.Quota)
		user.TotalQuota = &totalQuota
		user.AffCode = common.GetRandomString(4)

		// 初始化用户设置
		if user.Setting == "" {
			defaultSetting := dto.UserSetting{RecordIpLog: true}
			user.SetSetting(defaultSetting)
		}

		if err := tx.Create(user).Error; err != nil {
			return err
		}
		return InitializeUserPricingGroupsFromTemplate(tx, user)
	})
}

// FinalizeOAuthUserCreation performs post-transaction tasks for OAuth user creation.
// This should be called after the transaction commits successfully.
func (user *User) FinalizeOAuthUserCreation(inviterId int) {
	// 用户创建成功后，根据角色初始化边栏配置
	var createdUser User
	if err := DB.Where("id = ?", user.Id).First(&createdUser).Error; err == nil {
		defaultSidebarConfig := generateDefaultSidebarConfigForRole(createdUser.Role)
		if defaultSidebarConfig != "" {
			currentSetting := createdUser.GetSetting()
			currentSetting.SidebarModules = defaultSidebarConfig
			createdUser.SetSetting(currentSetting)
			createdUser.Update(false)
			common.SysLog(fmt.Sprintf("为新用户 %s (角色: %d) 初始化边栏配置", createdUser.Username, createdUser.Role))
		}
	}

	if common.QuotaForNewUser > 0 {
		RecordLog(user.Id, LogTypeSystem, fmt.Sprintf("新用户注册赠送 %s", logger.LogQuota(common.QuotaForNewUser)))
	}
	if inviterId != 0 && operation_setting.IsPaymentComplianceConfirmed() {
		if common.QuotaForInvitee > 0 {
			_ = IncreaseUserQuotaAndTotal(user.Id, int64(common.QuotaForInvitee))
			RecordLog(user.Id, LogTypeSystem, fmt.Sprintf("使用邀请码赠送 %s", logger.LogQuota(common.QuotaForInvitee)))
		}
		if common.QuotaForInviter > 0 {
			RecordLog(inviterId, LogTypeSystem, fmt.Sprintf("邀请用户赠送 %s", logger.LogQuota(common.QuotaForInviter)))
			_ = inviteUser(inviterId)
		}
	}
}

func (user *User) Update(updatePassword bool) error {
	var previous User
	if err := DB.Select("auth_version", "group").Find(&previous, user.Id).Error; err != nil {
		return err
	}
	if err := DB.Transaction(func(tx *gorm.DB) error {
		return user.UpdateWithTx(tx, updatePassword)
	}); err != nil {
		return err
	}
	// 分组变化可能在事务里补了定价授权：提交后再失效一次，
	// 避免事务内读到的旧授权被其他请求缓存下来。
	if user.Group != "" && previous.Group != user.Group {
		InvalidatePricingGroupCaches()
	}
	if err := updateUserCache(*user); err != nil {
		return err
	}
	if user.AuthVersion > previous.AuthVersion {
		_, err := RevokeAllUserSessions(user.Id, "user_security_changed")
		return err
	}
	return nil
}

func (user *User) UpdateWithTx(tx *gorm.DB, updatePassword bool) error {
	var err error
	if updatePassword {
		user.Password, err = common.Password2Hash(user.Password)
		if err != nil {
			return err
		}
	}
	newUser := *user
	current := User{}
	if newUser.Group != "" && pricing_group_setting.IsPricingGroupV2ReadEnabled() {
		if err := lockPricingGroupsForUserGroupTemplate(tx, newUser.Group); err != nil {
			return err
		}
	}
	if err = lockForUpdate(tx).First(&current, user.Id).Error; err != nil {
		return err
	}
	// 必须在 Updates 之前取：tx.Model(&current).Updates(...) 会把新值回写进 current。
	previousGroup := current.Group
	// Updates(struct) ignores zero values. Match that behavior when deciding
	// whether this request actually changes authentication-sensitive state;
	// partial self-profile updates intentionally leave role/status/group empty.
	authChanged := (updatePassword && current.Password != newUser.Password) ||
		(newUser.Role != 0 && current.Role != newUser.Role) ||
		(newUser.Status != 0 && current.Status != newUser.Status) ||
		(newUser.Group != "" && current.Group != newUser.Group)
	if authChanged {
		newUser.AuthVersion, err = IncrementUserAuthVersionWithTx(tx, user.Id)
		if err != nil {
			return err
		}
	}
	if err = tx.Model(&current).Omit("quota", "used_quota", "total_quota", "request_count", "auth_version", "pricing_group_version").Updates(newUser).Error; err != nil {
		return err
	}
	if err = tx.First(user, user.Id).Error; err != nil {
		return err
	}
	if newUser.Group != "" {
		return ApplyPricingGrantsOnGroupChange(tx, user, previousGroup)
	}
	return nil
}

func (user *User) Edit(updatePassword bool) error {
	var previous User
	if err := DB.Select("auth_version", "group").Find(&previous, user.Id).Error; err != nil {
		return err
	}
	if err := DB.Transaction(func(tx *gorm.DB) error {
		return user.EditWithTx(tx, updatePassword)
	}); err != nil {
		return err
	}
	// 分组变化可能在事务里补了定价授权：提交后再失效一次，
	// 避免事务内读到的旧授权被其他请求缓存下来。
	if user.Group != "" && previous.Group != user.Group {
		InvalidatePricingGroupCaches()
	}
	if err := updateUserCache(*user); err != nil {
		return err
	}
	if user.AuthVersion > previous.AuthVersion {
		_, err := RevokeAllUserSessions(user.Id, "user_security_changed")
		return err
	}
	return nil
}

// ValidateGroupRateLimits 校验用户的分组速率 JSON（规格 §21.3）。
//
// 空串 = 不配置（行为与现在一致）；有内容必须是
// `{"<分组>":{"limit":-1|0|>0,"fallback":bool}}`。
// ⛔ limit 只允许 -1 / 0 / 正数：-2 这种既不是「不限」也不是「不限」，会让
// 判定逻辑落进未定义分支。
func ValidateGroupRateLimits(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var parsed map[string]struct {
		Limit    int  `json:"limit"`
		Fallback bool `json:"fallback"`
	}
	if err := common.UnmarshalJsonStr(trimmed, &parsed); err != nil {
		return fmt.Errorf("分组速率配置不是合法 JSON 对象：%v", err)
	}
	for group, cfg := range parsed {
		if strings.TrimSpace(group) == "" {
			return fmt.Errorf("分组速率配置里有空的分组名")
		}
		if cfg.Limit < -1 {
			return fmt.Errorf("分组 %q 的并发上限不能小于 -1（-1 表示不限）", group)
		}
		if cfg.Limit > 1000000 {
			return fmt.Errorf("分组 %q 的并发上限过大", group)
		}
	}
	return nil
}

func (user *User) EditWithTx(tx *gorm.DB, updatePassword bool) error {
	var err error
	if err := ValidateGroupRateLimits(user.GroupRateLimits); err != nil {
		return err
	}
	if updatePassword {
		user.Password, err = common.Password2Hash(user.Password)
		if err != nil {
			return err
		}
	}

	newUser := *user
	updates := map[string]interface{}{
		"username":                newUser.Username,
		"display_name":            newUser.DisplayName,
		"group":                   newUser.Group,
		"remark":                  newUser.Remark,
		"allow_online_topup":      newUser.AllowOnlineTopup,
		"max_concurrency":         newUser.MaxConcurrency,
		"group_rate_limits":       newUser.GroupRateLimits,
		"refusal_demote_override": newUser.RefusalDemoteOverride,
		"distill_detect_override": newUser.DistillDetectOverride,
		"distill_notify_override": newUser.DistillNotifyOverride,
	}
	// settlement_currency 为空表示本次请求未提交该字段（如用户列表里仅切换"允许在线充值"的
	// 部分更新），此时保留数据库原值，避免把用户的结算方式误清为默认（按人民币）。
	// 全量编辑抽屉始终提交 CNY/USD，非空时正常更新。
	if newUser.SettlementCurrency != "" {
		updates["settlement_currency"] = newUser.SettlementCurrency
	}
	if updatePassword {
		updates["password"] = newUser.Password
	}

	current := User{}
	if newUser.Group != "" && pricing_group_setting.IsPricingGroupV2ReadEnabled() {
		if err := lockPricingGroupsForUserGroupTemplate(tx, newUser.Group); err != nil {
			return err
		}
	}
	if err = lockForUpdate(tx).First(&current, user.Id).Error; err != nil {
		return err
	}
	// 必须在 Updates 之前取：tx.Model(&current).Updates(...) 会把新值回写进 current。
	previousGroup := current.Group
	authChanged := (updatePassword && current.Password != newUser.Password) || current.Group != newUser.Group
	if authChanged {
		newUser.AuthVersion, err = IncrementUserAuthVersionWithTx(tx, user.Id)
		if err != nil {
			return err
		}
	}
	if err = tx.Model(&current).Updates(updates).Error; err != nil {
		return err
	}
	if err = tx.First(user, user.Id).Error; err != nil {
		return err
	}
	return ApplyPricingGrantsOnGroupChange(tx, user, previousGroup)
}

func (user *User) ClearBinding(bindingType string) error {
	if user.Id == 0 {
		return errors.New("user id is empty")
	}

	bindingColumnMap := map[string]string{
		"email":    "email",
		"github":   "github_id",
		"discord":  "discord_id",
		"oidc":     "oidc_id",
		"wechat":   "wechat_id",
		"telegram": "telegram_id",
		"linuxdo":  "linux_do_id",
	}

	column, ok := bindingColumnMap[bindingType]
	if !ok {
		return errors.New("invalid binding type")
	}

	if err := DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&User{}).Where("id = ?", user.Id).Update(column, "").Error; err != nil {
			return err
		}
		if bindingType == ExternalIdentityProviderTelegram {
			return ReleaseExternalIdentityWithTx(tx, ExternalIdentityProviderTelegram, user.Id)
		}
		return nil
	}); err != nil {
		return err
	}

	if err := DB.Where("id = ?", user.Id).First(user).Error; err != nil {
		return err
	}

	return updateUserCache(*user)
}

func (user *User) Delete() error {
	if user.Id == 0 {
		return errors.New("id 为空！")
	}
	var nextAuthVersion int64
	if err := DB.Transaction(func(tx *gorm.DB) error {
		var err error
		nextAuthVersion, err = IncrementUserAuthVersionWithTx(tx, user.Id)
		if err != nil {
			return err
		}
		return tx.Delete(user).Error
	}); err != nil {
		return err
	}
	InvalidatePricingGroupCaches()
	if err := publishCommittedUserAuthVersion(user.Id, nextAuthVersion); err != nil {
		return err
	}
	if _, err := RevokeAllUserSessions(user.Id, "user_deleted"); err != nil {
		return err
	}
	return invalidateUserCache(user.Id)
}

func (user *User) HardDelete() error {
	if user.Id == 0 {
		return errors.New("id 为空！")
	}
	var tokens []Token
	var deletedAuthVersion int64
	err := DB.Transaction(func(tx *gorm.DB) error {
		var err error
		deletedAuthVersion, err = IncrementUserAuthVersionWithTx(tx, user.Id)
		if err != nil {
			return err
		}
		if common.RedisEnabled {
			if err := tx.Unscoped().Select("id", commonKeyCol).Where("user_id = ?", user.Id).Find(&tokens).Error; err != nil {
				return err
			}
		}
		if err := deleteUserAuthenticationData(tx, user.Id); err != nil {
			return err
		}
		return tx.Unscoped().Delete(user).Error
	})
	if err != nil {
		return err
	}
	InvalidatePricingGroupCaches()
	if err := publishCommittedUserAuthVersion(user.Id, deletedAuthVersion); err != nil {
		common.SysError(fmt.Sprintf("failed to publish auth tombstone after hard deleting user %d: %v", user.Id, err))
	}
	if err := invalidateTokensCache(tokens); err != nil {
		common.SysError(fmt.Sprintf("failed to invalidate token cache after hard deleting user %d: %v", user.Id, err))
	}
	if err := invalidateUserCache(user.Id); err != nil {
		common.SysError(fmt.Sprintf("failed to invalidate user cache after hard deleting user %d: %v", user.Id, err))
	}
	return nil
}

func deleteUserAuthenticationData(tx *gorm.DB, userId int) error {
	if err := releaseAllExternalIdentitiesWithTx(tx, userId); err != nil {
		return err
	}
	for _, authenticationData := range []any{
		&TwoFABackupCode{},
		&TwoFA{},
		&UserSession{},
		&AuthFlow{},
		&PasskeyCredential{},
		&Token{},
	} {
		if err := tx.Unscoped().Where("user_id = ?", userId).Delete(authenticationData).Error; err != nil {
			return err
		}
	}
	return deleteUserOAuthBindingsByUserId(tx, userId)
}

// ValidateAndFill check password & user status
func (user *User) ValidateAndFill() (err error) {
	// When querying with struct, GORM will only query with non-zero fields,
	// that means if your field's value is 0, '', false or other zero values,
	// it won't be used to build query conditions
	password := user.Password
	username := strings.TrimSpace(user.Username)
	if username == "" || password == "" {
		return ErrUserEmptyCredentials
	}
	// find by username or email
	err = DB.Where("username = ? OR email = ?", username, username).First(user).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrInvalidCredentials
		}
		return fmt.Errorf("%w: %v", ErrDatabase, err)
	}
	if user.Password == "" {
		return ErrInvalidCredentials
	}
	okay := common.ValidatePasswordAndHash(password, user.Password)
	if !okay || user.Status != common.UserStatusEnabled {
		return ErrInvalidCredentials
	}
	return nil
}

func (user *User) FillUserById() error {
	if user.Id == 0 {
		return errors.New("id 为空！")
	}
	DB.Where(User{Id: user.Id}).First(user)
	return nil
}

func (user *User) FillUserByEmail() error {
	if user.Email == "" {
		return errors.New("email 为空！")
	}
	DB.Where(User{Email: user.Email}).First(user)
	return nil
}

func (user *User) FillUserByGitHubId() error {
	if user.GitHubId == "" {
		return errors.New("GitHub id 为空！")
	}
	DB.Where(User{GitHubId: user.GitHubId}).First(user)
	return nil
}

// UpdateGitHubId updates the user's GitHub ID (used for migration from login to numeric ID)
func (user *User) UpdateGitHubId(newGitHubId string) error {
	if user.Id == 0 {
		return errors.New("user id is empty")
	}
	return DB.Model(user).Update("github_id", newGitHubId).Error
}

func (user *User) FillUserByDiscordId() error {
	if user.DiscordId == "" {
		return errors.New("discord id 为空！")
	}
	DB.Where(User{DiscordId: user.DiscordId}).First(user)
	return nil
}

func (user *User) FillUserByOidcId() error {
	if user.OidcId == "" {
		return errors.New("oidc id 为空！")
	}
	DB.Where(User{OidcId: user.OidcId}).First(user)
	return nil
}

func (user *User) FillUserByWeChatId() error {
	if user.WeChatId == "" {
		return errors.New("WeChat id 为空！")
	}
	DB.Where(User{WeChatId: user.WeChatId}).First(user)
	return nil
}

func (user *User) FillUserByTelegramId() error {
	if user.TelegramId == "" {
		return errors.New("Telegram id 为空！")
	}
	err := DB.Where(User{TelegramId: user.TelegramId}).First(user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errors.New("该 Telegram 账户未绑定")
	}
	return nil
}

func IsEmailAlreadyTaken(email string) bool {
	count, err := CountUsersByEmail(email)
	return err == nil && count > 0
}

func GetUniqueUserByEmail(email string) (*User, error) {
	email = NormalizeEmail(email)
	if email == "" {
		return nil, ErrEmailNotFound
	}
	var users []User
	if err := DB.Where("LOWER(email) = ?", email).Limit(2).Find(&users).Error; err != nil {
		return nil, err
	}
	switch len(users) {
	case 0:
		return nil, ErrEmailNotFound
	case 1:
		return &users[0], nil
	default:
		return nil, ErrEmailAmbiguous
	}
}

func IsWeChatIdAlreadyTaken(wechatId string) bool {
	return DB.Unscoped().Where("wechat_id = ?", wechatId).Find(&User{}).RowsAffected == 1
}

func IsGitHubIdAlreadyTaken(githubId string) bool {
	return DB.Unscoped().Where("github_id = ?", githubId).Find(&User{}).RowsAffected == 1
}

func IsDiscordIdAlreadyTaken(discordId string) bool {
	return DB.Unscoped().Where("discord_id = ?", discordId).Find(&User{}).RowsAffected == 1
}

func IsOidcIdAlreadyTaken(oidcId string) bool {
	return DB.Where("oidc_id = ?", oidcId).Find(&User{}).RowsAffected == 1
}

func IsTelegramIdAlreadyTaken(telegramId string) bool {
	return DB.Unscoped().Where("telegram_id = ?", telegramId).Find(&User{}).RowsAffected == 1
}

func ResetUserPasswordByEmail(email string, password string) error {
	if email == "" || password == "" {
		return errors.New("邮箱地址或密码为空！")
	}
	user, err := GetUniqueUserByEmail(email)
	if err != nil {
		return err
	}
	hashedPassword, err := common.Password2Hash(password)
	if err != nil {
		return err
	}
	if err = DB.Transaction(func(tx *gorm.DB) error {
		if _, err := IncrementUserAuthVersionWithTx(tx, user.Id); err != nil {
			return err
		}
		return tx.Model(&User{}).Where("id = ?", user.Id).Update("password", hashedPassword).Error
	}); err != nil {
		return err
	}
	if err := PublishUserAuthCache(user.Id); err != nil {
		return err
	}
	_, err = RevokeAllUserSessions(user.Id, "password_reset")
	return err
}

func IsAdmin(userId int) bool {
	if userId == 0 {
		return false
	}
	var user User
	err := DB.Where("id = ?", userId).Select("role").Find(&user).Error
	if err != nil {
		common.SysLog("no such user " + err.Error())
		return false
	}
	return user.Role >= common.RoleAdminUser
}

func ValidateAccessToken(token string) (*User, error) {
	if token == "" {
		return nil, nil
	}
	token = strings.Replace(token, "Bearer ", "", 1)
	user := &User{}
	err := DB.Where("access_token = ?", token).First(user).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: %v", ErrDatabase, err)
	}
	return user, nil
}

// GetUserQuota gets quota from Redis first, falls back to DB if needed
func GetUserQuota(id int, fromDB bool) (quota int, err error) {
	defer func() {
		// Update Redis cache asynchronously on successful DB read
		if shouldUpdateRedis(fromDB, err) {
			gopool.Go(func() {
				if err := updateUserQuotaCache(id, quota); err != nil {
					common.SysLog("failed to update user quota cache: " + err.Error())
				}
			})
		}
	}()
	if !fromDB && common.RedisEnabled {
		quota, err := getUserQuotaCache(id)
		if err == nil {
			return quota, nil
		}
		// Don't return error - fall through to DB
	}
	fromDB = true
	err = DB.Model(&User{}).Where("id = ?", id).Select("quota").Find(&quota).Error
	if err != nil {
		return 0, err
	}

	return quota, nil
}

func GetUserUsedQuota(id int) (quota int, err error) {
	err = DB.Model(&User{}).Where("id = ?", id).Select("used_quota").Find(&quota).Error
	return quota, err
}

func GetUserEmail(id int) (email string, err error) {
	err = DB.Model(&User{}).Where("id = ?", id).Select("email").Find(&email).Error
	return email, err
}

// GetUserGroup gets group from Redis first, falls back to DB if needed
func GetUserGroup(id int, fromDB bool) (group string, err error) {
	defer func() {
		// Update Redis cache asynchronously on successful DB read
		if shouldUpdateRedis(fromDB, err) {
			gopool.Go(func() {
				if err := RefreshUserGroupCache(id); err != nil {
					common.SysLog("failed to update user group cache: " + err.Error())
				}
			})
		}
	}()
	if !fromDB && common.RedisEnabled {
		group, err := getUserGroupCache(id)
		if err == nil {
			return group, nil
		}
		// Don't return error - fall through to DB
	}
	fromDB = true
	err = DB.Model(&User{}).Where("id = ?", id).Select(commonGroupCol).Find(&group).Error
	if err != nil {
		return "", err
	}

	return group, nil
}

// GetUserSetting gets setting from Redis first, falls back to DB if needed
func GetUserSetting(id int, fromDB bool) (settingMap dto.UserSetting, err error) {
	var setting string
	defer func() {
		// Update Redis cache asynchronously on successful DB read
		if shouldUpdateRedis(fromDB, err) {
			gopool.Go(func() {
				if err := updateUserSettingCache(id, setting); err != nil {
					common.SysLog("failed to update user setting cache: " + err.Error())
				}
			})
		}
	}()
	if !fromDB && common.RedisEnabled {
		setting, err := getUserSettingCache(id)
		if err == nil {
			return setting, nil
		}
		// Don't return error - fall through to DB
	}
	fromDB = true
	// can be nil setting
	var safeSetting sql.NullString
	err = DB.Model(&User{}).Where("id = ?", id).Select("setting").Find(&safeSetting).Error
	if err != nil {
		return settingMap, err
	}
	if safeSetting.Valid {
		setting = safeSetting.String
	} else {
		setting = ""
	}
	userBase := &UserBase{
		Setting: setting,
	}
	return userBase.GetSetting(), nil
}

func IncreaseUserQuota(id int, quota int, db bool) (err error) {
	if quota < 0 {
		return errors.New("quota 不能为负数！")
	}
	gopool.Go(func() {
		err := cacheIncrUserQuota(id, int64(quota))
		if err != nil {
			common.SysLog("failed to increase user quota: " + err.Error())
		}
	})
	if !db && common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeUserQuota, id, quota)
		return nil
	}
	return increaseUserQuota(id, quota)
}

func IncreaseUserQuotaAndTotal(id int, quota int64) error {
	if quota < 0 {
		return errors.New("quota 不能为负数！")
	}
	if !common.QuotaFitsInt(quota) {
		return errors.New("quota exceeds platform integer range")
	}
	if err := DB.Model(&User{}).Where("id = ?", id).Updates(map[string]interface{}{
		"quota":       gorm.Expr("quota + ?", quota),
		"total_quota": gorm.Expr("CASE WHEN total_quota IS NULL THEN NULL ELSE total_quota + ? END", quota),
	}).Error; err != nil {
		return err
	}
	gopool.Go(func() {
		if err := cacheIncrUserQuota(id, quota); err != nil {
			common.SysLog("failed to increase user quota: " + err.Error())
		}
	})
	return nil
}

func increaseUserQuota(id int, quota int) (err error) {
	err = DB.Model(&User{}).Where("id = ?", id).Update("quota", gorm.Expr("quota + ?", quota)).Error
	if err != nil {
		return err
	}
	return err
}

func DecreaseUserQuota(id int, quota int, db bool) (err error) {
	if quota < 0 {
		return errors.New("quota 不能为负数！")
	}
	gopool.Go(func() {
		err := cacheDecrUserQuota(id, int64(quota))
		if err != nil {
			common.SysLog("failed to decrease user quota: " + err.Error())
		}
	})
	if !db && common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeUserQuota, id, -quota)
		return nil
	}
	return decreaseUserQuota(id, quota)
}

func DecreaseUserQuotaAndTotal(id int, quota int64) error {
	if quota < 0 {
		return errors.New("quota 不能为负数！")
	}
	if !common.QuotaFitsInt(quota) {
		return errors.New("quota exceeds platform integer range")
	}
	if err := DB.Model(&User{}).Where("id = ?", id).Updates(map[string]interface{}{
		"quota":       gorm.Expr("quota - ?", quota),
		"total_quota": gorm.Expr("CASE WHEN total_quota IS NULL THEN NULL WHEN total_quota - ? < 0 THEN 0 ELSE total_quota - ? END", quota, quota),
	}).Error; err != nil {
		return err
	}
	gopool.Go(func() {
		if err := cacheDecrUserQuota(id, quota); err != nil {
			common.SysLog("failed to decrease user quota: " + err.Error())
		}
	})
	return nil
}

func OverrideUserQuotaAndTotal(id int, oldQuota int64, newQuota int64) error {
	if !common.QuotaFitsInt(oldQuota) || !common.QuotaFitsInt(newQuota) {
		return errors.New("quota exceeds platform integer range")
	}
	delta := newQuota - oldQuota
	if err := DB.Model(&User{}).Where("id = ?", id).Updates(map[string]interface{}{
		"quota":       newQuota,
		"total_quota": gorm.Expr("CASE WHEN total_quota IS NULL THEN NULL WHEN total_quota + ? < 0 THEN 0 ELSE total_quota + ? END", delta, delta),
	}).Error; err != nil {
		return err
	}
	gopool.Go(func() {
		if err := updateUserQuotaCache(id, int(newQuota)); err != nil {
			common.SysLog("failed to update user quota: " + err.Error())
		}
	})
	return nil
}

func decreaseUserQuota(id int, quota int) (err error) {
	err = DB.Model(&User{}).Where("id = ?", id).Update("quota", gorm.Expr("quota - ?", quota)).Error
	if err != nil {
		return err
	}
	return err
}

func DeltaUpdateUserQuota(id int, delta int) (err error) {
	if delta == 0 {
		return nil
	}
	if delta > 0 {
		return IncreaseUserQuota(id, delta, false)
	} else {
		return DecreaseUserQuota(id, -delta, false)
	}
}

//func GetRootUserEmail() (email string) {
//	DB.Model(&User{}).Where("role = ?", common.RoleRootUser).Select("email").Find(&email)
//	return email
//}

func GetRootUser() (user *User) {
	DB.Where("role = ?", common.RoleRootUser).First(&user)
	return user
}

func UpdateUserLastLoginAt(id int) {
	if err := DB.Model(&User{}).Where("id = ?", id).Update("last_login_at", common.GetTimestamp()).Error; err != nil {
		common.SysLog("failed to update user last_login_at: " + err.Error())
	}
}

func UpdateUserUsedQuotaAndRequestCount(id int, quota int) {
	if common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeUsedQuota, id, quota)
		addNewRecord(BatchUpdateTypeRequestCount, id, 1)
		return
	}
	updateUserUsedQuotaAndRequestCount(id, quota, 1)
}

func UpdateUserUsedQuota(id int, quota int) {
	if quota == 0 {
		return
	}
	if common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeUsedQuota, id, quota)
		return
	}
	updateUserUsedQuota(id, quota)
}

func updateUserUsedQuotaAndRequestCount(id int, quota int, count int) {
	err := DB.Model(&User{}).Where("id = ?", id).Updates(
		map[string]interface{}{
			"used_quota":    gorm.Expr("used_quota + ?", quota),
			"request_count": gorm.Expr("request_count + ?", count),
		},
	).Error
	if err != nil {
		common.SysLog("failed to update user used quota and request count: " + err.Error())
		return
	}

	//// 更新缓存
	//if err := invalidateUserCache(id); err != nil {
	//	common.SysError("failed to invalidate user cache: " + err.Error())
	//}
}

func updateUserQuotaUsedQuotaAndRequestCount(id int, quota int, usedQuota int, requestCount int) {
	if quota == 0 && usedQuota == 0 && requestCount == 0 {
		return
	}

	err := DB.Model(&User{}).Where("id = ?", id).Updates(
		map[string]interface{}{
			"quota":         gorm.Expr("quota + ?", quota),
			"used_quota":    gorm.Expr("used_quota + ?", usedQuota),
			"request_count": gorm.Expr("request_count + ?", requestCount),
		},
	).Error
	if err != nil {
		common.SysLog("failed to batch update user quota, used quota and request count: " + err.Error())
	}
}

func updateUserUsedQuota(id int, quota int) {
	err := DB.Model(&User{}).Where("id = ?", id).Updates(
		map[string]interface{}{
			"used_quota": gorm.Expr("used_quota + ?", quota),
		},
	).Error
	if err != nil {
		common.SysLog("failed to update user used quota: " + err.Error())
	}
}

func updateUserRequestCount(id int, count int) {
	err := DB.Model(&User{}).Where("id = ?", id).Update("request_count", gorm.Expr("request_count + ?", count)).Error
	if err != nil {
		common.SysLog("failed to update user request count: " + err.Error())
	}
}

// GetUsernameById gets username from Redis first, falls back to DB if needed
func GetUsernameById(id int, fromDB bool) (username string, err error) {
	defer func() {
		// Update Redis cache asynchronously on successful DB read
		if shouldUpdateRedis(fromDB, err) {
			gopool.Go(func() {
				if err := updateUserNameCache(id, username); err != nil {
					common.SysLog("failed to update user name cache: " + err.Error())
				}
			})
		}
	}()
	if !fromDB && common.RedisEnabled {
		username, err := getUserNameCache(id)
		if err == nil {
			return username, nil
		}
		// Don't return error - fall through to DB
	}
	fromDB = true
	err = DB.Model(&User{}).Where("id = ?", id).Select("username").Find(&username).Error
	if err != nil {
		return "", err
	}

	return username, nil
}

func IsLinuxDOIdAlreadyTaken(linuxDOId string) bool {
	var user User
	err := DB.Unscoped().Where("linux_do_id = ?", linuxDOId).First(&user).Error
	return !errors.Is(err, gorm.ErrRecordNotFound)
}

func (user *User) FillUserByLinuxDOId() error {
	if user.LinuxDOId == "" {
		return errors.New("linux do id is empty")
	}
	err := DB.Where("linux_do_id = ?", user.LinuxDOId).First(user).Error
	return err
}

func RootUserExists() bool {
	var user User
	err := DB.Where("role = ?", common.RoleRootUser).First(&user).Error
	if err != nil {
		return false
	}
	return true
}
