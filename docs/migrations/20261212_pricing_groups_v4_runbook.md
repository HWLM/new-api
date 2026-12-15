# 定价分组 v4 升级与回滚手册（不含授信，Excel 导入授权）

本手册对应两份 PostgreSQL 脚本：

- 准备脚本：`20261212_pricing_groups_v4_postgresql.sql`
- 导入后校验脚本：`20261212_pricing_groups_v4_postgresql_import_verify.sql`

本手册只覆盖定价分组、用户分组与用户可见分组。授信流水、授信余额与相关列不在本次迁移范围内。

**本策略下，`user_pricing_groups` 的业务行由审核后的 Excel/CSV 导入，准备脚本不会自动展开或写入用户授权。**导入完成后必须运行校验脚本，通过后才能开启 `PricingGroupV2Read`。

## 1. 前提

- 所有节点连接同一个 Redis 实例与库编号：定价分组缓存失效依赖 Redis 广播；没有 Redis 时各节点要等下一轮配置同步（默认 60 秒）才生效，切换开关后需等一个同步周期再放量。
- PostgreSQL 15+ 使用准备脚本做建表、加列、基础分组 seed 与 options/模板同步；`user_pricing_groups` 随后由导入完成。SQLite / MySQL 由应用 AutoMigrate 建表，但本手册的 Excel 导入策略以 PostgreSQL 为主。
- 执行导入、校验和切读前，冻结旧分组配置，至少备份 `GroupRatio`、`GroupGroupRatio`、`UserUsableGroups`、`AutoGroups`、`group_ratio_setting.user_group_visible_groups`、`group_ratio_setting.group_special_usable_group`，并备份主库、演练恢复。
- 不要调用 `POST /api/pricing_groups/migrate`，并保持 `PRICING_GROUP_MIGRATION_TOOLS_ENABLED=false`。该接口按旧规则自动展开，不包含本次 Excel 的自身分组补齐、fixed/spread 选择和默认分组策略。

## 2. 升级顺序

| 阶段 | 动作 | 通过条件 |
| --- | --- | --- |
| 1. 冻结与备份 | 记录构建提交、数据库类型版本、旧 Option 快照；备份主库并演练恢复。 | 快照与备份可读，旧配置不再改动。 |
| 2. 停写扩表与基础分组 | 保持 `PricingGroupV2Read=false`。执行准备脚本。脚本只建表/加列/索引、seed `pricing_groups`、迁移模板与版本标记、归一 `abilities.source`，**不写 `user_pricing_groups`**。 | 脚本无错误；`pricing_groups` 数量与旧 `GroupRatio` 一致；`user_pricing_groups_rows_existing=0`；基础倍率差异为已确认清单。 |
| 3. 导入用户授权 | 停写窗口内把审核后的 Excel/CSV 导入 `user_pricing_groups`；同一事务 bump `users.pricing_group_version`（本次按全部有效用户 bump）。仍保持 `PricingGroupV2Read=false`。 | 导入行数与文件一致；全部有效用户版本均大于 0；没有重复 `(user_id, group_name)`。 |
| 4. 导入后校验 | 执行导入后校验脚本。脚本不写永久表，旧规则只用于构造期望集。 | `expected_rows = imported_rows`；missing/extra/visibility/ratio/mode/default/version/legacy_managed/timestamp/orphan 等所有 hard 失败计数为 0；信息项已人工确认。 |
| 5. 启动新版 | 启动单个主节点，保持 `PricingGroupV2Read=false`。启动迁移只做建表/加列、`user_selectable` 回填、默认分组回填、模板与版本标记、`abilities.source` 归一，不会展开分组或用户授权。 | 启动日志无迁移错误。 |
| 6. 抽样核对 | 用升级前快照和导入 Excel 逐用户核对可见分组、默认分组与实际倍率。 | 抽样用户与 Excel / 旧快照一致。 |
| 7. 切读 | Root 在系统设置把 `PricingGroupV2Read` 置为 `true`，等待各节点同步并实测。 | 用户端分组下拉、模型列表、实际扣费倍率与 Excel 一致。 |
| 8. 观察 | 对比 403、无渠道、倍率回退日志和 `admin_info.pricing_consistency`。 | 无异常增量。 |

导入后校验默认按“上线前后实际倍率一致”严格检查。如果本次确实要调价，先在变更评估中登记差异清单并调整校验口径，不要直接忽略 `ratio_mismatches`。

