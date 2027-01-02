package controller

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func decodeCursorPagingSupported(t *testing.T, body []byte) bool {
	t.Helper()
	var response struct {
		Success bool `json:"success"`
		Data    struct {
			CursorPagingSupported bool `json:"cursor_paging_supported"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(body, &response))
	require.True(t, response.Success)
	return response.Data.CursorPagingSupported
}

// 旧分页与游标分页两个响应路径都必须附带 cursor_paging_supported 能力标识。
func TestLogListResponsesExposeCursorPagingCapability(t *testing.T) {
	prev := common.LogDatabaseType()
	t.Cleanup(func() { common.SetLogDatabaseType(prev) })
	gin.SetMode(gin.TestMode)

	for _, tc := range []struct {
		name   string
		dbType common.DatabaseType
		want   bool
	}{
		{"postgres", common.DatabaseTypePostgreSQL, true},
		{"clickhouse", common.DatabaseTypeClickHouse, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			common.SetLogDatabaseType(tc.dbType)

			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			respondUserLogs(c, &common.PageInfo{Page: 1, PageSize: 10}, []*model.Log{})
			assert.Equal(t, tc.want, decodeCursorPagingSupported(t, recorder.Body.Bytes()))

			cursorRecorder := httptest.NewRecorder()
			cursorCtx, _ := gin.CreateTestContext(cursorRecorder)
			respondUserLogsCursor(cursorCtx, &model.LogListPage{Total: 0, Items: []*model.Log{}},
				&common.PageInfo{Page: 1, PageSize: 10})
			assert.Equal(t, tc.want, decodeCursorPagingSupported(t, cursorRecorder.Body.Bytes()))
		})
	}
}
