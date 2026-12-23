/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { z } from 'zod'

import type { AdminPermissionMatrix } from '@/lib/admin-permissions'

// ============================================================================
// User Schema & Types
// ============================================================================

/** User status: 1 = enabled, 2 = disabled, 3+ = other states */
export const userStatusSchema = z.number()
export type UserStatus = z.infer<typeof userStatusSchema>

/** User role: 1 = common user, 10 = admin, 100 = root */
export const userRoleSchema = z.number()
export type UserRole = z.infer<typeof userRoleSchema>

export const userSchema = z.object({
  id: z.number(),
  username: z.string(),
  display_name: z.string(),
  password: z.string().optional(),
  github_id: z.string().optional(),
  oidc_id: z.string().optional(),
  wechat_id: z.string().optional(),
  telegram_id: z.string().optional(),
  email: z.string().optional(),
  quota: z.number(),
  used_quota: z.number(),
  total_quota: z.number().optional(),
  request_count: z.number(),
  group: z.string(),
  max_concurrency: z.number().optional(),
  /**
   * 拒答降级用户级三态开关：
   *   -1  该用户永远不降级
   *    0  跟随全局 refusal_demote_setting.enabled
   *    1  该用户强制启用（即便全局关闭）
   */
  refusal_demote_override: z.number().optional(),
  /** 蒸馏检测用户级三态：-1=豁免，0=跟随全局，1=强制启用 */
  distill_detect_override: z.number().optional(),
  /** 蒸馏告警「是否通知用户」三态：-1=永不通知，0=跟随全局，1=强制通知 */
  distill_notify_override: z.number().optional(),
  /** §21.3 分组速率 JSON 字符串，空 = 未配置 */
  group_rate_limits: z.string().nullable().optional(),
  aff_code: z.string().optional(),
  aff_count: z.number().optional(),
  aff_quota: z.number().optional(),
  aff_history_quota: z.number().optional(),
  inviter_id: z.number().optional(),
  inviter_username: z.string().optional(),
  linux_do_id: z.string().optional(),
  status: userStatusSchema,
  role: userRoleSchema,
  created_at: z.number().optional(),
  updated_at: z.number().optional(),
  last_login_at: z.number().optional(),
  DeletedAt: z.any().nullable().optional(),
  remark: z.string().optional(),
  settlement_currency: z.string().optional(),
  is_vip_customer: z.boolean().optional(),
  business_channel: z.string().optional(),
  allow_online_topup: z.boolean().optional(),
  is_agent: z.boolean().optional(),
  agent_token_id: z.number().optional(),
  /** 仅 GET /api/user/:id 返回：用户所在分组对应的充值比例，调整额度弹窗回显使用 */
  topup_group_ratio: z.number().optional(),
  admin_permissions: z
    .record(z.string(), z.record(z.string(), z.boolean()))
    .optional(),
})
export type User = z.infer<typeof userSchema>

export const userListSchema = z.array(userSchema)

// ============================================================================
// API Request/Response Types
// ============================================================================

/** Generic API response */
export interface ApiResponse<T = unknown> {
  success: boolean
  message?: string
  data?: T
}

export type UserSortBy =
  | 'id'
  | 'username'
  | 'quota'
  | 'group'
  | 'created_at'
  | 'last_login_at'

export type UserSortOrder = 'asc' | 'desc'

export interface GetUsersParams {
  p?: number
  page_size?: number
  sort_by?: UserSortBy
  sort_order?: UserSortOrder
}

export interface GetUsersResponse {
  success: boolean
  message?: string
  data?: {
    items: User[]
    total: number
    page: number
    page_size: number
  }
}

export interface UserQuotaHistoryItem {
  id: number
  created_at: number
  type: number
  delta_quota: number | null
  before_quota: number | null
  after_quota: number | null
  content: string
  model_name: string
  token_name: string
  request_id: string
  operation_type?: string
  quota_type?: string
  recharge_input_amount?: number
  recharge_after_ratio_amount?: number
  /** 管理员在额度调整时录入的备注；type=3 时可能有值 */
  remark?: string
}

export interface UserQuotaHistoryResponse {
  success: boolean
  message?: string
  data?: {
    items: UserQuotaHistoryItem[]
    total: number
    page: number
    page_size: number
    current_quota: number
  }
}

export interface SearchUsersParams {
  keyword?: string
  group?: string
  role?: string
  status?: string
  /** '' = 不筛选，'true' = 仅重点客户，'false' = 仅非重点客户 */
  is_vip?: string
  allow_online_topup?: string
  /** '' = 不筛选，'true' = 仅代理商，'false' = 仅非代理商 */
  is_agent?: string
  /** unix 秒，0/undefined = 不筛选 */
  created_at_start?: number
  /** unix 秒，0/undefined = 不筛选 */
  created_at_end?: number
  p?: number
  page_size?: number
  sort_by?: UserSortBy
  sort_order?: UserSortOrder
}

