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
/**
 * 渠道级「强制截断」设置。
 *
 * 这两个值保存在渠道的 setting JSON 里，后端（分支 feat/enforce-max-tokens）
 * 从同一份 JSON 读取。字段名与默认值只在本文件定义，读取和写入都从这里取；
 * 后端字段名如有调整，只改这里即可。
 */

export const ENFORCE_MAX_TOKENS_SETTING_KEYS = {
  /** 是否开启强制截断 */
  enabled: 'enforce_max_tokens',
  /** 截断阈值：仅当请求的 max_tokens 不超过该值时才截断 */
  threshold: 'enforce_max_tokens_threshold',
} as const

export const ENFORCE_MAX_TOKENS_DEFAULT_ENABLED = false
export const ENFORCE_MAX_TOKENS_DEFAULT_LIMIT = 64

/** 是否为大于 0 的整数（表单允许的阈值范围） */
export function isPositiveInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isInteger(value) && value >= 1
}

/**
 * 把渠道设置里的阈值规整为表单可用值。
 * 旧渠道没有该字段、或存了非法值（非数字、小数、小于 1）时回落到默认值。
 */
export function normalizeEnforceMaxTokensThreshold(value: unknown): number {
  return isPositiveInteger(value) ? value : ENFORCE_MAX_TOKENS_DEFAULT_LIMIT
}
