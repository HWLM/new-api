-- 定价分组 v4 导入后校验（不含授信），适用 PostgreSQL 15+ 和 psql。
-- 读取旧配置构造期望集，校验 user_pricing_groups 与导入结果是否一致。
-- 期望集口径：旧可见集 + 用户自身分组（旧 GroupRatio 中存在）+ 仅 GroupGroupRatio
-- 的隐藏项（分组存在）。该口径与交付的 Excel sheet2 一致。
-- 本脚本不改写任何永久表，只创建 ON COMMIT DROP 临时表；失败时 RAISE，事务回滚。
-- 运行前：user_pricing_groups 已导入；PricingGroupV2Read 仍为 false。
-- 当前按「上线前后实际倍率一致」严格校验；若本次有意调价，ratio_mismatches 会列出差异，
-- 脚本仍会失败，需先确认差异清单再决定是否调整校验口径。
-- psql -X -d 'service=new-api' -v target_schema=public \
--   -f docs/migrations/20261212_pricing_groups_v4_postgresql_import_verify.sql
-- 可选变量：-v lock_timeout=15s（默认 15s）、-v statement_timeout=0（默认不限）。
\set ON_ERROR_STOP on
\if :{?target_schema}
\else
  \set target_schema public
\endif
\if :{?lock_timeout}
\else
  \set lock_timeout 15s
\endif
\if :{?statement_timeout}
\else
  \set statement_timeout 0
\endif
\pset pager off

BEGIN ISOLATION LEVEL REPEATABLE READ;
SET LOCAL lock_timeout = :'lock_timeout';
SET LOCAL statement_timeout = :'statement_timeout';
SET LOCAL idle_in_transaction_session_timeout = '60s';
SET LOCAL row_security = off;
SET LOCAL search_path TO :"target_schema", pg_temp;
SELECT set_config('pricing_v4_verify.schema', :'target_schema', true);

DO $preflight$
DECLARE
    target_schema text := current_setting('pricing_v4_verify.schema');
    table_count integer;
BEGIN
    IF current_setting('server_version_num')::integer < 150000 THEN
        RAISE EXCEPTION 'PostgreSQL 15 or later is required';
    END IF;
    IF current_schema() IS DISTINCT FROM target_schema
       OR target_schema LIKE 'pg\_%' OR target_schema = 'information_schema' THEN
        RAISE EXCEPTION 'Invalid application schema: %', target_schema;
    END IF;
    SELECT count(*) INTO table_count
    FROM pg_class
    WHERE relnamespace = current_schema()::regnamespace AND relkind = 'r'
      AND relname IN ('users', 'options', 'abilities', 'pricing_groups', 'user_pricing_groups');
    IF table_count <> 5 THEN
        RAISE EXCEPTION 'Expected tables users, options, abilities, pricing_groups, user_pricing_groups; run the prepare script first';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = target_schema AND table_name = 'users'
          AND column_name = 'pricing_group_version'
    ) THEN
        RAISE EXCEPTION 'users.pricing_group_version missing; run the prepare script first';
    END IF;
    IF EXISTS (
        SELECT 1 FROM options
        WHERE key = 'PricingGroupV2Read' AND lower(value) = 'true'
    ) THEN
        RAISE EXCEPTION 'PricingGroupV2Read must be false during import verification';
    END IF;
END
$preflight$;

\echo [1/5] Checking legacy configuration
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

DO $base_ratios$
BEGIN
    PERFORM ratio::double precision FROM v4_base_ratios;
END
$base_ratios$;

\echo [2/5] Building expected grants from legacy configuration
CREATE TEMP TABLE v4_users ON COMMIT DROP AS
SELECT id, COALESCE(username, '') AS username, COALESCE("group", '') AS user_group,
       pricing_group_version, role, status
FROM users WHERE deleted_at IS NULL;
ANALYZE v4_users;

