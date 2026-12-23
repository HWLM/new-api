package controller

import (
	"fmt"
	"math"
	"net/http"
	"sort"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type creditConfirmationVersion struct {
	Count int64 `json:"count"`
	MaxID int   `json:"max_id"`
}

type creditConfirmationRow struct {
	UserID         int     `json:"user_id"`
	TotalCredit    float64 `json:"total_credit"`
	TotalRepayment float64 `json:"total_repayment"`
	Outstanding    float64 `json:"outstanding"`
	Excess         float64 `json:"excess"`
	Disputed       bool    `json:"disputed"`
	Confirmed      bool    `json:"confirmed"`
}

// 清单只读取小型业务流水，不读取 logs；历史净额不是历史真实分轮还原。
func creditConfirmationList(tx *gorm.DB) (creditConfirmationVersion, []creditConfirmationRow, error) {
	var version creditConfirmationVersion
	if err := tx.Model(&model.CreditRecord{}).Select("COUNT(*) AS count, COALESCE(MAX(id), 0) AS max_id").Scan(&version).Error; err != nil {
		return version, nil, err
	}
	var records []model.CreditRecord
	if err := tx.Order("created_at, id").Find(&records).Error; err != nil {
		return version, nil, err
	}
	rows := make(map[int]*creditConfirmationRow)
	running := make(map[int]float64)
	// 记录每次正向授信到达前的最低 running，循环后与清零共用同一相对容差判定是否 cross。
	minRunningAtCredit := make(map[int]float64)
	hasCreditArrival := make(map[int]bool)
	for _, record := range records {
		row := rows[record.UserId]
		if row == nil {
			row = &creditConfirmationRow{UserID: record.UserId}
			rows[record.UserId] = row
		}
		if record.CycleNo > 0 {
			row.Confirmed = true
		}
		if record.CycleNo != 0 {
			continue
		}
		switch record.Type {
		case model.CreditRecordTypeCredit:
			if record.Amount > 0 {
				if prior, seen := minRunningAtCredit[record.UserId]; !seen || running[record.UserId] < prior {
					minRunningAtCredit[record.UserId] = running[record.UserId]
				}
				hasCreditArrival[record.UserId] = true
			}
			row.TotalCredit += record.Amount
			running[record.UserId] += record.Amount
		case model.CreditRecordTypeRepayment:
			row.TotalRepayment += record.Amount
			running[record.UserId] -= record.Amount
		}
	}
	result := make([]creditConfirmationRow, 0, len(rows))
	for _, row := range rows {
		row.Outstanding = row.TotalCredit - row.TotalRepayment
		tolerance := creditConfirmationTolerance(row.TotalCredit, row.TotalRepayment)
		if math.Abs(row.Outstanding) <= tolerance {
			row.Outstanding = 0
		}
		if row.Outstanding < 0 {
			row.Excess = -row.Outstanding
		}
		crossed := hasCreditArrival[row.UserID] && minRunningAtCredit[row.UserID] < -tolerance
		row.Disputed = crossed && row.Outstanding > 0
		result = append(result, *row)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].UserID < result[j].UserID })
	return version, result, nil
}

// creditConfirmationTolerance 历史确认按金额量级取相对容差，吸收大额多笔浮点累计误差；
// crossed 判定与 Outstanding 清零共用该容差。
func creditConfirmationTolerance(totalCredit, totalRepayment float64) float64 {
	return math.Max(creditAmountTolerance, 1e-12*math.Max(math.Abs(totalCredit), math.Abs(totalRepayment)))
}

func creditConfirmationOption(tx *gorm.DB, key, value string) error {
	return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "key"}}, DoUpdates: clause.AssignmentColumns([]string{"value"})}).Create(&model.Option{Key: key, Value: value}).Error
}

// creditConfirmationError 返回稳定业务码，供确认面板区分“版本真变化”与其他业务拒绝。
func creditConfirmationError(code, message string) error {
	return &creditWriteError{http.StatusConflict, code, message}
}

