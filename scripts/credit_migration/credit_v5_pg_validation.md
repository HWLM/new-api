# 授信账务历史数据迁移（PostgreSQL）校验与操作文档

- 状态：**定稿（R-011 T-078，含 BUG-023 同步更新）**——migrate 侧按 T-076 终态 + BUG-023 修复（`E7F8F87F…` / 848 行）对齐；rollback 侧按 T-077 终态（`2239361A…` / 159 行）写实。
- 日期：2026-12-22
- 适用脚本：`scripts/credit_migration/credit_v5_pg_migrate_20261222.sql`、`scripts/credit_migration/credit_v5_pg_rollback_20261222.sql`
- 定稿位置：仓库 `scripts/credit_migration/credit_v5_pg_validation.md`（与两 SQL 内引用一致）；`D:\test\R-011\credit_v5_pg_validation.md` 保留同内容副本。
- 说明：本文仅涉及 **PostgreSQL 授信 v5 迁移**；与 R-007 A3 的 SQLite / `migrate-quota-delta.mjs` 口径无关，两套文档不得混用（A3 的 `credit_records.quota_delta` 回填规则、对象名与本文不同）。

## 0. 脚本对象快照（SHA256）

| 文件 | 大小 / 行数 | SHA256 | 时间 |
|---|---|---|---|
| `scripts/credit_migration/credit_v5_pg_migrate_20261222.sql` | 36,159 B / 848 行 | `E7F8F87FAC0DBAC6F2B1002FCD780B1CC4D2D2E96339A2E6D10456FA7C703BF3` | 2026-12-22 21:25:07 |
| `scripts/credit_migration/credit_v5_pg_rollback_20261222.sql` | 6,967 B / 159 行 | `2239361AA01A1A71FB62791803B195D1388973FA436B792E26F2C49C616BD46A` | 2026-12-22 21:03:08 |

（下文行号均针对上表两文件。）

## 1. 范围与部署前提（D-1 / D-2）

- **仅支持 PostgreSQL 单库部署**：主库即日志库，`public.logs` 与 `credit_records` / `vip_daily_consumptions` / `options` 在同一数据库。
- **独立 LOG_DB 或 ClickHouse 部署不执行本脚本**：迁移脚本会在入口校验拒绝（不会在错误库建 `credit_log_snapshot`），请按 §6 人工方案处理。
- **执行前必须在同一 psql 会话中显式确认单库模式**：
  ```sql
  SET credit_v5.log_db_mode = 'main';
  ```
  该设置是会话级；`psql -c "SET ..."` 与 `psql -f 脚本` 分属两个会话，会失败。请在同一交互会话中先 `SET` 再 `\i` 执行脚本，或使用包含 `SET` 与 `\i` 的包装脚本（见 §4）；也可用 `PGOPTIONS='-c credit_v5.log_db_mode=main'` 提供会话 GUC。
- **维护窗口与停写**：在维护窗口停止授信 / 额度 / 消费写入后执行一次；迁移期间相关表加锁（`credit_records` ACCESS EXCLUSIVE、`vip_daily_consumptions`/`options` SHARE ROW EXCLUSIVE、`users`/`logs` SHARE；见迁移脚本 :92-96）。
- **执行账号权限**：需要建表、建索引、写入 `credit_records` / `vip_daily_consumptions` / `options` 的权限；**不得用只读账号执行**。
- **外部备份**：执行前先做一致性备份（如 `pg_dump` / 停写后文件级备份），记录备份路径、时间与校验值；脚本内的 `credit_v5_migration.backup_*` 仅作回滚依据，不替代外部备份。
- **前置条件汇总**：① 单库 + 会话设置 `credit_v5.log_db_mode='main'`；② 当日零消耗窗口（§3）；③ 未执行过迁移（`migration_log` 无 id=1，脚本 :150-156）；④ 外部备份完成。

## 2. #3 入口校验（D-3）

