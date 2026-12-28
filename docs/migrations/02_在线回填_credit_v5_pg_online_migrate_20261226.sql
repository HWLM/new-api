-- ============================================================================
-- 授信 v5 在线回填（PostgreSQL）— 不停客户流量的快照版
--
-- 用法（与“先部署新版本、用页面按钮冻结、再回填”的顺序一致）：
--   1) T0 之前低峰先执行 credit_v5_pg_online_schema_20261226.sql：扩表/建索引，
--      并把 credit_v5_start_at 自动设为下一个本地自然日 00:00（D）；
--   2) 随后、务必在 D 和 T0 之前滚动部署完新版本（部署可能要 20～30 分钟）。
--      新版本在 D 前仍强制走旧口径，同时开始写真实请求快照；
--   3) 在管理端授信统计页点“冻结授信写”按钮，确认没有在途的管理端授信写；
--   4) 在同一个连接里整份执行本文件。它只对本事务开始时的一个
--      REPEATABLE READ 数据库快照做读取和回填，不锁 users / logs / options /
--      vip_daily_consumptions，不阻塞普通客户调用和日志写入；
--   5) 提交成功且校验通过后保持冻结，等 D 日 00:00 自动切新口径。D 日白天可先跑
--      finalize（只补旧日期、自动跳过未结束的 D 日）。确认正常后点“解除授信写冻结”。
--      D 日全天 credited_quota 由 D+1 00:10 的日统计任务自动计算；之后可选再跑一次
--      finalize 做全天核验，不是必须。
--
-- 和原 20261223 停流版的区别：
--   * 不再锁定 users / logs / vip_daily_consumptions / options；只对 credit_records
--     加写互斥锁，防止管理员授信写和回填抢同一批记录。
--   * 不执行表结构 DDL（已由 online_schema 文件先行完成）。
--   * 不处理历史每日统计和推导快照：新代码按 credit_v5_start_at 生效日 D 读取，
--     stat_date < D 仍取旧 quota；D 日起由新版本写真实请求快照。本文件不写
--     vip_daily_consumptions.credited_quota，也不向 credit_log_snapshot 插推导行。
--   * 其余匹配、额度反推、轮次拆分、结清、审计和核心一致性校验与 20261223 相同。
--
-- 执行前提：
--   * 单库部署（主库含 public.logs）；独立 LOG_DB / ClickHouse 不支持；
--   * public.credit_log_snapshot 允许已有新版本写入的真实快照；本脚本不删、不改、
--     不依赖这些快照，也不再生造推导快照。D 日前的快照不影响 <D 日期的 quota 读法；
--   * 管理端授信写已冻结，并且执行期间没有旧版/新版在写 credit_records；
--   * 本脚本进入事务后所有读取都取同一 REPEATABLE READ 快照；普通客户请求
--     和 users/logs 的并发写入不会被阻塞，但也不会被本事务看到。
--
-- 重要：对缺日志授信要反推的用户，users.quota + used_quota 必须在该用户没有
-- 在途预扣/结算时取值（见 20261223 脚本说明）。本在线脚本不加全局锁，必须由
-- 迁移流程在取快照时确保候选用户无在途请求，或只做日志可匹配的基线。
-- ============================================================================

SET credit_v5.log_db_mode = 'main';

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
        RAISE EXCEPTION '单库模式未确认：请先执行 SET credit_v5.log_db_mode = ''main'' 再运行本脚本；独立 LOG_DB 或 ClickHouse 部署不属于本脚本支持范围，请转 DBA 另行人工处理（本脚本拒绝执行，不会在错误库建 credit_log_snapshot）';
    END IF;
    IF to_regclass('public.logs') IS NULL THEN
        RAISE EXCEPTION '未找到 public.logs：本脚本只支持单库模式（主库含 public.logs）；独立 LOG_DB 或 ClickHouse 部署不属于本脚本支持范围，请转 DBA 另行人工处理';
    END IF;
END
$log_db_mode_pre$;

