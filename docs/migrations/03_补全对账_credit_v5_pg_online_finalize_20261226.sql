-- ============================================================================
-- 授信 v5 在线迁移：零点切换后的追平/对账（PostgreSQL）
--
-- 执行时机：D 日 00:00 自动切换后即可执行（D 日 00:00 前会被拒绝）。
--   * 旧日期（stat_date < D）的 credited_quota 回填，D 日白天就可以做；
--   * D 日按全天快照重算：脚本会检查 D 日是否完整结束（当前时间 >= D+1 00:00）。
--     D 日中途运行时自动跳过这一段并输出 d_day_completed=false，不会写半天数。
--     等 D+1 00:00 以后（最好等 00:10 日统计任务跑完）再跑一遍即可。
-- 作用：
--   1) 旧日期（stat_date < D）的 credited_quota 回填为旧 quota 口径（与
--      credit_stats.go 的 D 前 CASE 读法一致，只是把列本身也补齐）。
--   2) D 日当天的 credited_quota 按 credit_log_snapshot 净额重算（幂等）。
--   3) 输出去重检查结果；不修改 users、logs。
--
-- 前提：
--   * credit_v5_pg_online_schema_20261226.sql 与
--     credit_v5_pg_online_migrate_20261226.sql 已成功执行；
--   * options.credit_v5_start_at 已设为本地 00:00:00 的 Unix 秒；
--   * 新版本已经处理 D 日流量并写入真实 credit_log_snapshot。
--
-- 说明：本脚本按 D 的整天（[D 00:00, D+1 00:00)）汇总快照，不造推导快照。
-- 若新版本在 D 日前就已部署，它从部署时开始写的快照只影响 D 日前的时间，
-- 而本脚本只重算 stat_date = D 的行；D 日前的日期按旧 quota 口径。
-- ============================================================================

BEGIN;
SET LOCAL TIME ZONE 'Asia/Shanghai';
SET LOCAL lock_timeout = '30s';
SET LOCAL statement_timeout = '30min';

DO $credit_v5_finalize_precheck$
DECLARE
    raw text;
    start_epoch bigint;
    local_dt timestamp;
BEGIN
    SELECT value INTO raw FROM public.options WHERE key = 'credit_v5_start_at';
    IF raw IS NULL OR btrim(raw) = '' THEN
        RAISE EXCEPTION 'credit_v5_start_at 未配置，不能执行零点后的追平';
    END IF;
    BEGIN
        start_epoch := btrim(raw)::bigint;
    EXCEPTION WHEN others THEN
        RAISE EXCEPTION 'credit_v5_start_at 不是 Unix 秒整数：%', raw;
    END;
    IF start_epoch <= 0 THEN
        RAISE EXCEPTION 'credit_v5_start_at 必须大于 0';
    END IF;
    local_dt := to_timestamp(start_epoch) AT TIME ZONE 'Asia/Shanghai';
    IF to_char(local_dt, 'HH24:MI:SS') <> '00:00:00' THEN
        RAISE EXCEPTION 'credit_v5_start_at 必须是 Asia/Shanghai 的本地 00:00:00，实际为 %',
            to_char(local_dt, 'YYYY-MM-DD HH24:MI:SS');
    END IF;
    IF NOT EXISTS (SELECT 1 FROM credit_v5_migration.legacy_stat_users LIMIT 1) THEN
        RAISE EXCEPTION '未找到 credit_v5_migration.legacy_stat_users，请先确认在线回填已成功执行';
    END IF;
    IF clock_timestamp() < to_timestamp(start_epoch) THEN
        RAISE EXCEPTION 'credit_v5_start_at 指定的 D 日还没到，不能执行零点后的追平';
    END IF;
END
$credit_v5_finalize_precheck$;

-- 1) 旧日期：旧授信/回款用户 credited_quota = quota（方案 A）。
--    只更新与目标值不同的行，可重复执行。
WITH cut AS (
    SELECT to_timestamp(value::bigint) AT TIME ZONE 'Asia/Shanghai' AS local_midnight
    FROM public.options
    WHERE key = 'credit_v5_start_at'
)
UPDATE public.vip_daily_consumptions v
SET credited_quota = v.quota
FROM credit_v5_migration.legacy_stat_users lu, cut
WHERE v.user_id = lu.user_id
  AND v.stat_date < to_char(cut.local_midnight, 'YYYY-MM-DD')
  AND v.credited_quota IS DISTINCT FROM v.quota;

