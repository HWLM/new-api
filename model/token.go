package model

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
)

type Token struct {
	Id                 int     `json:"id"`
	UserId             int     `json:"user_id" gorm:"index"`
	Key                string  `json:"key" gorm:"type:varchar(128);uniqueIndex"`
	Status             int     `json:"status" gorm:"default:1"`
	Name               string  `json:"name" gorm:"index" `
	CreatedTime        int64   `json:"created_time" gorm:"bigint"`
	AccessedTime       int64   `json:"accessed_time" gorm:"bigint"`
	ExpiredTime        int64   `json:"expired_time" gorm:"bigint;default:-1"` // -1 means never expired
	RemainQuota        int     `json:"remain_quota" gorm:"default:0"`
	UnlimitedQuota     bool    `json:"unlimited_quota"`
	DailyQuota         int     `json:"daily_quota" gorm:"default:0"`
	WeeklyQuota        int     `json:"weekly_quota" gorm:"default:0"`
	ModelLimitsEnabled bool    `json:"model_limits_enabled"`
	ModelLimits        string  `json:"model_limits" gorm:"type:text"`
	AllowIps           *string `json:"allow_ips" gorm:"default:''"`
	UsedQuota          int     `json:"used_quota" gorm:"default:0"` // used quota
	DailyUsed          int     `json:"daily_used" gorm:"-"`
	WeeklyUsed         int     `json:"weekly_used" gorm:"-"`
	Group              string  `json:"group" gorm:"default:''"`
	// LegacyGroupCandidates / LegacyGroupPlaceholder 记录令牌显式写用户分组时的
	// 旧展开结果与来源分组，用于区分「用户分组占位」与「显式选定分组」。
	LegacyGroupCandidates  *string `json:"-" gorm:"type:text"`
	LegacyGroupPlaceholder *string `json:"-" gorm:"type:varchar(64)"`
	// FixedPricingGroups 表示令牌是否显式选择了定价分组（而非用户分组占位）。
	FixedPricingGroups bool           `json:"-"`
	CrossGroupRetry    bool           `json:"cross_group_retry"` // 跨分组重试，仅auto分组有效
	IsAgentToken       bool           `json:"is_agent_token" gorm:"type:bool;column:is_agent_token;index"`
	DeletedAt          gorm.DeletedAt `gorm:"index"`
}

func (token *Token) Clean() {
	token.Key = ""
}

func MaskTokenKey(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 4 {
		return strings.Repeat("*", len(key))
	}
	if len(key) <= 8 {
		return key[:2] + "****" + key[len(key)-2:]
	}
	return key[:4] + "**********" + key[len(key)-4:]
}

func (token *Token) GetFullKey() string {
	return token.Key
}

func (token *Token) GetMaskedKey() string {
	return MaskTokenKey(token.Key)
}

