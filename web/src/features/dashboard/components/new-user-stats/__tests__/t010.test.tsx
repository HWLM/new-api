/*
Copyright (C) 2023-2026 QuantumNous
See LICENSE/AGPL header conventions in web/AGENTS.md; test file for acceptance contract.
*/
// R-012 合并文件：new-user-stats/__tests__/t010.test.tsx（原 3 个文件合并；断言原样搬移，未删用例）
// 来源与用例：
//   - t010a-details-table.test.tsx（6 用例：回款列契约接线/源码级断言，无 RTL）
//   - t010a-types.test.ts（1 用例：D-07 字段与 repayment 排序键编译期断言）
//   - t010-contract.test.ts（3 用例：T-010 回款响应契约）
// 合并说明：仅合并 import 与公共 helper（loadLocale 无、无冲突 helper）；断言与条件未改。
//
// 原文件说明（保留）：
// R-001 T-010（含 D-07）前端验收测试（测试A；2026-12-18 由 TODO 占位升级为真实断言）。
// 被测：new-user-stats/details-table.tsx（全时间/按天/当日三模式回款列与 Range Totals）、
//   new-user-stats/api.ts（sort_by 透传与单日无 sort）、new-user-stats/types.ts
//   （DetailsSortKey / DetailsRow / DetailsDailyRow / DetailsDailyResp / DetailsFilter /
//   DetailsDailyFilter / DetailsSingleDayFilter / DetailsSingleDayResp）。
// 依据：验收准备-授信-测试A-T008T009T010.md CP10-01/02 增补（D-07）；测试B 18:42 在途快照；
//   后端 F-12..F-15。口径：node:test + tsgo 编译期类型断言 + 源码契约接线断言（无 RTL；
//   组件交互留 UAT），零外部依赖。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { describe, test } from 'node:test'

import type { DetailsTable } from '../details-table'
import type {
  DetailsDailyFilter,
  DetailsDailyResp,
  DetailsDailyRow,
  DetailsFilter,
  DetailsRow,
  DetailsSingleDayFilter,
  DetailsSingleDayResp,
  DetailsSortKey,
} from '../types'

// ===== 来源：t010a-details-table.test.tsx =====

// 导出锚点：DetailsTable 改名/删除导出即 tsgo 红（交付后继续有效）。
// 引用锚点避免 tsgo -b noUnusedLocals 对未使用 type 导入的报错
// （export 使引用元组自身也视为已使用；测试文件导出类型无副作用）。
type _DetailsTableExportAnchor = typeof DetailsTable
export type _AnchorReferenced = [_DetailsTableExportAnchor]

const SRC = readFileSync(new URL('../details-table.tsx', import.meta.url), 'utf8')
const API_SRC = readFileSync(new URL('../api.ts', import.meta.url), 'utf8')

function countOccurrences(haystack: string, needle: string): number {
  return haystack.split(needle).length - 1
}

