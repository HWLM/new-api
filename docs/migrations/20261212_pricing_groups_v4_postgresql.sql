-- 定价分组 v4 原地数据迁移（不含授信）——准备阶段，适用 PostgreSQL 15+ 和 psql。
-- 在已备份、暂停应用写入的维护窗口运行。连接串或 service 名由执行环境提供。
-- psql -X -d 'service=new-api' -v target_schema=public -f docs/migrations/20261212_pricing_groups_v4_postgresql.sql
-- 可选变量：-v lock_timeout=15s（默认 15s）、-v statement_timeout=0（默认不限）。
-- 写入范围为 pricing_groups、users.pricing_group_version、abilities.source，
-- 以及 options 中的模板配置和迁移标记；不涉及授信流水、授信余额与日志库。
-- 本脚本不写 user_pricing_groups 的业务行。旧配置展开和用户授权由 Excel 导入完成，
-- 导入后运行同目录 20261212_pricing_groups_v4_postgresql_import_verify.sql 校验。
-- 一次执行只补缺失的基础分组/选项标记，不覆盖管理员后来的修改：
--   1. GroupRatio → pricing_groups；
--   2. 早期 v4 模板表 → options.pricing_group_templates，abilities.source 归一；
--   3. users.pricing_group_version 列与旧版本表迁移。
-- 本脚本不访问日志库，不写用户级授权。其余新增列（tokens / logs / tasks）是纯 DDL，
-- 由应用 AutoMigrate 创建，不涉及数据搬运。
-- 授信相关表与列（credit_records、users.credit_*、vip_daily_consumptions.credit_quota）
-- 不在本脚本范围内，由单独的发版流程处理。
-- 见同目录 20261212_pricing_groups_v4_runbook.md。
\set ON_ERROR_STOP on
\if :{?target_schema}
\else
  \set target_schema public
\endif
\timing on

\if :{?lock_timeout}
\else
  \set lock_timeout 15s
\endif
\if :{?statement_timeout}
\else
  \set statement_timeout 0
\endif

BEGIN ISOLATION LEVEL READ COMMITTED;
SET LOCAL lock_timeout = :'lock_timeout';
SET LOCAL statement_timeout = :'statement_timeout';
SET LOCAL idle_in_transaction_session_timeout = '60s';
SET LOCAL row_security = off;
SET LOCAL search_path TO :"target_schema", pg_temp;
SELECT set_config('pricing_v4_migration.schema', :'target_schema', true);

DO $preflight$
DECLARE
    target_schema text := current_setting('pricing_v4_migration.schema');
    write_tables text[] := ARRAY[
        'users', 'options', 'abilities', 'pricing_groups',
        'user_pricing_groups'
    ];
    unexpected text;
BEGIN
    IF current_setting('server_version_num')::integer < 150000 THEN
        RAISE EXCEPTION 'PostgreSQL 15 or later is required';
    END IF;
    IF current_schema() IS DISTINCT FROM target_schema
       OR target_schema LIKE 'pg\_%' OR target_schema = 'information_schema' THEN
        RAISE EXCEPTION 'Invalid application schema: %', target_schema;
    END IF;
    IF NOT pg_try_advisory_xact_lock(hashtext('pricing_groups_v4'), hashtext(target_schema)) THEN
        RAISE EXCEPTION 'Another pricing groups v4 migration is running';
    END IF;
    IF NOT (SELECT count(*) = 3 FROM pg_class
            WHERE relnamespace = current_schema()::regnamespace AND relkind = 'r'
              AND relname IN ('users', 'options', 'abilities')) THEN
        RAISE EXCEPTION 'Expected application tables users, options, abilities';
    END IF;
    IF EXISTS (
        SELECT 1 FROM options
        WHERE key = 'PricingGroupV2Read' AND lower(value) = 'true'
    ) THEN
        RAISE EXCEPTION 'PricingGroupV2Read must be false during prepare/import';
    END IF;

    -- Standard application tables have no custom write handlers. Stop before DDL if a
    -- custom handler or partition could redirect effects outside the tables listed above.
    SELECT c.relname INTO unexpected
    FROM pg_class c
    WHERE c.relnamespace = current_schema()::regnamespace AND c.relname = ANY(write_tables)
      AND (c.relkind <> 'r' OR c.relispartition OR c.relhasrules
        OR EXISTS (SELECT 1 FROM pg_inherits i WHERE i.inhparent = c.oid OR i.inhrelid = c.oid)
        OR EXISTS (SELECT 1 FROM pg_trigger t WHERE t.tgrelid = c.oid AND NOT t.tgisinternal AND t.tgenabled <> 'D')
        OR EXISTS (SELECT 1 FROM pg_constraint f WHERE f.confrelid = c.oid AND f.contype = 'f'
                   AND f.confupdtype IN ('c', 'n', 'd')))
    LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'Review custom trigger, rule, inheritance or cascading FK on %.%', target_schema, unexpected;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_event_trigger WHERE evtenabled <> 'D') THEN
        RAISE EXCEPTION 'Review active DDL event triggers before migrating';
    END IF;
