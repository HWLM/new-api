/*
Copyright (C) 2023-2026 QuantumNous

For commercial licensing, please contact support@quantumnous.com
*/
import { api } from '@/lib/api'

/**
 * 定价分组列表的刷新信号。
 *
 * 列表数据存在面板组件的本地 state（不是 React Query），跨组件的 invalidateQueries
 * 打不到它：切读路径条在页面顶部，面板在下面，迁移完不刷新时管理员得手动刷页。
 * 用一个窗口事件让顶部主动通知面板重新取数。
 */
const PRICING_GROUPS_REFRESH_EVENT = 'new-api:pricing-groups-refresh'

export function requestPricingGroupsRefresh() {
  if (typeof window === 'undefined') return
  window.dispatchEvent(new Event(PRICING_GROUPS_REFRESH_EVENT))
}

export function onPricingGroupsRefresh(handler: () => void) {
  if (typeof window === 'undefined') return () => {}
  window.addEventListener(PRICING_GROUPS_REFRESH_EVENT, handler)
  return () => window.removeEventListener(PRICING_GROUPS_REFRESH_EVENT, handler)
}

export async function migratePricingGroups() {
  const res = await api.post<{
    success: boolean
    message?: string
    data?: { users: number; inserted_rows: number }
  }>('/api/pricing_groups/migrate', undefined, { skipBusinessError: true })
  return res.data
}

export interface PricingGroupAdminRow {
  id: number
  name: string
  description: string
  default_ratio: number
  cost_ratio: number
  user_selectable: boolean
  status: number
  channel_ids: number[]
  has_ability: boolean
  channel_count: number
  spread_user_count: number
  bound_user_count: number
}

export interface PricingGroupChannel {
  id: number
  name: string
  status: number
  is_multi_key: boolean
  multi_key_size: number
  multi_key_status: Record<string, number> | null
}

export interface PricingGroupBoundUser {
  id: number
  username: string
  display_name: string
  status: number
}

export interface PricingGroupDetail {
  group: {
    id: number
    name: string
    description: string
    default_ratio: number
    user_selectable: boolean
    status: number
    cost_ratio: number
  }
  spread_user_count: number
  bound_user_count: number
  bound_users: PricingGroupBoundUser[]
  channels: PricingGroupChannel[]
}

export interface PricingGroupPayload {
  name: string
  default_ratio: number
  user_selectable?: boolean
  status: number
  description: string
  cost_ratio?: number
}

interface PricingGroupSaveResult {
  success: boolean
  message?: string
  cost_warnings?: string[]
  data?: Pick<PricingGroupAdminRow, 'name' | 'default_ratio' | 'cost_ratio'>
}

export async function getPricingGroups(): Promise<{
  success: boolean
  message?: string
  data: PricingGroupAdminRow[]
}> {
  const res = await api.get('/api/pricing_groups/', { skipBusinessError: true })
  return res.data
}

export async function getPricingGroupDetail(
  id: number
): Promise<{ success: boolean; message?: string; data: PricingGroupDetail }> {
  const res = await api.get(`/api/pricing_groups/${id}`, {
    skipBusinessError: true,
  })
  return res.data
}

export async function createPricingGroup(
  payload: PricingGroupPayload
): Promise<PricingGroupSaveResult> {
  const res = await api.post('/api/pricing_groups/', payload, {
    skipBusinessError: true,
  })
  return res.data
}

export async function updatePricingGroup(
  id: number,
  payload: PricingGroupPayload
): Promise<PricingGroupSaveResult> {
  const res = await api.put(`/api/pricing_groups/${id}`, payload, {
    skipBusinessError: true,
  })
  return res.data
}

export interface UserGroupDefaultsRow {
  user_group: string
  group_names: string[]
  /** 该用户分组下的用户数（不含已删除）。 */
  user_count?: number
  /** 充值倍率；null 表示未设置（充值时按 1 计）。 */
  topup_ratio?: number | null
}

/** 充值倍率里有、但已经不对应任何用户分组的键（旧版残留）。 */
export interface TopupOrphanRow {
  user_group: string
  topup_ratio: number
}

export async function getUserGroupDefaults(): Promise<{
  success: boolean
  message?: string
  data?: {
    rows: UserGroupDefaultsRow[]
    orphan_groups?: string[]
    topup_orphans?: TopupOrphanRow[]
    /** 只有 root 能改充值倍率；其余管理员只读。 */
    can_edit_topup?: boolean
    /** 默认可见模板只在 v4 读路径下生效。 */
    v4_enabled?: boolean
  }
}> {
  const res = await api.get('/api/pricing_groups/user_group_defaults', {
    skipBusinessError: true,
  })
  return res.data
}

/**
 * 保存某个用户分组的设置。
 * groupNames：undefined = 不修改模板（只改充值倍率）；数组（含空数组）= 整份替换。
 * topupRatio：undefined = 不修改；null = 删除（回到默认 1）；数字 = 写入。
 * 只有 root 可以带 topupRatio，否则后端返回 403。
 */
export async function updateUserGroupDefaults(
  userGroup: string,
  groupNames?: string[],
  topupRatio?: number | null
): Promise<{ success: boolean; message?: string }> {
  const body: { group_names?: string[]; topup_ratio?: number | null } = {}
  if (groupNames !== undefined) {
    body.group_names = groupNames
  }
  if (topupRatio !== undefined) {
    body.topup_ratio = topupRatio
  }
  const res = await api.put(
    `/api/pricing_groups/user_group_defaults/${encodeURIComponent(userGroup)}`,
    body,
    { skipBusinessError: true }
  )
  return res.data
}

/** 删除一个已经不对应任何用户分组的充值倍率键（仅 root）。 */
export async function clearTopupOrphan(userGroup: string): Promise<{
  success: boolean
  message?: string
}> {
  const res = await api.delete(
    `/api/pricing_groups/topup_orphans/${encodeURIComponent(userGroup)}`,
    { skipBusinessError: true }
  )
  return res.data
}

/** 旧 GroupRatio 里有、定价分组表里没有的分组名（只读清单）。 */
export async function getLegacyUnmigratedGroups(): Promise<{
  success: boolean
  message?: string
  data?: { name: string; ratio: number }[]
}> {
  const res = await api.get('/api/pricing_groups/legacy_unmigrated', {
    skipBusinessError: true,
  })
  return res.data
}

export async function deleteUserGroup(userGroup: string): Promise<{
  success: boolean
  message?: string
}> {
  const res = await api.delete(
    `/api/pricing_groups/user_group_defaults/${encodeURIComponent(userGroup)}`,
    { skipBusinessError: true }
  )
  return res.data
}