- 脚本在任何 DDL / 加锁之前、以及 `BEGIN` 后第一段各做一次入口校验（事务外 `DO $log_db_mode_pre$`，:46-58；事务内 `DO $log_db_mode$`，:74-86，均在 `LOCK TABLE` :92 之前）：
  - `current_setting('credit_v5.log_db_mode', true)` 为 NULL 或 ≠ `'main'` → `RAISE EXCEPTION`（:52 / :80）；
  - `to_regclass('public.logs')` 为空 → `RAISE EXCEPTION`（:55 / :83）。
- 报错文案（与 SQL 逐字一致）：
  - 「单库模式未确认：请先执行 SET credit_v5.log_db_mode = 'main' 再运行本脚本；独立 LOG_DB 或 ClickHouse 部署请按 credit_v5_pg_validation.md 人工作业（本脚本拒绝执行，不会在错误库建 credit_log_snapshot）」
  - 「未找到 public.logs：本脚本只支持单库模式（主库含 public.logs）；独立 LOG_DB 或 ClickHouse 部署请按 credit_v5_pg_validation.md 人工作业」
- 拒绝时**不会在错误库创建任何对象**（含 `credit_log_snapshot`、`credit_v5_migration` schema）。
- 人工方案指引见 §6。

## 3. #1 当日零消耗窗口（D-4）

- 迁移只回填「已存在的历史日行」；若迁移当天已产生消耗/请求，当日基线会被漏算或被次日汇总覆盖。脚本在 LOCK 之后、任何数据改动/备份之前（`DO $zero_consumption$`，:166-192）检查三条件，任一命中即 `RAISE EXCEPTION`：
  1. `public.logs` 今日（`created_at >= EXTRACT(EPOCH FROM date_trunc('day', now()))`）无 `type = 2` 消耗日志（:173-179，RAISE :178）；
  2. `public.vip_daily_consumptions` 今日（`stat_date = to_char(now(), 'YYYY-MM-DD')`）无日行，或日行 `quota / credited_quota / request_count / tokens` 全为 0（:180-187，RAISE :186）；
  3. `public.credit_log_snapshot` 为空（未产生上线后请求快照）（:188-190，RAISE :189）。
- 报错文案（与 SQL 一致）：
  - 「当日零消耗窗口校验未通过：public.logs 在今日（% 起）已有 type=2 消耗日志。请等待次日零消耗窗口后重跑；或转人工处理（评估当天消耗与授信基线，勿直接迁移）」
  - 「当日零消耗窗口校验未通过：public.vip_daily_consumptions 今日（%）已有非零日行。请等待次日零消耗窗口后重跑；或转人工处理」
  - 「当日零消耗窗口校验未通过：public.credit_log_snapshot 已有请求快照（系统已产生新流量）。请转人工处理，不得在已有流量时执行迁移」
- **检查 SQL 示例**（可复制执行，结果应全为 0/空）：
  ```sql
  -- (a) 今日 type=2 消耗日志
  SELECT count(*) FROM public.logs
   WHERE type = 2
     AND created_at >= EXTRACT(EPOCH FROM date_trunc('day', now()));
  -- (b) 今日非零日行
  SELECT count(*) FROM public.vip_daily_consumptions
   WHERE stat_date = to_char(now(), 'YYYY-MM-DD')
     AND (quota <> 0 OR credited_quota <> 0 OR request_count <> 0 OR tokens <> 0);
  -- (c) 请求快照行数
  SELECT count(*) FROM public.credit_log_snapshot;
  ```
- **当日边界 / 时区**：三条件与 `migration_log` 均按数据库会话的 `now()` / `date_trunc('day', now())` / `to_char(now(), 'YYYY-MM-DD')` 计算；请确认会话 `TimeZone` 与业务自然日口径一致（可在同一会话 `SHOW TimeZone;` 查看）。
- **不满足时**：等待次日零消耗窗口后重跑；或转人工处理（评估当天消耗与授信基线，勿直接迁移）。
- **`migration_log.note` 校验标记**（:809-810）：迁移成功提交时最后写入
  `credit v5 old-ledger migration completed; zero_consumption_verified`
  查询方式：
  ```sql
  SELECT id, completed_at, note FROM credit_v5_migration.migration_log WHERE id = 1;
  ```
  返回 1 行且 `note` 含 `zero_consumption_verified` 即表示零消费校验通过并完成迁移。