CREATE TEMP TABLE v4_group_rules ON COMMIT DROP AS
SELECT groups.user_group, COALESCE(visible.value -> groups.user_group, '[]') AS explicit_groups,
       COALESCE(special.value -> groups.user_group, '{}') AS exceptions,
       COALESCE(ratios.value -> groups.user_group, '{}') AS ratios,
       selectable.value AS selectable
FROM (SELECT DISTINCT user_group FROM v4_users) groups
CROSS JOIN v4_source_options visible CROSS JOIN v4_source_options special
CROSS JOIN v4_source_options ratios CROSS JOIN v4_source_options selectable
WHERE visible.key = 'group_ratio_setting.user_group_visible_groups'
  AND special.key = 'group_ratio_setting.group_special_usable_group'
  AND ratios.key = 'GroupGroupRatio' AND selectable.key = 'UserUsableGroups';

DO $group_rules$
DECLARE
    conflict text;
BEGIN
    SELECT format('%s / %s', r.user_group, item.name) INTO conflict
    FROM v4_group_rules r CROSS JOIN LATERAL jsonb_array_elements_text(r.explicit_groups) item(name)
    WHERE r.user_group NOT IN ('', item.name) AND r.selectable ? item.name
      AND (item.name = 'auto' OR EXISTS (SELECT 1 FROM pricing_groups p WHERE p.name = item.name))
      AND r.exceptions ? ('-:' || item.name)
      AND (r.exceptions ? ('+:' || item.name)
           OR (left(item.name, 2) NOT IN ('+:', '-:') AND r.exceptions ? item.name))
    LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'Ambiguous legacy add/remove rules: %', conflict;
    END IF;
END
$group_rules$;

CREATE TEMP TABLE v4_group_grants ON COMMIT DROP AS
WITH candidates AS (
    SELECT r.user_group, item.name AS group_name, true AS visible
    FROM v4_group_rules r CROSS JOIN LATERAL jsonb_array_elements_text(r.explicit_groups) item(name)
    WHERE r.selectable ? item.name
      AND (EXISTS (SELECT 1 FROM v4_base_ratios b WHERE b.name = item.name) OR item.name = 'auto')
      AND (r.user_group = '' OR NOT (r.exceptions ? ('-:' || item.name)))
    UNION ALL
    SELECT r.user_group, item.name, true
    FROM v4_group_rules r
    CROSS JOIN LATERAL (
        SELECT CASE WHEN keys.name LIKE '+:%' THEN substr(keys.name, 3) ELSE keys.name END AS name
        FROM jsonb_object_keys(r.exceptions) AS keys(name)
        WHERE keys.name NOT LIKE '-:%'
    ) item
    WHERE item.name <> '' AND item.name <> 'auto'
      AND NOT (r.exceptions ? ('-:' || item.name))
      AND EXISTS (SELECT 1 FROM v4_base_ratios b WHERE b.name = item.name)
    UNION ALL
    SELECT r.user_group, name, false
    FROM v4_group_rules r CROSS JOIN LATERAL jsonb_object_keys(r.ratios) item(name)
)
SELECT c.user_group, c.group_name, bool_or(c.visible) AS visible,
       (r.ratios -> c.group_name)::numeric AS ratio_override,
       p.id IS NOT NULL OR (c.group_name = 'auto' AND bool_or(c.visible)) AS has_target
FROM candidates c JOIN v4_group_rules r USING (user_group)
LEFT JOIN pricing_groups p ON p.name = c.group_name
GROUP BY c.user_group, c.group_name, r.ratios, p.id;
ANALYZE v4_group_grants;

DO $grant_ratios$
BEGIN
    PERFORM ratio_override::double precision FROM v4_group_grants WHERE has_target;
END
$grant_ratios$;

CREATE TEMP TABLE v4_expected_grants ON COMMIT DROP AS
SELECT u.id AS user_id, g.group_name, g.visible, g.ratio_override
FROM v4_users u JOIN v4_group_grants g USING (user_group)
WHERE g.has_target;
ANALYZE v4_expected_grants;