### 2.1 其他数据库 / 仍选择旧自动展开的环境

> 本节仅适用于**明确选择旧配置自动展开**、且不采用本手册 Excel 导入的环境。本次 PostgreSQL 生产部署不要执行本节。

1. 先启动一次新版，让 AutoMigrate 建好 `pricing_groups`、`user_pricing_groups` 与相关列（此时 `PricingGroupV2Read` 仍为 `false`）。
2. 以进程环境变量 `PRICING_GROUP_MIGRATION_TOOLS_ENABLED=true` 重启（迁移接口默认关闭）。
3. 使用管理员会话（浏览器登录后带 Cookie，或同源 fetch）调用：

   ```bash
   # 浏览器的 Cookie 名不是固定的 session：从开发者工具 → Network → 任一 /api 请求
   # 的 Request Headers 里复制完整的 Cookie 头，整段替换下面的 <COOKIE_HEADER>。
   curl -X POST http://127.0.0.1:3000/api/pricing_groups/migrate \
     -H "Content-Type: application/json" \
     -H 'Cookie: <COOKIE_HEADER>'
   ```

   返回 `users / inserted_rows / empty_users`；重复执行只补缺失、不覆盖已保存授权。该接口不会生成本次 Excel 的自身分组默认行和 fixed/spread 选择。

### 2.2 切读前必须通过的前置检查

1. 已运行 `20261212_pricing_groups_v4_postgresql_import_verify.sql` 且通过（所有 hard 失败计数为 0）。
2. `pricing_groups` 非空（当前旧 `GroupRatio` 对应 197 条），`user_pricing_groups` 行数与导入文件一致。
3. 每个有授权行的用户恰好 1 个 `is_default=TRUE` 且 `visible=TRUE`；默认分组按本次导入口径为自身分组。
4. 没有 `user_pricing_groups` 行的用户（例如用户 1191）已人工确认处理方案。
5. 所有有效用户的 `users.pricing_group_version` 已 bump（校验脚本会硬失败）。
6. `PricingGroupV2Read` 在以上项目通过前保持 `false`。

```sql
-- 前置检查（配合校验脚本结果一起看）
SELECT (SELECT count(*) FROM pricing_groups) AS pricing_groups,
       (SELECT count(*) FROM user_pricing_groups) AS user_pricing_groups_rows,
       (SELECT count(*) FROM user_pricing_groups WHERE visible) AS visible_grants,
       (SELECT count(*) FROM users WHERE deleted_at IS NULL AND pricing_group_version = 0) AS live_users_zero_version;
```

### 2.3 导入字段与 `user_pricing_groups` 列对应

`分组配置迁移.xlsx` 的 `sheet2` 淡蓝色 A-G 列是业务字段：

| Excel 列 | 表字段 |
| --- | --- |
| A `user_id` | `user_id` |
| B `pricing_mode` | `pricing_mode` |
| C `group_name` | `group_name` |
| D `ratio_override` | `ratio_override` |
| E `ratio_spread` | `ratio_spread` |
| F `is_default` | `is_default` |
| G `visible` | `visible` |

`user_pricing_groups` 还有 4 个列不在蓝色 A-G 中，导入时必须处理：

- `id`：`bigserial` 主键，导入**不要指定**，让数据库自增；
- `legacy_managed`：导入时统一写 `false`，不要留 NULL；
- `created_at`、`updated_at`：导入时统一写当前 epoch 秒，例如 `floor(extract(epoch FROM now()))`，不要留 NULL。

准备脚本不会给这些列自动赋值。只导入蓝色 A-G 会导致 `legacy_managed`、`created_at`、`updated_at` 为 NULL；导入后校验会硬失败 `legacy_managed_rows` 或 `invalid_timestamp_rows`。

参考写入：

```sql
-- stg 为按 Excel 导入的暂存表；ratio_override/ratio_spread 的空值必须转成 NULL。
INSERT INTO user_pricing_groups
    (user_id, group_name, pricing_mode, ratio_override, ratio_spread,
     is_default, visible, legacy_managed, created_at, updated_at)
SELECT user_id, group_name, pricing_mode,
       CASE WHEN trim(ratio_override) = '' THEN NULL ELSE ratio_override::numeric END,
       CASE WHEN trim(ratio_spread) = '' THEN NULL ELSE ratio_spread::numeric END,
       is_default, visible, false,
       floor(extract(epoch FROM now())), floor(extract(epoch FROM now()))
FROM stg;
```