// GetGroups 解析 token.Group 字段为去重、保持顺序的分组列表。
// 兼容历史单分组写法：单个非空字符串等价于单元素列表。
func (token *Token) GetGroups() []string {
	if token.Group == "" {
		return nil
	}
	parts := strings.Split(token.Group, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func (token *Token) GetIpLimits() []string {
	// delete empty spaces
	//split with \n
	ipLimits := make([]string, 0)
	if token.AllowIps == nil {
		return ipLimits
	}
	cleanIps := strings.ReplaceAll(*token.AllowIps, " ", "")
	if cleanIps == "" {
		return ipLimits
	}
	ips := strings.Split(cleanIps, "\n")
	for _, ip := range ips {
		ip = strings.TrimSpace(ip)
		ip = strings.ReplaceAll(ip, ",", "")
		if ip != "" {
			ipLimits = append(ipLimits, ip)
		}
	}
	return ipLimits
}

func GetAllUserTokens(userId int, startIdx int, num int) ([]*Token, error) {
	var tokens []*Token
	var err error
	err = DB.Where("user_id = ?", userId).Order("id desc").Limit(num).Offset(startIdx).Find(&tokens).Error
	return tokens, err
}

// sanitizeLikePattern 校验并清洗用户输入的 LIKE 搜索模式。
// 规则：
//  1. 转义 ! 和 _（使用 ! 作为 ESCAPE 字符，兼容 MySQL/PostgreSQL/SQLite）
//  2. 连续的 % 合并为单个 %
//  3. 最多允许 2 个 %
//  4. 含 % 时（模糊搜索），去掉 % 后关键词长度必须 >= 2
//  5. 不含 % 时按精确匹配
func sanitizeLikePattern(input string) (string, error) {
	// 1. 先转义 ESCAPE 字符 ! 自身，再转义 _
	//    使用 ! 而非 \ 作为 ESCAPE 字符，避免 MySQL 中反斜杠的字符串转义问题
	input = strings.ReplaceAll(input, "!", "!!")
	input = strings.ReplaceAll(input, `_`, `!_`)

	if err := validateLikePattern(input); err != nil {
		return "", err
	}

	// 5. 无 % 时，精确全匹配
	return input, nil
}

func validateLikePattern(input string) error {
	// 1. 连续的 % 直接拒绝
	if strings.Contains(input, "%%") {
		return errors.New("搜索模式中不允许包含连续的 % 通配符")
	}

	// 2. 统计 % 数量，不得超过 2
	count := strings.Count(input, "%")
	if count > 2 {
		return errors.New("搜索模式中最多允许包含 2 个 % 通配符")
	}

	// 3. 含 % 时，去掉 % 后关键词长度必须 >= 2
	if count > 0 {
		stripped := strings.ReplaceAll(input, "%", "")
		if len(stripped) < 2 {
			return errors.New("使用模糊搜索时，关键词长度至少为 2 个字符")
		}
	}

	return nil
}

const searchHardLimit = 100

func SearchUserTokens(userId int, keyword string, token string, offset int, limit int) (tokens []*Token, total int64, err error) {
	// model 层强制截断
	if limit <= 0 || limit > searchHardLimit {
		limit = searchHardLimit
	}
	if offset < 0 {
		offset = 0
	}

	if token != "" {
		token = strings.TrimPrefix(token, "sk-")
	}

	// 超量用户（令牌数超过上限）只允许精确搜索，禁止模糊搜索
	maxTokens := operation_setting.GetMaxUserTokens()
	hasFuzzy := strings.Contains(keyword, "%") || strings.Contains(token, "%")
	if hasFuzzy {
		count, err := CountUserTokens(userId)
		if err != nil {
			common.SysLog("failed to count user tokens: " + err.Error())
			return nil, 0, errors.New("获取令牌数量失败")
		}
		if int(count) > maxTokens {
			return nil, 0, errors.New("令牌数量超过上限，仅允许精确搜索，请勿使用 % 通配符")
		}
	}

	baseQuery := DB.Model(&Token{}).Where("user_id = ?", userId)

	// 非空才加 LIKE 条件，空则跳过（不过滤该字段）
	if keyword != "" {
		keywordPattern, err := sanitizeLikePattern(keyword)
		if err != nil {
			return nil, 0, err
		}
		baseQuery = baseQuery.Where("name LIKE ? ESCAPE '!'", keywordPattern)
	}
	if token != "" {
		tokenPattern, err := sanitizeLikePattern(token)
		if err != nil {
			return nil, 0, err
		}
		baseQuery = baseQuery.Where(commonKeyCol+" LIKE ? ESCAPE '!'", tokenPattern)
	}

	// 先查匹配总数（用于分页，受 maxTokens 上限保护，避免全表 COUNT）
	err = baseQuery.Limit(maxTokens).Count(&total).Error
	if err != nil {
		common.SysError("failed to count search tokens: " + err.Error())
		return nil, 0, errors.New("搜索令牌失败")
	}

	// 再分页查数据
	err = baseQuery.Order("id desc").Offset(offset).Limit(limit).Find(&tokens).Error
	if err != nil {
		common.SysError("failed to search tokens: " + err.Error())
		return nil, 0, errors.New("搜索令牌失败")
	}
	return tokens, total, nil
}

func ValidateUserToken(key string) (token *Token, err error) {
	if key == "" {
		return nil, ErrTokenNotProvided
	}
	token, err = GetTokenByKey(key, false)
	if err == nil {
		if token.Status == common.TokenStatusExhausted ||
			token.Status == common.TokenStatusExpired ||
			token.Status != common.TokenStatusEnabled {
			return token, ErrTokenInvalid
		}
		if token.ExpiredTime != -1 && token.ExpiredTime < common.GetTimestamp() {
			if !common.RedisEnabled {
				token.Status = common.TokenStatusExpired
				err := token.SelectUpdate()
				if err != nil {
					common.SysLog("failed to update token status" + err.Error())
				}
			}
			return token, ErrTokenInvalid
		}
		if !token.UnlimitedQuota && token.RemainQuota <= 0 {
			if !common.RedisEnabled {
				token.Status = common.TokenStatusExhausted
				err := token.SelectUpdate()
				if err != nil {
					common.SysLog("failed to update token status" + err.Error())
				}
			}
			return token, ErrTokenInvalid
		}
		return token, nil
	}
	common.SysLog("ValidateUserToken: failed to get token: " + err.Error())
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrTokenInvalid
	}
	return nil, fmt.Errorf("%w: %v", ErrDatabase, err)
}

func GetTokenByIds(id int, userId int) (*Token, error) {
	if id == 0 || userId == 0 {
		return nil, errors.New("id 或 userId 为空！")
	}
	token := Token{Id: id, UserId: userId}
	var err error = nil
	err = DB.First(&token, "id = ? and user_id = ?", id, userId).Error
	return &token, err
}

func GetTokenById(id int) (*Token, error) {
	if id == 0 {
		return nil, errors.New("id 为空！")
	}
	token := Token{Id: id}
	var err error = nil
	err = DB.First(&token, "id = ?", id).Error
	if shouldUpdateRedis(true, err) {
		gopool.Go(func() {
			if err := cacheSetToken(token); err != nil {
				common.SysLog("failed to update user status cache: " + err.Error())
			}
		})
	}
	return &token, err
}

func GetTokenByKey(key string, fromDB bool) (token *Token, err error) {
	defer func() {
		// Update Redis cache asynchronously on successful DB read
		if shouldUpdateRedis(fromDB, err) && token != nil {
			gopool.Go(func() {
				if err := cacheSetToken(*token); err != nil {
					common.SysLog("failed to update user status cache: " + err.Error())
				}
			})
		}
	}()
	if !fromDB && common.RedisEnabled {
		// Try Redis first
		token, err := cacheGetTokenByKey(key)
		if err == nil {
			return token, nil
		}
		// Don't return error - fall through to DB
	}
	fromDB = true
	err = DB.Where(commonKeyCol+" = ?", key).First(&token).Error
	return token, err
}

func (token *Token) Insert() error {
	return DB.Transaction(func(tx *gorm.DB) error {
		// v4 下新令牌的分组都是显式定价分组（或 auto）。锁住并校验这些行，
		// 与并发改名串行化；改名完成后再写入旧名会直接失败。
		if token.FixedPricingGroups {
			if _, err := lockPricingGroupsForV4Write(tx, token.GetGroups(), true); err != nil {
				return err
			}
		}
		return tx.Create(token).Error
	})
}

// Update persists editable token fields. A group edit also clears the old snapshot.
func (token *Token) Update(groupChanged bool) error {
	fields := []string{"name", "status", "expired_time", "remain_quota", "unlimited_quota",
		"daily_quota", "weekly_quota", "model_limits_enabled", "model_limits", "allow_ips", "cross_group_retry"}
	if groupChanged {
		fields = append(fields, "group", "fixed_pricing_groups", "legacy_group_candidates", "legacy_group_placeholder")
	}
	err := DB.Model(token).Select(fields).Updates(token).Error
	if err == nil {
		InvalidateTokenCacheByKey(token.Key)
	}
	return err
}

// UpdateWithGroupBaseline 在事务内更新令牌。groupChanged=true 时，baselineGroup 必须是
// 控制器读取到的原分组；如果并发改名已经改变了库里的分组，返回 ErrTokenGroupConflict，
// 防止旧表单把新分组覆盖回旧名称。groupChanged=false 时只更新其他字段，完全不碰分组。
func (token *Token) UpdateWithGroupBaseline(groupChanged bool, baselineGroup string) error {
	var current Token
	err := DB.Transaction(func(tx *gorm.DB) error {
		if groupChanged {
			// 全局锁序：先锁被引用的定价分组，再锁令牌。
			if _, err := lockPricingGroupsForV4Write(tx, token.GetGroups(), true); err != nil {
				return err
			}
		}
		if err := lockForUpdate(tx).Where("id = ? AND user_id = ?", token.Id, token.UserId).
			First(&current).Error; err != nil {
			return err
		}
		if groupChanged && current.Group != baselineGroup {
			return ErrTokenGroupConflict
		}
		fields := []string{"name", "status", "expired_time", "remain_quota", "unlimited_quota",
			"daily_quota", "weekly_quota", "model_limits_enabled", "model_limits", "allow_ips", "cross_group_retry"}
		if groupChanged {
			fields = append(fields, "group", "fixed_pricing_groups", "legacy_group_candidates", "legacy_group_placeholder")
		}
		if err := tx.Model(&current).Select(fields).Updates(token).Error; err != nil {
			return err
		}
		if !groupChanged {
			// 让接口响应与库里的真实分组一致：并发改名可能已经在本次读取后替换了名称。
			token.Group = current.Group
			token.FixedPricingGroups = current.FixedPricingGroups
			token.LegacyGroupCandidates = current.LegacyGroupCandidates
			token.LegacyGroupPlaceholder = current.LegacyGroupPlaceholder
		}
		return nil
	})
	if err == nil {
		InvalidateTokenCacheByKey(current.Key)
	}
	return err
}

func (token *Token) SelectUpdate() (err error) {
	defer func() {
		if shouldUpdateRedis(true, err) {
			gopool.Go(func() {
				err := cacheSetToken(*token)
				if err != nil {
					common.SysLog("failed to update token cache: " + err.Error())
				}
			})
		}
	}()
	// This can update zero values
	return DB.Model(token).Select("accessed_time", "status").Updates(token).Error
}

func (token *Token) Delete() (err error) {
	defer func() {
		if shouldUpdateRedis(true, err) {
			gopool.Go(func() {
				err := cacheDeleteToken(token.Key)
				if err != nil {
					common.SysLog("failed to delete token cache: " + err.Error())
				}
			})
		}
	}()
	err = DB.Delete(token).Error
	return err
}

func (token *Token) IsModelLimitsEnabled() bool {
	return token.ModelLimitsEnabled
}

func (token *Token) GetModelLimits() []string {
	if token.ModelLimits == "" {
		return []string{}
	}
	return strings.Split(token.ModelLimits, ",")
}

func (token *Token) GetModelLimitsMap() map[string]bool {
	limits := token.GetModelLimits()
	limitsMap := make(map[string]bool)
	for _, limit := range limits {
		limitsMap[limit] = true
	}
	return limitsMap
}

func DisableModelLimits(tokenId int) error {
	token, err := GetTokenById(tokenId)
	if err != nil {
		return err
	}
	token.ModelLimitsEnabled = false
	token.ModelLimits = ""
	return token.Update(false)
}

func DeleteTokenById(id int, userId int) (err error) {
	// Why we need userId here? In case user want to delete other's token.
	if id == 0 || userId == 0 {
		return errors.New("id 或 userId 为空！")
	}
	token := Token{Id: id, UserId: userId}
	err = DB.Where(token).First(&token).Error
	if err != nil {
		return err
	}
	return token.Delete()
}

func IncreaseTokenQuota(tokenId int, key string, quota int) (err error) {
	if quota < 0 {
		return errors.New("quota 不能为负数！")
	}
	if common.RedisEnabled {
		gopool.Go(func() {
			err := cacheIncrTokenQuota(key, int64(quota))
			if err != nil {
				common.SysLog("failed to increase token quota: " + err.Error())
			}
		})
	}
	if common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeTokenQuota, tokenId, quota)
		return nil
	}
	return increaseTokenQuota(tokenId, quota)
}