-- Excel 口径：用户自身分组若在旧 GroupRatio（并已落到 pricing_groups），补为可见行。
INSERT INTO v4_expected_grants (user_id, group_name, visible, ratio_override)
SELECT u.id, u.user_group, true, (r.ratios ->> u.user_group)::numeric
FROM v4_users u
JOIN v4_group_rules r USING (user_group)
JOIN v4_base_ratios b ON b.name = u.user_group
JOIN pricing_groups p ON p.name = u.user_group
WHERE u.user_group <> ''
  AND NOT EXISTS (
      SELECT 1 FROM v4_expected_grants e
      WHERE e.user_id = u.id AND e.group_name = u.user_group
  );

-- 旧规则若把自身分组作为隐藏 GGR 行，Excel 口径下它应是可见行。
UPDATE v4_expected_grants e
SET visible = true
FROM v4_users u
WHERE u.id = e.user_id
  AND e.group_name = u.user_group
  AND EXISTS (SELECT 1 FROM pricing_groups p WHERE p.name = u.user_group);

\echo [3/5] Building validation summary
CREATE TEMP TABLE v4_validation ON COMMIT DROP AS
SELECT
    (SELECT count(*) FROM v4_base_ratios b
      WHERE NOT EXISTS (SELECT 1 FROM pricing_groups p WHERE p.name = b.name)) AS missing_base_pricing_groups,
    (SELECT count(*) FROM v4_expected_grants) AS expected_rows,
    (SELECT count(*) FROM user_pricing_groups) AS imported_rows,
    (SELECT count(*) FROM v4_expected_grants e
       LEFT JOIN user_pricing_groups g
         ON g.user_id = e.user_id AND g.group_name = e.group_name
      WHERE g.id IS NULL) AS missing_expected_rows,
    (SELECT count(*) FROM user_pricing_groups g
       LEFT JOIN v4_expected_grants e
         ON e.user_id = g.user_id AND e.group_name = g.group_name
      WHERE e.user_id IS NULL) AS extra_imported_rows,
    (SELECT count(*) FROM v4_expected_grants e
       JOIN user_pricing_groups g
         ON g.user_id = e.user_id AND g.group_name = e.group_name
      WHERE g.visible IS DISTINCT FROM e.visible) AS visible_mismatches,
    (SELECT count(*) FROM v4_expected_grants e
       JOIN v4_base_ratios b ON b.name = e.group_name
       JOIN user_pricing_groups g
         ON g.user_id = e.user_id AND g.group_name = e.group_name
       JOIN pricing_groups p ON p.name = g.group_name
      WHERE e.group_name <> 'auto'
        AND ROUND(COALESCE(e.ratio_override, b.ratio, 1), 4) IS DISTINCT FROM
            ROUND(CASE
                WHEN g.pricing_mode = 'spread' THEN p.default_ratio + g.ratio_spread
                WHEN g.pricing_mode = 'fixed' THEN COALESCE(g.ratio_override, p.default_ratio)
                ELSE NULL
            END, 4)) AS ratio_mismatches,
    (SELECT count(*) FROM user_pricing_groups
      WHERE group_name <> 'auto'
        AND (pricing_mode IS NULL OR pricing_mode NOT IN ('fixed', 'spread')
          OR (pricing_mode = 'fixed' AND (ratio_override IS NULL OR ratio_spread IS NOT NULL))
          OR (pricing_mode = 'spread' AND (ratio_spread IS NULL OR ratio_override IS NOT NULL)))) AS invalid_mode_rows,
    (SELECT count(*) FROM user_pricing_groups
      WHERE visible IS NULL OR is_default IS NULL) AS null_flag_rows,
    (SELECT count(*) FROM (
        SELECT user_id FROM user_pricing_groups WHERE is_default
        GROUP BY user_id HAVING count(*) > 1
     ) grouped) AS users_with_multiple_defaults,
    (SELECT count(*) FROM user_pricing_groups
      WHERE is_default AND visible IS NOT TRUE) AS hidden_defaults,
    (SELECT count(*) FROM (
        SELECT DISTINCT e.user_id FROM v4_expected_grants e
     ) expected_users
     WHERE NOT EXISTS (
        SELECT 1 FROM user_pricing_groups g
        WHERE g.user_id = expected_users.user_id AND g.is_default
     )) AS users_missing_default,
    (SELECT count(*) FROM v4_users u
       JOIN v4_expected_grants e
         ON e.user_id = u.id AND e.group_name = u.user_group
      WHERE e.visible
        AND NOT EXISTS (
            SELECT 1 FROM user_pricing_groups g
            WHERE g.user_id = u.id AND g.is_default AND g.visible
              AND g.group_name = u.user_group
        )) AS default_not_own_group,
    (SELECT count(*) FROM users u
      WHERE u.deleted_at IS NULL AND u.pricing_group_version = 0) AS live_users_zero_version,
    (SELECT count(*) FROM user_pricing_groups
      WHERE legacy_managed IS DISTINCT FROM false) AS legacy_managed_rows,
    (SELECT count(*) FROM user_pricing_groups
      WHERE created_at IS NULL OR updated_at IS NULL
        OR created_at <= 0 OR updated_at <= 0) AS invalid_timestamp_rows,
    (SELECT count(*) FROM user_pricing_groups g
      WHERE g.visible AND g.group_name <> 'auto'
        AND NOT EXISTS (SELECT 1 FROM pricing_groups p WHERE p.name = g.group_name)) AS visible_orphans;

