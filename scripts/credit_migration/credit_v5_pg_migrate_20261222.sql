-- ============================================================================
-- 授信账务历史数据迁移（PostgreSQL）
--
-- 适用：仅在维护窗口、停止授信/额度/消费写入后执行一次。
-- 执行者：需要建表、建索引、写入 credit_records/vip_daily_consumptions/options 的权限。
-- 不要用只读的 readapi 账号执行本文件。
--
-- 执行前提（R-011）：
--   * 只支持单库部署（主库即日志库，public.logs 在同一库）。执行前必须在本会话
--     显式确认：SET credit_v5.log_db_mode = 'main';
--     独立 LOG_DB / ClickHouse 部署请按 credit_v5_pg_validation.md 人工作业，本脚本拒绝执行。
--   * 必须在当日零消耗窗口内执行：public.logs 今日无 type=2 消耗、今日日行全零、
--     public.credit_log_snapshot 为空；任一不满足即停止（见下方零消费前置校验）。
--
-- 已确认的迁移口径：
--   1. 旧流水按 user_id 分组，按 (created_at, id) 排序。
--      当前轮未结清金额 <= 0 即结束；下一次正向授信开新的一轮。
--      未结清时追加授信仍属于当前轮；负向授信冲回与回款都减少当前轮余额。
--   2. 能从旧管理日志唯一匹配的授信/冲回流，quota_delta 使用日志中的 quota（含正负）。
--   3. 其余缺日志的正向授信：仅对本次确认的旧账，假设这些用户历史上只有授信来源。
--      lifetime_supply = users.quota + users.used_quota（used_quota 为净消耗，退款已抵扣）。
--      缺日志合计 = lifetime_supply - 已匹配授信的 quota_delta 净额。
--      合计按各笔原授信金额比例分摊；每笔至少 1，余数按最大余数法分配。
--      这是轮次合计口径的反推，不是逐笔原始授予事实的恢复。
--      R-011：反推前先做资金来源硬校验——候选用户若存在充值/赠送管理日志、
--      在线充值日志（logs type=1）或已使用兑换码（redemptions.status=3）等非授信
--      供给证据，且未登记在 credit_v5_migration.inference_whitelist，整事务停止并
--      列出 user_id 清单转人工；人工确认仅授信来源后登记白名单再重跑。
--   4. 每个结束时余额 <= 0 的历史轮补一条 type=3、amount=0、settle_key=cycle_no 的结清行。
--      结束时间取该轮首次达到余额 <= 0 的记录时间。
--   5. 历史 vip_daily_consumptions：对所有旧授信/回款用户的历史日行
--      credited_quota = 原 quota（方案 A，保持旧报表口径）。
--   6. 超回款原样保留，不在轮次间结转；仅按上述余额 <= 0 结束该轮。
--   7. 已完成数据迁移并校验后，在同一事务最后启用 credit_v4_enabled=true。
--   8. R-011：首笔非正向授信（回款/负向冲回早于首笔正向授信）的用户不整事务失败，
--      写入 credit_v5_migration.manual_review（reason='repayment_before_first_credit'）
--      并保持 cycle_no=0；该用户不参与反推、补结清与 postcheck 6.4/6.6，其余用户继续迁移。
--
-- 没有向 credit_log_snapshot 回填任何旧日志：该表只接收上线后的新请求。
-- ============================================================================

-- ----------------------------------------------------------------------------
-- R-011 #3 入口校验（事务外第一条）：在任何 DDL/加锁之前拒绝非单库部署，
-- 不在错误库创建任何对象（含 credit_log_snapshot）。
-- ----------------------------------------------------------------------------
DO $log_db_mode_pre$
DECLARE
    mode text;
BEGIN
    mode := current_setting('credit_v5.log_db_mode', true);
    IF mode IS NULL OR mode <> 'main' THEN
        RAISE EXCEPTION '单库模式未确认：请先执行 SET credit_v5.log_db_mode = ''main'' 再运行本脚本；独立 LOG_DB 或 ClickHouse 部署请按 credit_v5_pg_validation.md 人工作业（本脚本拒绝执行，不会在错误库建 credit_log_snapshot）';
    END IF;
    IF to_regclass('public.logs') IS NULL THEN
        RAISE EXCEPTION '未找到 public.logs：本脚本只支持单库模式（主库含 public.logs）；独立 LOG_DB 或 ClickHouse 部署请按 credit_v5_pg_validation.md 人工作业';
    END IF;
END
$log_db_mode_pre$;

-- ----------------------------------------------------------------------------
-- R-011 #2 反推来源白名单表在事务外预建：迁移因缺少来源证据中止回滚后，
-- 运维仍可在此表登记已人工确认的用户后重跑；重跑保留已登记内容。
-- ----------------------------------------------------------------------------
CREATE SCHEMA IF NOT EXISTS credit_v5_migration;
CREATE TABLE IF NOT EXISTS credit_v5_migration.inference_whitelist (
    user_id bigint PRIMARY KEY
);

