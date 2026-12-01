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
import assert from 'node:assert/strict'
import { describe, test } from 'node:test'

import {
  formatServerWallTime,
  isServerWholeDay,
  isServerWholeDayInZone,
  isSupportedTimeZone,
  serverDayStartMs,
  serverDayStartMsInZone,
} from './server-day'

// 记录页默认「当天」按服务器时区切：与浏览器时区无关，只看服务器偏移。
describe('serverDayStartMs', () => {
  test('东八区服务器：UTC 2026-11-29 20:00 已是服务器的 11-30', () => {
    const instant = Date.UTC(2026, 10, 29, 20, 0)
    // 服务器 11-30 00:00 (+08:00) = UTC 11-29 16:00
    assert.equal(serverDayStartMs(instant, 480), Date.UTC(2026, 10, 29, 16, 0))
  })

  test('UTC 服务器：同一时刻仍是 11-29', () => {
    const instant = Date.UTC(2026, 10, 29, 20, 0)
    assert.equal(serverDayStartMs(instant, 0), Date.UTC(2026, 10, 29, 0, 0))
  })

  test('西五区服务器：UTC 11-30 03:00 仍是服务器的 11-29', () => {
    const instant = Date.UTC(2026, 10, 30, 3, 0)
    // 服务器 11-29 00:00 (-05:00) = UTC 11-29 05:00
    assert.equal(serverDayStartMs(instant, -300), Date.UTC(2026, 10, 29, 5, 0))
  })

  test('刚好在服务器零点', () => {
    const midnight = Date.UTC(2026, 10, 29, 16, 0) // +08:00 的 11-30 00:00
    assert.equal(serverDayStartMs(midnight, 480), midnight)
  })
})

// 筛选栏旁的「对应服务器时间」：按服务器偏移显示墙上时间，与浏览器时区无关；
// 与服务器「今年」不同年时带上年份。
describe('formatServerWallTime', () => {
  const now = Date.UTC(2026, 10, 30, 4, 0) // 服务器（东八区）2026-11-30 12:00
  test('UTC 11-29 16:00 在东八区服务器是 11-30 00:00', () => {
    assert.equal(
      formatServerWallTime(Date.UTC(2026, 10, 29, 16, 0), 480, now),
      '11-30 00:00'
    )
  })
  test('同一时刻在 UTC 服务器是 11-29 16:00', () => {
    assert.equal(
      formatServerWallTime(Date.UTC(2026, 10, 29, 16, 0), 0, now),
      '11-29 16:00'
    )
  })
  test('不是今年的日期带年份，今年的不带', () => {
    // UTC 2025-12-30 16:00 = 服务器 2025-12-31 00:00（去年）
    assert.equal(
      formatServerWallTime(Date.UTC(2025, 11, 30, 16, 0), 480, now),
      '2025-12-31 00:00'
    )
    // UTC 2025-12-31 16:00 = 服务器 2026-01-01 00:00（今年）
    assert.equal(
      formatServerWallTime(Date.UTC(2025, 11, 31, 16, 0), 480, now),
      '01-01 00:00'
    )
  })
})

// 判断用户选的区间是否等于服务器的一整天（不一致时页面给提示）。
describe('isServerWholeDay', () => {
  const start = Date.UTC(2026, 10, 29, 16, 0) // 东八区 11-30 00:00
  const end = start + (23 * 60 + 59) * 60_000 // 东八区 11-30 23:59
  test('服务器整天 → true', () => {
    assert.equal(isServerWholeDay(start, end, 480), true)
  })
  test('浏览器（UTC）整天手填 00:00–23:59 → 对东八区服务器不是整天', () => {
    const browserStart = Date.UTC(2026, 10, 30, 0, 0)
    const browserEnd = browserStart + (23 * 60 + 59) * 60_000
    assert.equal(isServerWholeDay(browserStart, browserEnd, 480), false)
  })
  test('跨两天的区间 → false', () => {
    assert.equal(isServerWholeDay(start, end + 24 * 3600_000, 480), false)
  })
})

// 服务器返回 IANA 区名时，偏移按「那一天」取，而不是按「现在」取 —— DST 切换日
// 用当前偏移去推历史日期会差一小时。
describe('serverDayStartMsInZone', () => {
  test('东八区：与按偏移计算的结果一致（无 DST）', () => {
    const instant = Date.UTC(2026, 10, 29, 20, 0)
    assert.equal(
      serverDayStartMsInZone(instant, 'Asia/Shanghai'),
      Date.UTC(2026, 10, 29, 16, 0)
    )
  })

  test('UTC：当天零点就是 UTC 零点', () => {
    const instant = Date.UTC(2026, 10, 29, 20, 0)
    assert.equal(
      serverDayStartMsInZone(instant, 'UTC'),
      Date.UTC(2026, 10, 29, 0, 0)
    )
  })

  test('美东 2026-03-08 夏令时开始：当天 00:00 仍按 EST（UTC-5）', () => {
    // 当天 12:00 已经是 EDT（UTC-4），零点仍是 EST
    const instant = Date.UTC(2026, 2, 8, 16, 0)
    assert.equal(
      serverDayStartMsInZone(instant, 'America/New_York'),
      Date.UTC(2026, 2, 8, 5, 0)
    )
  })
})

describe('isServerWholeDayInZone', () => {
  test('东八区整天 → true', () => {
    const start = Date.UTC(2026, 10, 29, 16, 0)
    const end = start + (23 * 60 + 59) * 60_000
    assert.equal(isServerWholeDayInZone(start, end, 'Asia/Shanghai'), true)
  })

  test('按浏览器 UTC 填的整天 → 对东八区不是整天', () => {
    const start = Date.UTC(2026, 10, 30, 0, 0)
    const end = start + (23 * 60 + 59) * 60_000
    assert.equal(isServerWholeDayInZone(start, end, 'Asia/Shanghai'), false)
  })
})

describe('isSupportedTimeZone', () => {
  test('合法区名可用，空值与垃圾值不可用', () => {
    assert.equal(isSupportedTimeZone('Asia/Shanghai'), true)
    assert.equal(isSupportedTimeZone('Not/AZone'), false)
    assert.equal(isSupportedTimeZone(''), false)
  })
})
