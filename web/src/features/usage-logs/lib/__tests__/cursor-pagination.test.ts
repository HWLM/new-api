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
  advanceCursorPage,
  canAdvanceCursorPage,
  createInitialLogCursorPages,
  isLegacyCursorPagingRequired,
  retreatCursorPage,
} from '../cursor-pagination.ts'

const pageOneNext = { created_at: 100, id: 10 }
const pageTwoNext = { created_at: 80, id: 8 }
const pageTwoPrev = { created_at: 90, id: 9 }

describe('log cursor page history', () => {
  test('requires legacy paging only when the backend explicitly reports cursor paging unsupported', () => {
    assert.equal(
      isLegacyCursorPagingRequired({ cursor_paging_supported: false }),
      true
    )
    assert.equal(
      isLegacyCursorPagingRequired({ cursor_paging_supported: true }),
      false
    )
    assert.equal(isLegacyCursorPagingRequired({}), false)
  })

  test('keeps next navigation available after returning from page two to page one', () => {
    const initialPages = createInitialLogCursorPages()
    const forward = advanceCursorPage(initialPages, 0, {
      has_more: true,
      next_cursor: pageOneNext,
    })
    assert.ok(forward)
    assert.equal(forward.pageIndex, 1)
    assert.equal(forward.pages.length, 2)

    const back = retreatCursorPage(forward.pages, forward.pageIndex, {
      has_more: true,
      next_cursor: pageTwoNext,
      prev_cursor: pageTwoPrev,
    })
    assert.ok(back)
    assert.equal(back.pageIndex, 0)
    assert.deepEqual(back.pages[0], {
      cursor: pageTwoPrev,
      direction: 'prev',
    })

    // prev 响应里的 has_more=false 只说明更新方向到底了；第 2 页已经访问过，
    // 下一页仍然必须可用。
    assert.equal(
      canAdvanceCursorPage(back.pages, back.pageIndex, {
        has_more: false,
        next_cursor: pageOneNext,
      }),
      true
    )
    const again = advanceCursorPage(back.pages, back.pageIndex, {
      has_more: false,
      next_cursor: pageOneNext,
    })
    assert.ok(again)
    assert.equal(again.pageIndex, 1)
    assert.equal(again.pages.length, 2)
  })

  test('only disables next when there is no stored page and the next direction is exhausted', () => {
    const pages = createInitialLogCursorPages()

    assert.equal(
      canAdvanceCursorPage(pages, 0, {
        has_more: false,
        next_cursor: null,
      }),
      false
    )
    assert.equal(
      canAdvanceCursorPage(pages, 0, {
        has_more: true,
        next_cursor: null,
      }),
      false
    )
    assert.equal(
      canAdvanceCursorPage(pages, 0, {
        has_more: true,
        next_cursor: pageOneNext,
      }),
      true
    )
  })

  test('does not leave the current page when previous cursor is unavailable', () => {
    const pages = createInitialLogCursorPages()
    assert.equal(retreatCursorPage(pages, 0, { prev_cursor: pageTwoPrev }), null)
    assert.equal(retreatCursorPage(pages, 1, { prev_cursor: null }), null)
  })
})