SELECT missing_base_pricing_groups, expected_rows, imported_rows, missing_expected_rows, extra_imported_rows,
       visible_mismatches, ratio_mismatches, invalid_mode_rows, null_flag_rows,
       users_with_multiple_defaults, hidden_defaults, users_missing_default,
       default_not_own_group, live_users_zero_version, legacy_managed_rows, invalid_timestamp_rows,
       visible_orphans
FROM v4_validation;

\echo [4/5] Listing mismatches (first 200 per category)
SELECT e.user_id, u.username, u.user_group, e.group_name, e.visible, e.ratio_override
FROM v4_expected_grants e
JOIN v4_users u ON u.id = e.user_id
LEFT JOIN user_pricing_groups g
  ON g.user_id = e.user_id AND g.group_name = e.group_name
WHERE g.id IS NULL
ORDER BY e.user_id, e.group_name
LIMIT 200;

SELECT g.user_id, u.username, u.user_group, g.group_name, g.pricing_mode, g.visible,
       g.ratio_override, g.ratio_spread
FROM user_pricing_groups g
LEFT JOIN v4_users u ON u.id = g.user_id
LEFT JOIN v4_expected_grants e
  ON e.user_id = g.user_id AND e.group_name = g.group_name
WHERE e.user_id IS NULL
ORDER BY g.user_id, g.group_name
LIMIT 200;

SELECT e.user_id, u.username, e.group_name,
       e.visible AS expected_visible, g.visible AS imported_visible
FROM v4_expected_grants e
JOIN v4_users u ON u.id = e.user_id
JOIN user_pricing_groups g
  ON g.user_id = e.user_id AND g.group_name = e.group_name
WHERE g.visible IS DISTINCT FROM e.visible
ORDER BY e.user_id, e.group_name
LIMIT 200;

SELECT e.user_id, u.username, e.group_name, e.visible,
       ROUND(COALESCE(e.ratio_override, b.ratio, 1), 4) AS expected_ratio,
       g.pricing_mode,
       ROUND(CASE
           WHEN g.pricing_mode = 'spread' THEN p.default_ratio + g.ratio_spread
           WHEN g.pricing_mode = 'fixed' THEN COALESCE(g.ratio_override, p.default_ratio)
           ELSE NULL
       END, 4) AS imported_effective_ratio
