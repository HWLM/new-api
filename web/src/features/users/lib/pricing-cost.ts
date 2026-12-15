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
 * 用户的生效倍率是否低于该分组的成本倍率。
 *
 * 与后端 UpdateUserPricingGroupsAdmin 的告警口径一致：
 *  - 成本倍率 <= 0 表示未配置，不校验；
 *  - 生效倍率 <= 0 不告警（免费分组不该被判成低于成本）；
 *  - 只有可见的行参与判断——不可见的授权不参与路由，标黄会误导。
 *
 * effective 由调用方传入，避免在前后端各写一套「固定倍率 / 基础+点差」的公式。
 */
export function isBelowCost(
  effective: number | null,
  costRatio: number,
  visible: boolean
): boolean {
  if (!visible || costRatio <= 0 || effective === null) {
    return false
  }
  return effective > 0 && effective < costRatio
}
