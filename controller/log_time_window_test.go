package controller

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
)

// 默认时间窗：start=0 取今天 00:00，end=0 取现在；显式传值不受影响。
// 没有这层兜底，空窗口的 count 与聚合会退化成全表扫描。
func TestDefaultLogTimeWindow(t *testing.T) {
	now := time.Now()
	// 默认窗口起点统一按业务时区 Asia/Shanghai 取今天 00:00，不依赖服务器本地时区。
	todayStart := model.LogDayStartUnix(now.Unix())

	start, end, realtime := defaultLogTimeWindow(0, 0)
	assert.Equal(t, todayStart, start, "start 缺省应为今天 00:00")
	assert.InDelta(t, now.Unix(), end, 5, "end 缺省应为现在")
	assert.True(t, realtime, "end 是补出来的，属于实时窗口")

	start, end, realtime = defaultLogTimeWindow(100, 200)
	assert.Equal(t, int64(100), start, "显式传值不应被覆盖")
	assert.Equal(t, int64(200), end)
	assert.False(t, realtime, "早于现在的显式 end 是历史窗口，必须用精确边界")

	start, end, realtime = defaultLogTimeWindow(0, 200)
	assert.Equal(t, todayStart, start)
	assert.Equal(t, int64(200), end)
	assert.False(t, realtime)
}

// 实时窗口的判定：前端日志页默认会显式带 end = now + 1h，
// 只看 end == 0 会把默认视图误判成历史窗口，分钟桶缓存就永远命中不了。
func TestDefaultLogTimeWindowRealtimeEnd(t *testing.T) {
	now := time.Now().Unix()

	for _, end := range []int64{0, now, now + 3600} {
		_, gotEnd, realtime := defaultLogTimeWindow(0, end)
		assert.True(t, realtime, "end=%d 应判为实时窗口", end)
		if end == 0 {
			assert.InDelta(t, now, gotEnd, 5)
		} else {
			assert.Equal(t, end, gotEnd, "实时窗口也要保留原始 end（+1h 不多算，未来没有数据）")
		}
	}

	_, end, realtime := defaultLogTimeWindow(0, now-3600)
	assert.False(t, realtime, "早于现在的 end 是历史窗口")
	assert.Equal(t, now-3600, end)
}