BEGIN;

-- ----------------------------------------------------------------------------
-- R-011 #3 入口校验（BEGIN 后第一段，仍在 LOCK 之前）：会话级显式确认单库模式。
-- ----------------------------------------------------------------------------
DO $log_db_mode$
DECLARE
    mode text;
BEGIN
    mode := current_setting('credit_v5.log_db_mode', true);
    IF mode IS NULL OR mode <> 'main' THEN
        RAISE EXCEPTION '单库模式未确认：请先执行 SET credit_v5.log_db_mode = ''main'' 再运行本脚本；独立 LOG_DB 或 ClickHouse 部署请按 credit_v5_pg_validation.md 人工作业（本脚本拒绝执行，不会在错误库建 credit_log_snapshot）';
    END IF;
    IF to_regclass('public.logs') IS NULL THEN
        RAISE EXCEPTION '未找到 public.logs：本脚本只支持单库模式（主库含 public.logs）；独立 LOG_DB 或 ClickHouse 部署请按 credit_v5_pg_validation.md 人工作业';
    END IF;
END
$log_db_mode$;

SET LOCAL lock_timeout = '30s';
SET LOCAL statement_timeout = '30min';

-- 维护窗口内冻结相关表的并发写入，保证备份、反推和轮次编号基于同一份数据。
LOCK TABLE public.credit_records IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.vip_daily_consumptions IN SHARE ROW EXCLUSIVE MODE;
LOCK TABLE public.users IN SHARE MODE;
LOCK TABLE public.logs IN SHARE MODE;
LOCK TABLE public.options IN SHARE ROW EXCLUSIVE MODE;

-- ----------------------------------------------------------------------------
-- 0. 新代码所需的新增列/表。可重复执行；不重写旧列。
-- ----------------------------------------------------------------------------
ALTER TABLE public.credit_records
    ADD COLUMN IF NOT EXISTS cycle_no bigint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS business_no varchar(64),
    ADD COLUMN IF NOT EXISTS settle_key bigint,
    ADD COLUMN IF NOT EXISTS applied_amount decimal,
    ADD COLUMN IF NOT EXISTS parent_id bigint DEFAULT 0,
    ADD COLUMN IF NOT EXISTS quota_delta bigint DEFAULT 0;

ALTER TABLE public.vip_daily_consumptions
    ADD COLUMN IF NOT EXISTS credited_quota bigint DEFAULT 0;

ALTER TABLE public.midjourneys
    ADD COLUMN IF NOT EXISTS credit_snapshot_json text;

CREATE TABLE IF NOT EXISTS public.credit_log_snapshot (
    id bigserial PRIMARY KEY,
    log_id bigint NOT NULL,
    request_id varchar(64),
    user_id bigint,
    cycle_no bigint,
    quota bigint,
    created_at bigint
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_credit_log_snapshot_log_id
    ON public.credit_log_snapshot (log_id);
CREATE INDEX IF NOT EXISTS idx_credit_log_snapshot_user_created
    ON public.credit_log_snapshot (user_id, created_at);
CREATE INDEX IF NOT EXISTS idx_credit_log_snapshot_created
    ON public.credit_log_snapshot (created_at);

CREATE INDEX IF NOT EXISTS idx_credit_records_user_cycle
    ON public.credit_records (user_id, cycle_no);
CREATE UNIQUE INDEX IF NOT EXISTS idx_credit_records_user_business_type
    ON public.credit_records (user_id, business_no, type);
CREATE UNIQUE INDEX IF NOT EXISTS idx_credit_records_user_settle
    ON public.credit_records (user_id, settle_key);

-- ----------------------------------------------------------------------------
-- 1. 迁移账本和数据库内备份。备份在本事务内创建；若中途失败整体回滚，
--    原表也不会留下任何改动。成功提交后备份表保留在 credit_v5_migration schema。
-- ----------------------------------------------------------------------------
CREATE SCHEMA IF NOT EXISTS credit_v5_migration;
CREATE TABLE IF NOT EXISTS credit_v5_migration.migration_log (
    id smallint PRIMARY KEY,
    completed_at timestamptz NOT NULL,
    note text
);

DO $precheck$
BEGIN
    IF EXISTS (SELECT 1 FROM credit_v5_migration.migration_log WHERE id = 1) THEN
        RAISE EXCEPTION 'credit_v5 migration has already completed; refusing to run twice';
    END IF;
END
$precheck$;

-- ----------------------------------------------------------------------------
-- R-011 #1 当日零消耗窗口前置校验（LOCK 之后、任何数据改动之前）。
-- 本迁移只回填「已存在的历史日行」；若迁移当天已产生消耗/请求，当日基线会被漏算
-- 或被次日汇总覆盖。因此要求：(a) public.logs 今日无 type=2 消耗日志；
-- (b) public.vip_daily_consumptions 今日日行不存在或全零；(c) public.credit_log_snapshot
-- 为空（未产生上线后请求快照）。任一命中即停止：请等待次日零消耗窗口后重跑，
-- 或转人工评估当天数据后另行处理。
-- ----------------------------------------------------------------------------
DO $zero_consumption$
DECLARE
    today_start bigint;
    today_date text;
BEGIN
    today_start := EXTRACT(EPOCH FROM date_trunc('day', now()))::bigint;
    today_date := to_char(now(), 'YYYY-MM-DD');
    IF EXISTS (
        SELECT 1 FROM public.logs
        WHERE type = 2 AND created_at >= today_start
        LIMIT 1
    ) THEN
        RAISE EXCEPTION '当日零消耗窗口校验未通过：public.logs 在今日（% 起）已有 type=2 消耗日志。请等待次日零消耗窗口后重跑；或转人工处理（评估当天消耗与授信基线，勿直接迁移）', today_date;
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.vip_daily_consumptions
        WHERE stat_date = today_date
          AND (quota <> 0 OR credited_quota <> 0 OR request_count <> 0 OR tokens <> 0)
        LIMIT 1
    ) THEN
        RAISE EXCEPTION '当日零消耗窗口校验未通过：public.vip_daily_consumptions 今日（%）已有非零日行。请等待次日零消耗窗口后重跑；或转人工处理', today_date;
    END IF;
    IF EXISTS (SELECT 1 FROM public.credit_log_snapshot LIMIT 1) THEN
        RAISE EXCEPTION '当日零消耗窗口校验未通过：public.credit_log_snapshot 已有请求快照（系统已产生新流量）。请转人工处理，不得在已有流量时执行迁移';
    END IF;
