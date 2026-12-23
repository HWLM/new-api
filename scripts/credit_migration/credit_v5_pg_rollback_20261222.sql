-- ============================================================================
-- credit_v5 PostgreSQL 迁移回滚
--
-- 用途：迁移脚本已提交后，如需撤销数据迁移，恢复到运行迁移之前的业务数据。
-- 仅应在同一维护窗口、迁移后尚未产生新业务写入时执行。
-- 必须先有 credit_v5_pg_migrate_20261222.sql 成功留下的 backup_* 表与 migration_log。
-- 校验失败时脚本会中止（不执行任何 DELETE/UPDATE，不 DROP SCHEMA），
-- 请勿手工绕过校验；请从外部备份恢复。
--
-- 本脚本恢复：
--   credit_records.cycle_no / quota_delta；
--   删除迁移脚本补写的 type=3 结清行（只删 inserted_settles 跟踪到的行）；
--   vip_daily_consumptions.credited_quota；
--   options 里的三个授信确认选项。
-- 不删除新增的列/表，避免破坏回滚后仍运行的新版本结构。
-- 回滚成功后删除 credit_v5_migration schema（含备份表）。
-- ============================================================================

BEGIN;

SET LOCAL lock_timeout = '30s';
SET LOCAL statement_timeout = '30min';

DO $rollback_precheck$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM credit_v5_migration.migration_log WHERE id = 1
    ) THEN
        RAISE EXCEPTION 'no completed credit_v5 migration found';
    END IF;
END
$rollback_precheck$;

LOCK TABLE public.credit_records IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.vip_daily_consumptions IN SHARE ROW EXCLUSIVE MODE;
LOCK TABLE public.options IN SHARE ROW EXCLUSIVE MODE;

DO $rollback_integrity$
DECLARE
    missing_original bigint;
    backup_credit_max bigint;
    current_credit_max bigint;
    backup_credit_count bigint;
    current_credit_count bigint;
    backup_daily_max bigint;
    current_daily_max bigint;
    snapshot_rows bigint;
    option_rows bigint;
    v4_enabled text;
BEGIN
    SELECT count(*) INTO missing_original
    FROM credit_v5_migration.backup_credit_records b
    LEFT JOIN public.credit_records cr ON cr.id = b.id
    WHERE cr.id IS NULL;
    IF missing_original > 0 THEN
        RAISE EXCEPTION
            'rollback refused: % original credit_records row(s) are missing；请从外部备份恢复（restore from external backup first）',
            missing_original;
    END IF;

    -- (a) 迁移后不得有新增 credit_records 行：排除迁移脚本自己补写并登记的 inserted_settles 行后，
    --     max(id) 必须与备份一致。
    SELECT COALESCE(max(id), 0) INTO backup_credit_max
    FROM credit_v5_migration.backup_credit_records;
    SELECT COALESCE(max(cr.id), 0) INTO current_credit_max
    FROM public.credit_records cr
    WHERE NOT EXISTS (
        SELECT 1 FROM credit_v5_migration.inserted_settles s WHERE s.id = cr.id
    );
    IF current_credit_max <> backup_credit_max THEN
        RAISE EXCEPTION
            'rollback refused: credit_records changed after migration (backup max id %, current max id excluding inserted settles %)；请从外部备份恢复（restore from external backup first）',
            backup_credit_max, current_credit_max;
    END IF;

    -- (b) 无低 id 新增且原始行全在：id <= 备份 max(id) 的行数（排除 inserted_settles 行）必须与备份行数一致。
    SELECT count(*) INTO backup_credit_count
    FROM credit_v5_migration.backup_credit_records;
    SELECT count(*) INTO current_credit_count
    FROM public.credit_records cr
    WHERE cr.id <= backup_credit_max
      AND NOT EXISTS (
          SELECT 1 FROM credit_v5_migration.inserted_settles s WHERE s.id = cr.id
      );
    IF current_credit_count <> backup_credit_count THEN
        RAISE EXCEPTION
            'rollback refused: credit_records rows at or below backup max id differ from backup (backup %, current %)；请从外部备份恢复（restore from external backup first）',
            backup_credit_count, current_credit_count;
    END IF;

    -- (c) 迁移后不得有新增 vip_daily_consumptions 行。
    SELECT COALESCE(max(id), 0) INTO backup_daily_max
    FROM credit_v5_migration.backup_vip_daily_consumptions;
    SELECT COALESCE(max(id), 0) INTO current_daily_max
    FROM public.vip_daily_consumptions;
    IF current_daily_max <> backup_daily_max THEN
        RAISE EXCEPTION
            'rollback refused: vip_daily_consumptions changed after migration (backup max id %, current max id %)；请从外部备份恢复（restore from external backup first）',
            backup_daily_max, current_daily_max;
    END IF;

    -- (d) 快照表不得有迁移后新行。
    SELECT count(*) INTO snapshot_rows FROM public.credit_log_snapshot;
    IF snapshot_rows <> 0 THEN
        RAISE EXCEPTION
            'rollback refused: credit_log_snapshot has % row(s) written after migration；请从外部备份恢复（restore from external backup first）',
            snapshot_rows;
    END IF;

    -- (e) 三个确认选项必须存在，且迁移启用态未被改动。
    SELECT count(DISTINCT key) INTO option_rows
    FROM public.options
    WHERE key IN ('credit_v4_enabled', 'credit_fill_version', 'credit_v4_disputed_user_ids');
    IF option_rows <> 3 THEN
        RAISE EXCEPTION
            'rollback refused: credit confirmation options are missing (% of 3 present)；请从外部备份恢复（restore from external backup first）',
            option_rows;
    END IF;
    SELECT value INTO v4_enabled FROM public.options WHERE key = 'credit_v4_enabled';
    IF v4_enabled IS DISTINCT FROM 'true' THEN
        RAISE EXCEPTION
            'rollback refused: credit_v4_enabled is % (expected true)；请从外部备份恢复（restore from external backup first）',
            COALESCE(v4_enabled, '<null>');
    END IF;
END
$rollback_integrity$;

-- 1. 只删除迁移脚本新增的结算行。
DELETE FROM public.credit_records cr
USING credit_v5_migration.inserted_settles s
WHERE cr.id = s.id;

-- 2. 恢复原记录的轮次、额度基线；其他字段本来就没有被迁移脚本修改。
UPDATE public.credit_records cr
SET cycle_no = b.cycle_no,
    quota_delta = b.quota_delta
FROM credit_v5_migration.backup_credit_records b
WHERE cr.id = b.id;

-- 3. 恢复历史统计 credited_quota。
UPDATE public.vip_daily_consumptions v
SET credited_quota = b.credited_quota
FROM credit_v5_migration.backup_vip_daily_consumptions b
WHERE v.id = b.id;

-- 4. 恢复三个确认选项为迁移前的原值（原值不存在则保持不存在）。
DELETE FROM public.options
WHERE key IN ('credit_v4_enabled', 'credit_fill_version', 'credit_v4_disputed_user_ids');

INSERT INTO public.options (key, value)
SELECT key, value FROM credit_v5_migration.backup_options;

-- 5. 清理本次迁移的账本、跟踪表、数据库内备份。
DROP SCHEMA credit_v5_migration CASCADE;

COMMIT;

-- 回滚完成后可自行查询：旧授信 cycle_no/quota_delta 应回到全 0，
-- 补写的 type=3 行已不存在，options 中三个键恢复原样。