-- ----------------------------------------------------------------------------
-- R-011 #2 旧白名单表保留兼容（情况1不以此来豁免扣减）。
-- ----------------------------------------------------------------------------
CREATE SCHEMA IF NOT EXISTS credit_v5_migration;
CREATE TABLE IF NOT EXISTS credit_v5_migration.inference_whitelist (
    user_id bigint PRIMARY KEY
);

BEGIN ISOLATION LEVEL REPEATABLE READ;
SET LOCAL TIME ZONE 'Asia/Shanghai';

-- ----------------------------------------------------------------------------
-- R-011 #3 入口校验（BEGIN 后第一段，仍在 LOCK 之前）：会话级显式确认单库模式。
-- ----------------------------------------------------------------------------
DO $log_db_mode$
DECLARE
    mode text;
BEGIN
    mode := current_setting('credit_v5.log_db_mode', true);
    IF mode IS NULL OR mode <> 'main' THEN
        RAISE EXCEPTION '单库模式未确认：请先执行 SET credit_v5.log_db_mode = ''main'' 再运行本脚本；独立 LOG_DB 或 ClickHouse 部署不属于本脚本支持范围，请转 DBA 另行人工处理（本脚本拒绝执行，不会在错误库建 credit_log_snapshot）';
    END IF;
    IF to_regclass('public.logs') IS NULL THEN
        RAISE EXCEPTION '未找到 public.logs：本脚本只支持单库模式（主库含 public.logs）；独立 LOG_DB 或 ClickHouse 部署不属于本脚本支持范围，请转 DBA 另行人工处理';
    END IF;
END
$log_db_mode$;

SET LOCAL lock_timeout = '30s';
SET LOCAL statement_timeout = '30min';

-- 在线版只冻结 credit_records 的写入（阻止管理端授信写与回填并发），
-- 不锁 users / logs / vip_daily_consumptions / options；普通客户请求继续写入。
-- 锁模式 SHARE ROW EXCLUSIVE 与 INSERT/UPDATE 冲突，但允许普通 SELECT。
LOCK TABLE public.credit_records IN SHARE ROW EXCLUSIVE MODE;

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
CREATE TABLE credit_v5_migration.cutover_info (
    id smallint PRIMARY KEY,
    cutover_at timestamptz NOT NULL,
    cutover_epoch bigint NOT NULL,
    day_date varchar(10) NOT NULL,
    day_start_epoch bigint NOT NULL
);

DO $precheck$
BEGIN
    IF EXISTS (SELECT 1 FROM credit_v5_migration.migration_log WHERE id = 1) THEN
        RAISE EXCEPTION 'credit_v5 migration has already completed; refusing to run twice';
    END IF;
END
$precheck$;

-- ----------------------------------------------------------------------------
-- 记录本次在线回填的执行时刻，仅用于审计/报告；新口径生效日 D 由
-- options.credit_v5_start_at 指定，不再用这里的时钟作为生效时刻。
-- 本脚本不写 vip_daily_consumptions、不造推导快照。新版本可能已提前上线并
-- 写了些真实快照；本脚本不依赖、不修改这些快照，也不要求快照表为空。
-- ----------------------------------------------------------------------------
INSERT INTO credit_v5_migration.cutover_info
    (id, cutover_at, cutover_epoch, day_date, day_start_epoch)
SELECT 1,
       ts,
       floor(extract(epoch FROM ts))::bigint,
       to_char(ts, 'YYYY-MM-DD'),
       extract(epoch FROM date_trunc('day', ts))::bigint
FROM (SELECT clock_timestamp() AS ts) x;

-- 固定备份名且不用 IF NOT EXISTS：如果已有同名表，说明环境不干净，直接报错，
-- 不覆盖原始备份，不继续迁移。
CREATE TABLE credit_v5_migration.backup_credit_records AS TABLE public.credit_records;
CREATE TABLE credit_v5_migration.backup_vip_daily_consumptions AS TABLE public.vip_daily_consumptions;
CREATE TABLE credit_v5_migration.backup_credit_log_snapshot AS TABLE public.credit_log_snapshot;
CREATE TABLE credit_v5_migration.backup_options AS
    SELECT * FROM public.options
    WHERE key IN ('credit_v4_enabled', 'credit_fill_version', 'credit_v4_disputed_user_ids');
