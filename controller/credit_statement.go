package controller

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

// GetCreditStatement 返回登录用户本人的授信账期（当前账期 + 历史各轮汇总）。
// GET /api/user/credit/statement（UserAuth，selfRoute）——只读、不受理任何参数，
// userId 只取登录身份，无法查询他人或全量数据。
func GetCreditStatement(c *gin.Context) {
	userId := c.GetInt("id")
	current, history, hasAny, err := model.GetCreditStatement(userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"current": current,
			"history": history,
			"has_any": hasAny,
		},
	})
}