func increaseTokenQuota(id int, quota int) (err error) {
	err = DB.Model(&Token{}).Where("id = ?", id).Updates(
		map[string]interface{}{
			"remain_quota":  gorm.Expr("remain_quota + ?", quota),
			"used_quota":    gorm.Expr("used_quota - ?", quota),
			"accessed_time": common.GetTimestamp(),
		},
	).Error
	return err
}

func DecreaseTokenQuota(id int, key string, quota int) (err error) {
	if quota < 0 {
		return errors.New("quota 不能为负数！")
	}
	if common.RedisEnabled {
		gopool.Go(func() {
			err := cacheDecrTokenQuota(key, int64(quota))
			if err != nil {
				common.SysLog("failed to decrease token quota: " + err.Error())
			}
		})
	}
	if common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeTokenQuota, id, -quota)
		return nil
	}
	return decreaseTokenQuota(id, quota)
}

func decreaseTokenQuota(id int, quota int) (err error) {
	err = DB.Model(&Token{}).Where("id = ?", id).Updates(
		map[string]interface{}{
			"remain_quota":  gorm.Expr("remain_quota - ?", quota),
			"used_quota":    gorm.Expr("used_quota + ?", quota),
			"accessed_time": common.GetTimestamp(),
		},
	).Error
	return err
}