END
$preflight$;

-- 维护窗口：先对应用表拿 ACCESS EXCLUSIVE。之后所有旧配置读取、新表 DDL 与数据展开
-- 都在没有并发写入的稳定状态上执行；READ COMMITTED 下每条语句读到最新已提交数据。
-- 锁在事务提交前一直持有，期间应用对该库的读写会被阻塞（见 runbook）。
LOCK TABLE users, options, abilities IN ACCESS EXCLUSIVE MODE;

\echo [1/4] Checking source configuration
-- These defaults are from setting/ratio_setting/group_ratio.go and setting/user_usable_group.go.
CREATE TEMP TABLE v4_source_options ON COMMIT DROP AS
SELECT defaults.key, COALESCE(o.value::jsonb, defaults.value) AS value
FROM (VALUES
    ('GroupRatio', '{"default":1,"vip":1,"svip":1}'::jsonb),
    ('GroupGroupRatio', '{"vip":{"edit_this":0.9}}'::jsonb),
    ('UserUsableGroups', '{"default":"默认分组","vip":"vip分组"}'::jsonb),
    ('group_ratio_setting.group_special_usable_group', '{"vip":{"append_1":"vip_special_group_1","-:remove_1":"vip_removed_group_1"}}'::jsonb),
    ('group_ratio_setting.user_group_visible_groups', '{}'::jsonb)
) defaults(key, value)
LEFT JOIN options o ON o.key = defaults.key;

DO $options$
DECLARE
    invalid text;
BEGIN
    SELECT key INTO invalid FROM v4_source_options WHERE jsonb_typeof(value) <> 'object' LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'Expected JSON object in option %', invalid;
    END IF;
    SELECT o.key INTO invalid
    FROM v4_source_options o CROSS JOIN LATERAL jsonb_each(o.value) item
    WHERE jsonb_typeof(item.value) <> CASE o.key
        WHEN 'GroupRatio' THEN 'number'
        WHEN 'UserUsableGroups' THEN 'string'
        WHEN 'group_ratio_setting.user_group_visible_groups' THEN 'array'
        ELSE 'object'
    END
    LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'Invalid JSON value type in option %', invalid;
    END IF;
    IF EXISTS (
        SELECT 1 FROM v4_source_options o CROSS JOIN LATERAL jsonb_each(o.value) section
        CROSS JOIN LATERAL jsonb_each(CASE WHEN jsonb_typeof(section.value) = 'object' THEN section.value END) item
        WHERE o.key IN ('GroupGroupRatio', 'group_ratio_setting.group_special_usable_group')
          AND jsonb_typeof(item.value) <> CASE WHEN o.key = 'GroupGroupRatio' THEN 'number' ELSE 'string' END
    ) OR EXISTS (
        SELECT 1 FROM v4_source_options o CROSS JOIN LATERAL jsonb_each(o.value) section
        CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(section.value) = 'array' THEN section.value END) item
        WHERE o.key = 'group_ratio_setting.user_group_visible_groups' AND jsonb_typeof(item.value) <> 'string'
    ) THEN
        RAISE EXCEPTION 'Invalid nested JSON type in legacy group configuration';
    END IF;
END
$options$;

CREATE TEMP TABLE v4_base_ratios ON COMMIT DROP AS
SELECT item.key AS name, item.value::numeric AS ratio
FROM v4_source_options o CROSS JOIN LATERAL jsonb_each(o.value) item
WHERE o.key = 'GroupRatio' AND item.key <> '';

-- The application consumes these ratios as float64. Validate representability without
-- losing the precision of the stored JSON number through a float-to-numeric round trip.
DO $base_ratios$
BEGIN
    PERFORM ratio::double precision FROM v4_base_ratios;
END
$base_ratios$;