## 4. 迁移执行步骤与命令（D-10）

1. **确认环境与停写**：维护窗口、停止写入、确认 PostgreSQL 单库部署（`public.logs` 存在）。
2. **外部备份**：`pg_dump` 或停写后文件级备份并留档。
3. **执行迁移（同一会话）**，示例：
   ```sql
   -- psql 交互会话（或包装文件内）
   SET credit_v5.log_db_mode = 'main';
   \i scripts/credit_migration/credit_v5_pg_migrate_20261222.sql
   ```
   包装文件方式：
   ```sql
   -- /tmp/credit_v5_run.sql
   SET credit_v5.log_db_mode = 'main';
   \i scripts/credit_migration/credit_v5_pg_migrate_20261222.sql
   ```
   ```bash
   psql "host=<host> dbname=<db> user=<owner_user>" -v ON_ERROR_STOP=1 -f /tmp/credit_v5_run.sql
   ```
   或 `PGOPTIONS='-c credit_v5.log_db_mode=main' psql ... -v ON_ERROR_STOP=1 -f scripts/credit_migration/credit_v5_pg_migrate_20261222.sql`。
   说明：`ON_ERROR_STOP=1` 保证任何 `RAISE` 立即中止；脚本内部为单事务，失败自动回滚（不留下任何数据改动）；事务外会预建 `credit_v5_migration` schema 与 `inference_whitelist`（§4.1，失败后保留以便登记白名单重跑）。
4. **读取执行结果**（提交后只读报告，:818-848）：输出统计项目 `matched_quota_delta`、`inferred_old_credit_rows`、`inferred_users`、`historical_rounds`、`historical_settled_rounds`、`inserted_settle_rows`、`history_credited_quota_rows`、`manual_review_users`，以及 `inferred_user` 明细（:841-844）与 `manual_review` 明细（:846-848）。
5. **迁移后校验**：
   ```sql
   SELECT id, completed_at, note FROM credit_v5_migration.migration_log WHERE id = 1;
   SELECT key, value FROM public.options
    WHERE key IN ('credit_v4_enabled', 'credit_fill_version', 'credit_v4_disputed_user_ids');
   -- 期望 credit_v4_enabled='true'；credit_fill_version 为 {"count":N,"max_id":M}；credit_v4_disputed_user_ids='[]'
   SELECT user_id, reason, detail FROM credit_v5_migration.manual_review ORDER BY user_id;
   ```
6. **成功提交后**：备份表保留在 `credit_v5_migration` schema（回滚依据，勿手工删除）；启用新版本服务；如需撤销按 §5 回滚。

### 4.1 #2 证据口径与白名单（D-5）

- **缺日志反推前提**：仅对「缺日志的正向授信」按 `lifetime_supply - 已匹配授信 quota_delta 净额` 反推；反推前做资金来源硬校验（`DO $inference_source_guard$`，:483-526）。
- **候选**：`credit_v5_migration.missing_grant_rows` 的 `user_id`（:489）。
- **证据口径表**（任一命中且不在白名单 → 整事务停止并列出 `user_id` 清单）：

  | 证据 | 条件 | SQL 位置 |
  |---|---|---|
  | 管理日志充值/赠送 | `public.logs`：`type = 3`、`operation_type = '额度'`、`quota_type IN ('充值','赠送')` | :494-496 |
  | 在线充值日志 | `public.logs`：`type = 1`（`LogTypeTopup`） | :500-501 |
  | 已使用兑换码 | `public.redemptions`：`used_user_id = 候选 user_id` 且 `status = 3`（Used；**`status=1`/`2` 不算已使用，不得写「status=1 算已使用」**） | :505-506 |

  常量口径：`logs.type`：`LogTypeTopup = 1`（在线充值）、`LogTypeConsume = 2`、`LogTypeManage = 3`（`model/log.go:175-185`）；`operation_type = '额度'`（`OperationTypeQuota`）；`quota_type ∈ {'充值','赠送','授信','回款'}`；`redemptions.status`：`Enabled=1 / Disabled=2 / Used=3`（`common/constants.go:241-243`）；`credit_records.type`：授信/冲回 `1`、回款 `2`、结清 `3`。
