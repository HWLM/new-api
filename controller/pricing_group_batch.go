package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

// BatchUpdateLegacyGroupOptions atomically persists the legacy group
// configuration snapshots sent by the client, without triggering per-option
// v4 synchronization.
func BatchUpdateLegacyGroupOptions(c *gin.Context) {
	// 用原始 JSON 解析，需要区分三种情况：
	//   - 字段缺省：本次不改这一项（只提交真正改过的项，避免把长开页面里的
	//     旧值整批写回、覆盖别人的修改）；
	//   - 显式 null / 非字符串：类型混淆，必须 400，不能当成「缺省」放过；
	//   - 字符串：正常值。
	// 直接解成 *string 会把前两种混成同一个 nil，等于放过类型混淆。
	var raw map[string]json.RawMessage
	if err := common.DecodeJson(c.Request.Body, &raw); err != nil {
		// 解析错误里带的是请求体片段：只进日志，不回前端。
		common.SysError("decode legacy group batch request failed: " + err.Error())
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": i18n.T(c, i18n.MsgInvalidParams)})
		return
	}
	pick := func(key string) (string, bool, bool) {
		value, present := raw[key]
		if !present {
			return "", false, true
		}
		trimmed := bytes.TrimSpace(value)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return "", false, false
		}
		var text string
		if err := common.Unmarshal(trimmed, &text); err != nil {
			return "", false, false
		}
		return text, true, true
	}

	// 每个字段的校验与落库键：分组倍率、可选分组、充值倍率、可见集。
	specs := []struct {
		requestKey string
		optionKey  string
		validate   func(string) error
	}{
		{"GroupRatio", "GroupRatio", ratio_setting.CheckGroupRatio},
		{"UserUsableGroups", "UserUsableGroups", func(value string) error {
			var usableGroups map[string]string
			return common.UnmarshalJsonStr(value, &usableGroups)
		}},
		{"TopupGroupRatio", "TopupGroupRatio", func(value string) error {
			var topupRatios map[string]float64
			if err := common.UnmarshalJsonStr(value, &topupRatios); err != nil {
				return err
			}
			// 与用户分组设置入口同口径：(0, 100]。两个入口写的是同一个
			// TopupGroupRatio，只在一处校验会让另一处写进 0 / 负数，
			// 充值时按 0 倍率算出免费充值。
			for group, ratio := range topupRatios {
				if _, err := parseTopupRatioChange(json.RawMessage(strconv.FormatFloat(ratio, 'g', -1, 64))); err != nil {
					return fmt.Errorf("%s: %s", group, pricingGroupErrorMessage(c, err))
				}
			}
			return nil
		}},
		{"UserGroupVisibleGroups", "group_ratio_setting.user_group_visible_groups", ratio_setting.CheckUserGroupVisibleGroups},
	}

	values := make(map[string]string, len(specs))
	for _, spec := range specs {
		value, present, ok := pick(spec.requestKey)
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": i18n.T(c, i18n.MsgInvalidParams)})
			return
		}
		if !present {
			continue
		}
		if err := spec.validate(value); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": err.Error()})
			return
		}
		values[spec.optionKey] = value
	}
	if len(values) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": i18n.T(c, i18n.MsgInvalidParams)})
		return
	}

	// 与单键保存共用同一入口：切读后旧配置冻结，未切读时同步定价分组与用户授权。
	err := service.UpdateLegacyPricingOptionsBulk(values, model.PricingGroupAuditOperator{
		Id: c.GetInt("id"), Username: c.GetString("username"),
	})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, service.ErrLegacyPricingFrozen) {
			status = http.StatusForbidden
		}
		c.JSON(status, gin.H{"success": false, "message": pricingGroupErrorMessage(c, err)})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		// 四项旧配置已落库，但用户授权在后台分批重建：前端据此提示「重建中」。
		"sync_pending": service.LegacyGrantSyncPending(),
	})
}
