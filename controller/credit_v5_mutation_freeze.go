package controller

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

// creditV5MutationFreezeState 是管理端"授信写开关"按钮读取/写入的状态。
type creditV5MutationFreezeState struct {
	Frozen bool `json:"frozen"`
}

// GetCreditV5MutationFreeze 返回当前是否处于授信 v5 迁移冻结窗口。
func GetCreditV5MutationFreeze(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    creditV5MutationFreezeState{Frozen: model.CreditV5MutationsFrozen()},
	})
}

// SetCreditV5MutationFreeze 是管理端按钮的写入口：true 冻结，false 解除。
// 走 options.credit_v5_mutation_frozen；所有实例的写入口直接读 DB，所以立即生效。
func SetCreditV5MutationFreeze(c *gin.Context) {
	var req struct {
		Frozen *bool `json:"frozen"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil || req.Frozen == nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	value := "false"
	if *req.Frozen {
		value = "true"
	}
	if err := model.UpdateOption(model.CreditV5MutationFrozenOptionKey, value); err != nil {
		common.ApiError(c, err)
		return
	}
	recordManageAudit(c, "credit.v5.mutation_freeze", map[string]interface{}{
		"frozen": *req.Frozen,
	})
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    creditV5MutationFreezeState{Frozen: *req.Frozen},
	})
}
