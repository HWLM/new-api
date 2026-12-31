-- 2026-12-24 日志冷热分层：冷表 public.logs_archive 二级索引脚本（阶段二：业务方迁移完成后执行）
--
-- 交付物：由运维在低峰期手工执行，程序不会自动建表/建索引（不进 AutoMigrate）。
-- 目标库：生产 PostgreSQL 15（方案《日志冷热分层改造方案.md》§4.2 / §16）。
-- 前提：已执行阶段一 `2026-12-24-log-archive-tables.sql`（建 logs_archive 表 + 主键，及 log_stats_daily），
--       且业务方线上迁移任务已完成、校验通过（在 5600 万行迁完后建索引）。
--
-- 说明
--   * 7 个二级索引（连同主键共 8 个；其中 (username, created_at) 与 (type, created_at)
--     为用户 2026-12-24 评审确认后新增，超出原方案 §4.2 的 5 个二级索引清单）：
--       (created_at, id)、(user_id, created_at, id)、(request_id)、
--       (token_id, created_at)、(account_id, created_at)、
--       (username, created_at)、(type, created_at)。
--   * 仍不建 model_name/group/channel_id/upstream_request_id/token_name 索引，
--     也不建单独的 (created_at)、(user_id, id) 索引。
--   * CREATE INDEX CONCURRENTLY 不能在事务块内运行：请用 psql -f 直接执行，
--     不要包在 BEGIN/COMMIT 中，也不要使用单事务模式（psql --single-transaction）。
--   * 失败遗留 INVALID 索引：CONCURRENTLY 建索引中途失败会留下 indisvalid=false 的索引，
--     而 IF NOT EXISTS 会因同名索引已存在而静默跳过、不会重建。重跑前先检查：
--       SELECT c.relname AS index_name, i.indisvalid
--       FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
--       JOIN pg_class t ON t.oid = i.indrelid
--       WHERE t.relname = 'logs_archive' AND NOT i.indisvalid;
--     对 indisvalid=false 的索引先 DROP INDEX CONCURRENTLY public.<index_name>; 再重跑本脚本。
--   * 业务方迁移的幂等只依赖主键 id，不依赖二级索引。

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_archive_created_at_id
    ON public.logs_archive (created_at, id);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_archive_user_id_created_at_id
    ON public.logs_archive (user_id, created_at, id);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_archive_request_id
    ON public.logs_archive (request_id);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_archive_token_id_created_at
    ON public.logs_archive (token_id, created_at);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_archive_account_id_created_at
    ON public.logs_archive (account_id, created_at);

-- 用户 2026-12-24 评审确认新增（按用户名筛选历史日志 / 按 type 筛选历史日志）
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_archive_username_created_at
    ON public.logs_archive (username, created_at);

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_logs_archive_type_created_at
    ON public.logs_archive (type, created_at);

-- 建完 7 个二级索引后，更新冷表统计信息（供查询规划器使用）。
-- 在 psql -f 自动提交模式下执行，非事务；无需单独再跑一次 ANALYZE。
ANALYZE public.logs_archive;

-- 复核：8 个索引均有效（主键 + 7 个二级索引）
SELECT c.relname AS index_name, i.indisvalid
FROM pg_index i
JOIN pg_class c ON c.oid = i.indexrelid
JOIN pg_class t ON t.oid = i.indrelid
JOIN pg_namespace n ON n.oid = t.relnamespace
WHERE n.nspname = 'public' AND t.relname = 'logs_archive'
ORDER BY c.relname;