CREATE TABLE credit_v5_migration.backup_users_quota AS
    SELECT id, quota, used_quota, total_quota FROM public.users;
-- 历史统计原口径的授信客户集合：以迁移前原始credit_records为准。
-- 之后即使个别旧授信/回款退出新轮次，旧报表仍按原授信客户集合保持方案A。
CREATE TABLE credit_v5_migration.legacy_stat_users AS
    SELECT DISTINCT user_id FROM public.credit_records WHERE type IN (1, 2);
CREATE TABLE credit_v5_migration.inserted_legacy_snapshots (
    snapshot_id bigint PRIMARY KEY,
    log_id bigint NOT NULL UNIQUE,
    user_id bigint NOT NULL,
    quota bigint NOT NULL,
    created_at bigint NOT NULL
);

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
    balance_plus_used bigint NOT NULL,
    stored_total_quota bigint,
    lifetime_supply bigint NOT NULL,
    known_quota_delta bigint NOT NULL,
    other_quota_deduction bigint NOT NULL,
    reconciliation_gap bigint,
    missing_quota_total bigint NOT NULL
);
CREATE TABLE credit_v5_migration.inferred_grants (
    credit_id bigint PRIMARY KEY,
    user_id bigint NOT NULL,
    quota_delta bigint NOT NULL
);
-- 已由业务确认：这三人扣完非授信来源后缺日志授信额度为0，相关旧授信与对应回款
-- 均视为实际未贡献 quota 的遗留记录，退出新轮次；只排除这些明确配对的记录，
-- 其余有真实日志额度的授信继续迁移（1306保留授信54/回款91；1325保留授信76）。
CREATE TABLE credit_v5_migration.zero_quota_legacy_pairs (
    user_id bigint NOT NULL,
    legacy_credit_id bigint PRIMARY KEY,
    paired_repayment_id bigint NOT NULL UNIQUE,
    legacy_amount numeric NOT NULL,
    repayment_amount numeric NOT NULL,
    evidence text NOT NULL
);
INSERT INTO credit_v5_migration.zero_quota_legacy_pairs
    (user_id, legacy_credit_id, paired_repayment_id, legacy_amount, repayment_amount, evidence)
VALUES
    (1191, 37, 38, 6198, 6198,
     '扣充值、5条旧额度覆盖/减少、注册赠送后余0；回款备注8月账单回款'),
    (1306, 17, 57, 2000, 272.68,
     '扣充值、有效授信、注册赠送后余0；回款备注渠道卫瓴客户9月已回款，随9月遗留授信退出'),
    (1325, 19, 75, 2000, 1868,
     '扣充值、有效授信、注册赠送后余0；10月账单结清回款在有效授信76创建前4分钟，随遗留授信退出');
-- R-011 情况1：在反推授信前，按来源登记并从“其余累计获得额度”中扣除的非授信来源。
CREATE TABLE credit_v5_migration.inference_other_sources (
    user_id bigint NOT NULL,
    source_type varchar(64) NOT NULL,
    source_rows bigint NOT NULL,
    quota_delta bigint NOT NULL,
    evidence text NOT NULL,
    PRIMARY KEY (user_id, source_type)
);
-- 有证据但入账额度无法从账本精确还原的非授信来源（例如非注册类的其他 type=4 系统奖励）。
-- 出现任何一行都必须人工处理，不能把余额差额直接当授信。
CREATE TABLE credit_v5_migration.inference_unquantified_evidence (
    user_id bigint NOT NULL,
    source_type varchar(64) NOT NULL,
    source_rows bigint NOT NULL,
    sample text,
    PRIMARY KEY (user_id, source_type)
);
-- R-011 #2：旧 inference_whitelist 仍在事务外预建，但情况1不依赖白名单放行。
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

