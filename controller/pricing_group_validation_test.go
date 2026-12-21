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

func TestPricingGroupRejectsUnroutableNames(t *testing.T) {
	require.NoError(t, i18n.Init())
	for _, name := range []string{"auto", "one,two", strings.Repeat("界", 65)} {
		for _, update := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/update-%t", name, update), func(t *testing.T) {
				db := setupPricingGroupControllerTestDB(t)
				require.NoError(t, db.AutoMigrate(&model.PricingGroup{}))
				require.NoError(t, db.Create(&model.PricingGroup{Id: 1, Name: "existing", DefaultRatio: 1}).Error)
				payload, err := common.Marshal(map[string]any{"name": name, "default_ratio": 1})
				require.NoError(t, err)
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Params = gin.Params{{Key: "id", Value: "1"}}
				c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(payload)))
				if update {
					UpdatePricingGroup(c)
				} else {
					CreatePricingGroup(c)
				}
				var response struct{ Success bool }
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
				assert.False(t, response.Success, recorder.Body.String())
				var groups []model.PricingGroup
				require.NoError(t, db.Find(&groups).Error)
				require.Len(t, groups, 1)
				assert.Equal(t, "existing", groups[0].Name)
			})
		}
	}
	for _, name := range []string{" Auto ", "normal", strings.Repeat("界", 64)} {
		req := pricingGroupUpsertRequest{Name: name, DefaultRatio: 1}
		require.NoError(t, req.normalize())
		assert.Equal(t, strings.TrimSpace(name), req.Name)
	}
}