describe('t010a details-table 回款列契约接线（源码级断言，无 RTL 口径）', () => {
  test('全时间表：Total Repayment 列头 + 排序接线 + 行值', () => {
    assert.ok(SRC.includes("t('Total Repayment (¥)')"), '全时间列头文案键存在')
    assert.ok(
      SRC.includes("handleSort('repayment')"),
      '全时间/按天列头排序接线存在'
    )
    assert.ok(SRC.includes("sortIndicator('repayment')"), '排序指示接线存在')
    assert.ok(
      SRC.includes('aria-sort={repaymentSort}'),
      'aria-sort 绑定 repayment 排序态'
    )
    assert.ok(
      SRC.includes('row.total_repayment_cny.toFixed(2)'),
      '全时间行值取 total_repayment_cny'
    )
  })

  test('按天表：Daily Repayment 列头可排序；行值 ?? 0 兜底', () => {
    assert.ok(SRC.includes("t('Daily Repayment (¥)')"), '按天/当日列头文案键存在')
    assert.ok(
      SRC.includes('(row.daily_repayment_cny ?? 0).toFixed(2)'),
      '按天/当日行值缺省按 0 兜底'
    )
  })

  test('当日表：有列头但无排序入口（后端固定排序）', () => {
    // 全文件 handleSort('repayment') 仅全时间+按天两处；当日列头为普通表头不可点击。
    // 配合 t010a-types 段（原 t010a-types.test.ts）的 DetailsSingleDayFilter 无 sort_by 类型断言。
    assert.equal(
      countOccurrences(SRC, "handleSort('repayment')"),
      2,
      'handleSort(repayment) 仅全时间与按天两处，当日无排序入口'
    )
  })

  test('Range Totals：读后端顶层 total_repayment_cny ?? 0，非当前页求和（D-07）', () => {
    assert.ok(SRC.includes("t('Repayment Total')"), 'Range Totals 回款总计文案键存在')
    assert.ok(
      SRC.includes('dailyQuery.data?.total_repayment_cny ?? 0'),
      '回款总计取后端顶层字段（未分页合计），缺省 0'
    )
    assert.ok(
      !SRC.includes('reduce('),
      'Range Totals 不按当前页行求和（无 reduce 累加）'
    )
  })

  test('排序方向语义：desc→descending、asc→ascending（aria-sort 契约）', () => {
    assert.ok(
      SRC.includes("filter.sort_dir === 'desc' ? 'descending' : 'ascending'"),
      '方向映射与 aria-sort 取值一致'
    )
  })

  test('api 层：sort_by/sort_dir 透传；单日接口无 sort 参数', () => {
    // fetchUserStatsDetails / fetchUserStatsDetailsDaily 的 params 拼装含 sort_by；
    // 单日（toDetailsSingleDayParams）不含 sort_*（后端固定排序，前端不传）。
    assert.ok(
      API_SRC.includes('if (f.sort_by) p.sort_by = f.sort_by'),
      '全时间/按天 api 透传 sort_by'
    )
    assert.ok(
      API_SRC.includes('if (f.sort_dir) p.sort_dir = f.sort_dir'),
      '全时间/按天 api 透传 sort_dir'
    )
    const singleDayParams = API_SRC.slice(API_SRC.indexOf('function toDetailsSingleDayParams'))
    assert.ok(
      !singleDayParams.includes('sort_by'),
      '单日 api 拼装不含 sort_by（无排序入口）'
    )
  })
})

// ===== 来源：t010a-types.test.ts =====
// R-001 T-010（含 D-07）前端验收测试（测试A；2026-12-18 由 TODO 占位升级为真实断言）。
// 被测：new-user-stats/types.ts（DetailsSortKey / DetailsRow / DetailsDailyRow /
//   DetailsDailyResp / DetailsFilter / DetailsDailyFilter / DetailsSingleDayFilter）。
// 口径：node:test + tsgo 编译期类型断言，零外部依赖（无 RTL；组件交互留 UAT）。

type _Assert<T extends true> = T

// D-07 新字段（已落地）真实断言：
type _RowTotalRepaymentNumber = _Assert<
  DetailsRow['total_repayment_cny'] extends number ? true : never
>
type _DailyRepaymentOptionalNumber = _Assert<
  DetailsDailyRow['daily_repayment_cny'] extends number | null | undefined
    ? true
    : never
>
type _DailyRespTotalRepaymentNumber = _Assert<
  DetailsDailyResp['total_repayment_cny'] extends number ? true : never
>

// sort_by 白名单：repayment 入联合、联合未退化为 string（防注入）、filter 引用该联合。
type _SortKeyHasRepayment = _Assert<
  'repayment' extends DetailsSortKey ? true : never
>
type _SortKeyNotOpenString = _Assert<
  string extends DetailsSortKey ? never : true
>
type _FilterSortByTyped = _Assert<
  DetailsFilter['sort_by'] extends DetailsSortKey | undefined ? true : never
>
type _DailyFilterSortByTyped = _Assert<
  DetailsDailyFilter['sort_by'] extends DetailsSortKey | undefined ? true : never
>

// 长期契约：当日统计无排序参数（后端固定排序 quota DESC, id ASC），不得引入 sort_*。
type _SingleDayHasNoSortBy = _Assert<
  'sort_by' extends keyof DetailsSingleDayFilter ? never : true
>

// 既有字段形状回归锁（不被本卡破坏）。
type _RowTotalCreditNumber = _Assert<
  DetailsRow['total_credit_cny'] extends number ? true : never
