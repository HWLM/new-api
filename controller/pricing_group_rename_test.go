package controller

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdatePricingGroupControllerReportsRenameAudit(t *testing.T) {
	db := setupPricingGroupControllerTestDB(t)
	require.NoError(t, i18n.Init())
	previousMemoryCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = false
	t.Cleanup(func() {
		common.MemoryCacheEnabled = previousMemoryCache
		model.InvalidatePricingGroupCaches()
	})
	previousV4 := pricing_group_setting.IsPricingGroupV2ReadEnabled()
	pricing_group_setting.SetPricingGroupV2ReadEnabled(false)
	t.Cleanup(func() { pricing_group_setting.SetPricingGroupV2ReadEnabled(previousV4) })
	model.InvalidatePricingGroupCaches()

	require.NoError(t, db.AutoMigrate(
		&model.PricingGroup{}, &model.UserPricingGroup{},
		&model.Channel{}, &model.Ability{}, &model.Token{}, &model.Log{},
	))
	operator := model.User{
		Id: 1, Username: "rename-operator", AffCode: "rename-operator-aff", Role: common.RoleRootUser,
		Group: "default", GroupRateLimits: `{"controller-old":{"limit":3}}`,
	}
	require.NoError(t, db.Create(&operator).Error)
	require.NoError(t, db.Create(&model.PricingGroup{
		Name: "controller-old", DefaultRatio: 1, Status: model.PricingGroupStatusEnabled, UserSelectable: true,
	}).Error)
	channel := model.Channel{Name: "controller-channel", Group: "controller-old", Models: "m1", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(&channel).Error)
	require.NoError(t, channel.AddAbilities(db))
	token := model.Token{
		UserId: operator.Id, Name: "controller-token", Key: "controller-token-key",
		Status: common.TokenStatusEnabled, Group: "controller-old", FixedPricingGroups: true,
	}
	require.NoError(t, db.Create(&token).Error)

	body := `{"name":"controller-new","default_ratio":1}`
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "id", Value: "1"}}
	c.Set("id", operator.Id)
	c.Set("username", operator.Username)
	c.Set("role", operator.Role)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	UpdatePricingGroup(c)

	var response struct {
		Success bool               `json:"success"`
		Message string             `json:"message"`
		Data    model.PricingGroup `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response), recorder.Body.String())
	require.True(t, response.Success, response.Message)
	assert.Equal(t, "controller-new", response.Data.Name)

	var storedChannel model.Channel
	require.NoError(t, db.First(&storedChannel, channel.Id).Error)
	assert.Equal(t, "controller-new", storedChannel.Group)
	var storedToken model.Token
	require.NoError(t, db.First(&storedToken, token.Id).Error)
	assert.Equal(t, "controller-new", storedToken.Group)

	var logs []model.Log
	require.NoError(t, db.Where("user_id = ? AND type = ?", operator.Id, model.LogTypeManage).
		Order("id DESC").Find(&logs).Error)
	require.NotEmpty(t, logs)
	var other map[string]any
	require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
	op, ok := other["op"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "pricing_group.update", op["action"])
	params, ok := op["params"].(map[string]any)
	require.True(t, ok)
	rename, ok := params["rename"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "controller-old", rename["old_name"])
	assert.Equal(t, "controller-new", rename["new_name"])
	assert.EqualValues(t, 1, rename["affected_channels"])
	assert.EqualValues(t, 1, rename["affected_tokens"])
	assert.EqualValues(t, 1, rename["affected_group_rate_limit_users"])
}

func TestUpdateChannelControllerUsesGroupBaseline(t *testing.T) {
	db := setupPricingGroupControllerTestDB(t)
	require.NoError(t, i18n.Init())
	previousMemoryCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = false
	t.Cleanup(func() { common.MemoryCacheEnabled = previousMemoryCache })
	previousV4 := pricing_group_setting.IsPricingGroupV2ReadEnabled()
	pricing_group_setting.SetPricingGroupV2ReadEnabled(false)
	t.Cleanup(func() { pricing_group_setting.SetPricingGroupV2ReadEnabled(previousV4) })

	require.NoError(t, db.AutoMigrate(
		&model.PricingGroup{}, &model.Channel{}, &model.Ability{}, &model.Log{},
	))
	operator := model.User{Id: 2, Username: "channel-operator", AffCode: "channel-operator-aff", Role: common.RoleRootUser, Group: "default"}
	require.NoError(t, db.Create(&operator).Error)
	require.NoError(t, db.Create(&[]model.PricingGroup{
		{Name: "channel-new", DefaultRatio: 1, Status: model.PricingGroupStatusEnabled},
		{Name: "channel-third", DefaultRatio: 1, Status: model.PricingGroupStatusEnabled},
	}).Error)
	channel := model.Channel{Name: "controller-baseline", Group: "channel-new", Models: "m1", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(&channel).Error)
	require.NoError(t, channel.AddAbilities(db))

	update := func(body string) httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Set("id", operator.Id)
		c.Set("username", operator.Username)
		c.Set("role", operator.Role)
		c.Request = httptest.NewRequest(http.MethodPut, "/api/channel/", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		UpdateChannel(c)
		return *recorder
	}

	recorder := update(`{"id":` + strconv.Itoa(channel.Id) + `,"name":"saved-other-fields","group":"channel-old","group_baseline":"channel-old"}`)
	var response struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response), recorder.Body.String())
	require.True(t, response.Success, response.Message)
	var stored model.Channel
	require.NoError(t, db.First(&stored, channel.Id).Error)
	assert.Equal(t, "saved-other-fields", stored.Name)
	assert.Equal(t, "channel-new", stored.Group, "an untouched stale group must not overwrite the renamed group")

	recorder = update(`{"id":` + strconv.Itoa(channel.Id) + `,"name":"must-not-save","group":"channel-third","group_baseline":"channel-old"}`)
	response = struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}{}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response), recorder.Body.String())
	assert.False(t, response.Success)
	require.NoError(t, db.First(&stored, channel.Id).Error)
	assert.Equal(t, "saved-other-fields", stored.Name)
	assert.Equal(t, "channel-new", stored.Group)
}
