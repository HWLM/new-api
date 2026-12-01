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

import { formatJevCost } from './jev-cost'

// 三处（汇总卡片 / 明细 / 按用户汇总）共用同一套金额显示规则。
describe('formatJevCost', () => {
  const cases: Array<[number | null | undefined, string]> = [
    [null, '—'],
    [undefined, '—'],
    [0, '$0'],
    [0.0000187, '$0.0000187'],
    [0.5, '$0.5000'],
    [0.01, '$0.0100'],
    [1.234, '$1.23'],
    [12.5, '$12.50'],
  ]
  for (const [input, expected] of cases) {
    test(`${String(input)} → ${expected}`, () => {
      assert.equal(formatJevCost(input), expected)
    })
  }
})