END
$zero_consumption$;

-- 固定备份名且不用 IF NOT EXISTS：如果已有同名表，说明环境不干净，直接报错，
-- 不覆盖原始备份，不继续迁移。
CREATE TABLE credit_v5_migration.backup_credit_records AS TABLE public.credit_records;
CREATE TABLE credit_v5_migration.backup_vip_daily_consumptions AS TABLE public.vip_daily_consumptions;
CREATE TABLE credit_v5_migration.backup_options AS
    SELECT * FROM public.options
    WHERE key IN ('credit_v4_enabled', 'credit_fill_version', 'credit_v4_disputed_user_ids');
CREATE TABLE credit_v5_migration.backup_users_quota AS
    SELECT id, quota, used_quota, total_quota FROM public.users;

CREATE TABLE credit_v5_migration.log_matches (
    credit_id bigint PRIMARY KEY,
    log_id bigint NOT NULL UNIQUE,
    user_id bigint NOT NULL,
    amount numeric NOT NULL,
    log_quota bigint NOT NULL,
    time_delta_seconds bigint NOT NULL
);
CREATE TABLE credit_v5_migration.round_assignment (
    credit_id bigint PRIMARY KEY,
    user_id bigint NOT NULL,
    event_rn bigint NOT NULL,
    event_type bigint NOT NULL,
    amount numeric NOT NULL,
    created_at bigint NOT NULL,
    new_cycle_no bigint NOT NULL,
    balance_after numeric NOT NULL
);
CREATE TABLE credit_v5_migration.round_closures (
    user_id bigint NOT NULL,
    new_cycle_no bigint NOT NULL,
    closed_at bigint NOT NULL,
    PRIMARY KEY (user_id, new_cycle_no)
);
CREATE TABLE credit_v5_migration.inserted_settles (
    id bigint PRIMARY KEY
);
CREATE TABLE credit_v5_migration.missing_grant_rows (
    credit_id bigint PRIMARY KEY,
    user_id bigint NOT NULL,
    amount numeric NOT NULL
);
CREATE TABLE credit_v5_migration.inferred_user (
    user_id bigint PRIMARY KEY,
    missing_count bigint NOT NULL,
    missing_amount numeric NOT NULL,
    quota_now bigint NOT NULL,
    used_quota bigint NOT NULL,
    stored_total_quota bigint,
    lifetime_supply bigint NOT NULL,
    known_quota_delta bigint NOT NULL,
    missing_quota_total bigint NOT NULL
);
CREATE TABLE credit_v5_migration.inferred_grants (
    credit_id bigint PRIMARY KEY,
    user_id bigint NOT NULL,
    quota_delta bigint NOT NULL
);
-- R-011 #2：inference_whitelist 已在事务外预建（失败回滚后仍可登记白名单再重跑）。
-- R-011 #5：首笔非正向授信、需人工核对的用户清单；这些用户保持 cycle_no=0。
CREATE TABLE credit_v5_migration.manual_review (
    user_id bigint PRIMARY KEY,
    reason varchar(64),
    detail text
);