export interface UserFormData {
  username: string
  display_name: string
  password?: string
  role?: number // Only used when creating user
  quota?: number // Only used when updating user
  group?: string // Only used when updating user
  max_concurrency?: number // Only used when updating user; 0 = system default
  /** 拒答降级用户级三态：-1=永不降级，0=跟随全局，1=强制启用 */
  refusal_demote_override?: number
  /** 蒸馏检测用户级三态：-1=豁免，0=跟随全局，1=强制启用 */
  distill_detect_override?: number
  /** 蒸馏告警「是否通知用户」三态：-1=永不通知，0=跟随全局，1=强制通知 */
  distill_notify_override?: number
  /** §21.3 分组速率 JSON 字符串；空串 = 清空配置 */
  group_rate_limits?: string
  remark?: string // Only used when updating user
  /** 结算方式：'CNY' = 按人民币，'USD' = 按美元 */
  settlement_currency?: string
  allow_online_topup?: boolean
  /** 邀请人用户名；空串表示清除邀请人。后端反查 → inviter_id */
  inviter_username?: string
  admin_permissions?: AdminPermissionMatrix
}

export type ManageUserAction =
  | 'promote'
  | 'demote'
  | 'enable'
  | 'disable'
  | 'delete'
  | 'add_quota'

export type QuotaAdjustMode = 'add' | 'subtract' | 'override'

/** 额度来源类型；授信的换算规则与充值一致，仅在日志与报表中区分 */
export type QuotaType = '充值' | '赠送' | '授信'

/** R-008 F：授信冲回成功响应 data 中的实际扣减额度与金额（均为正数） */
export interface CreditReversalApplied {
  applied_quota?: number
  applied_amount?: number
}

export interface ManageUserQuotaPayload {
  id: number
  action: 'add_quota'
  mode: QuotaAdjustMode
  /** override 模式、以及不带类型的 subtract 使用：直接 quota 单位的数值 */
  value?: number
  /** add / subtract 模式使用：额度来源类型 */
  quota_type?: QuotaType
  /**
   * add / subtract 模式使用：管理员页面填写的原始金额。
   * add 时按「金额 ÷ 比例 ÷ 价格」换算；subtract 时填多少就减多少（不换算），
   * 并以负数记入 logs.recharge_input_amount，使各金额口径得到净额。
   */
  recharge_amount?: number
  /** 仅 add 模式使用：充值比例 */
  ratio?: number
  /** 仅授信 subtract（TOKENS 展示模式）使用：以授予额度（token）为权威的冲回目标 */
  quota_delta_target?: number
  /** 本次额度调整的备注；会追加到日志 content 并写入 admin_info.remark，仅管理员可见 */
  remark?: string
}

// ============================================================================
// TG Notification Settings
// ============================================================================

export interface TgNotifySettings {
  bot_token: string
  chat_id: string
  /**
   * 过载类告警（并发超限 / 拒答降级）专用接收群。空串则回落到 chat_id。
   */
  overload_chat_id?: string
  /** 独立开关：并发超限触发时发 TG */
  notify_concurrency_enabled?: boolean
  /** 独立开关：拒答降级首次命中时发 TG */
  notify_refusal_demote_enabled?: boolean
}

// ============================================================================
// VIP Stats Detail
// ============================================================================

export interface VipStatsSummary {
  user_count: number
  today_consumed: number
  weekly_consumed: number
  current_remaining: number
  today_requests: number
  today_tokens: number
  weekly_requests: number
  weekly_tokens: number
  /** 较昨日同时段（昨天 00:00 ~ now-24h） */
  yesterday_consumed: number
  yesterday_requests: number
  yesterday_tokens: number
  /** 较上周期（[today-14, today-8] 这 7 个整天） */
  prev_week_consumed: number
  prev_week_requests: number
  prev_week_tokens: number
}

export interface VipStatsRow {
  user_id: number
  username: string
  /** 客户简称，来自 users.display_name */
  display_name: string
  remaining: number
  daily: number[]
  daily_requests: number[]
  daily_tokens: number[]
  /** 归属邀请人：当前 VIP 客户邀请人的 username；无邀请人则为空 */
  inviter_username: string
  /** 归属渠道：当前 VIP 客户邀请人的 business_channel；无邀请人/邀请人非商务账号则为空 */
  inviter_business_channel: string
}

export interface VipStatsDetail {
  summary: VipStatsSummary
  dates: string[]
  rows: VipStatsRow[]
  totals: number[]
  total_requests: number[]
  total_tokens: number[]
}

// ============================================================================
// VIP Stats Trend (单用户 两周期对比)
// ============================================================================

export type TrendMode = 'daily' | 'weekly' | 'monthly' | 'custom'
export type TrendGranularity = 'day' | 'hour'

export interface TrendSeries {
  /** x 轴 label：day → "MM-DD"；hour → "MM-DD HH:00" */
  buckets: string[]
  /** 对应 quota 数值（前端转 $ 显示） */
  values: number[]
  total: number
}

export interface VipStatsTrend {
  granularity: TrendGranularity
  current: TrendSeries
  compare: TrendSeries
  current_total: number
  compare_total: number
  diff: number
  /** 已乘 100，单位 %；compare_total=0 时返回 0 */
  change_rate: number
}

/** trend 接口请求参数 */
export interface VipStatsTrendParams {
  user_id: number
  granularity: TrendGranularity
  current_start: string // YYYY-MM-DD
  current_end: string
  compare_start: string
  compare_end: string
  /** 仅 granularity=hour 时使用；day 时省略走默认 0/23 */
  current_start_hour?: number
  current_end_hour?: number
  compare_start_hour?: number
  compare_end_hour?: number
}

// ============================================================================
// Dialog Types
// ============================================================================

export type UsersDialogType =
  | 'create'
  | 'update'
  | 'delete'
  | 'tg-settings'
  | 'quota-history'
