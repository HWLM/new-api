package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPricingGroupUserRoleBoundary(t *testing.T) {
	for _, endpoint := range []struct {
		name    string
		handler gin.HandlerFunc
		body    string
	}{
		{"read", GetUserPricingGroupsAdmin, ""},
		{"update", UpdateUserPricingGroupsAdmin, `{"version":0,"rows":[]}`},
		{"copy", CopyUserPricingGroupsAdmin, `{"source_user_id":5}`},
	} {
		for _, target := range []int{1, 3, 4} {
			t.Run(fmt.Sprintf("%s/target-%d", endpoint.name, target), func(t *testing.T) {
				db := setupPricingGroupControllerTestDB(t)
				require.NoError(t, db.AutoMigrate(&model.UserPricingGroup{}))
				for id, role := range map[int]int{1: common.RoleAdminUser, 3: common.RoleAdminUser, 4: common.RoleRootUser, 5: common.RoleCommonUser} {
					require.NoError(t, db.Create(&model.User{Id: id, Username: fmt.Sprintf("role-%d", id), AffCode: fmt.Sprintf("role-%d", id), Role: role}).Error)
				}
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Set("id", 1)
				c.Set("role", common.RoleAdminUser)
				c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(target)}}
				c.Request = httptest.NewRequest(http.MethodPut, "/", strings.NewReader(endpoint.body))
				endpoint.handler(c)
				var response struct {
					Success bool   `json:"success"`
					Message string `json:"message"`
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
				assert.False(t, response.Success, recorder.Body.String())
				assert.Equal(t, i18n.T(c, i18n.MsgUserNoPermissionSameLevel), response.Message)
				var user model.User
				require.NoError(t, db.First(&user, target).Error)
				assert.Zero(t, user.PricingGroupVersion)
			})
		}
	}
}

func TestPricingGroupBatchPreflightAndRootAccess(t *testing.T) {
	for _, role := range []int{common.RoleAdminUser, common.RoleRootUser} {
		t.Run(fmt.Sprint(role), func(t *testing.T) {
			db := setupPricingGroupControllerTestDB(t)
			model.InitColumnRefs()
			t.Cleanup(model.InitColumnRefs)
			require.NoError(t, db.AutoMigrate(&model.PricingGroup{}, &model.UserPricingGroup{}, &model.Log{}))
			model.InvalidatePricingGroupCaches()
			t.Cleanup(model.InvalidatePricingGroupCaches)
			for id, userRole := range map[int]int{1: common.RoleCommonUser, 2: common.RoleAdminUser, 3: common.RoleRootUser, 5: common.RoleCommonUser} {
				group := "targets"
				if id == 5 {
					group = "source"
				}
				require.NoError(t, db.Create(&model.User{Id: id, Username: fmt.Sprintf("batch-role-%d", id), AffCode: fmt.Sprintf("batch-role-%d", id), Group: group, Role: userRole}).Error)
			}
			require.NoError(t, db.Create(&model.PricingGroup{Name: "grant", DefaultRatio: 1, UserSelectable: true}).Error)
			require.NoError(t, db.Create(&model.UserPricingGroup{UserId: 5, GroupName: "grant", Visible: true}).Error)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Set("id", 3)
			c.Set("role", role)
			c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"source_user_id":5,"user_group":"targets"}`))
			BatchCopyUserPricingGroupsAdmin(c)
			var response struct {
				Success bool `json:"success"`
				Applied int  `json:"applied"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			assert.Equal(t, role == common.RoleRootUser, response.Success, recorder.Body.String())
			var count int64
			require.NoError(t, db.Model(&model.UserPricingGroup{}).Where("user_id IN ?", []int{1, 2, 3}).Count(&count).Error)
			if role == common.RoleRootUser {
				assert.EqualValues(t, 3, count)
				assert.Equal(t, 3, response.Applied)
			} else {
				assert.Zero(t, count)
			}
		})
	}
}

func TestPricingGroupCopyRejectsProtectedSource(t *testing.T) {
	for _, handler := range []struct {
		name  string
		serve gin.HandlerFunc
	}{
		{"copy", CopyUserPricingGroupsAdmin},
		{"batch", BatchCopyUserPricingGroupsAdmin},
	} {
		t.Run(handler.name, func(t *testing.T) {
			db := setupPricingGroupControllerTestDB(t)
			require.NoError(t, db.Create(&model.User{Id: 1, Username: "normal", AffCode: "normal", Role: common.RoleCommonUser}).Error)
			require.NoError(t, db.Create(&model.User{Id: 2, Username: "protected", AffCode: "protected", Role: common.RoleRootUser}).Error)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Set("role", common.RoleAdminUser)
			c.Params = gin.Params{{Key: "id", Value: "1"}}
			c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"source_user_id":2,"user_group":"default"}`))
			handler.serve(c)
			var response struct {
				Success bool   `json:"success"`
				Message string `json:"message"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			assert.False(t, response.Success, recorder.Body.String())
			assert.Equal(t, i18n.T(c, i18n.MsgUserNoPermissionSameLevel), response.Message)
		})
	}
}