// CountUserTokens returns total number of tokens for the given user, used for pagination
func CountUserTokens(userId int) (int64, error) {
	var total int64
	err := DB.Model(&Token{}).Where("user_id = ?", userId).Count(&total).Error
	return total, err
}

// BatchDeleteTokens 删除指定用户的一组令牌，返回成功删除数量和被跳过的代理身份 apikey 数量。
// 代理身份 apikey 不在批删范围内，必须通过取消代理身份来清理。
func BatchDeleteTokens(ids []int, userId int) (deleted int, skippedAgent int, err error) {
	if len(ids) == 0 {
		return 0, 0, errors.New("ids 不能为空！")
	}

	tx := DB.Begin()

	var allTokens []Token
	if err := tx.Where("user_id = ? AND id IN (?)", userId, ids).Find(&allTokens).Error; err != nil {
		tx.Rollback()
		return 0, 0, err
	}

	deletableIds := make([]int, 0, len(allTokens))
	deletableTokens := make([]Token, 0, len(allTokens))
	for _, tok := range allTokens {
		if tok.IsAgentToken {
			skippedAgent++
			continue
		}
		deletableIds = append(deletableIds, tok.Id)
		deletableTokens = append(deletableTokens, tok)
	}

	if len(deletableIds) == 0 {
		tx.Rollback()
		return 0, skippedAgent, nil
	}

	if err := tx.Where("user_id = ? AND id IN (?)", userId, deletableIds).Delete(&Token{}).Error; err != nil {
		tx.Rollback()
		return 0, 0, err
	}

	if err := tx.Commit().Error; err != nil {
		return 0, 0, err
	}

	if common.RedisEnabled {
		gopool.Go(func() {
			for _, t := range deletableTokens {
				_ = cacheDeleteToken(t.Key)
			}
		})
	}

	return len(deletableTokens), skippedAgent, nil
}