-- 2) D 日：按当天快照净额重算 credited_quota（全部用户；快照为 0/不存在即 0）。
--    只有 D 日完整结束（当前时间 >= D+1 00:00）才执行；D 日中途跳过。
WITH cut AS (
    SELECT value::bigint AS start_epoch,
           to_char(to_timestamp(value::bigint) AT TIME ZONE 'Asia/Shanghai', 'YYYY-MM-DD') AS day_date,
           clock_timestamp() >= to_timestamp(value::bigint + 86400) AS day_completed
    FROM public.options
    WHERE key = 'credit_v5_start_at'
)
UPDATE public.vip_daily_consumptions v
SET credited_quota = COALESCE((
        SELECT sum(cs.quota)
        FROM public.credit_log_snapshot cs
        WHERE cs.user_id = v.user_id
          AND cs.created_at >= cut.start_epoch
          AND cs.created_at < cut.start_epoch + 86400
    ), 0)
FROM cut
WHERE v.stat_date = cut.day_date
  AND cut.day_completed;

-- 3) 对账（只读结果；应由执行人查看确认）。
WITH cut AS (
    SELECT clock_timestamp() >= to_timestamp(value::bigint + 86400) AS day_completed
    FROM public.options
    WHERE key = 'credit_v5_start_at'
)
SELECT 'd_day_completed' AS item, day_completed::text AS value FROM cut;

WITH cut AS (
    SELECT value::bigint AS start_epoch,
           to_char(to_timestamp(value::bigint) AT TIME ZONE 'Asia/Shanghai', 'YYYY-MM-DD') AS day_date
    FROM public.options
    WHERE key = 'credit_v5_start_at'
)
SELECT 'pre_d_credited_quota_not_equal_quota' AS item, count(*)::text AS value
FROM public.vip_daily_consumptions v, cut
WHERE EXISTS (
        SELECT 1 FROM credit_v5_migration.legacy_stat_users lu WHERE lu.user_id = v.user_id
    )
  AND v.stat_date < cut.day_date
  AND v.credited_quota IS DISTINCT FROM v.quota;

WITH cut AS (
    SELECT value::bigint AS start_epoch,
           to_char(to_timestamp(value::bigint) AT TIME ZONE 'Asia/Shanghai', 'YYYY-MM-DD') AS day_date
    FROM public.options
    WHERE key = 'credit_v5_start_at'
)
SELECT 'd_day_credited_quota_not_equal_snapshot' AS item, count(*)::text AS value
FROM public.vip_daily_consumptions v, cut
WHERE v.stat_date = cut.day_date
  AND clock_timestamp() >= to_timestamp(cut.start_epoch + 86400)
  AND v.credited_quota IS DISTINCT FROM COALESCE((
        SELECT sum(cs.quota)
        FROM public.credit_log_snapshot cs
        WHERE cs.user_id = v.user_id
          AND cs.created_at >= cut.start_epoch
          AND cs.created_at < cut.start_epoch + 86400
    ), 0);

-- D 日非零消费/退款日志中没有快照的条目数。
-- 注意：这里没有请求开始时的 credited 状态，普通非授信用户的消费本来就不会有快照，
-- 所以这个数字不是异常门槛，只用于人工抽查是否存在“本应有快照却没有”的遗漏。
WITH cut AS (
    SELECT value::bigint AS start_epoch
    FROM public.options
    WHERE key = 'credit_v5_start_at'
)
SELECT 'd_day_nonzero_net_logs_without_snapshot_diagnostic' AS item, count(*)::text AS value
FROM public.logs l, cut
WHERE l.type IN (2, 6)
  AND l.quota <> 0
  AND l.created_at >= cut.start_epoch
  AND l.created_at < cut.start_epoch + 86400
  AND NOT EXISTS (SELECT 1 FROM public.credit_log_snapshot cs WHERE cs.log_id = l.id);

SELECT 'd_day_snapshot_rows' AS item, count(*)::text AS value
FROM public.credit_log_snapshot cs, (
    SELECT value::bigint AS start_epoch FROM public.options WHERE key = 'credit_v5_start_at'
) cut
WHERE cs.created_at >= cut.start_epoch
  AND cs.created_at < cut.start_epoch + 86400;

COMMIT;
