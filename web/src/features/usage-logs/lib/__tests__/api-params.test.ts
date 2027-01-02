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

import { buildApiParams } from '../utils.ts'

describe('common logs pagination params', () => {
  const base = {
    page: 2,
    pageSize: 20,
    searchParams: {},
    accessScope: 'admin' as const,
  }

  test('legacy page paging keeps the requested page number', () => {
    assert.equal(buildApiParams(base).p, 2)
  })

  test('cursor paging omits the legacy page parameter and sends the cursor', () => {
    const params = buildApiParams({
      ...base,
      cursor: { created_at: 100, id: 5 },
      direction: 'next',
    })
    assert.equal(params.p, undefined)
    assert.equal(params.cursor_created_at, 100)
    assert.equal(params.cursor_id, 5)
    assert.equal(params.direction, 'next')
  })
})