-- R-011 情况1：不再把“命中其他来源”的用户直接赶进白名单，而是按实际来源扣减。
--
-- 下列金额都是实际进账 quota（不是充值人民币金额）：
--   admin_recharge / admin_gift：logs.quota 是本次实际增减额，负向日志按负数净额计入；
--   legacy_admin_untyped_adjustment：旧版覆盖额度/减少额度的 quota_type=NULL，
--       实际增减也在 logs.quota（例：用户226覆盖-24,584,268,575；1191共-1,905,980,000）；
--   online_topup_and_redeem_logs：type=1 在线充值/兑换码入账日志的 quota；
--   checkin：checkins.quota_awarded 累计签到奖励。
--   signup_gift_logged：type=4 新用户注册赠送日志，每条按 QuotaForNewUser 计入。
--   另有注册赠送未留 type4 的老账号42/134/226，经同日未使用账号初始额度和当月流水核实，
--       每人按5,000,000登记 signup_gift_unlogged_legacy。
-- lifetime_supply 用 quota+used_quota；total_quota 只作为审计列 reconciliation_gap
-- （=quota+used-total）。生产42/134的total少计来自旧日志已清理后初始化，并不阻断。
INSERT INTO credit_v5_migration.inference_other_sources
    (user_id, source_type, source_rows, quota_delta, evidence)
WITH candidates AS (
    SELECT DISTINCT user_id FROM credit_v5_migration.missing_grant_rows
)
SELECT c.user_id, 'admin_recharge', count(l.id), COALESCE(sum(l.quota), 0)::bigint,
       'logs.type=3 operation_type=额度 quota_type=充值；logs.quota 实际增减净额'
FROM candidates c
JOIN public.logs l ON l.user_id = c.user_id
WHERE l.type = 3 AND l.operation_type = '额度' AND l.quota_type = '充值'
GROUP BY c.user_id
UNION ALL
SELECT c.user_id, 'admin_gift', count(l.id), COALESCE(sum(l.quota), 0)::bigint,
       'logs.type=3 operation_type=额度 quota_type=赠送；logs.quota 实际增减净额'
FROM candidates c
JOIN public.logs l ON l.user_id = c.user_id
WHERE l.type = 3 AND l.operation_type = '额度' AND l.quota_type = '赠送'
GROUP BY c.user_id
UNION ALL
SELECT c.user_id, 'legacy_admin_untyped_adjustment', count(l.id), COALESCE(sum(l.quota), 0)::bigint,
       'logs.type=3 operation_type=额度 quota_type IS NULL：旧版管理员覆盖/减少额度的实际增减净额'
FROM candidates c
JOIN public.logs l ON l.user_id = c.user_id
WHERE l.type = 3 AND l.operation_type = '额度' AND l.quota_type IS NULL
GROUP BY c.user_id
UNION ALL
SELECT c.user_id, 'online_topup_and_redeem_logs', count(l.id), COALESCE(sum(l.quota), 0)::bigint,
       'logs.type=1 在线充值及兑换码入账日志；已含 RecordTopupLog 的兑换码行，不再另加 redemptions.quota'
FROM candidates c
JOIN public.logs l ON l.user_id = c.user_id
WHERE l.type = 1
GROUP BY c.user_id
UNION ALL
SELECT c.user_id, 'checkin', count(k.id), COALESCE(sum(k.quota_awarded), 0)::bigint,
       'checkins.quota_awarded 全部历史签到奖励'
FROM candidates c
JOIN public.checkins k ON k.user_id = c.user_id
GROUP BY c.user_id
UNION ALL
SELECT c.user_id,
       'signup_gift_logged',
       count(l.id),
       (count(l.id) * COALESCE((SELECT value::bigint FROM public.options WHERE key = 'QuotaForNewUser'), 0))::bigint,
       'logs.type=4 新用户注册赠送；每条按生产配置 options.QuotaForNewUser=5,000,000 计'
FROM candidates c
JOIN public.logs l ON l.user_id = c.user_id
WHERE l.type = 4 AND COALESCE(l.content, '') LIKE '新用户注册赠送%'
GROUP BY c.user_id;