FROM v4_expected_grants e
JOIN v4_users u ON u.id = e.user_id
JOIN v4_base_ratios b ON b.name = e.group_name
JOIN user_pricing_groups g
  ON g.user_id = e.user_id AND g.group_name = e.group_name
JOIN pricing_groups p ON p.name = g.group_name
WHERE e.group_name <> 'auto'
  AND ROUND(COALESCE(e.ratio_override, b.ratio, 1), 4) IS DISTINCT FROM
      ROUND(CASE
          WHEN g.pricing_mode = 'spread' THEN p.default_ratio + g.ratio_spread
          WHEN g.pricing_mode = 'fixed' THEN COALESCE(g.ratio_override, p.default_ratio)
          ELSE NULL
      END, 4)
ORDER BY e.user_id, e.group_name
LIMIT 200;

SELECT g.user_id, u.username, g.group_name, g.pricing_mode, g.ratio_override, g.ratio_spread
FROM user_pricing_groups g
LEFT JOIN v4_users u ON u.id = g.user_id
WHERE g.group_name <> 'auto'
  AND (g.pricing_mode IS NULL OR g.pricing_mode NOT IN ('fixed', 'spread')
    OR (g.pricing_mode = 'fixed' AND (g.ratio_override IS NULL OR g.ratio_spread IS NOT NULL))
    OR (g.pricing_mode = 'spread' AND (g.ratio_spread IS NULL OR g.ratio_override IS NOT NULL)))
ORDER BY g.user_id, g.group_name
LIMIT 200;

SELECT u.id AS user_id, u.username, u.user_group,
       (SELECT count(*) FROM user_pricing_groups g
         WHERE g.user_id = u.id AND g.is_default) AS default_count,
       (SELECT string_agg(g.group_name, ',' ORDER BY g.group_name)
          FROM user_pricing_groups g
         WHERE g.user_id = u.id AND g.is_default) AS default_groups
FROM v4_users u
WHERE EXISTS (SELECT 1 FROM v4_expected_grants e WHERE e.user_id = u.id)
  AND (
    (SELECT count(*) FROM user_pricing_groups g
      WHERE g.user_id = u.id AND g.is_default) <> 1
    OR EXISTS (SELECT 1 FROM user_pricing_groups g
                WHERE g.user_id = u.id AND g.is_default AND g.visible IS NOT TRUE)
    OR (EXISTS (SELECT 1 FROM v4_expected_grants e
                 WHERE e.user_id = u.id AND e.group_name = u.user_group AND e.visible)
        AND NOT EXISTS (SELECT 1 FROM user_pricing_groups g
                         WHERE g.user_id = u.id AND g.is_default AND g.visible
                           AND g.group_name = u.user_group))
  )
ORDER BY u.id
LIMIT 200;

SELECT u.id, u.username, u."group" AS user_group, u.pricing_group_version
FROM users u
WHERE u.deleted_at IS NULL AND u.pricing_group_version = 0
ORDER BY u.id
LIMIT 200;

SELECT g.user_id, u.username, g.group_name, g.legacy_managed
FROM user_pricing_groups g
LEFT JOIN v4_users u ON u.id = g.user_id
WHERE g.legacy_managed IS DISTINCT FROM false
ORDER BY g.user_id, g.group_name
LIMIT 200;

SELECT g.user_id, u.username, g.group_name, g.created_at, g.updated_at
FROM user_pricing_groups g
LEFT JOIN v4_users u ON u.id = g.user_id
WHERE g.created_at IS NULL OR g.updated_at IS NULL
   OR g.created_at <= 0 OR g.updated_at <= 0
ORDER BY g.user_id, g.group_name
LIMIT 200;

