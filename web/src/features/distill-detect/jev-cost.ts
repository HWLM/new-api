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
 * Jev 花费金额（USD）的统一显示：汇总卡片、明细列表、按用户汇总都用这一个。
 *
 * 小数位按金额大小选：≥ $1 保留 2 位，≥ $0.01 保留 4 位，更小保留 7 位
 * （单次调用约 $0.00002，4 位会显示成 $0.0000，看起来像没花钱）。
 * 空值（没有用量数据）显示「—」；0 显示「$0」。
 */
export function formatJevCost(value: number | null | undefined): string {
  if (value == null || !Number.isFinite(value)) return '—'
  if (value === 0) return '$0'
  return `$${value.toFixed(jevCostDigits(Math.abs(value)))}`
}

function jevCostDigits(abs: number): number {
  if (abs >= 1) return 2
  if (abs >= 0.01) return 4
  return 7
}
