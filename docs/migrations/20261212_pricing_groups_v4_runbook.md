# 定价分组 v4 升级与回滚手册（不含授信，20261216 新口径）

本手册对应一份 SQL：

- 一键迁移与校验：`20261217_pricing_groups_v4_postgresql.sql`

桌面 `分组数据.sql` 保留为原始生成文件，不参与部署；本目录的一键 SQL 已合并准备、业务数据、用户分组归并和导入后校验。

本手册只覆盖定价分组、用户分组与用户可见分组。授信流水、授信余额与相关列不在本次迁移范围内。

**分工：一键脚本在同一事务内完成 v4 表结构、users/abilities/options/模板与版本列、49 个 `pricing_groups`、`user_pricing_groups` 数据、1765 补充、用户分组迁移和导入后校验；末尾校验失败会整体回滚。**

## 1. 前提

- 所有节点连接同一个 Redis 实例与库编号：定价分组缓存失效依赖 Redis 广播；没有 Redis 时缓存 TTL 为 1 秒，有 Redis 时为 10 秒。
- PostgreSQL 15+。生产如果还没有 `pricing_groups` 和 `user_pricing_groups`，一键脚本会自行建表；用户版本列等其他 v4 结构也在同一个脚本内创建。
- 执行前冻结旧分组配置，至少备份 `GroupRatio`、`GroupGroupRatio`、`UserUsableGroups`、`AutoGroups`、`group_ratio_setting.user_group_visible_groups`、`group_ratio_setting.group_special_usable_group`，并备份主库、演练恢复。
- 不要调用 `POST /api/pricing_groups/migrate`，并保持 `PRICING_GROUP_MIGRATION_TOOLS_ENABLED=false`。本次不使用旧自动展开和旧 `migrate` 工具。
- 执行 `20261217_pricing_groups_v4_postgresql.sql` 前，`PricingGroupV2Read` 必须保持 `false`。

## 2. 升级顺序

| 阶段 | 动作 | 通过条件 |
| --- | --- | --- |
| 1. 冻结与备份 | 记录构建提交、数据库版本、旧 Option 快照；备份主库并演练恢复。 | 快照与备份可读，旧配置不再改动。 |
| 2. 跑一键迁移脚本 | 保持 `PricingGroupV2Read=false`。停写窗口内执行 `20261217_pricing_groups_v4_postgresql.sql`。脚本先做 v4 表结构/列/索引/模板/版本列，再导入 49 个 `pricing_groups`、11,672 行 `user_pricing_groups`、1765 的 5 行，把不在保留列表的 404 个有效用户迁移到 `超级VIP`（含 1191、1765；同步 `users.auth_version` 和代理 token），最后在同一事务内校验并删除 staging。 | 脚本无错误；`options.key` 唯一索引存在；`users.pricing_group_version`、`abilities.source` 已处理；`pricing_groups=49`；`user_pricing_groups=11672`；默认行 8；旧分组已清除；有效用户全部在保留列表、1191/1765 为 `超级VIP`；全部有效用户版本大于 0。 |
| 3. 启动新版 | 启动单个主节点，保持 `PricingGroupV2Read=false`。启动不再为已 bump 版本的用户重新推导默认。 | 启动日志无迁移错误。 |
| 4. 抽样核对 | 对照本次工作簿和旧快照，核对可见分组、默认分组、49 个分组基础倍率与实际倍率。 | 抽样用户与工作簿/旧快照一致；User 1 调价已确认。 |
| 5. 切读 | Root 在系统设置把 `PricingGroupV2Read=true`，等待缓存和节点同步后实测。 | 用户端令牌/Playground 分组下拉、实际扣费倍率与工作簿一致。 |
| 6. 观察 | 对比 403、无渠道、倍率回退日志和 `admin_info.pricing_consistency`。 | 无异常增量。 |

前端的可见性：管理端“定价分组面板”和“用户编辑 → Visible pricing groups”直接读新表；用户端令牌/Playground 的分组下拉只有在 `PricingGroupV2Read=true` 后才读新表。当前 `PricingGroupV2Read=false` 时，`users.group` 归并会立即改变用户端旧可见分组页面（改为 `超级VIP` 的旧可见集），这与定价授权导入是两件事。直接执行 SQL 不会触发应用层缓存失效，必要时重启应用或等缓存 TTL（有 Redis 约 10 秒，无 Redis 约 1 秒）。

