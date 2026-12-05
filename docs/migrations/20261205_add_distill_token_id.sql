-- =============================================================================
-- Migration: add token dimension to distill detection records
-- Date:      2026-12-05
-- Feature:   蒸馏检测按令牌（API key）判定 —— 命中记录与 Jev 调用记录加 token_id / token_name
-- =============================================================================
--
-- 背景:
--   蒸馏检测从「按用户」改为「按令牌」判定。命中记录（distill_detect_hits）与
--   Jev 调用记录（distill_jev_calls）原来只有 user_id，无法区分同一用户下是
--   哪一个令牌被判定/命中。本迁移给两张表补令牌维度。
--
-- 影响:
--   - distill_detect_hits 加 token_id（默认 0）+ token_name（快照，默认 ''）；
--     token_name 在写入时定死，令牌改名/删除后仍显示判定当时的名字。
--   - distill_jev_calls 加 token_id（默认 0）；展示名走实时反查，不落快照。
--   - 老行 token_id 恒为 0、token_name 为空：不回填（已定），展示时令牌列显「-」。
--   - 新增两个组合索引 (token_id, 时间)，用于按令牌查命中/调用。
--
-- 兼容性:
--   - GORM AutoMigrate 会自动补列并建同名索引（SQLite / MySQL / PostgreSQL）。
--   - PG 生产请在发布新版本**之前**手动执行下面语句：CONCURRENTLY 建索引不锁表；
--     索引名与代码一致，新版本启动时发现已存在就不会再建。
--   - ⛔ CREATE INDEX CONCURRENTLY 不能放在事务里执行：用 psql 直接执行本文件。
--   - ADD COLUMN IF NOT EXISTS 幂等，可重复执行。
--
-- 回滚: 见文件末尾.
-- =============================================================================


-- -----------------------------------------------------------------------------
-- PostgreSQL (>= 9.6)
-- -----------------------------------------------------------------------------

ALTER TABLE distill_detect_hits
    ADD COLUMN IF NOT EXISTS token_id INTEGER NOT NULL DEFAULT 0;

ALTER TABLE distill_detect_hits
    ADD COLUMN IF NOT EXISTS token_name VARCHAR(128) NOT NULL DEFAULT '';

ALTER TABLE distill_jev_calls
    ADD COLUMN IF NOT EXISTS token_id INTEGER NOT NULL DEFAULT 0;

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_distill_hits_token_time
    ON distill_detect_hits (token_id, sampled_at);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_distill_jev_calls_token_time
    ON distill_jev_calls (token_id, created_at);


-- -----------------------------------------------------------------------------
-- MySQL (>= 5.7.8) — 仅在同时部署 MySQL 时执行（InnoDB 在线建索引，不阻塞读写）
-- -----------------------------------------------------------------------------
-- ALTER TABLE distill_detect_hits
--     ADD COLUMN token_id INT NOT NULL DEFAULT 0,
--     ADD COLUMN token_name VARCHAR(128) NOT NULL DEFAULT '';
-- ALTER TABLE distill_jev_calls
--     ADD COLUMN token_id INT NOT NULL DEFAULT 0;
-- ALTER TABLE distill_detect_hits
--     ADD INDEX idx_distill_hits_token_time (token_id, sampled_at), ALGORITHM=INPLACE, LOCK=NONE;
-- ALTER TABLE distill_jev_calls
--     ADD INDEX idx_distill_jev_calls_token_time (token_id, created_at), ALGORITHM=INPLACE, LOCK=NONE;


-- -----------------------------------------------------------------------------
-- 执行后校验 (PostgreSQL)：两个索引均应返回 1 行，且 indisvalid = true
-- -----------------------------------------------------------------------------
-- SELECT c.relname, i.indisvalid
--   FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
--  WHERE c.relname IN ('idx_distill_hits_token_time', 'idx_distill_jev_calls_token_time');


-- =============================================================================
-- 回滚脚本 (出问题时执行)
-- =============================================================================
--
-- 只删索引与列不影响数据（老版本代码不读这些列，可直接删）：
--
-- PostgreSQL:
--   DROP INDEX CONCURRENTLY IF EXISTS idx_distill_hits_token_time;
--   DROP INDEX CONCURRENTLY IF EXISTS idx_distill_jev_calls_token_time;
--   ALTER TABLE distill_detect_hits DROP COLUMN IF EXISTS token_id, DROP COLUMN IF EXISTS token_name;
--   ALTER TABLE distill_jev_calls DROP COLUMN IF EXISTS token_id;
