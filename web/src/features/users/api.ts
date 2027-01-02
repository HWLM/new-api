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
import type { PermissionCatalog } from '@/lib/admin-permissions'
import { api } from '@/lib/api'

import type {
  User,
  GetUsersParams,
  GetUsersResponse,
  SearchUsersParams,
  UserFormData,
  ManageUserAction,
  ManageUserQuotaPayload,
  ApiResponse,
  TgNotifySettings,
  VipStatsDetail,
  VipStatsTrend,
  VipStatsTrendParams,
  UserQuotaHistoryResponse,
  CreditReversalApplied,
} from './types'

// ============================================================================
// User Management APIs
// ============================================================================

/**
 * Get paginated users list
 */
export async function getUsers(
  params: GetUsersParams = {}
): Promise<GetUsersResponse> {
  const { p = 1, page_size = 10, sort_by, sort_order } = params
  const res = await api.get('/api/user/', {
    params: {
      p,
      page_size,
      sort_by,
      sort_order,
    },
  })
  return res.data
}

/**
 * Search users by keyword or group
 */
export async function searchUsers(
  params: SearchUsersParams
): Promise<GetUsersResponse> {
  const {
    keyword = '',
    group = '',
    role = '',
    status = '',
    is_vip = '',
    allow_online_topup = '',
    is_agent = '',
    created_at_start,
    created_at_end,
    p = 1,
    page_size = 10,
    sort_by,
    sort_order,
  } = params
  const queryParams = new URLSearchParams()
  queryParams.set('keyword', keyword)
  queryParams.set('group', group)
  if (role) queryParams.set('role', role)
  if (status) queryParams.set('status', status)
  if (is_vip) queryParams.set('is_vip', is_vip)
  if (allow_online_topup) {
    queryParams.set('allow_online_topup', allow_online_topup)
  }
  if (is_agent) queryParams.set('is_agent', is_agent)
  if (created_at_start) {
    queryParams.set('created_at_start', String(created_at_start))
  }
  if (created_at_end) queryParams.set('created_at_end', String(created_at_end))
  queryParams.set('p', String(p))
  queryParams.set('page_size', String(page_size))
  if (sort_by) queryParams.set('sort_by', sort_by)
  if (sort_order) queryParams.set('sort_order', sort_order)
  const res = await api.get(`/api/user/search?${queryParams.toString()}`)
  return res.data
}

/**
 * Get single user by ID
 */
export async function getUser(id: number): Promise<ApiResponse<User>> {
  const res = await api.get(`/api/user/${id}`)
  return res.data
}

export async function getUserQuotaHistory(
  userId: number,
  page: number,
  pageSize: number,
  type?: number,
  quotaType?: string,
  startTimestamp?: number,
  endTimestamp?: number
): Promise<UserQuotaHistoryResponse> {
  const params: Record<string, number | string> = {
    p: page,
    page_size: pageSize,
  }
  if (type && type > 0) params.type = type
  if (quotaType) params.quota_type = quotaType
  if (startTimestamp && startTimestamp > 0) {
    params.start_timestamp = startTimestamp
  }
  if (endTimestamp && endTimestamp > 0) {
    params.end_timestamp = endTimestamp
  }
  const res = await api.get(`/api/user/${userId}/quota-history`, {
    params,
  })
  return res.data
}

/**
 * Create a new user
 */
export async function createUser(
  data: UserFormData
): Promise<ApiResponse<User>> {
  const res = await api.post('/api/user/', data)
  return res.data
}

/**
 * Update an existing user
 */
export async function updateUser(
  data: UserFormData & { id: number }
): Promise<ApiResponse<Partial<User>>> {
  const res = await api.put('/api/user/', data)
  return res.data
}

/**
 * Delete a single user (hard delete)
 */
export async function deleteUser(id: number): Promise<ApiResponse> {
  const res = await api.delete(`/api/user/${id}/`)
  return res.data
}

/**
 * Manage user (promote, demote, enable, disable, delete)
 */
export async function manageUser(
  id: number,
  action: ManageUserAction
): Promise<ApiResponse<Partial<User>>> {
  const res = await api.post('/api/user/manage', { id, action })
  return res.data
}

/**
 * Adjust user quota atomically (add/subtract/override)
 */
export async function adjustUserQuota(
  payload: ManageUserQuotaPayload
): Promise<ApiResponse<Partial<User> & CreditReversalApplied>> {
  // R-007 B6：失败由对话框统一按错误码映射只提示一次，关闭全局业务/HTTP 错误提示。
  const res = await api.post('/api/user/manage', payload, {
    skipBusinessError: true,
    skipErrorHandler: true,
  })
  return res.data
}

/**
 * Reset user's Passkey registration
 */
export async function resetUserPasskey(id: number): Promise<ApiResponse> {
  const res = await api.delete(`/api/user/${id}/reset_passkey`)
  return res.data
}

/**
 * Reset user's Two-Factor Authentication setup
 */