func GetTokenKeysByIds(ids []int, userId int) ([]Token, error) {
	var tokens []Token
	err := DB.Select("id", commonKeyCol).
		Where("user_id = ? AND id IN (?)", userId, ids).
		Find(&tokens).Error
	return tokens, err
}

// GetTokenNamesByIds 批量拿 token name。被删除的令牌拿不到（返回 ""）。
// 列表每页最多 200 行，逐行查令牌会变成最多 200 次查询；这里合成一次 IN 查询。
func GetTokenNamesByIds(tokenIds []int) (map[int]string, error) {
	result := make(map[int]string, len(tokenIds))
	if len(tokenIds) == 0 {
		return result, nil
	}
	type row struct {
		Id   int
		Name string
	}
	var rows []row
	if err := DB.Model(&Token{}).
		Select("id, name").
		Where("id IN ?", tokenIds).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		result[r.Id] = r.Name
	}
	return result, nil
}

func tokenDayWindowRange(now time.Time) (int64, int64) {
	loc := now.Location()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	end := start.Add(24 * time.Hour)
	return start.Unix(), end.Unix()
}

func tokenWeekWindowRange(now time.Time) (int64, int64) {
	loc := now.Location()
	weekday := int(now.Weekday())
	if weekday == 0 {
		weekday = 7
	}
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -(weekday - 1))
	end := start.AddDate(0, 0, 7)
	return start.Unix(), end.Unix()
}

