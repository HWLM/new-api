-- =============================================================================
-- Migration: add Jev cost columns to `distill_jev_calls`
-- Date:      2026-11-27
-- Feature:   蒸馏检测 → Jev 调用记录：输入/输出 Token、花费金额（USD）
-- =============================================================================
--
-- 背景:
--   每次真实调用 Jev 判定服务时，从响应 usage 读取计费 token，按当时单价算出
--   花费并写入记录；页面新增「输入/输出 Token」「花费金额」两列与花费汇总。
--
-- 影响:
--   - 给 distill_jev_calls 加 6 个可空列，均无默认值:
--       jev_model      判定服务响应里的实际版本（如 jev-1.14.0）
--       input_tokens   usage.input_tokens
--       output_tokens  usage.output_tokens
--       cost_usd       本次花费（USD），写入时按当时单价算好
--       input_price    计价时的输入单价快照（USD / 百万 token）
--       output_price   计价时的输出单价快照（USD / 百万 token）
--   - 历史行这 6 列为 NULL，不回填；页面显示「—」，不计入花费汇总。
--   - 列可空且无默认值：PostgreSQL 加列只改元数据，不重写表，不长时间锁表。
--   - 单价配置走 options 表（distill_detect_setting.jev_input_price /
--     jev_output_price），无需改表；未配置时使用默认官方价 0.042 / 0。
--
-- 兼容性:
--   - GORM AutoMigrate 在 SQLite / MySQL 上启动时自动加列;
--   - PG 生产请在发布新版本**之前**手动执行下面 ALTER TABLE。
--     列类型与 GORM 在 PG 上自动生成的完全一致（已在 PostgreSQL 15 上核对），
--     执行后新版本启动时 AutoMigrate 不会再改这张表。
--   - 语句带 IF NOT EXISTS，可重复执行。
--
-- 回滚: 见文件末尾.
-- =============================================================================


-- -----------------------------------------------------------------------------
-- PostgreSQL (>= 9.6)
-- -----------------------------------------------------------------------------

ALTER TABLE distill_jev_calls
    ADD COLUMN IF NOT EXISTS jev_model     VARCHAR(64),
    ADD COLUMN IF NOT EXISTS input_tokens  BIGINT,
    ADD COLUMN IF NOT EXISTS output_tokens BIGINT,
    ADD COLUMN IF NOT EXISTS cost_usd      NUMERIC,
    ADD COLUMN IF NOT EXISTS input_price   NUMERIC,
    ADD COLUMN IF NOT EXISTS output_price  NUMERIC;


-- -----------------------------------------------------------------------------
-- MySQL (>= 5.7.8) — 仅在同时部署 MySQL 时执行
-- -----------------------------------------------------------------------------
-- ALTER TABLE distill_jev_calls
--     ADD COLUMN jev_model     VARCHAR(64) NULL,
--     ADD COLUMN input_tokens  BIGINT      NULL,
--     ADD COLUMN output_tokens BIGINT      NULL,
--     ADD COLUMN cost_usd      DOUBLE      NULL,
--     ADD COLUMN input_price   DOUBLE      NULL,
--     ADD COLUMN output_price  DOUBLE      NULL;


-- -----------------------------------------------------------------------------
-- 执行后校验 (PostgreSQL)：应返回 6 行
-- -----------------------------------------------------------------------------
-- SELECT column_name, data_type
--   FROM information_schema.columns
--  WHERE table_name = 'distill_jev_calls'
--    AND column_name IN ('jev_model','input_tokens','output_tokens',
--                        'cost_usd','input_price','output_price');


-- =============================================================================
-- 回滚脚本 (出问题时执行)
-- =============================================================================
--
-- 先回滚应用版本，再删列（新版本代码会写这些列，先删列会导致写入失败）。
--
-- PostgreSQL:
--   ALTER TABLE distill_jev_calls
--       DROP COLUMN IF EXISTS jev_model,
--       DROP COLUMN IF EXISTS input_tokens,
--       DROP COLUMN IF EXISTS output_tokens,
--       DROP COLUMN IF EXISTS cost_usd,
--       DROP COLUMN IF EXISTS input_price,
--       DROP COLUMN IF EXISTS output_price;
--
-- MySQL:
--   ALTER TABLE distill_jev_calls
--       DROP COLUMN jev_model, DROP COLUMN input_tokens, DROP COLUMN output_tokens,
--       DROP COLUMN cost_usd, DROP COLUMN input_price, DROP COLUMN output_price;
--
-- 单价配置（可选清理）:
--   DELETE FROM options WHERE key IN ('distill_detect_setting.jev_input_price',
--                                     'distill_detect_setting.jev_output_price');