- **白名单**：`credit_v5_migration.inference_whitelist(user_id bigint PRIMARY KEY)`（:65-67），**在事务外预建**（:64，迁移因证据不足中止回滚后仍保留，可登记后重跑）。登记示例（冲突处理）：
  ```sql
  INSERT INTO credit_v5_migration.inference_whitelist (user_id)
  VALUES (12345)
  ON CONFLICT (user_id) DO NOTHING;
  ```
- **命中失败**（:519-524）：`RAISE NOTICE`（:520）先输出完整候选 `user_id` 清单（`string_agg(user_id::text, ',' ORDER BY user_id)`，不截断）；随后 `RAISE EXCEPTION`（:521-523）消息含命中用户总数与 `user_id` 清单摘要（`left(..., 500)` 截断，:523），文案为：
  「缺日志反推命中其他资金来源证据（充值/赠送/在线充值/已使用兑换码）的用户 % 个，且未在 credit_v5_migration.inference_whitelist 中：%。转人工：确认仅授信来源后 INSERT INTO credit_v5_migration.inference_whitelist(user_id) VALUES (...) 并重跑本脚本」；
  事务回滚，`inference_whitelist` 保留。**恢复指引：从 psql 的 `NOTICE` 输出捕获完整候选 `user_id` 清单**（psql 默认把 `NOTICE` 显示到输出/stderr，执行时请保留完整输出；`missing_grant_rows` 在事务内建、失败回滚后不存在，不能作为事后清单来源）。若未捕获到 NOTICE，可按同口径核对证据用户（全量参考，需自行限定到候选）：
  ```sql
  SELECT DISTINCT user_id FROM public.logs
   WHERE (type = 3 AND operation_type = '额度' AND quota_type IN ('充值','赠送')) OR type = 1
  UNION
  SELECT DISTINCT used_user_id FROM public.redemptions WHERE status = 3;
  ```
- **登记后重跑**：新开同一 psql 会话 → 重新 `SET credit_v5.log_db_mode = 'main';` → 再 `\i scripts/credit_migration/credit_v5_pg_migrate_20261222.sql`（脚本内 `CREATE SCHEMA IF NOT EXISTS` / `CREATE TABLE IF NOT EXISTS` 保留白名单已登记内容）。
- **不得**按当前 Price 或分组比例猜测回填；人工确认仅授信来源后才登记白名单。

### 4.2 #5 manual_review（D-6）

- 首笔非正向授信（回款/负向冲回早于首笔正向授信）的用户不再整事务失败：写入
  `credit_v5_migration.manual_review(user_id bigint PRIMARY KEY, reason varchar(64), detail text)`（:254-258），
  `reason = 'repayment_before_first_credit'`，
  `detail = 'old repayment/reversal occurs before the first positive credit; cycle_no kept 0'`（:400-407）；
  该用户保持 `cycle_no = 0`（`:409-417` UPDATE 排除 manual_review 用户），**排除**：
  - 轮次关闭/补写结清行（`round_closures`，:420-439，排除 :433-436）；
  - 缺日志反推（`missing_grant_rows`，全文 :465-475，排除 :472-475）；
  - postcheck 6.4（正/负基线，:699、:712）与 6.6（轮次从 1 连续，:742）排除 manual_review 用户；
  其余用户继续迁移。
- 报告清单查询：
  ```sql
  SELECT user_id, reason, detail FROM credit_v5_migration.manual_review ORDER BY user_id;
  ```
  （脚本提交后报告 :839 输出 `manual_review_users` 计数，:846-848 输出明细。）
