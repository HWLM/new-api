package model

import (
	"time"
)

// DistillJevCall 是一次**真实**调用 Jev 判定服务的流水。
//
// 为什么要单独一张表而不是塞进命中记录：
//   - 命中小表只记「判中了」的那几条；运营要看的却是「到底调了多少次、每次
//     为什么失败」，未命中与失败的调用只有这里能看到；
//   - 失败（超时、HTTP 错误、解析失败）也记一行，否则排查「检定服务是不是挂了
//     或者密钥错了」时无从下手；
//   - 去重跳过的那次**不算调用**，不写行（规格：去重只省 Jev 调用）。
//
// 与 distill_detect_hits 的关系：调用成功且命中时两边各有一条，用 user_id +
// request_id + 时间对得上；这里只管「调用本身」。
type DistillJevCall struct {
	Id int64 `json:"id" gorm:"primaryKey;autoIncrement"`
	// UserId 被检测的用户（不是操作者）。
	UserId    int    `json:"user_id" gorm:"index:idx_distill_jev_calls_user_time,priority:1"`
	// TokenId 被检测请求所用令牌（API key）的 id；0 = 老数据 / 无令牌维度。
	TokenId   int    `json:"token_id" gorm:"default:0;index:idx_distill_jev_calls_token_time,priority:1"`
	RequestId string `json:"request_id" gorm:"type:varchar(64);index"`
	Model     string `json:"model" gorm:"type:varchar(128)"`
	ChannelId int    `json:"channel_id"`
	// Rpm 发这次判定时，该用户当前分钟的请求计数（激活阈值的判定依据）。
	Rpm int `json:"rpm"`
	// Outcome 调用结果：success / http_error / timeout / network_error / parse_error。
	Outcome string `json:"outcome" gorm:"type:varchar(32);index"`
	// HttpStatus 判定服务的 HTTP 状态码；没拿到响应（超时/网络错误）时为 0。
	HttpStatus int `json:"http_status"`
	// Score 判定服务给出的最高分；只有 success 才有值，其余为 NULL。
	Score *float64 `json:"score"`
	// Threshold 当时的命中阈值（缺省 0.60），失败记录也写，便于对照。
	Threshold float64 `json:"threshold"`
	// DurationMs 这次调用的耗时（毫秒）。
	DurationMs int64 `json:"duration_ms"`
	// Error 失败时的错误摘要；成功时为空。
	Error string `json:"error" gorm:"type:varchar(500)"`

	// ── Jev 检测成本（只有响应里带 usage 的调用才有值；失败与老记录为 NULL）──
	// JevModel 判定服务响应里的 model（实际版本，如 jev-1.14.0），区别于上面
	// 被检测请求的 Model。只用于审计，不参与计价（官方价格不分版本）。
	JevModel string `json:"jev_model" gorm:"type:varchar(64)"`
	// InputTokens / OutputTokens 来自响应 usage.input_tokens / usage.output_tokens。
	InputTokens  *int `json:"input_tokens"`
	OutputTokens *int `json:"output_tokens"`
	// CostUsd 本次调用花费（USD），写入时按当时单价算好，改价不影响历史。
	CostUsd *float64 `json:"cost_usd"`
	// InputPrice / OutputPrice 计价时使用的单价快照（USD / 百万 token）。
	InputPrice  *float64 `json:"input_price"`
	OutputPrice *float64 `json:"output_price"`
	// CreatedAt 调用发生的时刻（调用开始时间）。
	// 单独的 idx_distill_jev_calls_created_at：页面默认只按时间筛选（不带用户），
	// 用不上 (user_id, created_at) 组合索引；过期清理也按它找行。
	// 生产 PG 由 docs/migrations 用 CREATE INDEX CONCURRENTLY 预先建好（不锁表），
	// 索引名与这里一致，AutoMigrate 发现已存在就不会再建。
	CreatedAt time.Time `json:"created_at" gorm:"index:idx_distill_jev_calls_user_time,priority:2;index:idx_distill_jev_calls_created_at;index:idx_distill_jev_calls_token_time,priority:2"`
}

func (DistillJevCall) TableName() string {
	return "distill_jev_calls"
}

// DistillJevCallUsernames 一次查出这一页涉及的用户名（user_id → username）。
// 列表每页最多 200 行，逐行查用户会变成最多 200 次查询；这里合成一次 IN 查询。
// 已删除的用户查不到，调用方显示为「-」。
func DistillJevCallUsernames(userIDs []int) (map[int]string, error) {
	return getUsernamesByIds(userIDs)
}

// DeleteDistillJevCallsBefore 删除 before 之前的调用记录，单批最多 batchSize 行，
// 返回本批实际删除的行数。调用方循环调用，直到返回值小于 batchSize。
//
// ⛔ 分批删除：一次删几十万行会长时间持有行锁、产生大量 WAL / 表膨胀。
// 用「先选一批 id、再按 id 删」的子查询写法，SQLite / MySQL / PostgreSQL 通用
// （DELETE ... LIMIT 只有 MySQL 支持）。MySQL 不允许在 DELETE 的子查询里直接引用
// 目标表，所以子查询外再包一层派生表。
//
// ⛔ 按 created_at 排序取批，走 idx_distill_jev_calls_created_at 直接定位最旧的行；
// 不按 id 排序 —— 那要求 id 与时间同向增长，不成立时每批都要先扫过大量未过期行。
func DeleteDistillJevCallsBefore(before time.Time, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = 5000
	}
	ids := DB.Model(&DistillJevCall{}).
		Select("id").
		Where("created_at < ?", before).
		Order("created_at").
		Limit(batchSize)
	wrapped := DB.Table("(?) AS expired", ids).Select("id")
	result := DB.Where("id IN (?)", wrapped).Delete(&DistillJevCall{})
	return result.RowsAffected, result.Error
}