-- 42/134/226 于2026-05-31/06-17/06-25注册，早于type4日志启用(2026-08-25)。
-- 生产同期未使用账号的 total_quota 为5,000,000；这三人流水与余额差额也恰好吻合5,000,000注册赠送。
-- 这是经只读证据人工确认的固定补扣，不推广成“所有老账号都扣5m”。
WITH candidates AS (
    SELECT DISTINCT user_id FROM credit_v5_migration.missing_grant_rows
),
confirmed(user_id, source_type, source_rows, quota_delta, evidence) AS (
    VALUES
        (42::bigint, 'signup_gift_unlogged_legacy'::varchar(64), 1::bigint, 5000000::bigint,
         '2026-05-31注册；同日未使用账号初始total=5,000,000；quota+used反推需扣注册赠送'),
        (134::bigint, 'signup_gift_unlogged_legacy'::varchar(64), 1::bigint, 5000000::bigint,
         '2026-06-17注册；早于type4日志；同期注册赠送标准5,000,000；对账后缺日志授信为整额'),
        (226::bigint, 'signup_gift_unlogged_legacy'::varchar(64), 1::bigint, 5000000::bigint,
         '2026-06-25注册；同日多数未使用账号初始total=5,000,000；扣注册赠送后缺日志授信45,000,000')
)
INSERT INTO credit_v5_migration.inference_other_sources
    (user_id, source_type, source_rows, quota_delta, evidence)
SELECT v.user_id, v.source_type, v.source_rows, v.quota_delta, v.evidence
FROM confirmed v
JOIN candidates c ON c.user_id = v.user_id;

-- 新用户注册赠送 type=4 日志已按 QuotaForNewUser 量化为 signup_gift_logged。
-- 其余 type=4（其他系统奖励、邀请赠送等）没有可量化字段，出现就停止反推。
INSERT INTO credit_v5_migration.inference_unquantified_evidence
    (user_id, source_type, source_rows, sample)
WITH candidates AS (
    SELECT DISTINCT user_id FROM credit_v5_migration.missing_grant_rows
)
SELECT c.user_id, 'system_reward_log_type4', count(l.id), min(left(l.content, 120))
FROM candidates c
JOIN public.logs l ON l.user_id = c.user_id
WHERE l.type = 4
  AND COALESCE(l.content, '') NOT LIKE '新用户注册赠送%'
GROUP BY c.user_id;

-- 兑换码表显示已使用、但 type=1 入账日志没有覆盖的部分，同样不能直接忽略。
INSERT INTO credit_v5_migration.inference_unquantified_evidence
    (user_id, source_type, source_rows, sample)
WITH candidates AS (
    SELECT DISTINCT user_id FROM credit_v5_migration.missing_grant_rows
),
redeem AS (
    SELECT c.user_id, count(r.id) AS n, COALESCE(sum(r.quota), 0)::bigint AS quota
    FROM candidates c
    JOIN public.redemptions r ON r.used_user_id = c.user_id AND r.status = 3
    GROUP BY c.user_id
),
logged AS (
    SELECT c.user_id, COALESCE(sum(l.quota), 0)::bigint AS quota
    FROM candidates c
    JOIN public.logs l ON l.user_id = c.user_id AND l.type = 1
    GROUP BY c.user_id
)
SELECT r.user_id, 'redemption_not_covered_by_type1_log', r.n,
       '用于兑换码的额度 ' || r.quota::text || '，已有 type=1 日志合计 ' || COALESCE(g.quota, 0)::text
FROM redeem r LEFT JOIN logged g ON g.user_id = r.user_id
WHERE r.quota > COALESCE(g.quota, 0);

INSERT INTO credit_v5_migration.inferred_user
    (user_id, missing_count, missing_amount, quota_now, used_quota,
     balance_plus_used, stored_total_quota, lifetime_supply, known_quota_delta,
     other_quota_deduction, reconciliation_gap, missing_quota_total)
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
),
other_sources AS (
    SELECT user_id, sum(quota_delta) AS other_quota_deduction
    FROM credit_v5_migration.inference_other_sources
    GROUP BY user_id
)
SELECT m.user_id,
       m.missing_count,
       m.missing_amount,
       u.quota::bigint,
       COALESCE(u.used_quota, 0)::bigint,
       (u.quota::bigint + COALESCE(u.used_quota, 0)::bigint),
       u.total_quota,
       (u.quota::bigint + COALESCE(u.used_quota, 0)::bigint) AS lifetime_supply,
       COALESCE(k.known_quota_delta, 0)::bigint,
       COALESCE(o.other_quota_deduction, 0)::bigint AS other_quota_deduction,
       ((u.quota::bigint + COALESCE(u.used_quota, 0)::bigint)
           - u.total_quota)::bigint AS reconciliation_gap,
       ((u.quota::bigint + COALESCE(u.used_quota, 0)::bigint)
           - COALESCE(k.known_quota_delta, 0)::bigint
           - COALESCE(o.other_quota_deduction, 0)::bigint)::bigint AS missing_quota_total
