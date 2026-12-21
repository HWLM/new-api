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

import {
  type AdminPermissionMatrix,
  type PermissionCatalog,
  normalizeAdminPermissions,
} from '@/lib/admin-permissions'
import { quotaUnitsToDollars } from '@/lib/format'
import { ROLE } from '@/lib/roles'

import { DEFAULT_GROUP } from '../constants'
import type { UserFormData, User } from '../types'
import {
  parseGroupRateLimits,
  serializeGroupRateLimits,
} from './group-rate-limits'

// ============================================================================
// Form Schema
// ============================================================================

export const userFormSchema = z.object({
  username: z.string().min(1, 'Username is required'),
  display_name: z.string().optional(),
  password: z.string().optional(),
  role: z.number().optional(),
  quota_dollars: z.number().optional(),
  group: z.string().optional(),
  max_concurrency: z.number().int().min(-1).optional(),
  refusal_demote_override: z.number().int().min(-1).max(1).optional(),
  distill_detect_override: z.number().int().min(-1).max(1).optional(),
  distill_notify_override: z.number().int().min(-1).max(1).optional(),
  group_rate_limits: z
    .array(
      z.object({
        group: z.string().trim().min(1, 'Select a group'),
        limit: z.number().int().min(-1),
        fallback: z.boolean(),
      })
    )
    .superRefine((rows, ctx) => {
      const seen = new Set<string>()
      rows.forEach((row, i) => {
        const g = row.group.trim()
        if (g && seen.has(g)) {
          ctx.addIssue({
            code: 'custom',
            path: [i, 'group'],
            message: 'Duplicate group',
          })
        }
        seen.add(g)
      })
    })
    .optional(),
  remark: z.string().optional(),
  settlement_currency: z.enum(['CNY', 'USD']).optional(),
  allow_online_topup: z.boolean().optional(),
  inviter_username: z.string().optional(),
  admin_permissions: z
    .record(z.string(), z.record(z.string(), z.boolean()))
    .optional(),
})

export type UserFormValues = z.infer<typeof userFormSchema>

// ============================================================================
// Form Defaults
// ============================================================================

export const USER_FORM_DEFAULT_VALUES: UserFormValues = {
  username: '',
  display_name: '',
  password: '',
  role: 1, // Default to common user
  quota_dollars: 0,
  group: DEFAULT_GROUP,
  max_concurrency: 0,
  refusal_demote_override: 0,
  distill_detect_override: 0,
  distill_notify_override: 0,
  group_rate_limits: [],
  remark: '',
  settlement_currency: 'CNY',
  allow_online_topup: true,
  inviter_username: '',
  admin_permissions: {},
}

// ============================================================================
// Form Data Transformation
// ============================================================================

/**
 * Transform form data to API payload
 */
export function transformFormDataToPayload(
  data: UserFormValues,
  userId?: number,
  catalog?: PermissionCatalog
): UserFormData & { id?: number } {
  // 邀请人字段 trim 一下；保留空串(明确表示"清除")也要传给后端
  const inviterUsername = (data.inviter_username ?? '').trim()
  const payload: UserFormData & { id?: number } = {
    username: data.username,
    display_name: data.display_name || data.username,
    password: data.password || undefined,
    allow_online_topup: data.allow_online_topup === true,
    inviter_username: inviterUsername,
    settlement_currency: data.settlement_currency || 'CNY',
  }
  const role = userId === undefined ? data.role || 1 : (data.role ?? 0)

  if (role >= ROLE.ADMIN && catalog) {
    payload.admin_permissions = normalizeAdminPermissions(
      data.admin_permissions as AdminPermissionMatrix | undefined,
      catalog
    )
  }

  // For create: only send required fields
  if (userId === undefined) {
    payload.role = role
    payload.group = data.group || DEFAULT_GROUP
  } else {
    // For update: quota is adjusted atomically via /api/user/manage, not sent here
    payload.group = data.group
    payload.remark = data.remark || undefined
    payload.max_concurrency = data.max_concurrency ?? 0
    payload.refusal_demote_override = data.refusal_demote_override ?? 0
    payload.distill_detect_override = data.distill_detect_override ?? 0
    payload.distill_notify_override = data.distill_notify_override ?? 0
    payload.group_rate_limits = serializeGroupRateLimits(
      data.group_rate_limits ?? []
    )
    payload.id = userId
  }

  return payload
}

/**
 * Transform user data to form defaults
 */
export function transformUserToFormDefaults(user: User): UserFormValues {
  return {
    username: user.username,
    display_name: user.display_name,
    password: '',
    role: user.role,
    quota_dollars: quotaUnitsToDollars(user.quota),
    group: user.group || DEFAULT_GROUP,
    max_concurrency: user.max_concurrency ?? 0,
    refusal_demote_override: user.refusal_demote_override ?? 0,
    distill_detect_override: user.distill_detect_override ?? 0,
    distill_notify_override: user.distill_notify_override ?? 0,
    group_rate_limits: parseGroupRateLimits(user.group_rate_limits),
    remark: user.remark || '',
    settlement_currency: user.settlement_currency === 'USD' ? 'USD' : 'CNY',
    allow_online_topup: user.allow_online_topup === true,
    inviter_username: user.inviter_username || '',
    admin_permissions: user.admin_permissions ?? {},
  }
}