- 后续人工处置指引：由业务/开发人工核对原始流水后另行处理（例如按 R-005/R-006 的轮次规则人工确认），不在本脚本自动处理；该用户 `credit_records.cycle_no` 保持 0，迁移后不会被误归轮。

## 5. #4 回滚校验与恢复（D-7，按 T-077 终态写实）

- 脚本：`scripts/credit_migration/credit_v5_pg_rollback_20261222.sql`（159 行；SHA256 `2239361AA01A1A71FB62791803B195D1388973FA436B792E26F2C49C616BD46A`）。
- **前提**：同一维护窗口内、迁移后尚未产生新业务写入；必须先有成功迁移留下的 `credit_v5_migration.migration_log(id=1)`（:24-32 预检）与 `backup_*` 表。
- **完整性校验**（`DO $rollback_integrity$`，:38-126，位于所有 `DELETE/UPDATE/DROP SCHEMA` 之前；任一不满足即 `RAISE EXCEPTION`，事务回滚，**保留备份 schema**，不删任何数据）：
  1. `missing_original`（:51-59）：`backup_credit_records` 中每一行在 `public.credit_records` 仍存在（缺行即拒）；
  2. **(a) 无迁移后新增 credit_records**（:61-74）：`public.credit_records` 的 `max(id)`（**排除 `credit_v5_migration.inserted_settles` 中迁移自建并登记的 type=3 结清行**）必须等于 `backup_credit_records.max(id)`；
  3. **(b) 无低 id 新增且原始行全在**（:76-89）：`public.credit_records` 中 `id <= backup max(id)` 且非 `inserted_settles` 的行数必须等于 `backup_credit_records` 行数；
  4. **(c) vip_daily_consumptions 无新增**（:91-100）：`public.vip_daily_consumptions.max(id)` 必须等于 `backup_vip_daily_consumptions.max(id)`；
  5. **(d) 快照无新行**（:102-108）：`public.credit_log_snapshot` 行数必须为 0；
  6. **(e) options 三键齐全且启用态未改**（:110-124）：`credit_v4_enabled` / `credit_fill_version` / `credit_v4_disputed_user_ids` 三键存在（`count(DISTINCT key)=3`）且 `credit_v4_enabled='true'`。
- **失败文案**：各分支 `RAISE EXCEPTION` 文案均含「请从外部备份恢复（restore from external backup first）」；例如：
  - `rollback refused: credit_records changed after migration (backup max id 2, current max id excluding inserted settles 4)；请从外部备份恢复（restore from external backup first）`
  - `rollback refused: credit_log_snapshot has 1 row(s) written after migration；请从外部备份恢复（restore from external backup first）`
  - `rollback refused: credit_v4_enabled is false (expected true)；请从外部备份恢复（restore from external backup first）`
  - `rollback refused: credit confirmation options are missing (2 of 3 present)；请从外部备份恢复（restore from external backup first）`
- **口径说明（技术负责人已确认（W260 群内裁定））**：迁移脚本会补写 type=3 结清行并登记到 `credit_v5_migration.inserted_settles`，迁移成功库的 `public.credit_records.max(id)` 本就大于 `backup_credit_records.max(id)`；若按字面比较会误拒正常回滚。因此 (a)(b) 的 public 侧**排除 `inserted_settles` 行**，其余校验按契约字面执行。
- **失败时**：脚本中止（`ON_ERROR_STOP=1` 时 psql 退出非 0），不执行任何 `DELETE/UPDATE`、不 `DROP SCHEMA`；**备份 schema 保留**，请勿手工绕过校验，按外部备份恢复（restore from external backup first）。
- **成功恢复步骤**（校验全部通过后）：
  1. `DELETE FROM public.credit_records USING credit_v5_migration.inserted_settles`（:128-131，只删迁移补写并登记的结清行）；
  2. `UPDATE public.credit_records` 按 `backup_credit_records` 恢复 `cycle_no`、`quota_delta`（:133-138）；
  3. `UPDATE public.vip_daily_consumptions` 按 `backup_vip_daily_consumptions` 恢复 `credited_quota`（:140-144）；
  4. 恢复三个 options：删除三键后 `INSERT ... SELECT FROM credit_v5_migration.backup_options`（:146-151，原值不存在则保持不存在）；
  5. `DROP SCHEMA credit_v5_migration CASCADE`（:153-154，放在最后）；
  6. `COMMIT`（:156）。
