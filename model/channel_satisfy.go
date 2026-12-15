package model

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

func IsChannelEnabledForGroupModel(group string, modelName string, channelID int, v4 bool) bool {
	ok, _ := IsChannelEnabledForGroupModelE(group, modelName, channelID, v4)
	return ok
}

// IsChannelEnabledForGroupModelE 与 IsChannelEnabledForGroupModel 相同，但把 v4 路由
// 查询的数据库错误如实返回，调用方可以区分「无权限」与「查询失败」。
func IsChannelEnabledForGroupModelE(group string, modelName string, channelID int, v4 bool) (bool, error) {
	if group == "" || modelName == "" || channelID <= 0 {
		return false, nil
	}
	if v4 {
		models := []string{modelName}
		if normalized := ratio_setting.FormatMatchingModelName(modelName); normalized != "" && normalized != modelName {
			models = append(models, normalized)
		}
		for _, candidate := range models {
			if common.MemoryCacheEnabled {
				channels, err := v4RoutingCandidates(group, candidate)
				if err != nil {
					return false, err
				}
				for _, channel := range channels {
					if channel.Id == channelID {
						return true, nil
					}
				}
				continue
			}
			ok, err := hasRoutingAbilityE(group, candidate, channelID, v4)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
		return false, nil
	}
	if !common.MemoryCacheEnabled {
		return isChannelEnabledForGroupModelDBE(group, modelName, channelID, v4)
	}

	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	if group2model2channels == nil {
		return false, nil
	}

	if isChannelIDInList(group2model2channels[group][modelName], channelID) {
		return true, nil
	}
	normalized := ratio_setting.FormatMatchingModelName(modelName)
	if normalized != "" && normalized != modelName {
		return isChannelIDInList(group2model2channels[group][normalized], channelID), nil
	}
	return false, nil
}

func isChannelEnabledForGroupModelDBE(group string, modelName string, channelID int, v4 bool) (bool, error) {
	ok, err := hasRoutingAbilityE(group, modelName, channelID, v4)
	if err != nil || ok {
		return ok, err
	}
	normalized := ratio_setting.FormatMatchingModelName(modelName)
	if normalized == "" || normalized == modelName {
		return false, nil
	}
	return hasRoutingAbilityE(group, normalized, channelID, v4)
}

func hasRoutingAbilityE(group, modelName string, channelID int, v4 bool) (bool, error) {
	var count int64
	err := scopeRoutingAbilities(DB.Model(&Ability{}), v4).
		Where("abilities."+commonGroupCol+" = ? AND abilities.channel_id = ? AND abilities.enabled = ? AND abilities.model = ?", group, channelID, true, modelName).
		Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func isChannelIDInList(list []int, channelID int) bool {
	for _, id := range list {
		if id == channelID {
			return true
		}
	}
	return false
}