-- ----------------------------------------------------------------------------
-- 2. 旧授信管理日志与 credit_records 的一对一匹配。
--
-- 规则：同用户、金额、正负方向一致；时间最近；只取一对一结果；
--       最近距离并列、同一流水被多条日志争用都不自动填。
--       生产实测唯一使用到的最大时间差为 1710 秒，这里用 3600 秒作为保守上限。
-- ----------------------------------------------------------------------------
WITH old_credit AS (
    SELECT id, user_id, created_at, amount
    FROM public.credit_records
    WHERE cycle_no = 0
      AND type = 1
      AND amount <> 0
      AND COALESCE(quota_delta, 0) = 0
),
eligible_logs AS (
    SELECT id, user_id, created_at, quota, recharge_input_amount
    FROM public.logs
    WHERE type = 3
      AND operation_type = '额度'
      AND quota_type = '授信'
      AND recharge_input_amount IS NOT NULL
      AND quota <> 0
),
pairs AS (
    SELECT c.id AS credit_id,
           l.id AS log_id,
           c.user_id,
           c.amount,
           l.quota AS log_quota,
           abs(l.created_at - c.created_at) AS time_delta_seconds
    FROM old_credit c
    JOIN eligible_logs l
      ON l.user_id = c.user_id
     AND ((l.quota > 0) = (c.amount > 0))
     AND abs(l.recharge_input_amount - c.amount) <= 0.000001
),
nearest_per_log AS (
    SELECT p.*,
           min(time_delta_seconds) OVER (PARTITION BY log_id) AS min_delta
    FROM pairs p
),
closest AS (
    SELECT * FROM nearest_per_log WHERE time_delta_seconds = min_delta
),
with_counts AS (
    SELECT closest.*,
           count(*) OVER (PARTITION BY log_id) AS log_tie_count,
           count(*) OVER (PARTITION BY credit_id) AS credit_use_count
    FROM closest
),
accepted AS (
    SELECT credit_id, log_id, user_id, amount, log_quota, time_delta_seconds
    FROM with_counts
    WHERE log_tie_count = 1
      AND credit_use_count = 1
      AND time_delta_seconds <= 3600
)
INSERT INTO credit_v5_migration.log_matches
SELECT credit_id, log_id, user_id, amount, log_quota, time_delta_seconds
FROM accepted;

UPDATE public.credit_records cr
SET quota_delta = lm.log_quota
FROM credit_v5_migration.log_matches lm
WHERE cr.id = lm.credit_id
  AND cr.cycle_no = 0
  AND COALESCE(cr.quota_delta, 0) = 0;

-- 负向冲回若无法从旧日志确定实际扣减额度，不能用“当前余额反推”硬填，
-- 否则会算高该轮的剩余可冲额度。出现这种情况立即停止。
DO $negative_unmatched$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM public.credit_records
        WHERE cycle_no = 0
          AND type = 1
          AND amount < 0
          AND COALESCE(quota_delta, 0) = 0
    ) THEN
        RAISE EXCEPTION 'negative credit reversal without matched log quota; manual review required';
    END IF;
END
$negative_unmatched$;

-- ----------------------------------------------------------------------------
-- 3. 自动拆分历史轮次。使用递归 CTE 按时间滚余额：
--    正向授信遇到余额 <=0 才开新轮，并重置余额（超回不结转下一轮）；
--    其余正向授信、负向冲回、回款都在当前轮累计。
-- ----------------------------------------------------------------------------
INSERT INTO credit_v5_migration.round_assignment
    (credit_id, user_id, event_rn, event_type, amount, created_at, new_cycle_no, balance_after)
WITH RECURSIVE ordered AS (
    SELECT id, user_id, type, amount, created_at,
           row_number() OVER (PARTITION BY user_id ORDER BY created_at, id) AS rn
    FROM public.credit_records
    WHERE cycle_no = 0
      AND type IN (1, 2)
),
walk AS (
    SELECT id AS credit_id,
           user_id,
           rn AS event_rn,
           type AS event_type,
           amount,
           created_at,
           CASE WHEN type = 1 AND amount > 0 THEN 1 ELSE 0 END::bigint AS new_cycle_no,
           CASE WHEN type = 1 THEN amount::numeric ELSE (-amount)::numeric END AS balance_after
    FROM ordered
    WHERE rn = 1
    UNION ALL
    SELECT o.id,
           o.user_id,
           o.rn,
           o.type,
           o.amount,
           o.created_at,
           CASE
               WHEN o.type = 1 AND o.amount > 0 AND w.balance_after <= 0
                   THEN w.new_cycle_no + 1
               ELSE w.new_cycle_no
           END AS new_cycle_no,
           CASE
               WHEN o.type = 1 AND o.amount > 0 AND w.balance_after <= 0
                   THEN o.amount::numeric
               WHEN o.type = 1
                   THEN w.balance_after + o.amount
               ELSE w.balance_after - o.amount
           END AS balance_after
    FROM ordered o
    JOIN walk w
      ON w.user_id = o.user_id
     AND o.rn = w.event_rn + 1
)
SELECT credit_id, user_id, event_rn, event_type, amount, created_at, new_cycle_no, balance_after
FROM walk;

