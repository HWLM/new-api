package relay

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// F-3（BUG-011 + BUG-019）测试B 独立复验（2026-12-21）：
// 源码序白盒 + marshalCreditSnapshot 契约 + Midjourney.CreditSnapshotJSON 字段/F-4 读取对齐。
// 真实 Midjourney 上游不可用，不做实机声明。

func fixF3FuncBody(t *testing.T, src, signature string) string {
	t.Helper()
	start := strings.Index(src, signature)
	require.GreaterOrEqual(t, start, 0, "missing function %s", signature)
	rest := src[start:]
	next := strings.Index(rest[len(signature):], "\nfunc ")
	if next >= 0 {
		return rest[:len(signature)+next]
	}
	return rest
}

func fixF3DeferBlock(t *testing.T, body string) string {
	t.Helper()
	start := strings.Index(body, "defer func() {")
	require.GreaterOrEqual(t, start, 0, "missing defer block")
	rest := body[start:]
	end := strings.Index(rest, "}()")
	require.Greater(t, end, 0, "missing defer terminator")
	return rest[:end+3]
}

func TestFixF3EnsureSnapshotBeforeHTTPAndDefersNoSnapshot(t *testing.T) {
	raw, err := os.ReadFile("mjproxy_handler.go")
	require.NoError(t, err)
	src := string(raw)

	cases := []struct {
		name       string
		signature  string
		ensureCall string
	}{
		{
			name:       "RelaySwapFace",
			signature:  "func RelaySwapFace(",
			ensureCall: "service.EnsureCreditSnapshot(c, info)",
		},
		{
			name:       "RelayMidjourneySubmit",
			signature:  "func RelayMidjourneySubmit(",
			ensureCall: "service.EnsureCreditSnapshot(c, relayInfo)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := fixF3FuncBody(t, src, tc.signature)
			require.Equal(t, 1, strings.Count(body, tc.ensureCall),
				"snapshot must be ensured exactly once in %s", tc.name)

			ensureIdx := strings.Index(body, tc.ensureCall)
			httpIdx := strings.Index(body, "service.DoMidjourneyHttpRequest(c, time.Second*60, fullRequestURL)")
			require.GreaterOrEqual(t, httpIdx, 0, "missing upstream HTTP call")
			assert.Less(t, ensureIdx, httpIdx, "EnsureCreditSnapshot must run before DoMidjourneyHttpRequest")

			deferBlock := fixF3DeferBlock(t, body)
			assert.NotContains(t, deferBlock, "EnsureCreditSnapshot", "defer must not capture snapshot")

			postIdx := strings.Index(body, "if err := service.PostConsumeQuota(")
			require.GreaterOrEqual(t, postIdx, 0, "missing PostConsumeQuota failure branch")
			afterPost := body[postIdx:]
			returnIdx := strings.Index(afterPost, "return")
			recordIdx := strings.Index(afterPost, "model.RecordConsumeLog(")
			userQuotaIdx := strings.Index(afterPost, "model.UpdateUserUsedQuotaAndRequestCount(")
			channelQuotaIdx := strings.Index(afterPost, "model.UpdateChannelUsedQuota(")
			require.Greater(t, returnIdx, 0, "PostConsumeQuota failure must return")
			require.Greater(t, recordIdx, 0, "consume log must exist")
			require.Greater(t, userQuotaIdx, 0, "used quota update must exist")
			require.Greater(t, channelQuotaIdx, 0, "channel quota update must exist")
			assert.Less(t, returnIdx, recordIdx, "failure must return before RecordConsumeLog")
			assert.Less(t, returnIdx, userQuotaIdx, "failure must return before UpdateUserUsedQuotaAndRequestCount")
			assert.Less(t, returnIdx, channelQuotaIdx, "failure must return before UpdateChannelUsedQuota")

			assert.Contains(t, body, "CreditSnapshotJSON: marshalCreditSnapshot(", "task creation must persist snapshot")
		})
	}
}

func TestFixF3MarshalCreditSnapshotContract(t *testing.T) {
	assert.Equal(t, "", marshalCreditSnapshot(nil), "nil relay info must not panic")

	info := &relaycommon.RelayInfo{
		CreditCycleNo:               4,
		CreditedAtStart:             true,
		CreditSnapshotCaptureFailed: false,
	}
	raw := marshalCreditSnapshot(info)
	require.NotEmpty(t, raw)

	var fields map[string]interface{}
	require.NoError(t, common.UnmarshalJsonStr(raw, &fields))
	assert.Equal(t, float64(4), fields["cycle_no"])
	assert.Equal(t, true, fields["credited"])
	assert.Equal(t, false, fields["capture_failed"])
	assert.Len(t, fields, 3)

	var snapshot relaycommon.CreditSnapshot
	require.NoError(t, common.UnmarshalJsonStr(raw, &snapshot))
	assert.Equal(t, 4, snapshot.CycleNo)
	assert.True(t, snapshot.Credited)
	assert.False(t, snapshot.CaptureFailed)

	failedRaw := marshalCreditSnapshot(&relaycommon.RelayInfo{
		CreditCycleNo:               0,
		CreditedAtStart:             false,
		CreditSnapshotCaptureFailed: true,
	})
	var failedFields map[string]interface{}
	require.NoError(t, common.UnmarshalJsonStr(failedRaw, &failedFields))
	assert.Equal(t, true, failedFields["capture_failed"])
}

func TestFixF3MidjourneySnapshotFieldAndRefundContract(t *testing.T) {
	field, ok := reflect.TypeOf(model.Midjourney{}).FieldByName("CreditSnapshotJSON")
	require.True(t, ok, "model.Midjourney must define CreditSnapshotJSON")
	assert.Equal(t, reflect.TypeOf(""), field.Type)
	assert.Contains(t, field.Tag.Get("gorm"), "type:text")
	assert.Equal(t, "credit_snapshot_json", field.Tag.Get("json"))

	raw, err := os.ReadFile("../controller/midjourney.go")
	require.NoError(t, err)
	refundSrc := string(raw)
	assert.Contains(t, refundSrc, "task.CreditSnapshotJSON")
	assert.Contains(t, refundSrc, "common.UnmarshalJsonStr(task.CreditSnapshotJSON, &snapshot)")
	assert.Contains(t, refundSrc, "other[common.CreditSnapshotContextKey] = snapshot")
}