### 2.1 本次数据口径

- `pricing_groups`：49 个分组，基础倍率以 `pricing_groups_base` 为准；删除不在 49 个里的旧分组。
- `description`：从旧链路 `options.UserUsableGroups` 动态取分组描述；取不到或为空时写 `''`。
- `codex非流`：新增分组，基础倍率 6.7。
- `user_pricing_groups`：11,672 行、1,517 个有行用户、49 个分组、8 个默认行。
- 默认分组：
  - 按旧默认逻辑，只有可见分组唯一的 6 个用户设为默认：1320、1369、1537、1547、1549、1635；
  - 116、227 已禁用，手工补入 `claude-可外接` 并设为默认；
  - 合计 8 个默认，其余 1,509 个用户没有默认分组；
  - 1191 不纳入 `user_pricing_groups`，但用户分组会迁到 `超级VIP`；gpt-4K生图不纳入。
- 新增用户 1754–1758 已在库中，不创建 `users`，正常导入其行；1765 按同组用户 1701 的旧链路样例补 5 行（3 spread + 2 fixed，目标保持旧实际倍率，无默认分组）。
- 用户分组归并：404 个有效用户（含 1191、1765）迁移到 `超级VIP`；两个软删除用户在 `default`，不处理。
- 30 天表覆盖（314 人 / 2,075 行，26 行新增）为本次最终业务口径。
- User 1 的 18 行可见分组调价为 1.0；其余用户目标倍率保持旧实际倍率。

### 2.2 切读前必须通过的前置检查

1. `20261217_pricing_groups_v4_postgresql.sql` 已通过，所有 hard 计数为 0。
2. `pricing_groups=49`，`user_pricing_groups=11672`，有行用户 1,517，默认行 8，重复 `(user_id, group_name)` 为 0。
3. 116、227 在 `claude-可外接`；1191 不在 `pricing_groups`/`user_pricing_groups` 数据中，但 `users.group` 已迁移到 `超级VIP`；1765 已补 5 行；gpt-4K生图未创建。
4. 每个有授权行的用户最多一个默认分组；不能有不可见默认；默认用户包含 116、227。
5. 所有有效用户的 `users.group` 都在保留列表内，1191、1765 为 `超级VIP`；所有 `deleted_at IS NULL` 用户的 `pricing_group_version > 0`。
6. `PricingGroupV2Read` 仍为 `false`，直到以上全部通过。
7. 一键脚本迁移的 `options.pricing_group_templates` 如仍引用已删除的旧分组，切读前在管理端清理；本次一键脚本不更新模板。

```sql
-- 前置检查（配合校验结果一起看）
SELECT (SELECT count(*) FROM pricing_groups) AS pricing_groups,
       (SELECT count(*) FROM user_pricing_groups) AS user_pricing_groups_rows,
       (SELECT count(DISTINCT user_id) FROM user_pricing_groups) AS user_pricing_group_users,
       (SELECT count(*) FROM user_pricing_groups WHERE is_default) AS default_rows,
       (SELECT count(*) FROM users WHERE deleted_at IS NULL AND pricing_group_version = 0) AS live_users_zero_version;
```

### 2.3 默认分组规则

1. 请求没有显式指定定价分组时（令牌分组为空，或旧占位令牌只写了用户自己的分组），才使用用户的默认定价分组。
2. 令牌显式写了其他分组，或请求带 `X-Niu-Token-Group` 头时，以令牌或请求头为准。
3. 默认分组下没有该模型的可用渠道时，按顺序退到其他候选分组，并按实际分组倍率重新计价、补齐预扣差额。
4. 默认分组被取消授权、隐藏或停用后不再生效；没有任何候选分组时返回 403。
5. 本次不要求每个有行用户都有默认；当前 8 个默认、1,509 个无默认是最终口径。

## 3. staging 校验

- 一键脚本创建并填充 `pricing_group_import_staging`。
- 脚本末尾校验检查：
  - 行数 11,672、用户 1,517、分组 49、默认 8；
  - staging 与 `user_pricing_groups` 行集合、A-G 字段一致；
  - mode/字段互斥、fixed/spread 目标公式；
  - `pricing_groups` 正好 49 个，基础倍率与 staging 一致；
  - 用户存在、116/227 行正确；
  - 有效用户全部在保留列表，1191/1765 已迁到 `超级VIP`；
  - 默认行、元数据、时间戳、版本。