func SumTokenConsumedQuotaInRange(tokenId int, startUnix int64, endUnix int64) (int, error) {
	if tokenId <= 0 {
		return 0, errors.New("invalid token id")
	}

	var total int64
	err := LOG_DB.Model(&Log{}).
		Where("token_id = ? AND type = ? AND created_at >= ? AND created_at < ?", tokenId, LogTypeConsume, startUnix, endUnix).
		Select("COALESCE(SUM(quota), 0)").
		Scan(&total).Error
	if err != nil {
		return 0, err
	}
	return int(total), nil
}

func GetTokenPeriodUsage(tokenId int, now time.Time) (dailyUsed int, weeklyUsed int, err error) {
	dayStart, dayEnd := tokenDayWindowRange(now)
	dailyUsed, err = SumTokenConsumedQuotaInRange(tokenId, dayStart, dayEnd)
	if err != nil {
		return 0, 0, err
	}

	weekStart, weekEnd := tokenWeekWindowRange(now)
	weeklyUsed, err = SumTokenConsumedQuotaInRange(tokenId, weekStart, weekEnd)
	if err != nil {
		return 0, 0, err
	}
	return dailyUsed, weeklyUsed, nil
}

func SumTokenConsumedQuotaMapInRange(tokenIds []int, startUnix int64, endUnix int64) (map[int]int, error) {
	usageMap := make(map[int]int, len(tokenIds))
	if len(tokenIds) == 0 {
		return usageMap, nil
	}
	if LOG_DB == nil {
		return usageMap, nil
	}

	type tokenQuotaSum struct {
		TokenId int   `gorm:"column:token_id"`
		Total   int64 `gorm:"column:total"`
	}

	var sums []tokenQuotaSum
	err := LOG_DB.Model(&Log{}).
		Select("token_id, COALESCE(SUM(quota), 0) AS total").
		Where("token_id IN ? AND type = ? AND created_at >= ? AND created_at < ?", tokenIds, LogTypeConsume, startUnix, endUnix).
		Group("token_id").
		Scan(&sums).Error
	if err != nil {
		return nil, err
	}

	for _, sum := range sums {
		usageMap[sum.TokenId] = int(sum.Total)
	}
	return usageMap, nil
}

// tokenPeriodUsage 是单个令牌的日/周用量。
// 缓存有效期走 jsonCacheTTL（60 秒）：同一批 token 不再在 60 秒内反复全量聚合
// （线上这一条曾经 390 次/天、均值 8.87 秒）。
type tokenPeriodUsage struct {
	Daily  int `json:"daily"`
	Weekly int `json:"weekly"`
}

// tokenPeriodGroup 合并同一批令牌的并发 miss，避免缓存刚过期时多请求同时打库。
var tokenPeriodGroup singleflight.Group

// tokenPeriodCacheKey 里带日窗/周窗起点：跨天、跨周自动失效，不需要额外的清理任务。
func tokenPeriodCacheKey(tokenId int, dayStart, weekStart int64) string {
	return fmt.Sprintf("tok:period:%d:%d:%d", tokenId, dayStart, weekStart)
}

func loadTokenPeriodCache(tokenId int, dayStart, weekStart int64) (tokenPeriodUsage, bool) {
	var usage tokenPeriodUsage
	if cacheGetJSON(tokenPeriodCacheKey(tokenId, dayStart, weekStart), &usage) {
		return usage, true
	}
	return tokenPeriodUsage{}, false
}

func storeTokenPeriodCache(tokenId int, dayStart, weekStart int64, usage tokenPeriodUsage) {
	cacheSetJSON(tokenPeriodCacheKey(tokenId, dayStart, weekStart), usage)
}

