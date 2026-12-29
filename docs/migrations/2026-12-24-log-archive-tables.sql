-- 2026-12-24 日志冷热分层：建表脚本（阶段一，迁移前执行）
--   本文件合并两张新表的建表 DDL：
--     1) 冷表 public.logs_archive（方案 §4.2，列结构同 logs + 主键）
--     2) 日汇总表 public.log_stats_daily（方案 §4.3，摘要键 dims_hash 唯一约束）
--
-- 交付物：由运维在低峰期手工执行，程序不会自动建表/建索引（不进 AutoMigrate）。
-- 目标库：生产 PostgreSQL 15。
-- 执行顺序（对应方案 §16 上线顺序）：
--   ① 执行本脚本：建 logs_archive（表 + 主键，不建二级索引）与 log_stats_daily；
--   ② 业务方线上数据迁移任务把 30 天前存量复制到 logs_archive；
--   ③ 迁移完成并校验后，再执行索引脚本
--      `2026-12-24-log-archive-logs-archive-indexes.sql` 建 7 个二级索引（CONCURRENTLY）。
--   注意：不要在 5600 万行迁移前执行索引脚本，否则迁移全程都要维护索引、拖慢迁移并造成索引膨胀。
--   ④ 管理员打开冷表读取开关（系统设置 → 运维 → 日志维护）；
--   ⑤ 每日清理任务（log_hot_cleanup，每日 02:00–06:00 由程序自动触发）自动逐日处理存量：
--      冷表已存在的数据幂等跳过写入 → 整日校验热/冷一致 → 通过后分批删除热表超 30 天数据
--      （不在本 SQL 内直接 DELETE）。

-- =====================================================================
-- 一、冷表 public.logs_archive（方案 §4.2）
-- =====================================================================
-- 说明
--   * 列结构与 public.logs 完全一致（LIKE ... INCLUDING DEFAULTS），
--     注意产生列定义快照：后续若 logs 增加列，需运维同步 ALTER TABLE logs_archive。
--   * LIKE ... INCLUDING DEFAULTS 会复制 logs.id 的 nextval 序列默认值，导致两表共用热表序列，
--     因此建表后立即 DROP DEFAULT（执行前请先只读确认 logs.id 的真实默认值：
--       SELECT column_default FROM information_schema.columns
--       WHERE table_schema='public' AND table_name='logs' AND column_name='id';）。
--   * 普通表，不分区。
--   * 共保留 8 个索引（1 个主键 + 7 个二级索引）：方案 §4.2 原定 5 个二级索引，
--     加用户 2026-12-24 评审确认新增的 (username, created_at)、(type, created_at)。
--     不建 token_name/model_name/group/channel_id/upstream_request_id 索引，
--     也不建单独的 (created_at)、(user_id, id) 索引。二级索引由索引脚本创建。

-- ① 建表（仅主键；与方案 §4.2 一致）
CREATE TABLE IF NOT EXISTS public.logs_archive (LIKE public.logs INCLUDING DEFAULTS);

-- ② 去掉从 logs 复制来的 id 序列默认值（两表不得共用热表序列）
ALTER TABLE public.logs_archive ALTER COLUMN id DROP DEFAULT;

-- ③ 主键：PG 9.6 没有 ADD CONSTRAINT IF NOT EXISTS，用 DO 块保证可重跑
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint c
        JOIN pg_class t ON t.oid = c.conrelid
        JOIN pg_namespace n ON n.oid = t.relnamespace
        WHERE n.nspname = 'public'
          AND t.relname = 'logs_archive'
          AND c.conname = 'logs_archive_pkey'
    ) THEN
        ALTER TABLE public.logs_archive ADD CONSTRAINT logs_archive_pkey PRIMARY KEY (id);
    END IF;
END
$$;

-- ④ 复核：表与主键
SELECT c.relname AS table_name, i.relname AS index_name
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
LEFT JOIN pg_index x ON x.indrelid = c.oid
LEFT JOIN pg_class i ON i.oid = x.indexrelid
WHERE n.nspname = 'public' AND c.relname = 'logs_archive'
ORDER BY i.relname;