func creditConfirmationConflict(message string) error {
	return creditConfirmationError("CREDIT_CONFIRMATION_VERSION_CONFLICT", message)
}

// creditConfirmationStateReadOnly 只读读取确认状态：不创建默认 Option 行、不加行锁；
// 缺省按未启用，非法状态返回错误（失败关闭，不误放行）。
func creditConfirmationStateReadOnly(db *gorm.DB) (enabled bool, disputed []int, version string, err error) {
	var options []model.Option
	if err = db.Where(map[string]interface{}{"key": []string{"credit_v4_enabled", "credit_fill_version", "credit_v4_disputed_user_ids"}}).Find(&options).Error; err != nil {
		return
	}
	for _, row := range options {
		switch row.Key {
		case "credit_v4_enabled":
			switch row.Value {
			case "true":
				enabled = true
			case "false", "":
			default:
				err = fmt.Errorf("invalid credit_v4_enabled state")
				return
			}
		case "credit_fill_version":
			version = row.Value
		case "credit_v4_disputed_user_ids":
			if row.Value != "" {
				if err = common.UnmarshalJsonStr(row.Value, &disputed); err != nil {
					return
				}
			}
		}
	}
	return
}

func GetCreditConfirmation(c *gin.Context) {
	var version creditConfirmationVersion
	var rows []creditConfirmationRow
	var enabled bool
	var frozen bool
	var stored string
	// 只读查询：不写默认 Option 行、不开写事务/行锁；缺省按未启用，非法值失败关闭。
	var err error
	enabled, _, stored, err = creditConfirmationStateReadOnly(model.DB)
	if err == nil {
		version, rows, err = creditConfirmationList(model.DB)
	}
	if err != nil {
		writeCreditMutationError(c, err)
		return
	}
	frozen = !enabled && stored != ""
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"version": version, "rows": rows, "enabled": enabled, "frozen": frozen}})
}

func FreezeCreditConfirmation(c *gin.Context) {
	var version creditConfirmationVersion
	err := model.RunCreditConfirmationTransaction(func(tx *gorm.DB) error {
		enabled, _, _, err := model.CreditConfirmationState(tx)
		if err != nil {
			return err
		}
		if enabled {
			return &creditWriteError{http.StatusConflict, "CREDIT_CONFIRMATION_ENABLED", "授信已启用，不可重新冻结历史确认"}
		}
		var rows []creditConfirmationRow
		version, rows, err = creditConfirmationList(tx)
		if err != nil {
			return err
		}
		disputed := make([]int, 0)
		for _, row := range rows {
			if row.Disputed {
				disputed = append(disputed, row.UserID)
			}
		}
		data, err := common.Marshal(version)
		if err != nil {
			return err
		}
		ids, err := common.Marshal(disputed)
		if err != nil {
			return err
		}
		if err := creditConfirmationOption(tx, "credit_v4_enabled", "false"); err != nil {
			return err
		}
		if err := creditConfirmationOption(tx, "credit_fill_version", string(data)); err != nil {
			return err
		}
		return creditConfirmationOption(tx, "credit_v4_disputed_user_ids", string(ids))
	})
	if err != nil {
		writeCreditMutationError(c, err)
		return
	}
	recordManageAudit(c, "credit.confirmation.freeze", map[string]interface{}{"version": version})
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"version": version}})
}