-- R-011 #5：首笔非正向授信（回款/负向冲回早于首笔正向授信）的用户不再整事务 RAISE：
-- 写入 manual_review 并保持 cycle_no=0，其余用户继续迁移。
INSERT INTO credit_v5_migration.manual_review (user_id, reason, detail)
SELECT ra.user_id,
       'repayment_before_first_credit',
       'old repayment/reversal occurs before the first positive credit; cycle_no kept 0'
FROM credit_v5_migration.round_assignment ra
WHERE ra.new_cycle_no <= 0
GROUP BY ra.user_id
ON CONFLICT (user_id) DO NOTHING;

UPDATE public.credit_records cr
SET cycle_no = ra.new_cycle_no
FROM credit_v5_migration.round_assignment ra
WHERE cr.id = ra.credit_id
  AND cr.cycle_no = 0
  AND NOT EXISTS (
      SELECT 1 FROM credit_v5_migration.manual_review mr
      WHERE mr.user_id = ra.user_id
  );

-- 每轮最后余额 <=0 的轮为已结束；closed_at 取该轮第一次到达 <=0 的记录时间。
INSERT INTO credit_v5_migration.round_closures (user_id, new_cycle_no, closed_at)
SELECT user_id, new_cycle_no, closed_at
FROM (
    SELECT ra.user_id,
           ra.new_cycle_no,
           ra.balance_after,
           min(ra.created_at) FILTER (WHERE ra.balance_after <= 0)
               OVER (PARTITION BY ra.user_id, ra.new_cycle_no) AS closed_at,
           row_number() OVER (
               PARTITION BY ra.user_id, ra.new_cycle_no
               ORDER BY ra.event_rn DESC
           ) AS rn_desc
    FROM credit_v5_migration.round_assignment ra
    WHERE NOT EXISTS (
        SELECT 1 FROM credit_v5_migration.manual_review mr
        WHERE mr.user_id = ra.user_id
    )
) last_event
WHERE rn_desc = 1
  AND balance_after <= 0;

WITH inserted AS (
    INSERT INTO public.credit_records
        (user_id, type, cycle_no, settle_key, amount, remark, operator_id, created_at)
    SELECT user_id,
           3,
           new_cycle_no,
           new_cycle_no,
           0,
           'credit_v5_migration:auto_settle',
           0,
           closed_at
    FROM credit_v5_migration.round_closures
    RETURNING id
)
INSERT INTO credit_v5_migration.inserted_settles (id)
SELECT id FROM inserted;

-- ----------------------------------------------------------------------------
-- 4. 缺日志旧授信反推。
--
-- 已匹配的进度信用日志、负向冲回日志先写入 quota_delta；剩余没有基线的正向行
-- 用 users.quota + users.used_quota 减去已确定授信额度净额反推。
-- 只对旧记录（round_assignment 中的行）参与，绝不触碰上线后的新授信。
-- ----------------------------------------------------------------------------
INSERT INTO credit_v5_migration.missing_grant_rows (credit_id, user_id, amount)
SELECT ra.credit_id, ra.user_id, ra.amount
FROM credit_v5_migration.round_assignment ra
JOIN public.credit_records cr ON cr.id = ra.credit_id
WHERE cr.type = 1
  AND cr.amount > 0
  AND COALESCE(cr.quota_delta, 0) = 0
  AND NOT EXISTS (
      SELECT 1 FROM credit_v5_migration.manual_review mr
      WHERE mr.user_id = ra.user_id
  );

-- R-011 #2：缺日志反推前的资金来源硬校验。
-- 反推假设「这些用户历史上只有授信来源」；若候选用户存在其他资金来源证据
-- （logs type=3 额度·充值/赠送、logs type=1 在线充值、redemptions.status=3 已使用兑换码），
-- 且未登记在 credit_v5_migration.inference_whitelist，则整事务停止并列出 user_id 清单。
-- 人工确认仅授信来源后：INSERT INTO credit_v5_migration.inference_whitelist(user_id) VALUES (...)
-- 再重跑本脚本。
DO $inference_source_guard$
DECLARE
    suspicious_count bigint;
    suspicious_ids text;
BEGIN
    WITH candidates AS (
        SELECT DISTINCT user_id FROM credit_v5_migration.missing_grant_rows
    ),
    evidence AS (
        SELECT c.user_id
        FROM candidates c
        JOIN public.logs l ON l.user_id = c.user_id
        WHERE l.type = 3 AND l.operation_type = '额度'
          AND l.quota_type IN ('充值', '赠送')
        UNION
        SELECT c.user_id
        FROM candidates c
        JOIN public.logs l ON l.user_id = c.user_id
        WHERE l.type = 1
        UNION
        SELECT c.user_id
        FROM candidates c
        JOIN public.redemptions r ON r.used_user_id = c.user_id
        WHERE r.status = 3
    ),
    unlisted AS (
        SELECT DISTINCT e.user_id
        FROM evidence e
        WHERE NOT EXISTS (
            SELECT 1 FROM credit_v5_migration.inference_whitelist w WHERE w.user_id = e.user_id
        )
    )
    SELECT count(*), string_agg(user_id::text, ',' ORDER BY user_id)
    INTO suspicious_count, suspicious_ids
    FROM unlisted;

    IF suspicious_count > 0 THEN
        RAISE NOTICE 'inference_source_guard 完整候选 user_id 清单（% 个，未被白名单排除）：%', suspicious_count, suspicious_ids;
        RAISE EXCEPTION
            '缺日志反推命中其他资金来源证据（充值/赠送/在线充值/已使用兑换码）的用户 % 个，且未在 credit_v5_migration.inference_whitelist 中：%。转人工：确认仅授信来源后 INSERT INTO credit_v5_migration.inference_whitelist(user_id) VALUES (...) 并重跑本脚本',
            suspicious_count, left(suspicious_ids, 500);
    END IF;