-- =====================================================================
-- 二、日汇总表 public.log_stats_daily（方案 §4.3）
-- =====================================================================
-- 说明
--   * 只滚动保留最近 30 个自然日的「已结束日期」数据；Today 不落表，实时查 logs。
--   * 唯一键：本版改为摘要键 (stat_date, dims_hash)。
--     dims_hash = char(64) sha256 hex，由应用侧对「归一后的维度值」计算：
--       user_id, username, channel_id, model_name, token_name, "group", type, account_id
--     每段按 len:value 长度前缀编码（先写长度再写内容）拼接后取 sha256；
--     NULL 统一归一为 0 / ''，与聚合 SELECT 的 COALESCE 一致。
--     说明：原方案 §4.3 的 UNIQUE (stat_date, user_id, username, channel_id, model_name,
--     token_name, "group", type, account_id) 含 4 个 varchar(255) 长文本维度，存在 PG btree
--     键宽上限风险；使用摘要键后唯一索引固定为 (date, char(64))，键宽稳定。
--     维度列仍全部 NOT NULL 有默认值（避免 NULL 不相等造成重复行）。
--   * 刷新任务按自然日幂等 upsert（INSERT ... VALUES ... ON CONFLICT (stat_date, dims_hash)
--     DO UPDATE），并删除 stat_date < 今天(上海) - 30 天的行。
--   * 索引：唯一约束 (stat_date, dims_hash) 对应的唯一索引用于 ON CONFLICT；不额外建索引。
--   * 本表仅 PG 使用（汇总表不落 SQLite/MySQL）。
--
-- 已建表环境的迁移（运维低峰期手工执行；汇总表只是缓存，可清空重建，不影响明细/历史数据）：
--   1) 查旧唯一约束名：
--      SELECT conname FROM pg_constraint
--      WHERE conrelid = 'public.log_stats_daily'::regclass AND contype = 'u';
--   2) 删旧唯一约束：
--      ALTER TABLE public.log_stats_daily DROP CONSTRAINT <上一步查到的旧唯一约束名>;
--   3) 加摘要列：
--      ALTER TABLE public.log_stats_daily ADD COLUMN IF NOT EXISTS dims_hash char(64) NOT NULL DEFAULT '';
--   4) 清空旧汇总行（旧行 dims_hash 均为默认空串，同一 stat_date 多行会与 (stat_date, dims_hash)
--      唯一约束冲突，必须先 TRUNCATE 再加新约束）：
--      TRUNCATE TABLE public.log_stats_daily;
--   5) 加新唯一约束：
--      ALTER TABLE public.log_stats_daily
--        ADD CONSTRAINT log_stats_daily_stat_date_dims_hash_key UNIQUE (stat_date, dims_hash);
--   6) 触发一次回填（log_stats_daily_refresh 任务 payload {"backfill_days":30}）

CREATE TABLE IF NOT EXISTS public.log_stats_daily (
    id bigserial PRIMARY KEY,
    stat_date date NOT NULL,
    dims_hash char(64) NOT NULL DEFAULT '',
    user_id integer NOT NULL DEFAULT 0,
    username varchar(255) NOT NULL DEFAULT '',
    channel_id integer NOT NULL DEFAULT 0,
    model_name varchar(255) NOT NULL DEFAULT '',
    token_name varchar(255) NOT NULL DEFAULT '',
    "group" varchar(255) NOT NULL DEFAULT '',
    type integer NOT NULL DEFAULT 0,
    account_id bigint NOT NULL DEFAULT 0,
    log_count bigint NOT NULL DEFAULT 0,
    request_count bigint NOT NULL DEFAULT 0,
    quota bigint NOT NULL DEFAULT 0,
    prompt_tokens bigint NOT NULL DEFAULT 0,
    completion_tokens bigint NOT NULL DEFAULT 0,
    claude_cache_tokens bigint NOT NULL DEFAULT 0,
    cache_tokens bigint NOT NULL DEFAULT 0,
    cache_creation_tokens bigint NOT NULL DEFAULT 0,
    recharge_amount numeric(20,6) NOT NULL DEFAULT 0,
    credit_amount numeric(20,6) NOT NULL DEFAULT 0,
    gift_amount numeric(20,6) NOT NULL DEFAULT 0,
    repayment_amount numeric(20,6) NOT NULL DEFAULT 0,
    UNIQUE (stat_date, dims_hash)
);

-- 复核：表结构
SELECT column_name, data_type, is_nullable, column_default
FROM information_schema.columns
WHERE table_schema = 'public' AND table_name = 'log_stats_daily'
ORDER BY ordinal_position;