- **回滚命令**：
  ```bash
  psql "host=<host> dbname=<db> user=<owner_user>" -v ON_ERROR_STOP=1 \
    -f scripts/credit_migration/credit_v5_pg_rollback_20261222.sql
  ```
  （回滚不需要 `SET credit_v5.log_db_mode`。）
- **回滚后验证 SQL**：
  ```sql
  -- 原旧授信行 cycle_no/quota_delta 复原（旧行应为 0；无迁移补写的结清行）
  SELECT count(*) FROM public.credit_records WHERE type = 3 AND remark = 'credit_v5_migration:auto_settle';
  SELECT key, value FROM public.options
   WHERE key IN ('credit_v4_enabled', 'credit_fill_version', 'credit_v4_disputed_user_ids');
  -- 期望三键恢复为迁移前原值（若原无则无行）
  SELECT count(*) FROM information_schema.schemata WHERE schema_name = 'credit_v5_migration';
  -- 期望 0（回滚成功已 DROP）
  ```
- **不删除新增列/表**：回滚不删除新增的列（`credit_records.cycle_no/quota_delta/business_no/settle_key/applied_amount/parent_id`、`vip_daily_consumptions.credited_quota`、`midjourneys.credit_snapshot_json` 等）与 `public.credit_log_snapshot` 表，避免破坏回滚后仍运行的新版本结构。

## 6. 独立 LOG_DB / ClickHouse 人工方案（D-2）

本脚本**只支持 PostgreSQL 单库**；独立日志库或 ClickHouse 部署时，迁移脚本入口会拒绝，不执行脚本。人工方案清单（须由 DBA/开发人工复核并留档，不得直接猜数）：

1. **停写与备份**：维护窗口停止授信/额度/消费写入；主库与日志库分别一致性备份并留档。
2. **核对部署形态**：确认主库（`credit_records`、`vip_daily_consumptions`、`options`）与日志库（`logs`、`credit_log_snapshot`）分离；确认 `public.logs` 不在主库。
3. **按 §3 口径核对零消耗窗口**：在主库/日志库分别确认「当日无消耗」「今日日行全零」「快照为空」；任一不满足等待次日或转人工。
4. **按 §4.1 口径核对证据**：对缺日志候选用户逐项核对日志库的充值/赠送/在线充值/已使用兑换码证据；无法确认的列入人工清单。
5. **按脚本同口径人工执行**：在主库建 `credit_v5_migration` 备份与账本表（同 §5 命名），按迁移脚本口径回填 `quota_delta`、轮次、结清行、`credited_quota`、options 三键；每条更新前后留档（行数/金额/用户清单）。
6. **回滚**：按 §5 的完整性校验项在人工执行前/后自行比对（`max(id)`、行数、快照空、options 三键+enabled='true'），任一不符停止并保留备份；恢复按 §5 恢复步骤执行。
7. **执行记录留档**：备份路径与校验值、停写时间、人工核对清单、执行 SQL 与结果。

> 说明：本人工方案为流程清单，不提供自动化脚本；具体 SQL 以 T-076/T-077 终态脚本口径为准。

## 7. 对象名 / 命名逐字一致（D-8）