\echo [2/4] Preparing v4 tables, columns and indexes
CREATE TABLE IF NOT EXISTS pricing_groups (
    id bigserial PRIMARY KEY, name varchar(64), default_ratio numeric, user_selectable boolean,
    status bigint, description text, cost_ratio numeric DEFAULT 0,
    created_at bigint, updated_at bigint
);
CREATE TABLE IF NOT EXISTS user_pricing_groups (
    id bigserial PRIMARY KEY, user_id bigint, group_name varchar(64), pricing_mode varchar(16),
    ratio_override numeric, ratio_spread numeric, is_default boolean, visible boolean, legacy_managed boolean,
    created_at bigint, updated_at bigint
);
-- 新表建好后立刻独占，后续 ALTER 与数据写入期间不接受并发访问。
LOCK TABLE pricing_groups, user_pricing_groups IN ACCESS EXCLUSIVE MODE;
-- 早期 v4 构建可能已经建过这两张表：补齐脚本用到的列，避免读到的列为 NULL 或缺列。
ALTER TABLE pricing_groups
    ADD COLUMN IF NOT EXISTS name varchar(64),
    ADD COLUMN IF NOT EXISTS default_ratio numeric,
    ADD COLUMN IF NOT EXISTS user_selectable boolean,
    ADD COLUMN IF NOT EXISTS status bigint,
    ADD COLUMN IF NOT EXISTS description text,
    ADD COLUMN IF NOT EXISTS cost_ratio numeric DEFAULT 0,
    ADD COLUMN IF NOT EXISTS created_at bigint,
    ADD COLUMN IF NOT EXISTS updated_at bigint;
ALTER TABLE user_pricing_groups
    ADD COLUMN IF NOT EXISTS pricing_mode varchar(16),
    ADD COLUMN IF NOT EXISTS ratio_override numeric,
    ADD COLUMN IF NOT EXISTS ratio_spread numeric,
    ADD COLUMN IF NOT EXISTS is_default boolean,
    ADD COLUMN IF NOT EXISTS visible boolean,
    ADD COLUMN IF NOT EXISTS legacy_managed boolean,
    ADD COLUMN IF NOT EXISTS created_at bigint,
    ADD COLUMN IF NOT EXISTS updated_at bigint;

-- 类型与 model/user.go 的 not null;default:0 一致，应用 AutoMigrate 不会再次 ALTER。
ALTER TABLE users
    ADD COLUMN IF NOT EXISTS pricing_group_version bigint NOT NULL DEFAULT 0;

-- 与应用 BackfillPricingGroupUserSelectable 同序：先抢占 v2 标记，只有抢到、
-- 且没有更早的 v1 标记时才把旧默认值补成「可授权」。先抢标记再更新，
-- 重复执行不会把管理员后来显式设置的 false 翻回 true。
-- NULL 单独处理：它只可能来自建列时没写默认值，不代表管理员意图，任何时候都补成可授权。
DO $pricing_group_selectable$
DECLARE
    claimed boolean;
BEGIN
    INSERT INTO options (key, value) VALUES ('pricing_group_user_selectable_backfilled_v2', '1')
    ON CONFLICT (key) DO NOTHING;
    claimed := FOUND;
    IF claimed AND NOT EXISTS (
        SELECT 1 FROM options WHERE key = 'pricing_group_user_selectable_backfilled_v1'
    ) THEN
        UPDATE pricing_groups SET user_selectable = true
        WHERE user_selectable IS NULL OR user_selectable = false;
    ELSE
        UPDATE pricing_groups SET user_selectable = true
        WHERE user_selectable IS NULL;
    END IF;
END
$pricing_group_selectable$;

DO $pricing_group_versions$
BEGIN
    INSERT INTO options (key, value) VALUES ('user_pricing_group_versions_moved_v1', '1')
    ON CONFLICT (key) DO NOTHING;
    IF FOUND AND to_regclass(format('%I.user_pricing_group_versions', current_schema())) IS NOT NULL THEN
        UPDATE users u
        SET pricing_group_version = v.version
        FROM user_pricing_group_versions v
        WHERE v.user_id = u.id AND v.version > 0 AND u.pricing_group_version = 0;
    END IF;
END
$pricing_group_versions$;

DO $pricing_group_templates$
DECLARE
    templates jsonb := '{}'::jsonb;
BEGIN
    IF EXISTS (SELECT 1 FROM options WHERE key = 'pricing_group_templates') THEN
        RETURN;
    END IF;
    IF to_regclass(format('%I.user_group_pricing_templates', current_schema())) IS NOT NULL THEN
        SELECT COALESCE(jsonb_object_agg(user_group, names), '{}'::jsonb)
        INTO templates
        FROM (
            SELECT user_group, jsonb_agg(DISTINCT group_name ORDER BY group_name) AS names
            FROM user_group_pricing_templates
            WHERE user_group <> '' AND group_name <> ''
            GROUP BY user_group
        ) grouped;
    END IF;
    INSERT INTO options (key, value) VALUES ('pricing_group_templates', templates::text)
    ON CONFLICT (key) DO NOTHING;
END
$pricing_group_templates$;

ALTER TABLE abilities ADD COLUMN IF NOT EXISTS source varchar(16) DEFAULT '';

CREATE UNIQUE INDEX IF NOT EXISTS idx_pricing_groups_name ON pricing_groups (name);
CREATE INDEX IF NOT EXISTS idx_pricing_groups_status ON pricing_groups (status);
CREATE UNIQUE INDEX IF NOT EXISTS idx_user_pricing_group ON user_pricing_groups (user_id, group_name);
CREATE INDEX IF NOT EXISTS idx_user_pricing_groups_user_id ON user_pricing_groups (user_id);
CREATE INDEX IF NOT EXISTS idx_user_pricing_groups_visible ON user_pricing_groups (visible);