## 3. 默认分组规则

1. 请求没有显式指定定价分组时（令牌分组为空，或旧占位令牌只写了用户自己的分组），才使用用户的默认定价分组。
2. 令牌显式写了其他分组，或请求带 `X-Niu-Token-Group` 头时，以令牌或请求头为准。
3. 默认分组下没有该模型的可用渠道时，按顺序退到其他候选分组，并按实际分组倍率重新计价、补齐预扣差额。
4. 默认分组被取消授权、隐藏或停用后不再生效；没有任何候选分组时返回 403。
5. **本次迁移的默认分组以导入的 Excel 为准**：当前每个有自身分组的用户，其自身分组行设置为默认；用户 1191 无授权行，需人工处理。导入事务会 bump 版本，应用启动不会为已 bump 版本的用户重新推导默认；未导入的早期 v4 用户仍按已保存值为准。

## 4. 回滚

- 读取回滚：把 `PricingGroupV2Read` 置回 `false`，确认各节点已生效。旧的 `GroupRatio` / `GroupGroupRatio` / 可见集配置在切读后进入只读，回滚后重新可编辑。
- 数据回滚：切读后新写入的用户级授权、默认分组与点差没有完整的旧配置镜像。若在开启新写入后回滚，先冻结写入、导出差量，再按业务口径补回旧配置或留待重新切读。
- 本次导入数据：`user_pricing_groups` 全量导入内容、`users.pricing_group_version` 的 bump 结果应保存在备份中；旧读取路径会忽略这两类数据，但重新切读需要保持或重新导入。
- 渠道回滚：按变更前快照恢复渠道分组、模型与启停状态，刷新渠道缓存后重新探测路由。
- 改名后回滚：切读后给定价分组改名，会同步改写 `AutoGroups`、用户分组可见集与特殊可用分组里的旧名，但**不会**改旧的 `GroupRatio`。回滚到旧读取路径后，这些分组在旧价格表里找不到，旧路径下不可用。回滚前请把这些分组改回原名，或在旧 `GroupRatio` 中补上新名。

## 4.1 相关环境变量

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `PRICING_GROUP_MIGRATION_TOOLS_ENABLED` | `false` | 开启 `POST /api/pricing_groups/migrate` 迁移接口。本次导入策略下保持 `false`。 |
| `PRICING_GROUP_STATS_CACHE_SECONDS` | `30` | 管理端定价分组面板「绑定用户数 / 渠道数 / 模型数」统计的缓存秒数。写路径会主动失效；直接改库或多节点广播丢失时，最长滞后这么久。设为 `0` 则每次实时统计（大库会变慢）。 |
| `SQLITE_PATH` | `one-api.db?_busy_timeout=30000` | 自定义 SQLite 路径时如未写 `_busy_timeout`，启动时自动补成 30000（毫秒），避免后台重建/审计与前台写库撞锁后立刻出现 `database is locked`。 |

## 5. 验收查询

先运行导入后校验脚本，必须通过；再按需执行以下补充查询。

```sql
-- 本次导入行数，应与最终 Excel 一致（当前生产快照预期 13150）。
SELECT count(*) AS user_pricing_groups_rows FROM user_pricing_groups;

-- 可见授权指向不存在的定价分组（auto 除外）：切读后会消失，应逐个核对。
SELECT g.user_id, g.group_name
FROM user_pricing_groups g
LEFT JOIN pricing_groups p ON p.name = g.group_name
WHERE g.visible AND g.group_name <> 'auto' AND p.id IS NULL;

-- 每个用户最多一个默认分组。
SELECT user_id, count(*) AS default_count
FROM user_pricing_groups WHERE is_default
GROUP BY user_id HAVING count(*) > 1;

-- 停用分组仍被授权：保留授权但不参与路由，确认是否符合预期。
SELECT g.user_id, g.group_name, p.status
FROM user_pricing_groups g JOIN pricing_groups p ON p.name = g.group_name
WHERE p.status <> 1;

-- 有效用户版本是否全部 bump（按本次导入事务口径应为 0）。
SELECT count(*) AS live_users_zero_version
FROM users
WHERE deleted_at IS NULL AND pricing_group_version = 0;
```
