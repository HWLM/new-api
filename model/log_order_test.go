package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetUserLogsOrdersByTimeThenIDAcrossPages(t *testing.T) {
	truncateTables(t)
	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 10, UserId: 101, Type: LogTypeConsume, CreatedAt: 300, Content: "newest", Other: `{}`},
		{Id: 20, UserId: 101, Type: LogTypeConsume, CreatedAt: 200, Content: "same-second-low", Other: `{}`},
		{Id: 30, UserId: 101, Type: LogTypeConsume, CreatedAt: 200, Content: "same-second-high", Other: `{}`},
		{Id: 40, UserId: 101, Type: LogTypeConsume, CreatedAt: 150, Content: "older", Other: `{}`},
		{Id: 90, UserId: 101, Type: LogTypeConsume, CreatedAt: 100, Content: "backfilled-old", Other: `{}`},
	}).Error)

	want := []string{"newest", "same-second-high", "same-second-low", "older", "backfilled-old"}
	logs, total, err := GetUserLogs([]int{101}, LogTypeConsume, 100, 300, "", "", "", 0, 10, "", "", "", true)
	require.NoError(t, err)
	assert.Equal(t, int64(len(want)), total)
	contents := make([]string, 0, len(logs))
	for _, log := range logs {
		contents = append(contents, log.Content)
	}
	assert.Equal(t, want, contents)

	// The same-second pair straddles a page boundary. Compare every page and
	// the concatenated result to catch missing or duplicate rows.
	var paged []string
	for _, page := range []struct {
		offset int
		want   []string
	}{
		{0, want[:2]},
		{2, want[2:4]},
		{4, want[4:]},
		{6, []string{}},
	} {
		logs, total, err := GetUserLogs([]int{101}, LogTypeConsume, 100, 300, "", "", "", page.offset, 2, "", "", "", true)
		require.NoError(t, err)
		assert.Equal(t, int64(len(want)), total, "offset %d", page.offset)
		contents := make([]string, 0, len(logs))
		for _, log := range logs {
			contents = append(contents, log.Content)
		}
		assert.Equal(t, page.want, contents, "offset %d", page.offset)
		paged = append(paged, contents...)
	}
	assert.Equal(t, want, paged)
}

func TestGetUserLogsOrdersSameSecondByIDDescending(t *testing.T) {
	truncateTables(t)
	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 20, UserId: 101, Type: LogTypeConsume, CreatedAt: 200, Content: "middle", Other: `{}`},
		{Id: 30, UserId: 101, Type: LogTypeConsume, CreatedAt: 200, Content: "high", Other: `{}`},
		{Id: 10, UserId: 101, Type: LogTypeConsume, CreatedAt: 200, Content: "low", Other: `{}`},
	}).Error)

	logs, total, err := GetUserLogs([]int{101}, LogTypeConsume, 200, 200, "", "", "", 0, 10, "", "", "", true)
	require.NoError(t, err)
	assert.Equal(t, int64(3), total)
	contents := make([]string, 0, len(logs))
	for _, log := range logs {
		contents = append(contents, log.Content)
	}
	assert.Equal(t, []string{"high", "middle", "low"}, contents)
}
