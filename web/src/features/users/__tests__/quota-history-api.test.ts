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
import { test } from 'node:test'

import { api } from '@/lib/api'

import { getUserQuotaHistory } from '../api'

function captureGetRequests() {
  const originalAdapter = api.defaults.adapter
  const requests: Array<Record<string, unknown>> = []
  api.defaults.adapter = async (config) => {
    requests.push(config as unknown as Record<string, unknown>)
    return {
      config,
      status: 200,
      statusText: 'OK',
      headers: {},
      data: {
        success: true,
        data: {
          items: [],
          total: 0,
          page: 1,
          page_size: 10,
          current_quota: 0,
        },
      },
    }
  }
  return {
    requests,
    restore: () => {
      api.defaults.adapter = originalAdapter
    },
  }
}

test('getUserQuotaHistory forwards explicit start/end timestamps for historical ranges', async () => {
  const capture = captureGetRequests()
  try {
    await getUserQuotaHistory(
      7,
      2,
      10,
      undefined,
      undefined,
      1767225600,
      1767311999
    )
    assert.equal(capture.requests.length, 1)
    assert.equal(
      capture.requests[0]?.url,
      '/api/user/7/quota-history'
    )
    assert.deepEqual(capture.requests[0]?.params, {
      p: 2,
      page_size: 10,
      start_timestamp: 1767225600,
      end_timestamp: 1767311999,
    })
  } finally {
    capture.restore()
  }
})

test('getUserQuotaHistory keeps backend default window when timestamps are omitted', async () => {
  const capture = captureGetRequests()
  try {
    await getUserQuotaHistory(7, 1, 10, 3, '充值')
    assert.deepEqual(capture.requests[0]?.params, {
      p: 1,
      page_size: 10,
      type: 3,
      quota_type: '充值',
    })
  } finally {
    capture.restore()
  }
})
