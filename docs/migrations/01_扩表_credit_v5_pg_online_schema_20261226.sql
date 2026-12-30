-- ============================================================================
-- 授信 v5 在线迁移：表结构准备（PostgreSQL）
--
-- 在 T0 取快照/执行在线回填 SQL 之前，用低峰窗口单独执行本文件。
-- 本文件做向后兼容的 ADD COLUMN / CREATE TABLE / CREATE INDEX，并在最后把
-- options.credit_v5_start_at 设为“下一个 Asia/Shanghai 自然日 00:00”（D）。
-- 除这一个新配置外，不回填、不改旧业务值。
-- 旧版本不认识新列/新表/新配置，可继续服务；普通客户请求不中断。
--
-- 注意：
--   * PostgreSQL 11+ 的 ADD COLUMN ... DEFAULT 常量通常是元数据操作；本文件仍设置
--     lock_timeout，遇锁等待会失败，稍后重试即可。不要把它和长事务混在一起。
--   * 索引用 CONCURRENTLY，必须在自动提交模式下逐条执行（不要包在 BEGIN/COMMIT 里）。
--   * 本文件不 ALTER public.logs，也不在 logs 上加任何索引。
--   * 请在计划操作当天执行：脚本按数据库时钟取“明天 00:00”。例如 2026-12-26
--     执行时，D 是 2026-12-27 00:00，credit_v5_start_at=1798300800。
--     若此时离 00:00 太近、来不及部署和回填，请换一天再执行，不要卡点硬上。
-- ============================================================================

SET lock_timeout = '5s';
SET statement_timeout = '0';

-- 1) credit_records 新字段（旧行读默认值 0 / NULL，不重写旧业务列）
ALTER TABLE public.credit_records
    ADD COLUMN IF NOT EXISTS cycle_no bigint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS business_no varchar(64),
    ADD COLUMN IF NOT EXISTS settle_key bigint,
    ADD COLUMN IF NOT EXISTS applied_amount decimal,
    ADD COLUMN IF NOT EXISTS parent_id bigint DEFAULT 0,
    ADD COLUMN IF NOT EXISTS quota_delta bigint DEFAULT 0;

-- 2) vip_daily_consumptions.credited_quota：D 日前不读它（新代码走旧 quota），
--    D 日起由新代码按请求快照写入；不回填旧值。
ALTER TABLE public.vip_daily_consumptions
    ADD COLUMN IF NOT EXISTS credited_quota bigint DEFAULT 0;

-- 3) 异步任务请求的授信快照上下文（新代码使用，历史行不补）
ALTER TABLE public.midjourneys
    ADD COLUMN IF NOT EXISTS credit_snapshot_json text;

-- 4) 请求级授信快照表（新代码写真实快照；旧版本不写）
CREATE TABLE IF NOT EXISTS public.credit_log_snapshot (
    id bigserial PRIMARY KEY,
    log_id bigint NOT NULL,
    request_id varchar(64),
    user_id bigint,
    cycle_no bigint,
    quota bigint,
    created_at bigint
);

CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_credit_log_snapshot_log_id
    ON public.credit_log_snapshot (log_id);
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_credit_log_snapshot_user_created
    ON public.credit_log_snapshot (user_id, created_at);
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_credit_log_snapshot_created
    ON public.credit_log_snapshot (created_at);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_credit_records_user_cycle
    ON public.credit_records (user_id, cycle_no);
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_credit_records_user_business_type
    ON public.credit_records (user_id, business_no, type);
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_credit_records_user_settle
    ON public.credit_records (user_id, settle_key);

-- 检查：并发建索引若失败会留下 invalid index，可查 pg_index.indisvalid；
-- 确认没有 invalid 后再执行在线回填。

-- 5) 自动设置新口径生效时间 = 下一个 Asia/Shanghai 自然日 00:00。
--    新版本要在 D 前滚动部署完（start_at 未到前，它仍按旧口径统计）。
--    注意：重复执行本文件会按当时的数据库时钟重算 D，已部署后不要随意重跑。
INSERT INTO public.options (key, value)
SELECT 'credit_v5_start_at',
       floor(extract(epoch FROM (
           (date_trunc('day', clock_timestamp() AT TIME ZONE 'Asia/Shanghai')
               + interval '1 day') AT TIME ZONE 'Asia/Shanghai'
       )))::bigint::text
ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value;

SELECT key, value,
       to_timestamp(value::bigint) AT TIME ZONE 'Asia/Shanghai' AS start_at_local
FROM public.options
WHERE key = 'credit_v5_start_at';