END
$inference_source_guard$;

INSERT INTO credit_v5_migration.inferred_user
    (user_id, missing_count, missing_amount, quota_now, used_quota,
     stored_total_quota, lifetime_supply, known_quota_delta, missing_quota_total)
WITH missing_by_user AS (
    SELECT user_id, count(*) AS missing_count, sum(amount) AS missing_amount
    FROM credit_v5_migration.missing_grant_rows
    GROUP BY user_id
),
known_credit AS (
    SELECT cr.user_id, COALESCE(sum(cr.quota_delta), 0) AS known_quota_delta
    FROM credit_v5_migration.round_assignment ra
    JOIN public.credit_records cr ON cr.id = ra.credit_id
    WHERE cr.type = 1
    GROUP BY cr.user_id
)
SELECT m.user_id,
       m.missing_count,
       m.missing_amount,
       u.quota::bigint,
       COALESCE(u.used_quota, 0)::bigint,
       u.total_quota,
       (u.quota::bigint + COALESCE(u.used_quota, 0)::bigint) AS lifetime_supply,
       COALESCE(k.known_quota_delta, 0)::bigint,
       (u.quota::bigint + COALESCE(u.used_quota, 0)::bigint
           - COALESCE(k.known_quota_delta, 0)::bigint) AS missing_quota_total
FROM missing_by_user m
JOIN public.users u ON u.id = m.user_id
LEFT JOIN known_credit k ON k.user_id = m.user_id;

DO $inference_guard$
DECLARE
    bad_count bigint;
BEGIN
    SELECT count(*) INTO bad_count
    FROM credit_v5_migration.inferred_user
    WHERE missing_quota_total <= 0
       OR missing_quota_total < missing_count;
    IF bad_count > 0 THEN
        RAISE EXCEPTION
            'credit quota inference is non-positive or smaller than the missing row count for % user(s); inspect credit_v5_migration.inferred_user',
            bad_count;
    END IF;
END
$inference_guard$;

-- 每笔先保底 1 quota；剩余额度按原人民币授信金额比例分配，整数余数按
-- 最大余数法依次给 1。这样总额精确等于 missing_quota_total，且每笔均 >0。
INSERT INTO credit_v5_migration.inferred_grants (credit_id, user_id, quota_delta)
WITH weighted AS (
    SELECT m.credit_id,
           m.user_id,
           m.amount::numeric AS amount,
           i.missing_quota_total::numeric AS total_quota,
           i.missing_count::numeric AS row_count,
           m.amount / sum(m.amount) OVER (PARTITION BY m.user_id) AS weight
    FROM credit_v5_migration.missing_grant_rows m
    JOIN credit_v5_migration.inferred_user i ON i.user_id = m.user_id
),
shares AS (
    SELECT w.*,
           ((total_quota - row_count) * weight) AS extra_raw
    FROM weighted w
),
floored AS (
    SELECT s.*,
           floor(extra_raw)::bigint AS extra_floor,
           extra_raw - floor(extra_raw) AS extra_fraction
    FROM shares s
),
ranked AS (
    SELECT f.*,
           row_number() OVER (
               PARTITION BY user_id
               ORDER BY extra_fraction DESC, amount DESC, credit_id
           ) AS remainder_rank,
           sum(extra_floor) OVER (PARTITION BY user_id) AS floor_sum
    FROM floored f
)
SELECT credit_id,
       user_id,
       (1::bigint + extra_floor
        + CASE
              WHEN remainder_rank <= (total_quota - row_count - floor_sum)
                  THEN 1
              ELSE 0
          END)::bigint AS quota_delta
FROM ranked;

UPDATE public.credit_records cr
SET quota_delta = ig.quota_delta
FROM credit_v5_migration.inferred_grants ig
WHERE cr.id = ig.credit_id
  AND COALESCE(cr.quota_delta, 0) = 0;

-- ----------------------------------------------------------------------------
-- 5. 历史每日授信消耗回填（方案 A）。
--    对所有旧授信/回款用户的历史日行，credited_quota = 旧 quota。
--    不改原 quota，也不将旧日志塞入 credit_log_snapshot。
-- ----------------------------------------------------------------------------
UPDATE public.vip_daily_consumptions v
SET credited_quota = v.quota
WHERE EXISTS (
    SELECT 1
    FROM credit_v5_migration.round_assignment ra
    WHERE ra.user_id = v.user_id
);

