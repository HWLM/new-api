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
 * 服务器时区下包含 instant 的那一天的起点（UTC 毫秒）。
 *
 * Jev 调用记录页的默认「当天」按服务器时区划分，与每日花费告警口径一致；
 * serverOffsetMinutes 是服务器相对 UTC 的偏移（东八区为 480）。
 */
export function serverDayStartMs(
  instantMs: number,
  serverOffsetMinutes: number
): number {
  const offsetMs = serverOffsetMinutes * 60_000
  // 加上偏移后，UTC 年月日就是服务器那边的日期。
  const serverWall = new Date(instantMs + offsetMs)
  return (
    Date.UTC(
      serverWall.getUTCFullYear(),
      serverWall.getUTCMonth(),
      serverWall.getUTCDate()
    ) - offsetMs
  )
}

/**
 * 某个时刻在服务器时区下的墙上时间（筛选栏提示用）：与服务器「今年」同年时显示
 * MM-DD HH:mm，不同年（跨年、查往年）时显示 YYYY-MM-DD HH:mm，避免日期有歧义。
 * nowMs 用来判断「今年」，测试里可以固定。
 */
export function formatServerWallTime(
  instantMs: number,
  serverOffsetMinutes: number,
  nowMs: number = Date.now()
): string {
  const offsetMs = serverOffsetMinutes * 60_000
  const d = new Date(instantMs + offsetMs)
  const thisYear = new Date(nowMs + offsetMs).getUTCFullYear()
  const pad = (n: number) => String(n).padStart(2, '0')
  const md = `${pad(d.getUTCMonth() + 1)}-${pad(d.getUTCDate())} ${pad(d.getUTCHours())}:${pad(d.getUTCMinutes())}`
  return d.getUTCFullYear() === thisYear ? md : `${d.getUTCFullYear()}-${md}`
}

/**
 * 区间 [fromMs, toMs]（to 精确到分钟，即 23:59）是否正好是服务器时区的某一整天，
 * 也就是与每日花费告警的「当天」口径一致。
 */
export function isServerWholeDay(
  fromMs: number,
  toMs: number,
  serverOffsetMinutes: number
): boolean {
  const start = serverDayStartMs(fromMs, serverOffsetMinutes)
  return fromMs === start && toMs === start + (23 * 60 + 59) * 60_000
}