- 通过后自动删除 `pricing_group_import_staging` 并提交。
- 任意步骤或校验失败时整个事务回滚，staging 不会保留；修复后重跑整个 `20261217_pricing_groups_v4_postgresql.sql`。

## 4. 回滚

- 读取回滚：把 `PricingGroupV2Read` 置回 `false`，确认各节点已生效。旧 `GroupRatio` / `GroupGroupRatio` / 可见集在切读后只读，回滚后重新可编辑。
- 数据回滚：切读后新写入的用户级授权、默认分组与点差没有完整的旧配置镜像。若开启新写入后回滚，先冻结写入、导出差量，再按业务口径补回旧配置或留待重新切读。
- 本次导入数据：`pricing_groups`、`user_pricing_groups`、`users.pricing_group_version` 的当前结果应保存在备份中；旧读取路径忽略这些数据，重新切读需要保持备份或重新导入。
- 渠道回滚：按变更前快照恢复渠道分组、模型与启停状态，刷新渠道缓存后重新探测路由。
- 改名后回滚：切读后给定价分组改名，会同步改写 `AutoGroups`、用户分组可见集与特殊可用分组里的旧名，但不会改旧 `GroupRatio`。回滚到旧读取路径前，把分组改回原名，或在旧 `GroupRatio` 中补上新名。

## 4.1 相关环境变量

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `PRICING_GROUP_MIGRATION_TOOLS_ENABLED` | `false` | 开启 `POST /api/pricing_groups/migrate`。本次保持 `false`。 |
| `PRICING_GROUP_STATS_CACHE_SECONDS` | `30` | 管理端定价分组面板统计缓存秒数；直接改库或多节点广播丢失时可能滞后。 |
| `SQLITE_PATH` | `one-api.db?_busy_timeout=30000` | SQLite 路径；本次生产 PostgreSQL 不使用。 |

## 5. 验收查询

一键脚本已包含 verify；脚本通过后再按需执行以下补充查询。

```sql
-- 本次数据行数，应为 11672；有行用户 1517；默认行 8。
SELECT count(*) AS user_pricing_groups_rows,
       count(DISTINCT user_id) AS user_pricing_group_users,
       count(*) FILTER (WHERE is_default) AS default_rows
FROM user_pricing_groups;

-- 定价分组应为 49 个。
SELECT count(*) AS pricing_groups FROM pricing_groups;

-- 可见授权指向不存在的定价分组（auto 除外）。
SELECT g.user_id, g.group_name
FROM user_pricing_groups g
LEFT JOIN pricing_groups p ON p.name = g.group_name
WHERE g.visible AND g.group_name <> 'auto' AND p.id IS NULL;

-- 每个用户最多一个默认分组。
SELECT user_id, count(*) AS default_count
FROM user_pricing_groups WHERE is_default
GROUP BY user_id HAVING count(*) > 1;

-- 停用分组仍被授权：保留授权但不参与路由。
SELECT g.user_id, g.group_name, p.status
FROM user_pricing_groups g JOIN pricing_groups p ON p.name = g.group_name
WHERE p.status <> 1;

-- 有效用户版本是否全部 bump（应为 0）。
SELECT count(*) AS live_users_zero_version
FROM users
WHERE deleted_at IS NULL AND pricing_group_version = 0;

-- 用户分组是否已归并：有效用户应全部在保留列表；1191、1765 应为超级VIP。
SELECT count(*) AS live_users_outside_keep_list
FROM users
WHERE deleted_at IS NULL
  AND "group" NOT IN (
      'default','vip','momo','ssvip','超级VIP','有赞商家-专属分组','wei1.3-1.5-2','VK','svip',
      '卫瓴-贝锐','taov0','磐众','epicho','hxg5008','jiang2.7','mr_li','wei2','weiling1.1','xiangshuyeah',
      'yazhedu','zhongv1','代理-AIeoTool','卫瓴-GPT','卫瓴3.0CC','卫瓴_北京分行','大伊万','每日互动专属',
      '连连','产品测试分组','试用客户'
  );

SELECT id, "group"
FROM users
WHERE id IN (1191, 1765) AND deleted_at IS NULL
ORDER BY id;
```