-- ----------------------------------------------------------------------------
-- 6. 迁移后一致性校验。任何一项不通过都会 RAISE，整个事务（包括启用、
--    结算补行、回填）全部回滚，不会留下半迁移状态。
-- ----------------------------------------------------------------------------
DO $postcheck$
DECLARE
    bad_count bigint;
    expected numeric;
BEGIN
    -- 6.1 原有授信/回款金额总额必须完全不变。
    SELECT COALESCE(sum(amount), 0) INTO expected
    FROM credit_v5_migration.backup_credit_records WHERE type = 1;
    SELECT count(*) INTO bad_count
    FROM (SELECT COALESCE(sum(amount), 0) AS s FROM public.credit_records WHERE type = 1) x
    WHERE x.s <> expected;
    IF bad_count > 0 THEN
        RAISE EXCEPTION 'credit type=1 amount total changed during migration';
    END IF;

    SELECT COALESCE(sum(amount), 0) INTO expected
    FROM credit_v5_migration.backup_credit_records WHERE type = 2;
    SELECT count(*) INTO bad_count
    FROM (SELECT COALESCE(sum(amount), 0) AS s FROM public.credit_records WHERE type = 2) x
    WHERE x.s <> expected;
    IF bad_count > 0 THEN
        RAISE EXCEPTION 'credit type=2 amount total changed during migration';
    END IF;

    -- 6.2 原始 credit_records 一行都不能少，原有字段值除 cycle_no/quota_delta 外不改变。
    SELECT count(*) INTO bad_count
    FROM credit_v5_migration.backup_credit_records b
    LEFT JOIN public.credit_records cr ON cr.id = b.id
    WHERE cr.id IS NULL
       OR cr.user_id <> b.user_id
       OR cr.type <> b.type
       OR cr.amount <> b.amount
       OR cr.created_at <> b.created_at
       OR cr.remark IS DISTINCT FROM b.remark
       OR cr.operator_id <> b.operator_id;
    IF bad_count > 0 THEN
        RAISE EXCEPTION 'an original credit_records row was deleted or had a protected column changed';
    END IF;

    -- 6.3 钱包余额、已用额度、累计获得额度不变（本脚本从不改 users）。
    SELECT count(*) INTO bad_count
    FROM credit_v5_migration.backup_users_quota b
    LEFT JOIN public.users u ON u.id = b.id
    WHERE u.id IS NULL
       OR u.quota IS DISTINCT FROM b.quota
       OR u.used_quota IS DISTINCT FROM b.used_quota
       OR u.total_quota IS DISTINCT FROM b.total_quota;
    IF bad_count > 0 THEN
        RAISE EXCEPTION 'a users quota column changed during migration';
    END IF;

    -- 6.4 全部旧正向授信必须已有正基线，旧负向冲回必须已有负基线。
    --     R-011 #5：manual_review 用户保持 cycle_no=0，不参与本项检查。
    SELECT count(*) INTO bad_count
    FROM public.credit_records cr
    WHERE cr.cycle_no > 0
      AND cr.type = 1
      AND cr.amount > 0
      AND COALESCE(cr.quota_delta, 0) <= 0
      AND NOT EXISTS (
          SELECT 1 FROM credit_v5_migration.manual_review mr WHERE mr.user_id = cr.user_id
      );
    IF bad_count > 0 THEN
        RAISE EXCEPTION 'positive old credit rows still lack quota_delta: %', bad_count;
    END IF;

    SELECT count(*) INTO bad_count
    FROM public.credit_records cr
    WHERE cr.cycle_no > 0
      AND cr.type = 1
      AND cr.amount < 0
      AND COALESCE(cr.quota_delta, 0) >= 0
      AND NOT EXISTS (
          SELECT 1 FROM credit_v5_migration.manual_review mr WHERE mr.user_id = cr.user_id
      );
    IF bad_count > 0 THEN
        RAISE EXCEPTION 'negative old credit rows still lack negative quota_delta: %', bad_count;
    END IF;

    -- 6.5 反推合计必须等于实际分摊合计，每笔均 >0。
    SELECT count(*) INTO bad_count
    FROM credit_v5_migration.inferred_user i
    FULL JOIN (
        SELECT user_id, sum(quota_delta) AS allocated, count(*) AS n
        FROM credit_v5_migration.inferred_grants
        GROUP BY user_id
    ) g ON g.user_id = i.user_id
    WHERE i.user_id IS NULL
       OR g.user_id IS NULL
       OR i.missing_quota_total <> g.allocated
       OR i.missing_count <> g.n
       OR g.allocated <= 0;
    IF bad_count > 0 THEN
        RAISE EXCEPTION 'inferred quota allocation does not match inferred total';
    END IF;

    -- 6.6 轮次从 1 连续编号，每个旧轮至少有一笔记录（manual_review 用户不参与，保持 cycle_no=0）。
    SELECT count(*) INTO bad_count
    FROM (
        SELECT ra.user_id, count(DISTINCT ra.new_cycle_no) AS n,
               min(ra.new_cycle_no) AS lo, max(ra.new_cycle_no) AS hi
        FROM credit_v5_migration.round_assignment ra
        WHERE NOT EXISTS (
            SELECT 1 FROM credit_v5_migration.manual_review mr WHERE mr.user_id = ra.user_id
        )
        GROUP BY ra.user_id
    ) x
    WHERE x.lo <> 1 OR x.hi <> x.n;
    IF bad_count > 0 THEN
        RAISE EXCEPTION 'old round numbers are not contiguous starting from 1';
    END IF;

    -- 6.7 每个关闭的旧轮恰有一条迁移补写的结清事件。
    SELECT count(*) INTO bad_count
    FROM credit_v5_migration.round_closures rc
    LEFT JOIN credit_v5_migration.inserted_settles s
      ON s.id IN (
          SELECT cr.id FROM public.credit_records cr
          WHERE cr.user_id = rc.user_id
            AND cr.type = 3
            AND cr.cycle_no = rc.new_cycle_no
            AND cr.settle_key = rc.new_cycle_no
            AND cr.amount = 0
      )
    WHERE s.id IS NULL;
    IF bad_count > 0 THEN
        RAISE EXCEPTION 'a closed old round is missing its migrated settle event';
    END IF;

    -- 6.8 旧授信/回款用户的历史日统计全部按方案 A 回填。
    SELECT count(*) INTO bad_count
    FROM public.vip_daily_consumptions v
    WHERE EXISTS (
        SELECT 1 FROM credit_v5_migration.round_assignment ra WHERE ra.user_id = v.user_id
    )
      AND v.credited_quota IS DISTINCT FROM v.quota;
    IF bad_count > 0 THEN
        RAISE EXCEPTION 'historical credited_quota backfill is incomplete';
    END IF;

    -- 非授信用户的历史 credited_quota 不允许被改动。
    SELECT count(*) INTO bad_count
    FROM public.vip_daily_consumptions v
    JOIN credit_v5_migration.backup_vip_daily_consumptions b ON b.id = v.id
    WHERE NOT EXISTS (
        SELECT 1 FROM credit_v5_migration.round_assignment ra WHERE ra.user_id = v.user_id
    )
      AND v.credited_quota IS DISTINCT FROM b.credited_quota;
    IF bad_count > 0 THEN
        RAISE EXCEPTION 'a non-credit user historical credited_quota was changed';
    END IF;