>
type _DailyCreditOptionalNumber = _Assert<
  DetailsDailyRow['daily_credit_cny'] extends number | undefined ? true : never
>

// 引用全部编译期断言，避免 tsgo -b noUnusedLocals 对未使用类型的报错
// （export 使引用元组自身也视为已使用；测试文件导出类型无副作用）。
export type _T010AAssertionsReferenced = [
  _RowTotalRepaymentNumber,
  _DailyRepaymentOptionalNumber,
  _DailyRespTotalRepaymentNumber,
  _SortKeyHasRepayment,
  _SortKeyNotOpenString,
  _FilterSortByTyped,
  _DailyFilterSortByTyped,
  _SingleDayHasNoSortBy,
  _RowTotalCreditNumber,
  _DailyCreditOptionalNumber,
]

describe('t010a new-user-stats types contract (真实断言)', () => {
  test('D-07 字段与 repayment 排序键的编译期类型断言已启用（tsgo 承担）', () => {
    // 类型级断言由上方 conditional types 承担；运行时零外部依赖。
    assert.ok(true)
  })
})

// ===== 来源：t010-contract.test.ts =====

type Assert<T extends true> = T
type SingleDayHasNoSort = Assert<
  'sort_by' extends keyof DetailsSingleDayFilter ? false : true
>
export type T010ContractAssertions = [SingleDayHasNoSort]

const summaryRow: DetailsRow = {
  user_id: 1,
  username: 'example',
  display_name: '',
  is_vip_customer: false,
  is_official: false,
  is_credited: true,
  business_channel: '',
  inviter_display_name: '',
  user_group: '',
  last_consume_at: 0,
  last_recharge_at: 0,
  total_requests: 0,
  total_tokens: 0,
  total_recharge_cny: 0,
  total_credit_cny: 0,
  total_repayment_cny: 42,
  total_consumed_usd: 0,
  remaining_usd: 0,
}

const dailyRow: DetailsDailyRow = {
  date: '2026-12-17',
  user_id: 1,
  username: 'example',
  display_name: '',
  is_vip_customer: false,
  is_official: false,
  is_credited: true,
  business_channel: '',
  inviter_display_name: '',
  user_group: '',
  daily_requests: 0,
  daily_consumed_usd: 0,
  daily_tokens: 0,
  daily_repayment_cny: null,
}

const dailyRowWithoutRepayment: DetailsDailyRow = { ...dailyRow }
delete dailyRowWithoutRepayment.daily_repayment_cny

const dailyResp: DetailsDailyResp = {
  rows: [dailyRow],
  total: 100,
  page: 1,
  page_size: 20,
  total_consumed_usd: 0,
  total_recharge_cny: 0,
  total_credit_cny: 0,
  total_repayment_cny: 80,
}

const summaryFilter: DetailsFilter = {
  sort_by: 'repayment',
  sort_dir: 'desc',
}
const dailyFilter: DetailsDailyFilter = {
  start_date: '2026-12-17',
  end_date: '2026-12-17',
  sort_by: 'repayment',
}
const singleDayResp: DetailsSingleDayResp = {
  rows: [dailyRow],
  total: 1,
  page: 1,
  page_size: 20,
}
const singleDayFilter: DetailsSingleDayFilter = { date: '2026-12-17' }

describe('T-010 repayment response contracts', () => {
  test('summary rows carry the full-time repayment total', () => {
    assert.equal(summaryRow.total_repayment_cny, 42)
    assert.equal(summaryFilter.sort_by, 'repayment')
  })

  test('daily rows allow nullable repayment while range totals use the response total', () => {
    assert.equal(dailyRow.daily_repayment_cny, null)
    assert.equal(dailyRowWithoutRepayment.daily_repayment_cny, undefined)
    assert.equal(dailyResp.total_repayment_cny, 80)
    assert.equal(dailyResp.rows[0]?.daily_repayment_cny, null)
    assert.equal(dailyFilter.sort_by, 'repayment')
  })

  test('single-day response remains without a top-level repayment total or sorting', () => {
    assert.equal('total_repayment_cny' in singleDayResp, false)
    assert.equal('sort_by' in singleDayFilter, false)
  })
})