\echo [3/4] Seeding base pricing groups
WITH inserted AS (
    INSERT INTO pricing_groups (name, default_ratio, user_selectable, status, description, cost_ratio, created_at, updated_at)
    SELECT name, ratio, true, 1, '', 0, floor(extract(epoch FROM now())), floor(extract(epoch FROM now()))
    FROM v4_base_ratios b
    WHERE NOT EXISTS (SELECT 1 FROM pricing_groups p WHERE p.name = b.name)
    ON CONFLICT (name) DO NOTHING
    RETURNING 1
)
SELECT count(*) AS pricing_groups_inserted FROM inserted;

ANALYZE pricing_groups;

\echo [4/4] Verifying pricing groups and reporting import prerequisites

-- 早期 v4 构建或手工 ALTER 可能留下 NULL：先归一，避免被当成停用/不可授权后
-- 永久跳过回填，也避免应用侧读到 NULL 时按零值处理。
UPDATE pricing_groups SET cost_ratio = 0 WHERE cost_ratio IS NULL;
-- 与 [2/4] 同向：NULL 只可能来自「建列时没写默认值」，不代表管理员意图，
-- 一律补成可授权。写成 false 会让整组变成不可新授权，而下面的 verify 只看
-- 「不为 NULL」，检查不出来。
UPDATE pricing_groups SET user_selectable = true WHERE user_selectable IS NULL;
-- default_ratio 是运行时唯一取值函数的输入：NULL 代表「未知」，不是「免费」。
-- 归一到 1.0（中性倍率）。归一成 0 时，未开「允许 0 倍率」会让整组退到 fallback
-- 1.0 并持续告警，开了开关则直接把整组打成免费，两者都是静默改价。
CREATE TEMP TABLE v4_null_base_ratios ON COMMIT DROP AS
SELECT name FROM pricing_groups WHERE default_ratio IS NULL;
UPDATE pricing_groups SET default_ratio = 1.0 WHERE default_ratio IS NULL;
-- status 不做归一：NULL 只可能来自早期构建，无法区分「管理员停用」与「建列未写默认」。
-- 强行置 1 会静默复活已停用分组并恢复路由；保持 NULL（运行时读作停用）并在 [4/4] 列出。
UPDATE abilities SET source = '' WHERE source IS NULL;

DO $verify$
BEGIN
    IF EXISTS (SELECT 1 FROM v4_base_ratios b WHERE NOT EXISTS (SELECT 1 FROM pricing_groups p WHERE p.name = b.name)) THEN
        RAISE EXCEPTION 'Base pricing group verification failed';
    END IF;
    -- 可授权状态不接受 NULL：启动兜底已被本脚本的 v2 标记跳过，NULL 会永久变成不可授权。
    IF EXISTS (SELECT 1 FROM pricing_groups WHERE user_selectable IS NULL) THEN
        RAISE EXCEPTION 'pricing_groups.user_selectable is NULL after backfill';
    END IF;
    -- default_ratio 被读成 0 会让整组按 fallback 1.0 计费，必须在切读前挡住。
    IF EXISTS (SELECT 1 FROM pricing_groups WHERE default_ratio IS NULL) THEN
        RAISE EXCEPTION 'pricing_groups.default_ratio is NULL after normalization';
    END IF;
END
$verify$;

-- 归一时确实是 NULL 的基础倍率：已按 1.0（中性倍率）落库，请逐个确认是否符合预期。
SELECT name AS base_ratio_normalized_to_one FROM v4_null_base_ratios ORDER BY name;
-- status 为 NULL 的定价分组：运行时按停用处理、不参与路由，请确认是否需要手动启用。
SELECT name AS pricing_group_with_null_status FROM pricing_groups WHERE status IS NULL ORDER BY name;

SELECT b.name, b.ratio AS legacy_base_ratio, p.default_ratio AS kept_base_ratio,
       p.status AS kept_status, p.user_selectable AS kept_user_selectable
FROM v4_base_ratios b JOIN pricing_groups p USING (name)
WHERE p.default_ratio IS DISTINCT FROM b.ratio OR p.status IS DISTINCT FROM 1;

-- 导入前检查：user_pricing_groups 应为空；非空说明已有早期 v4 数据或导入提前执行过。
SELECT (SELECT count(*) FROM pricing_groups) AS pricing_groups,
       (SELECT count(*) FROM user_pricing_groups) AS user_pricing_groups_rows_existing;

COMMIT;
\echo Pricing groups v4 prepare committed. Next: import user_pricing_groups, then run 20261212_pricing_groups_v4_postgresql_import_verify.sql.
