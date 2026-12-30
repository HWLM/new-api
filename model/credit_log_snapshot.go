package model

// CreditLogSnapshot 将授信请求消耗绑定到请求发生时的轮次。
// 仅存于 LOG_DB，与对应日志同事务写入；不向大 logs 表加列或回填历史。
type CreditLogSnapshot struct {
	Id        int    `json:"id" gorm:"primaryKey"`
	LogId     int    `json:"log_id" gorm:"uniqueIndex:idx_credit_log_snapshot_log_id;not null"`
	RequestId string `json:"request_id" gorm:"type:varchar(64)"`
	UserId    int    `json:"user_id" gorm:"index:idx_credit_log_snapshot_user_created,priority:1"`
	CycleNo   int    `json:"cycle_no"`
	Quota     int    `json:"quota"`
	CreatedAt int64  `json:"created_at" gorm:"index:idx_credit_log_snapshot_user_created,priority:2;index:idx_credit_log_snapshot_created"`
}

func (CreditLogSnapshot) TableName() string {
	return "credit_log_snapshot"
}