// sumTokenPeriodUsage 一条 SQL 同时算日窗与周窗：
// 外层按周窗 + token 集合 + type 过滤，日窗用 CASE 在聚合里筛。
// 替代原来「日窗、周窗各扫一次」的两条查询。
func sumTokenPeriodUsage(tokenIds []int, dayStart, dayEnd, weekStart, weekEnd int64) (map[int]tokenPeriodUsage, error) {
	usages := make(map[int]tokenPeriodUsage, len(tokenIds))
	if len(tokenIds) == 0 || LOG_DB == nil {
		return usages, nil
	}
	type tokenPeriodRow struct {
		TokenId int   `gorm:"column:token_id"`
		Daily   int64 `gorm:"column:daily"`
		Weekly  int64 `gorm:"column:weekly"`
	}
	var rows []tokenPeriodRow
	// 日窗必须两端都限定：外层是周窗，只给下界的话同周「明天」的消费会算进今天。
	err := LOG_DB.Model(&Log{}).
		Select("token_id, COALESCE(SUM(CASE WHEN created_at >= ? AND created_at < ? THEN quota ELSE 0 END), 0) AS daily, COALESCE(SUM(quota), 0) AS weekly", dayStart, dayEnd).
		Where("token_id IN ? AND type = ? AND created_at >= ? AND created_at < ?", tokenIds, LogTypeConsume, weekStart, weekEnd).
		Group("token_id").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		usages[row.TokenId] = tokenPeriodUsage{Daily: int(row.Daily), Weekly: int(row.Weekly)}
	}
	return usages, nil
}

func GetTokenPeriodUsageMap(tokenIds []int, now time.Time) (map[int]int, map[int]int, error) {
	dailyUsedMap := make(map[int]int, len(tokenIds))
	weeklyUsedMap := make(map[int]int, len(tokenIds))
	if len(tokenIds) == 0 || LOG_DB == nil {
		return dailyUsedMap, weeklyUsedMap, nil
	}

	dayStart, dayEnd := tokenDayWindowRange(now)
	weekStart, weekEnd := tokenWeekWindowRange(now)

	misses := make([]int, 0, len(tokenIds))
	for _, tokenId := range tokenIds {
		if tokenId <= 0 {
			continue
		}
		if usage, ok := loadTokenPeriodCache(tokenId, dayStart, weekStart); ok {
			dailyUsedMap[tokenId] = usage.Daily
			weeklyUsedMap[tokenId] = usage.Weekly
			continue
		}
		misses = append(misses, tokenId)
	}
	if len(misses) == 0 {
		return dailyUsedMap, weeklyUsedMap, nil
	}

	// 同一批 miss 只让一个请求去打库，其余等它的结果。
	groupKey := fmt.Sprintf("tok:period:%d:%d:%v", dayStart, weekStart, misses)
	loaded, err, _ := tokenPeriodGroup.Do(groupKey, func() (any, error) {
		return sumTokenPeriodUsage(misses, dayStart, dayEnd, weekStart, weekEnd)
	})
	if err != nil {
		return nil, nil, err
	}
	usages, _ := loaded.(map[int]tokenPeriodUsage)

	for _, tokenId := range misses {
		usage := usages[tokenId]
		dailyUsedMap[tokenId] = usage.Daily
		weeklyUsedMap[tokenId] = usage.Weekly
		// 没有记录也缓存成 0，否则空闲令牌每次都会打库。
		storeTokenPeriodCache(tokenId, dayStart, weekStart, usage)
	}
	return dailyUsedMap, weeklyUsedMap, nil
}

// InvalidateUserTokensCache 清理指定用户所有令牌在 Redis 中的缓存，
// 配合 InvalidateUserCache 使用，可在用户被禁用/删除时立即阻断其令牌的请求。
// 下一次请求将从数据库重新加载令牌及用户状态，从而立即识别出被禁用的用户。
func InvalidateUserTokensCache(userId int) error {
	if !common.RedisEnabled {
		return nil
	}
	if userId <= 0 {
		return errors.New("userId 无效")
	}
	var tokens []Token
	if err := DB.Unscoped().
		Select("id", commonKeyCol).
		Where("user_id = ?", userId).
		Find(&tokens).Error; err != nil {
		return err
	}
	return invalidateTokensCache(tokens)
}

func invalidateTokensCache(tokens []Token) error {
	if !common.RedisEnabled {
		return nil
	}
	var firstErr error
	for _, t := range tokens {
		if t.Key == "" {
			continue
		}
		if err := cacheDeleteToken(t.Key); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
