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

import { isHistoricalDetailRangeTooWide } from '../utils'

describe('historical log detail range limit', () => {
  const now = new Date(2026, 11, 24, 15, 0, 0)

  test('allows a range inside the hot window regardless of span', () => {
    const start = new Date(2026, 10, 25, 0, 0, 0)
    const end = new Date(2026, 11, 24, 15, 0, 0)
    assert.equal(isHistoricalDetailRangeTooWide(start, end, now), false)
  })

  test('rejects a historical range spanning more than 31 days', () => {
    const start = new Date(2026, 9, 1, 0, 0, 0)
    const end = new Date(2026, 11, 24, 15, 0, 0)
    assert.equal(isHistoricalDetailRangeTooWide(start, end, now), true)
  })

  test('allows a historical range spanning at most 31 days', () => {
    const start = new Date(2026, 9, 1, 0, 0, 0)
    const end = new Date(2026, 9, 20, 0, 0, 0)
    assert.equal(isHistoricalDetailRangeTooWide(start, end, now), false)
  })

  test('allows exactly 31 days for a historical range', () => {
    const start = new Date(2026, 9, 1, 0, 0, 0)
    const end = new Date(2026, 10, 1, 0, 0, 0)
    assert.equal(isHistoricalDetailRangeTooWide(start, end, now), false)
  })
})