func ConfirmCreditConfirmation(c *gin.Context) {
	var req struct {
		Version *creditConfirmationVersion `json:"version"`
		UserIDs []int                      `json:"user_ids"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil || req.Version == nil || len(req.UserIDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "version 与 user_ids 必填"})
		return
	}
	ids := make(map[int]bool, len(req.UserIDs))
	for _, id := range req.UserIDs {
		if id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "user_ids 无效"})
			return
		}
		ids[id] = true
	}
	err := model.RunCreditConfirmationTransaction(func(tx *gorm.DB) error {
		enabled, disputed, stored, err := model.CreditConfirmationState(tx)
		if err != nil {
			return err
		}
		if enabled {
			return creditConfirmationError("CREDIT_CONFIRMATION_ENABLED", "授信已启用，不可确认历史")
		}
		var snapshot creditConfirmationVersion
		if stored == "" {
			return creditConfirmationError("CREDIT_CONFIRMATION_NOT_FROZEN", "请先生成冻结快照")
		}
		if err := common.UnmarshalJsonStr(stored, &snapshot); err != nil {
			return err
		}
		current, rows, err := creditConfirmationList(tx)
		if err != nil {
			return err
		}
		if current != snapshot || *req.Version != snapshot {
			return creditConfirmationConflict("历史清单版本变化，请重新核对")
		}
		known := make(map[int]creditConfirmationRow, len(rows))
		for _, row := range rows {
			known[row.UserID] = row
		}
		for _, id := range disputed {
			if ids[id] {
				return creditConfirmationError("CREDIT_CONFIRMATION_DISPUTED", "争议客户历史待核对，不可批量确认")
			}
		}
		for id := range ids {
			row, ok := known[id]
			if !ok {
				return &creditWriteError{http.StatusBadRequest, "CREDIT_CONFIRMATION_INVALID_USER", "清单中不存在该客户"}
			}
			if row.Disputed {
				return creditConfirmationError("CREDIT_CONFIRMATION_DISPUTED", "争议客户历史待核对，不可批量确认")
			}
			if row.Confirmed {
				continue
			}
			if err := tx.Model(&model.CreditRecord{}).Where("user_id = ? AND cycle_no = 0 AND id <= ?", id, snapshot.MaxID).Update("cycle_no", 1).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		writeCreditMutationError(c, err)
		return
	}
	recordManageAudit(c, "credit.confirmation.confirm", map[string]interface{}{"version": req.Version, "user_ids": req.UserIDs})
	c.JSON(http.StatusOK, gin.H{"success": true})
}

func EnableCreditConfirmation(c *gin.Context) {
	// 在任何主库状态改变前拒绝不支持的日志部署，不默认降级。
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "code": "CREDIT_CH_UNSUPPORTED", "message": "CH 不支持授信快照，需另行方案"})
		return
	}
	err := model.RunCreditConfirmationTransaction(func(tx *gorm.DB) error {
		enabled, disputed, stored, err := model.CreditConfirmationState(tx)
		if err != nil {
			return err
		}
		if enabled {
			return nil
		}
		if stored == "" {
			return creditConfirmationError("CREDIT_CONFIRMATION_NOT_FROZEN", "历史核对未完成")
		}
		var snapshot creditConfirmationVersion
		if err := common.UnmarshalJsonStr(stored, &snapshot); err != nil {
			return err
		}
		current, rows, err := creditConfirmationList(tx)
		if err != nil {
			return err
		}
		if current != snapshot {
			return creditConfirmationConflict("历史清单版本变化，禁止启用")
		}
		excluded := make(map[int]bool, len(disputed))
		for _, id := range disputed {
			excluded[id] = true
		}
		for _, row := range rows {
			if row.Disputed && !excluded[row.UserID] {
				return creditConfirmationError("CREDIT_CONFIRMATION_DISPUTED", "争议客户未隔离")
			}
			if !row.Confirmed && !excluded[row.UserID] {
				return creditConfirmationError("CREDIT_CONFIRMATION_UNCONFIRMED", fmt.Sprintf("客户 %d 历史尚未确认", row.UserID))
			}
		}
		return creditConfirmationOption(tx, "credit_v4_enabled", "true")
	})
	if err != nil {
		writeCreditMutationError(c, err)
		return
	}
	recordManageAudit(c, "credit.confirmation.enable", nil)
	c.JSON(http.StatusOK, gin.H{"success": true})
}