export async function resetUserTwoFA(id: number): Promise<ApiResponse> {
  const res = await api.delete(`/api/user/${id}/2fa`)
  return res.data
}

/**
 * Get all available groups
 */
export async function getGroups(): Promise<ApiResponse<string[]>> {
  const res = await api.get('/api/group/')
  return res.data
}

export async function getUserGroups(): Promise<string[]> {
  // 只读接口（仅需管理员身份）：不能依赖 pricing_group_write 权限，
  // 否则无写权限的管理员打开抽屉就 403、分组下拉只剩 default。
  const res = await api.get('/api/group/user_groups')
  const names = res.data?.data as string[] | undefined
  // 失败/空列表不再伪造 ['default']：否则管理员会把用户误改到 default 分组。
  return Array.isArray(names) ? names : []
}

/**
 * Get the permission catalog (resources, actions, and role baselines).
 * Source of truth lives in the backend authz package.
 */
export async function getPermissionCatalog(): Promise<PermissionCatalog> {
  const res = await api.get('/api/authz/catalog')
  return {
    resources: res.data?.data?.resources ?? [],
    roles: res.data?.data?.roles ?? [],
  }
}

// ============================================================================
// Admin Binding Management APIs
// ============================================================================

export interface OAuthBinding {
  provider_id: string
  provider_name: string
  user_id?: number
  external_id?: string
}

/**
 * Get user's custom OAuth bindings (admin)
 */
export async function getUserOAuthBindings(
  userId: number
): Promise<ApiResponse<OAuthBinding[]>> {
  const res = await api.get(`/api/user/${userId}/oauth/bindings`)
  return res.data
}

/**
 * Clear a user's built-in binding (admin)
 */
export async function adminClearUserBinding(
  userId: number,
  bindingType: string
): Promise<ApiResponse> {
  const res = await api.delete(`/api/user/${userId}/bindings/${bindingType}`)
  return res.data
}

/**
 * Unbind custom OAuth for a user (admin)
 */
export async function adminUnbindCustomOAuth(
  userId: number,
  providerId: string
): Promise<ApiResponse> {
  const res = await api.delete(
    `/api/user/${userId}/oauth/bindings/${providerId}`
  )
  return res.data
}

/**
 * Batch mark/unmark users as VIP customers (admin)
 */
export async function batchMarkVipCustomer(
  ids: number[],
  isVip: boolean
): Promise<ApiResponse<{ affected: number }>> {
  const res = await api.post('/api/user/batch_vip', { ids, is_vip: isVip })
  return res.data
}

/**
 * Batch enable/disable online top-up for users (admin)
 */
export async function batchSetAllowOnlineTopup(
  ids: number[],
  allowOnlineTopup: boolean
): Promise<ApiResponse<{ affected: number }>> {
  const res = await api.post('/api/user/batch_online_topup', {
    ids,
    allow_online_topup: allowOnlineTopup,
  })
  return res.data
}

/**
 * Set / change / clear the business channel of a user (admin).
 * Empty string = remove the business account marker.
 */
export async function setUserBusinessChannel(
  id: number,
  channel: string
): Promise<ApiResponse> {
  const res = await api.post('/api/user/business_channel', { id, channel })
  return res.data
}

/**
 * Mark a user as an agent (admin). Backend creates an agent apikey
 * bound to the user's group and returns the plaintext key once for
 * copying. The key is never returned again by any other endpoint.
 */
export async function markUserAsAgent(
  id: number
): Promise<ApiResponse<{ key: string }>> {
  const res = await api.post('/api/user/mark_agent', { id })
  return res.data
}

/**
 * Unmark a user as an agent (admin). Deletes the agent apikey.
 */
export async function unmarkUserAsAgent(id: number): Promise<ApiResponse> {
  const res = await api.post('/api/user/unmark_agent', { id })
  return res.data
}

/**
 * Fetch an existing agent user's apikey plaintext (admin) for re-copy.
 * Backend enforces the same role check as mark_agent and only returns
 * a key when the user is still flagged as agent.
 */
export async function getAgentApikey(
  id: number
): Promise<ApiResponse<{ key: string }>> {
  const res = await api.get(`/api/user/${id}/agent_apikey`)
  return res.data
}

/**
 * Get TG notification group settings (admin)
 */
export async function getTgNotifySettings(): Promise<
  ApiResponse<TgNotifySettings>
> {
  const res = await api.get('/api/user/tg_notify')
  return res.data
}

/**
 * Update TG notification group settings (admin)
 */
export async function updateTgNotifySettings(
  data: TgNotifySettings
): Promise<ApiResponse> {
  const res = await api.put('/api/user/tg_notify', data)
  return res.data
}

/**
 * Get VIP customer 7-day consumption detail (public endpoint, password gated).
 * Caller must pass the access password via header.
 */
