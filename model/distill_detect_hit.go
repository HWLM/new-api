package model

import (
	"time"
)

// DistillDetectHit 是一条「蒸馏检测命中」流水。
//
// 为什么单独建表而不是塞进 logs：
//   - logs 是全量请求日志级别的大表，且有留存清理；命中是要拿去通知客户的
//     凭证，运营会按 request_id 反查，不能被日志清理带走。
//   - 命中量极小（一个用户一轮降级只记一条），单独建表后按用户/时间查询
//     可以直接走索引，不受 logs 体量影响。
//
// 与 logs 的关系：命中**不代替**正常请求日志，它只是一条旁路记录；运营拿到
// RequestId 之后仍然去 logs 看这次请求的完整上下文。
type DistillDetectHit struct {
	Id     int64 `json:"id" gorm:"primaryKey;autoIncrement"`
	UserId int   `json:"user_id" gorm:"index:idx_distill_hits_user_time,priority:1"`
	// TokenId 命中请求所用令牌（API key）的 id；0 = 老数据 / 无令牌维度。
	TokenId int `json:"token_id" gorm:"default:0;index:idx_distill_hits_token_time,priority:1"`
	// TokenName 令牌名**快照**：写入时定死，令牌改名/删除后仍显示判定当时
	// 的名字（与 question_results 同一哲学）。
	TokenName string `json:"token_name" gorm:"type:varchar(128);default:''"`
	// RequestId 是运营拿去通知客户的编号，与响应头 X-Oneapi-Request-Id 同值。
	RequestId string `json:"request_id" gorm:"type:varchar(64);index;not null"`
	Model     string `json:"model" gorm:"type:varchar(128)"`
	ChannelId int    `json:"channel_id"`
	// FallbackId 实际重导到的兜底渠道；0 = 未重导（观察模式，或兜底不可用）。
	FallbackId int `json:"fallback_id"`
	// Score 是四题里的最高分；命中即 >= 配置的阈值。
	Score float64 `json:"score"`
	// BankId 目前恒为 "train"（只迁移了「训练数据与评测」这一个题库）。
	BankId string `json:"bank_id" gorm:"type:varchar(32);not null"`
	// Categories 是四题逐题分数，JSON 文本；解析失败时留空，不影响主分数。
	Categories string `json:"categories" gorm:"type:text"`
	// QuestionResults 是逐题快照（规格 §18）：`[{id,name,score,hit}]`，JSON 文本。
	//
	// ⛔ 题名与 hit 都在**写入时**定死：题目以后改名/删除、阈值以后调整，
	// 历史记录仍然显示当时判定时看到的东西，不会被现在的配置改判。
	// 老行这一列为空，展示时用 Categories + 当前题库名兜底。
	QuestionResults string `json:"question_results" gorm:"type:text"`
	// DedupReused 这条命中是「复用前次判定」补记的（规格 §19）：同一正文在去重
	// 窗口内已经判过且命中，这次不再调 Jev，直接记一次确认命中。
	// ⛔ 去重只省 Jev 调用，不省命中计数 —— 否则反复发同一段蒸馏正文的用户
	// 永远凑不齐确认次数。
	DedupReused bool `json:"dedup_reused"`
	// DocChars 实际送判定的正文字符数，用于核对采样是否生效。
	DocChars int `json:"doc_chars"`
	// SampledAt 判定发生的时刻。
	SampledAt time.Time `json:"sampled_at" gorm:"index:idx_distill_hits_user_time,priority:2;index:idx_distill_hits_token_time,priority:2"`
	// DemoteUntil 本轮降级到期时刻；仅在非观察模式且确认数达到阈值时写入，观察模式恒为空。
	DemoteUntil *time.Time `json:"demote_until"`
	// AlertSent 管理员侧告警（TG/企微）是否已发出；发送失败保持 false，运营可对照日志排查。
	AlertSent bool `json:"alert_sent"`
	// AlertSentUser 用户侧告警（用户所选通知渠道）是否已发出；与 AlertSent 分开记录，便于审计
	// 「发给了谁、哪个渠道成败」。
	AlertSentUser bool `json:"alert_sent_user"`
	// AlertSentChannels 管理员侧实际发出告警的通道，逗号分隔（telegram,wecom）。
	AlertSentChannels string `json:"alert_sent_channels" gorm:"type:varchar(64)"`
	// AlertSentUserChannel 用户侧实际发出告警的通道（email/webhook/bark/gotify/feishu/dingtalk）。
	AlertSentUserChannel string `json:"alert_sent_user_channel" gorm:"type:varchar(16)"`
}

func (DistillDetectHit) TableName() string {
	return "distill_detect_hits"
}