FROM missing_by_user m
JOIN public.users u ON u.id = m.user_id
LEFT JOIN known_credit k ON k.user_id = m.user_id
LEFT JOIN other_sources o ON o.user_id = m.user_id;

DO $zero_legacy_pair_guard$
DECLARE
    bad_ids text;
BEGIN
    -- 每个反推合计为0的用户必须已登记精确到记录的遗留授信/配对回款方案。
    SELECT string_agg(i.user_id::text, ',' ORDER BY i.user_id) INTO bad_ids
    FROM credit_v5_migration.inferred_user i
    WHERE i.missing_quota_total = 0
      AND NOT EXISTS (
          SELECT 1 FROM credit_v5_migration.zero_quota_legacy_pairs z WHERE z.user_id = i.user_id
      );
    IF bad_ids IS NOT NULL THEN
        RAISE EXCEPTION '以下用户扣除其他来源后缺日志授信额度为0，但尚未确认遗留记录处理方案：%', bad_ids;
    END IF;

    -- 逐条核对白名单中的ID、类型、金额、所属用户确实与原始生产记录一致，防止错删有效流水。
    SELECT string_agg(z.user_id::text || '/' || z.legacy_credit_id::text, ',' ORDER BY z.user_id)
    INTO bad_ids
    FROM credit_v5_migration.zero_quota_legacy_pairs z
    JOIN credit_v5_migration.inferred_user i ON i.user_id = z.user_id AND i.missing_quota_total = 0
    LEFT JOIN credit_v5_migration.backup_credit_records b
        ON b.id = z.legacy_credit_id AND b.user_id = z.user_id AND b.type = 1 AND b.amount = z.legacy_amount
    LEFT JOIN credit_v5_migration.backup_credit_records r
        ON r.id = z.paired_repayment_id AND r.user_id = z.user_id AND r.type = 2 AND r.amount = z.repayment_amount
    WHERE b.id IS NULL
       OR r.id IS NULL
       OR NOT EXISTS (
           SELECT 1 FROM credit_v5_migration.missing_grant_rows m
           WHERE m.credit_id = z.legacy_credit_id AND m.user_id = z.user_id
       );
    IF bad_ids IS NOT NULL THEN
        RAISE EXCEPTION '零额度遗留配对与原始credit_records/缺日志行不符（用户/授信ID）：%', left(bad_ids, 500);
    END IF;

    -- 零额度用户的所有缺日志行必须恰好就是配对表登记的遗留授信行。
    SELECT string_agg(m.user_id::text || '/' || m.credit_id::text, ',' ORDER BY m.user_id, m.credit_id)
    INTO bad_ids
    FROM credit_v5_migration.missing_grant_rows m
    JOIN credit_v5_migration.inferred_user i ON i.user_id = m.user_id
    WHERE i.missing_quota_total = 0
      AND NOT EXISTS (
          SELECT 1 FROM credit_v5_migration.zero_quota_legacy_pairs z
          WHERE z.user_id = m.user_id AND z.legacy_credit_id = m.credit_id
      );
    IF bad_ids IS NOT NULL THEN
        RAISE EXCEPTION '零额度用户还有未配对缺日志授信行：%', left(bad_ids, 500);
    END IF;
END
$zero_legacy_pair_guard$;

-- 只把确认的零残额用户对写入生效排除表；未命中零残额的其他映射不生效。
CREATE TABLE credit_v5_migration.zero_quota_exclusions AS
SELECT z.*
FROM credit_v5_migration.zero_quota_legacy_pairs z
JOIN credit_v5_migration.inferred_user i ON i.user_id = z.user_id
WHERE i.missing_quota_total = 0;