| 对象 | 名称（逐字） | 脚本位置（migrate / rollback） |
|---|---|---|
| 迁移 schema | `credit_v5_migration` | migrate :64/:143 / rollback :27 等 |
| 白名单表 | `credit_v5_migration.inference_whitelist(user_id)` | migrate :65-67 |
| 人工复核表 | `credit_v5_migration.manual_review(user_id, reason, detail)` | migrate :254-258 |
| 迁移账本 | `credit_v5_migration.migration_log(id, completed_at, note)` | migrate :144-148 |
| 补写结清登记 | `credit_v5_migration.inserted_settles(id)` | migrate :228-230 |
| 备份表 | `backup_credit_records`、`backup_vip_daily_consumptions`、`backup_options`、`backup_users_quota` | migrate :196-202 |
| 请求快照表 | `public.credit_log_snapshot` | migrate :115-130 |
| 会话 GUC | `credit_v5.log_db_mode`（值 `'main'`） | migrate :50/:78 |
| options 三键 | `credit_v4_enabled`、`credit_fill_version`、`credit_v4_disputed_user_ids`；启用值 `'true'` | migrate :796-808 / rollback :113/:148 |
| manual_review reason | `repayment_before_first_credit` | migrate :402 |
| manual_review detail | `old repayment/reversal occurs before the first positive credit; cycle_no kept 0` | migrate :403 |
| migration_log note 标记 | `credit v5 old-ledger migration completed; zero_consumption_verified` | migrate :811 |
| 补写结清行 remark | `credit_v5_migration:auto_settle` | migrate :449 |

（以上已与迁移/回滚两 SQL 终态逐字核对，大小写/下划线一致。）

## 8. 常量与 SQL 口径（D-9）

- `logs.type`：`1` 在线充值（`LogTypeTopup`）、`2` 消耗（`LogTypeConsume`）、`3` 管理日志（`LogTypeManage`）（`model/log.go:175-185`）。
- `logs.operation_type`：`'额度'`（`OperationTypeQuota`）；`logs.quota_type`：`'充值'`、`'赠送'`、`'授信'`、`'回款'`（`model/log.go:192-197`）。
- `credit_records.type`：`1` 授信/冲回、`2` 回款、`3` 结清（迁移补写 `type=3, amount=0, settle_key=cycle_no, remark='credit_v5_migration:auto_settle'`）。
- `redemptions.status`：`Enabled=1 / Disabled=2 / Used=3`（`common/constants.go:241-243`）；证据只认 `status=3` 且 `used_user_id = 候选 user_id`；**不写「status=1 算已使用」**。
- 零消费校验标记、manual_review reason、对象名均见 §7；本文件不混用 A3（SQLite/mjs）口径。

## 9. 验证状态与限制（D-9）

- 本文档为**定稿**；本轮**未执行**任何迁移（生产 / UAT 库均未执行）。
- 不声称在生产执行过迁移；**不引用 pg-verify 旧结果**。
- T-074/T-079 的 PG15 合成库演练结果仅证明逻辑，不作为生产实机结论；生产实机验证属上线前 U 项（由项目负责人另行安排）。
- 独立 LOG_DB / ClickHouse 人工方案仅流程清单（§6），未实机演练。
- MySQL / 其他非 PostgreSQL 库不适用本文档。

## 10. 交叉引用与步骤完整（D-10）

- 操作顺序：部署前提（§1）→ 入口校验（§2）→ 零消费窗口（§3）→ 执行迁移（§4，含 #2 白名单 §4.1 / #5 manual_review §4.2）→ 迁移后校验（§4 步骤 5）→ 回滚（§5）或启用（§4 步骤 6）。
- 引用的 SQL 文件路径与仓库 `scripts/credit_migration/` 一致；命令示例含 `SET credit_v5.log_db_mode`（同会话）与 `ON_ERROR_STOP=1`。
- 不遗漏 #3 / #1 / #2 / #4 / #5 任一项。
- 与 T-074/T-079 演练结果的一致性：**已对齐**（PG15 合成库，演练端口 55433；55432 被 v2 遗留孤儿 postmaster 占用，属僵尸 socket 遗留问题，待处置后重跑即可）——T-074 红基线 **3/6 红复现**（#2 含 02b 兑换码路径、#5；#1/#3/#4 因在途 baseline 快照抢跑已修，未捕红、如实声明）；T-079 修复后复验 **7/7 全绿、0 红、RUN_EXIT=0**（01 blocked、02 ids=2,7、02b 仅 status=3 命中证明 redemptions 分支且负例 9 不命中、02c 白名单重跑 qd=1000000×2、03 单库拦截、04 schema kept、05 manual_review=5 / user6 cycle=1）。