SELECT g.user_id, u.username, g.group_name, g.visible
FROM user_pricing_groups g
LEFT JOIN v4_users u ON u.id = g.user_id
WHERE g.visible AND g.group_name <> 'auto'
  AND NOT EXISTS (SELECT 1 FROM pricing_groups p WHERE p.name = g.group_name)
ORDER BY g.user_id, g.group_name
LIMIT 200;

\echo [5/5] Legacy configuration exceptions and users without grants (informational)
SELECT r.user_group, item.name AS missing_pricing_group,
       (SELECT count(*) FROM v4_users u WHERE u.user_group = r.user_group) AS users_affected
FROM v4_group_rules r
CROSS JOIN LATERAL jsonb_object_keys(r.ratios) item(name)
WHERE NOT EXISTS (SELECT 1 FROM pricing_groups p WHERE p.name = item.name)
ORDER BY r.user_group, item.name;

SELECT u.id, u.username, u.user_group, u.pricing_group_version
FROM v4_users u
WHERE NOT EXISTS (SELECT 1 FROM user_pricing_groups g WHERE g.user_id = u.id)
ORDER BY u.id;

DO $verify$
DECLARE
    v record;
    problems text := '';
BEGIN
    SELECT * INTO v FROM v4_validation;
    IF v.missing_base_pricing_groups > 0 THEN
        problems := problems || format(E'\nmissing_base_pricing_groups=%s', v.missing_base_pricing_groups);
    END IF;
    IF v.missing_expected_rows > 0 THEN
        problems := problems || format(E'\nmissing_expected_rows=%s', v.missing_expected_rows);
    END IF;
    IF v.extra_imported_rows > 0 THEN
        problems := problems || format(E'\nextra_imported_rows=%s', v.extra_imported_rows);
    END IF;
    IF v.visible_mismatches > 0 THEN
        problems := problems || format(E'\nvisible_mismatches=%s', v.visible_mismatches);
    END IF;
    IF v.ratio_mismatches > 0 THEN
        problems := problems || format(E'\nratio_mismatches=%s', v.ratio_mismatches);
    END IF;
    IF v.invalid_mode_rows > 0 THEN
        problems := problems || format(E'\ninvalid_mode_rows=%s', v.invalid_mode_rows);
    END IF;
    IF v.null_flag_rows > 0 THEN
        problems := problems || format(E'\nnull_flag_rows=%s', v.null_flag_rows);
    END IF;
    IF v.users_with_multiple_defaults > 0 THEN
        problems := problems || format(E'\nusers_with_multiple_defaults=%s', v.users_with_multiple_defaults);
    END IF;
    IF v.hidden_defaults > 0 THEN
        problems := problems || format(E'\nhidden_defaults=%s', v.hidden_defaults);
    END IF;
    IF v.users_missing_default > 0 THEN
        problems := problems || format(E'\nusers_missing_default=%s', v.users_missing_default);
    END IF;
    IF v.default_not_own_group > 0 THEN
        problems := problems || format(E'\ndefault_not_own_group=%s', v.default_not_own_group);
    END IF;
    IF v.live_users_zero_version > 0 THEN
        problems := problems || format(E'\nlive_users_zero_version=%s', v.live_users_zero_version);
    END IF;
    IF v.legacy_managed_rows > 0 THEN
        problems := problems || format(E'\nlegacy_managed_rows=%s', v.legacy_managed_rows);
    END IF;
    IF v.invalid_timestamp_rows > 0 THEN
        problems := problems || format(E'\ninvalid_timestamp_rows=%s', v.invalid_timestamp_rows);
    END IF;
    IF v.visible_orphans > 0 THEN
        problems := problems || format(E'\nvisible_orphans=%s', v.visible_orphans);
    END IF;
    IF problems <> '' THEN
        RAISE EXCEPTION 'user_pricing_groups import verification failed:%', problems;
    END IF;
END
$verify$;

COMMIT;
\echo Pricing groups v4 import verification passed.
