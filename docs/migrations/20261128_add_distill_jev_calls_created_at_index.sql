-- =============================================================================
-- Migration: add `created_at` index to `distill_jev_calls`
-- Date:      2026-11-28
-- Feature:   蒸馏检测 → Jev 调用记录：按时间查询加速 + 过期清理
-- =============================================================================
--
-- 背景:
--   Jev 调用记录每天约 2.8 万行。页面默认只按时间筛选（不带用户），用不上
--   现有的 (user_id, created_at) 组合索引，数据一多就全表扫描；新增的过期清理
--   任务也按 created_at 找过期行。
--
-- 影响:
--   - 新增单列索引 idx_distill_jev_calls_created_at，不改表结构、不改数据。
--   - 保留天数配置走 options 表（distill_detect_setting.jev_call_retention_days），
--     默认 90 天，0 = 永久保留；无需改表。
--   - 新版本上线后，主节点每 6 小时分批（每批 5000 行）删除过期记录。首次清理
--     会删掉超过 90 天的全部历史记录，如需保留请先把保留天数调大或设为 0。
--
-- 兼容性:
--   - GORM AutoMigrate 会自动建同名索引（SQLite / MySQL / PostgreSQL 都会）。
--     但 AutoMigrate 用普通 CREATE INDEX，建索引期间会阻塞这张表的写入。
--   - PG 生产请在发布新版本**之前**手动执行下面语句：CONCURRENTLY 建索引不锁表；
--     索引名与代码一致，新版本启动时发现已存在就不会再建。
--   - ⛔ CREATE INDEX CONCURRENTLY 不能放在事务里执行：用 psql 直接执行本文件，
--     不要包在 BEGIN/COMMIT 里，也不要用会自动开事务的工具执行。
--   - 如果执行中断，可能留下一个 INVALID 的索引；先 DROP 再重新执行（见文末）。
--
-- 回滚: 见文件末尾.
-- =============================================================================


-- -----------------------------------------------------------------------------
-- PostgreSQL (>= 9.6)
-- -----------------------------------------------------------------------------

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_distill_jev_calls_created_at
    ON distill_jev_calls (created_at);


-- -----------------------------------------------------------------------------
-- MySQL (>= 5.7.8) — 仅在同时部署 MySQL 时执行（InnoDB 在线建索引，不阻塞读写）
-- -----------------------------------------------------------------------------
-- ALTER TABLE distill_jev_calls
--     ADD INDEX idx_distill_jev_calls_created_at (created_at), ALGORITHM=INPLACE, LOCK=NONE;


-- -----------------------------------------------------------------------------
-- 执行后校验 (PostgreSQL)：应返回 1 行，且 indisvalid = true
-- -----------------------------------------------------------------------------
-- SELECT c.relname, i.indisvalid
--   FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
--  WHERE c.relname = 'idx_distill_jev_calls_created_at';
--
-- 若 indisvalid = false（执行中断留下的无效索引），先删再重建:
--   DROP INDEX CONCURRENTLY IF EXISTS idx_distill_jev_calls_created_at;
--   然后重新执行上面的 CREATE INDEX CONCURRENTLY。


-- =============================================================================
-- 回滚脚本 (出问题时执行)
-- =============================================================================
--
-- 只删索引不影响数据；旧版本代码不依赖这个索引，可直接删除。
--
-- PostgreSQL:
--   DROP INDEX CONCURRENTLY IF EXISTS idx_distill_jev_calls_created_at;
--
-- MySQL:
--   ALTER TABLE distill_jev_calls DROP INDEX idx_distill_jev_calls_created_at;
--
-- 保留天数配置（可选清理）:
--   DELETE FROM options WHERE key = 'distill_detect_setting.jev_call_retention_days';
