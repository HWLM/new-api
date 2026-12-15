package common

import "strings"

type DatabaseType string

const (
	DatabaseTypeMySQL      DatabaseType = "mysql"
	DatabaseTypeSQLite     DatabaseType = "sqlite"
	DatabaseTypePostgreSQL DatabaseType = "postgres"
	DatabaseTypeClickHouse DatabaseType = "clickhouse"
)

var mainDatabaseType = DatabaseTypeSQLite
var logDatabaseType = DatabaseTypeSQLite

func MainDatabaseType() DatabaseType {
	return mainDatabaseType
}

func LogDatabaseType() DatabaseType {
	return logDatabaseType
}

func SetMainDatabaseType(databaseType DatabaseType) {
	mainDatabaseType = databaseType
}

func SetLogDatabaseType(databaseType DatabaseType) {
	logDatabaseType = databaseType
}

func SetDatabaseTypes(mainType DatabaseType, logType DatabaseType) {
	mainDatabaseType = mainType
	logDatabaseType = logType
}

func UsingMainDatabase(databaseType DatabaseType) bool {
	return mainDatabaseType == databaseType
}

func UsingLogDatabase(databaseType DatabaseType) bool {
	return logDatabaseType == databaseType
}

var SQLitePath = "one-api.db?_busy_timeout=30000"

// sqliteDefaultBusyTimeout 与默认 SQLitePath 保持一致。
const sqliteDefaultBusyTimeout = "_busy_timeout=30000"

// ensureSQLiteBusyTimeout 给自定义 SQLITE_PATH 补上 busy_timeout。
//
// SQLite 只有库级写锁：没有 busy_timeout 时，后台任务（授权重建、审计写入）
// 与前台事务撞锁会立刻报 database is locked，而不是等一会儿。默认路径自带
// 30s 等待，自定义路径经常漏掉，这里统一补齐；已显式配置的不覆盖。
func ensureSQLiteBusyTimeout(path string) string {
	if path == "" || strings.Contains(path, "_busy_timeout=") || strings.Contains(path, "busy_timeout") {
		return path
	}
	if strings.Contains(path, "?") {
		return path + "&" + sqliteDefaultBusyTimeout
	}
	return path + "?" + sqliteDefaultBusyTimeout
}