END
$postcheck$;

-- ----------------------------------------------------------------------------
-- 7. 写入确认状态，使新代码启动后直接启用。迁移账本最后写入。
-- ----------------------------------------------------------------------------
INSERT INTO public.options (key, value)
VALUES ('credit_v4_enabled', 'true')
ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value;

INSERT INTO public.options (key, value)
SELECT 'credit_fill_version',
       json_build_object('count', count(*), 'max_id', COALESCE(max(id), 0))::text
FROM public.credit_records
ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value;

INSERT INTO public.options (key, value)
VALUES ('credit_v4_disputed_user_ids', '[]')
ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value;

INSERT INTO credit_v5_migration.migration_log (id, completed_at, note)
VALUES (1, clock_timestamp(), 'credit v5 old-ledger migration completed; zero_consumption_verified');

COMMIT;

-- ----------------------------------------------------------------------------
-- 8. 执行结果报告（提交后只读）。
-- ----------------------------------------------------------------------------
SELECT 'matched_quota_delta' AS item, count(*)::text AS value
FROM credit_v5_migration.log_matches
UNION ALL
SELECT 'inferred_old_credit_rows', count(*)::text FROM credit_v5_migration.inferred_grants
UNION ALL
SELECT 'inferred_users', count(*)::text FROM credit_v5_migration.inferred_user
UNION ALL
SELECT 'historical_rounds', count(DISTINCT (user_id, new_cycle_no))::text
FROM credit_v5_migration.round_assignment
UNION ALL
SELECT 'historical_settled_rounds', count(*)::text FROM credit_v5_migration.round_closures
UNION ALL
SELECT 'inserted_settle_rows', count(*)::text FROM credit_v5_migration.inserted_settles
UNION ALL
SELECT 'history_credited_quota_rows',
       (SELECT count(*)::text FROM public.vip_daily_consumptions v
        WHERE EXISTS (
            SELECT 1 FROM credit_v5_migration.round_assignment ra
            WHERE ra.user_id = v.user_id
        ))
UNION ALL
SELECT 'manual_review_users', count(*)::text FROM credit_v5_migration.manual_review;

SELECT user_id, missing_count, missing_amount, quota_now, used_quota,
       stored_total_quota, lifetime_supply, known_quota_delta, missing_quota_total
FROM credit_v5_migration.inferred_user
ORDER BY user_id;

SELECT user_id, reason, detail
FROM credit_v5_migration.manual_review
ORDER BY user_id;