DO $inference_guard$
DECLARE
    unresolved_ids text;
    unquantified_ids text;
BEGIN
    SELECT string_agg(user_id::text, ',' ORDER BY user_id) INTO unquantified_ids
    FROM (SELECT DISTINCT user_id FROM credit_v5_migration.inference_unquantified_evidence) u;
    IF unquantified_ids IS NOT NULL THEN
        RAISE NOTICE '存在无法量化的系统赠送/兑换码证据的用户：%', unquantified_ids;
        RAISE EXCEPTION '情况1扣除非授信来源中止：这些用户有 type=4 注册/邀请奖励或未入 type=1 日志的兑换码，无法从账本精确还原入账额度：%', unquantified_ids;
    END IF;

    SELECT string_agg(user_id::text || '(缺口=' || missing_quota_total::text || ')', ', ' ORDER BY user_id)
    INTO unresolved_ids
    FROM credit_v5_migration.inferred_user
    WHERE missing_quota_total < 0
       OR (missing_quota_total > 0 AND missing_quota_total < missing_count);
    IF unresolved_ids IS NOT NULL THEN
        RAISE EXCEPTION
            '情况1扣除非授信来源后，缺日志授信合计为负（还有未识别来源）或为正但小于缺行数：%',
            left(unresolved_ids, 1000);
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
    WHERE i.missing_quota_total > 0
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
-- 4.4 业务已确认：零残额用户的“遗留授信 + 配对旧回款”退出新轮次。
--     之前为计算反推先按全部旧记录试算过轮次；这里撤销试算的 cycle/结清行，
--     只排除确认的逐笔配对，再按真正进入新模型的记录重建轮次、结清事件。
--     quota_delta 不回滚：有效且已匹配的授信保留日志基线。
--     例：1306仅退出授信17/回款57，保留有效授信54和11月回款91；
--         1325仅退出授信19/回款75，保留有效授信76；1191两条均退出。
-- ----------------------------------------------------------------------------
DELETE FROM public.credit_records cr
USING credit_v5_migration.inserted_settles s
WHERE cr.id = s.id;
DELETE FROM credit_v5_migration.inserted_settles;
DELETE FROM credit_v5_migration.round_closures;

UPDATE public.credit_records cr
SET cycle_no = 0
FROM credit_v5_migration.round_assignment ra
WHERE cr.id = ra.credit_id;
DELETE FROM credit_v5_migration.round_assignment;

INSERT INTO credit_v5_migration.round_assignment
    (credit_id, user_id, event_rn, event_type, amount, created_at, new_cycle_no, balance_after)