export async function getVipStatsDetail(
  password: string
): Promise<ApiResponse<VipStatsDetail>> {
  const res = await api.get('/api/vip_stats/detail', {
    headers: { 'X-VIP-Stats-Password': password },
  })
  return res.data
}

/**
 * Verify VIP stats access password (public).
 */
export async function verifyVipStatsPassword(
  password: string
): Promise<ApiResponse> {
  const res = await api.post('/api/vip_stats/verify', { password })
  return res.data
}

/**
 * Get single-user trend comparison (current period vs compare period).
 * Password-gated via X-VIP-Stats-Password header.
 */
export async function getVipStatsTrend(
  password: string,
  params: VipStatsTrendParams
): Promise<ApiResponse<VipStatsTrend>> {
  const qs = new URLSearchParams()
  qs.set('user_id', String(params.user_id))
  qs.set('granularity', params.granularity)
  qs.set('current_start', params.current_start)
  qs.set('current_end', params.current_end)
  qs.set('compare_start', params.compare_start)
  qs.set('compare_end', params.compare_end)
  if (params.granularity === 'hour') {
    qs.set('current_start_hour', String(params.current_start_hour ?? 0))
    qs.set('current_end_hour', String(params.current_end_hour ?? 23))
    qs.set('compare_start_hour', String(params.compare_start_hour ?? 0))
    qs.set('compare_end_hour', String(params.compare_end_hour ?? 23))
  }
  const res = await api.get(`/api/vip_stats/trend?${qs.toString()}`, {
    headers: { 'X-VIP-Stats-Password': password },
  })
  return res.data
}

// ============================================================================
// 分组与授信 v4：用户级可见定价分组 / 倍率
// ============================================================================

export interface UserPricingGroupAdminRow {
  group_name: string
  description: string
  default_ratio: number
  /** 分组成本倍率基线；0 表示未配置。用于行内「低于成本」标记。 */
  cost_ratio: number
  status: number
  user_selectable: boolean
  visible: boolean
  pricing_mode: 'fixed' | 'spread'
  ratio_override: number | null
  ratio_spread: number | null
  effective_ratio: number
  has_ability: boolean
  is_default: boolean
  channel_count: number
  model_count: number
}

/**
 * 某用户对全部定价分组的勾选与倍率（管理员）。
 * version 是授权集合的版本号，保存时要带回，用于并发保护。
 */
export async function getUserPricingGroups(id: number): Promise<
  ApiResponse<UserPricingGroupAdminRow[]> & {
    version?: number
    allow_zero_ratio?: boolean
    /** 被后端过滤掉的分组数（既未授权给该用户、也不再开放新授权）。 */
    hidden_group_count?: number
    /** 当前是否走定价分组 v4 读路径：普通管理员也能拿到，不依赖仅超管可读的 /api/option/。 */
    pricing_group_v2_read?: boolean
  }
> {
  const res = await api.get(`/api/user/${id}/pricing_groups`)
  return res.data
}

/**
 * 保存某用户的可见定价分组与倍率（管理员，唯一写入口）。
 * version 取自读取时返回的版本号；不一致时后端拒绝覆盖。
 * 返回 warnings：勾选了但当下没有可用渠道的分组（可见≠有货）。
 */
export async function updateUserPricingGroups(
  id: number,
  rows: {
    group_name: string
    visible: boolean
    pricing_mode: 'fixed' | 'spread'
    ratio_override: number | null
    ratio_spread: number | null
    is_default: boolean
  }[],
  version: number
): Promise<
  ApiResponse<{
    warnings?: string[]
    disabled_warnings?: string[]
    cost_warnings?: string[]
  }> & {
    code?: string
    // 后端在顶层返回「可见但无可用渠道」的分组，data 里也有一份。
    warnings?: string[]
    disabled_warnings?: string[]
    cost_warnings?: string[]
  }
> {
  // 业务失败（如版本冲突）由调用方统一提示，避免全局拦截器再弹一次重复 toast。
  const res = await api.put(
    `/api/user/${id}/pricing_groups`,
    { rows, version },
    { skipBusinessError: true }
  )
  return res.data
}

/**
 * 按用户批量套用：把源用户的可见分组与倍率整表复制给目标用户。
 */
export async function copyUserPricingGroups(
  id: number,
  sourceUserId: number
): Promise<ApiResponse<unknown> & { version?: number }> {
  const res = await api.post(
    `/api/user/${id}/pricing_groups/copy_from`,
    { source_user_id: sourceUserId },
    { skipBusinessError: true }
  )
  return res.data
}

// 按用户分组批量套用：把源用户的授权套给该用户分组下的全部用户。
export async function batchCopyUserPricingGroups(
  sourceUserId: number,
  userGroup: string
): Promise<ApiResponse<unknown> & { applied?: number }> {
  const res = await api.post(
    '/api/user/batch_pricing_groups',
    { source_user_id: sourceUserId, user_group: userGroup },
    { skipBusinessError: true }
  )
  return res.data
}
