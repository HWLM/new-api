package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #14 PUT 省略 status：只改描述/倍率时，停用分组必须保持停用，不能被 normalize 静默启用。
func TestUpdatePricingGroupKeepsStatusWhenOmitted(t *testing.T) {
	db := setupPricingGroupControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.PricingGroup{}))
	require.NoError(t, db.Create(&model.PricingGroup{
		Id: 71, Name: "keep-disabled", DefaultRatio: 1, Status: model.PricingGroupStatusDisabled,
		Description: "before",
	}).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "id", Value: "71"}}
	c.Request = httptest.NewRequest(http.MethodPut, "/api/pricing_groups/71",
		strings.NewReader(`{"name":"keep-disabled","default_ratio":2,"description":"after"}`))
	UpdatePricingGroup(c)

	var response struct {
		Success bool `json:"success"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success, recorder.Body.String())

	var stored model.PricingGroup
	require.NoError(t, db.First(&stored, 71).Error)
	assert.Equal(t, model.PricingGroupStatusDisabled, stored.Status, "省略 status 不得把停用分组改回启用")
	assert.Equal(t, 2.0, stored.DefaultRatio)
	assert.Equal(t, "after", stored.Description)

	// 显式传 status 时才允许改状态。
	recorder = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "id", Value: "71"}}
	c.Request = httptest.NewRequest(http.MethodPut, "/api/pricing_groups/71",
		strings.NewReader(`{"name":"keep-disabled","default_ratio":2,"status":1}`))
	UpdatePricingGroup(c)
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success, recorder.Body.String())
	require.NoError(t, db.First(&stored, 71).Error)
	assert.Equal(t, model.PricingGroupStatusEnabled, stored.Status)
}