WITH RECURSIVE ordered AS (
    SELECT c.id, c.user_id, c.type, c.amount, c.created_at,
           row_number() OVER (PARTITION BY c.user_id ORDER BY c.created_at, c.id) AS rn
    FROM public.credit_records c
    WHERE c.cycle_no = 0
      AND c.type IN (1, 2)
      AND NOT EXISTS (
          SELECT 1 FROM credit_v5_migration.zero_quota_exclusions z
          WHERE z.legacy_credit_id = c.id OR z.paired_repayment_id = c.id
      )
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

-- 已在前面登记的首笔非正向授信用户保持manual_review；重新试算若出现新的同类用户也登记。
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
  AND ra.new_cycle_no > 0
  AND NOT EXISTS (
      SELECT 1 FROM credit_v5_migration.manual_review mr
      WHERE mr.user_id = ra.user_id
  );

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

    -- 6.5 正残额用户：反推合计必须等于实际分摊合计，每笔均 >0。
    --     已确认的零残额遗留用户：不得有inferred_grants（不得伪造额度）。
    SELECT count(*) INTO bad_count
    FROM credit_v5_migration.inferred_user i
    FULL JOIN (
        SELECT user_id, sum(quota_delta) AS allocated, count(*) AS n
        FROM credit_v5_migration.inferred_grants
        GROUP BY user_id
    ) g ON g.user_id = i.user_id
    WHERE i.user_id IS NULL
       OR i.missing_quota_total < 0
       OR (i.missing_quota_total > 0 AND (
              g.user_id IS NULL
              OR i.missing_quota_total <> g.allocated
              OR i.missing_count <> g.n
              OR g.allocated <= 0
          ))
       OR (i.missing_quota_total = 0 AND g.user_id IS NOT NULL);
    IF bad_count > 0 THEN
        RAISE EXCEPTION 'inferred quota allocation does not match inferred total';
    END IF;

    -- 6.5a 已确认退出的遗留授信/回款必须仍在新轮次之外，且不携带任何虚构基线。
    SELECT count(*) INTO bad_count
    FROM credit_v5_migration.zero_quota_exclusions z
    JOIN public.credit_records lc ON lc.id = z.legacy_credit_id
    JOIN public.credit_records pr ON pr.id = z.paired_repayment_id
    WHERE lc.user_id <> z.user_id
       OR pr.user_id <> z.user_id
       OR lc.cycle_no <> 0
       OR pr.cycle_no <> 0
       OR COALESCE(lc.quota_delta, 0) <> 0
       OR EXISTS (
           SELECT 1 FROM credit_v5_migration.round_assignment ra
           WHERE ra.credit_id IN (z.legacy_credit_id, z.paired_repayment_id)
       );
    IF bad_count > 0 THEN
        RAISE EXCEPTION 'an authorized legacy credit/repayment pair is still present in new rounds';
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
VALUES (1, clock_timestamp(), 'credit v5 old-ledger online snapshot migration completed; effective day configured by credit_v5_start_at');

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
SELECT 'zero_residual_legacy_users', count(DISTINCT user_id)::text
FROM credit_v5_migration.zero_quota_exclusions
UNION ALL
SELECT 'excluded_legacy_credit_rows', count(*)::text
FROM credit_v5_migration.zero_quota_exclusions
UNION ALL
SELECT 'excluded_paired_repayment_rows', count(*)::text
FROM credit_v5_migration.zero_quota_exclusions
UNION ALL
SELECT 'historical_rounds', count(DISTINCT (user_id, new_cycle_no))::text
FROM credit_v5_migration.round_assignment
UNION ALL
SELECT 'historical_settled_rounds', count(*)::text FROM credit_v5_migration.round_closures
UNION ALL
SELECT 'inserted_settle_rows', count(*)::text FROM credit_v5_migration.inserted_settles
UNION ALL
SELECT 'synthetic_legacy_snapshots', count(*)::text
FROM credit_v5_migration.inserted_legacy_snapshots
UNION ALL
SELECT 'history_credited_quota_rows',
       (SELECT count(*)::text FROM public.vip_daily_consumptions v
        WHERE EXISTS (
            SELECT 1 FROM credit_v5_migration.legacy_stat_users lu
            WHERE lu.user_id = v.user_id
        ))
UNION ALL
SELECT 'manual_review_users', count(*)::text FROM credit_v5_migration.manual_review;

SELECT user_id, missing_count, missing_amount, quota_now, used_quota,
       balance_plus_used, stored_total_quota, lifetime_supply, known_quota_delta,
       other_quota_deduction, reconciliation_gap, missing_quota_total
FROM credit_v5_migration.inferred_user
ORDER BY user_id;

SELECT user_id, source_type, source_rows, quota_delta, evidence
FROM credit_v5_migration.inference_other_sources
ORDER BY user_id, source_type;

SELECT * FROM credit_v5_migration.cutover_info;

SELECT z.user_id, z.legacy_credit_id, z.paired_repayment_id,
       z.legacy_amount, z.repayment_amount, z.evidence
FROM credit_v5_migration.zero_quota_exclusions z
ORDER BY z.user_id;

SELECT user_id, sum(quota)::bigint AS synthetic_quota_today, count(*)::bigint AS synthetic_rows
FROM credit_v5_migration.inserted_legacy_snapshots
GROUP BY user_id
ORDER BY user_id;

SELECT user_id, reason, detail
FROM credit_v5_migration.manual_review
ORDER BY user_id;
