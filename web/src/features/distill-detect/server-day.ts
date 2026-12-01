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

/**
 * 该 IANA 区名是否可用。浏览器时区库缺失或后端返回了别名/垃圾值时，
 * 直接丢给 Intl 会抛 RangeError，所以调用方先过一遍这里。
 */
export function isSupportedTimeZone(name: string): boolean {
  if (!name) return false
  try {
    return (
      new Intl.DateTimeFormat('en-US', { timeZone: name }).resolvedOptions()
        .timeZone !== ''
    )
  } catch {
    return false
  }
}

/**
 * 某时刻在指定 IANA 时区的 UTC 偏移（分钟）。DST 期间该值会随日期变化，
 * 所以不能用「当前偏移」去推算历史日期。
 */
export function zoneOffsetMinutes(
  instantMs: number,
  timeZone: string
): number {
  const parts = new Intl.DateTimeFormat('en-US', {
    timeZone,
    hour12: false,
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  }).formatToParts(new Date(instantMs))
  const read = (type: string) =>
    Number(parts.find((part) => part.type === type)?.value ?? '0')
  // 个别环境把午夜格式化成 24 点，取模归一。
  const wallUtc = Date.UTC(
    read('year'),
    read('month') - 1,
    read('day'),
    read('hour') % 24,
    read('minute'),
    read('second')
  )
  return Math.round((wallUtc - instantMs) / 60_000)
}

/**
 * 指定 IANA 时区下包含 instant 的那一天起点（UTC 毫秒）。
 *
 * 与 serverDayStartMs 的区别：偏移按「那一天」取，而不是按「现在」取，
 * 所以跨夏令时（DST）的日期也能算准。区名非法时调用方应先过滤。
 */
export function serverDayStartMsInZone(
  instantMs: number,
  timeZone: string
): number {
  const instantOffset = zoneOffsetMinutes(instantMs, timeZone)
  const wall = new Date(instantMs + instantOffset * 60_000)
  const wallMidnightUtc = Date.UTC(
    wall.getUTCFullYear(),
    wall.getUTCMonth(),
    wall.getUTCDate()
  )
  // 用「当天 00:00 附近」的偏移再算一次：DST 切换日与 instant 的偏移可能不同。
  const midnightOffset = zoneOffsetMinutes(
    wallMidnightUtc - instantOffset * 60_000,
    timeZone
  )
  return wallMidnightUtc - midnightOffset * 60_000
}

/** 与 formatServerWallTime 相同，但偏移按指定 IANA 时区、按该时刻取。 */
export function formatServerWallTimeInZone(
  instantMs: number,
  timeZone: string,
  nowMs: number = Date.now()
): string {
  return formatServerWallTime(
    instantMs,
    zoneOffsetMinutes(instantMs, timeZone),
    nowMs
  )
}

/** 与 isServerWholeDay 相同，但按指定 IANA 时区判断。 */
export function isServerWholeDayInZone(
  fromMs: number,
  toMs: number,
  timeZone: string
): boolean {
  const start = serverDayStartMsInZone(fromMs, timeZone)
  return fromMs === start && toMs === start + (23 * 60 + 59) * 60_000
}
