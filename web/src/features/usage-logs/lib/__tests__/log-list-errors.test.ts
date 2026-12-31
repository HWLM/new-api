import assert from 'node:assert/strict'
import { test } from 'node:test'

import { getServerErrorMessageKey } from '../../../../lib/server-error-message.ts'

const rangeError = {
  success: false,
  message: '历史日志明细单次最多查询 31 天，请缩小时间范围或改用导出',
}
const rangeKey =
  'Historical log details can span at most 31 days. Narrow the time range or use export instead.'

test('a rejected historical log range uses translated export guidance', () => {
  assert.equal(getServerErrorMessageKey(rangeError), rangeKey)
  assert.equal(getServerErrorMessageKey(new Error(rangeError.message)), rangeKey)
  assert.equal(getServerErrorMessageKey({ response: { data: rangeError } }), rangeKey)
})

test('other log errors do not suggest a narrower date range', () => {
  assert.equal(getServerErrorMessageKey({ message: '查询日志失败' }), 'Failed to load logs')
  assert.equal(getServerErrorMessageKey({ message: 'Other failure' }), null)
})