## 11. 对齐结果（W266/W270 按 T-076/T-077 终态 + BUG-023 修复）

| # | 核对项 | 对齐结果 |
|---|---|---|
| ① | migrate 终态哈希/大小/行数 | BUG-023 修复后 `E7F8F87FAC0DBAC6F2B1002FCD780B1CC4D2D2E96339A2E6D10456FA7C703BF3` / 36,159 B / 848 行 / 21:25:07（T-076 原终态 `3E4B8F1D…` / 36,011 B / 847 行 / 21:06:40）；rollback `2239361A…` / 6,967 B / 159 行 |
| ② | #3 两段入口校验行号与文案 | 事务外 :46-58（RAISE :52/:55）；事务内 :74-86（RAISE :80/:83）；文案已逐字写入 §2 |
| ② | #1 三条件行号与 note 标记 | :166-192（a :173-179、b :180-187、c :188-190）；note :811 `credit v5 old-ledger migration completed; zero_consumption_verified` |
| ② | #2 白名单结构/失败消息/截断/重跑 | 表 :65-67；guard :483-526；证据 :491-507；RAISE NOTICE 完整清单 :520 + RAISE EXCEPTION 摘要 :521-523；截断 `left(...,500)` :523；重跑命令见 §4.1 |
| ② | #5 表结构/reason/detail/排除点 | 表 :254-258；INSERT :400-407；reason/detail :402/:403；排除 :409-417（UPDATE）、:420-439（round_closures）、:465-475（missing_grant_rows，排除 :472-475）、:699/:712（postcheck 6.4）、:742（postcheck 6.6） |
| ③ | 输出报告项目名 | :818-839 八项 + `inferred_user` :841-844 + `manual_review` :846-848（§4 步骤 4 已列） |
| ③ | options 三键与 enabled | :796-808（`credit_v4_enabled='true'` :796-798；`credit_fill_version` :800-804；`credit_v4_disputed_user_ids='[]'` :806-808） |
| ④ | 对象名/常量表逐字比对 | §7/§8 与两 SQL 终态逐字一致（含 `credit_v5_migration:auto_settle` :449、`inference_whitelist` :65-67、`manual_review` :254-258 等） |
| ⑤ | T-074/T-079 演练结果 | **已对齐**：T-074 红基线 3/6 红复现（02/02b/05；01/03/04 抢跑已修未捕红声明）；T-079 绿复验 7/7 全绿、0 红、RUN_EXIT=0（01 blocked、02 ids=2,7、02b 仅 status=3 命中证明 redemptions 分支、02c 白名单 qd=1000000×2、03 单库拦截、04 schema kept、05 manual_review=5 / user6 cycle=1）；演练端口 55433（55432 为 v2 遗留孤儿 postmaster 占用的僵尸 socket 遗留，待处置） |

## 12. 文档证据（定稿）

- 本文件：仓库 `scripts/credit_migration/credit_v5_pg_validation.md`（定稿落盘）；副本 `D:\test\R-011\credit_v5_pg_validation.md`（同内容）。
- 依据：`D:\test\R-011\D-T-076-开发A-授信.md`（migrate 终态；BUG-023 修复后 migrate `E7F8F87F…` / 848 行，RAISE NOTICE 输出完整候选清单）、`D:\test\R-011\D-T-077-开发B-授信.md`（rollback 终态）、`D:\test\R-011\T-075-阶段二预置-测试B.md` §六 D-1..D-10、两 SQL 工作区终态。
- 未 commit/push；未跑 SQL / 测试。
