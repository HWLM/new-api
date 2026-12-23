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
// R-012 合并文件：credit-stats/__tests__/t009-contract.test.ts（原 3 个文件合并；断言原样搬移，未删用例）
// 来源与用例清单：
//   t009a-i18n-keys.test.ts（1）→ T-009 8 个文案键在 7 个 locale 全部存在（缺陷复现）
//   t009a-types-api.test.ts（4）→ T-009 类型/API 契约（编译期）+ 回款/处置表单 schema 边界
//   t009-validation.test.ts（8）→ T-009 回款与处置校验（4）+ 授信错误归一化/映射（4）
// 合并说明：仅合并 import 与公共 helper（LOCALES/loadLocale 仅 i18n 段使用一次）；`_Expect/_Equal/_Extends`
// 沿用原 t009a-types-api 定义；断言与条件未改。
//
// 原文件说明（保留）：
// R-001 T-009 前端验收测试（测试A，先行落盘 2026-12-17；2026-12-17 15:14 随 types.ts 落地更新）。
// 被测：credit-stats/types.ts（CreditRepaymentPayload / CreditDisposalPayload /
//   CreditRecordRow / CreditRecordType 契约类型）、credit-stats/api.ts（createCreditRepayment /
//   createCreditDisposal）、lib/credit-mutation-error.ts、lib/repayment-schema.ts。
// 依据：验收准备-授信-测试A-T008T009T010.md CP09-01/04；测试B 契约对照 F-01/F-02/F-03/D-03/E-11。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { describe, test } from 'node:test'

import {
  CreditMutationError,
  getCreditMutationErrorMessage,
  normalizeCreditError,
} from '../lib/credit-mutation-error'
import { disposalFormSchema, repaymentFormSchema } from '../lib/repayment-schema'
import type {
  CreditDisposalPayload,
  CreditRecordRow,
  CreditRecordType,
  CreditRepaymentPayload,
} from '../types'

// ===== 来源：t009a-i18n-keys.test.ts =====
// 背景：D-009 交付说明称「七个 locale 脚本补齐、missingCount=0」，但测试B 静态复核
// 与测试A 独立 grep 均发现 T-009 使用的 8 个文案键在 7 个 locale 文件全部缺失。
// 本用例把这 8 个键的缺失转成可复跑的自动化断言：修复前 8×7 全红（缺陷证据），
// 开发B 补齐 7 locale + static-keys 后转绿。

const LOCALES = ['en', 'zh', 'zh-TW', 'fr', 'ja', 'ru', 'vi'] as const

// T-009 缺失键（独立核实结论：以下 8 键在 7 locale 全缺）
const T009_KEYS = [
  'Business No',
  'Business No is required',
  'Business No must be 64 characters or fewer',
  'Disposal Voucher No is required',
  'Disposal Voucher No must be 64 characters or fewer',
  'Disposal',
  'Pending Amount',
  'Record Type',
] as const

function loadLocale(locale: string): Record<string, string> {
  const url = new URL(`../../../../../i18n/locales/${locale}.json`, import.meta.url)
  const data = JSON.parse(readFileSync(url, 'utf8')) as
    | Record<string, string>
    | { translation?: Record<string, string> }
  // 项目 locale 文件为嵌套结构 {"translation": {...}}；兼容平铺结构。
  // 先取嵌套形状的 translation 再 ?? 回退整体 dict，避免 Record<string,string>
  // 索引签名使 data.translation 退化为 string（:37 原类型不匹配点）。
  const nested = data as { translation?: Record<string, string> }
  const dict: Record<string, string> = nested.translation ?? (data as Record<string, string>)
  return dict
}

describe('t009a i18n keys across 7 locales (缺陷复现)', () => {
  test('T-009 使用的 8 个文案键必须在 7 个 locale 全部存在', () => {
    const missing: string[] = []
    for (const locale of LOCALES) {
      const data = loadLocale(locale)
      for (const key of T009_KEYS) {
        if (!(key in data)) {
          missing.push(`${locale}:${key}`)
        }
      }
    }
    assert.deepEqual(missing, [], `缺失键（修复前 8×7=56 条）：${missing.join(', ')}`)
  })
})

// ===== 来源：t009a-types-api.test.ts =====
// 编译期契约：已落字段形状（回归保护）。
// 2026-12-17 19:0x 按开发A 交叉 Review「never 型别断言保护缺口」加固：
// 旧 `_Assert<T extends true> = T` + `X extends Y ? true : never` 在条件失败时得 never，
// 而 never extends true 恒真 → 断言失效。改用 Equal/Extends 产出 boolean + Expect 约束，
// 条件失败时 `_Expect<false>` 直接违反 extends true 约束 → tsgo 红（真实保护）。
type _Expect<T extends true> = T
type _Equal<X, Y> = (<T>() => T extends X ? 1 : 2) extends (<T>() => T extends Y ? 1 : 2)
  ? true
  : false
type _Extends<X, Y> = X extends Y ? true : false
type _PayloadUserIdNumber = _Expect<_Equal<CreditRepaymentPayload['user_id'], number>>
type _PayloadAmountNumber = _Expect<_Equal<CreditRepaymentPayload['amount'], number>>
type _PayloadRemarkOptional = _Expect<
  _Extends<undefined, CreditRepaymentPayload['remark']>
>
// F-01：business_no 必填 string（已落）。
type _PayloadBusinessNoRequired = _Expect<
  _Equal<CreditRepaymentPayload['business_no'], string>
>
// F-02：处置 payload 六字段关键项（disposal_no 必填、method 可选）。
type _DisposalNoRequired = _Expect<_Equal<CreditDisposalPayload['disposal_no'], string>>
type _DisposalMethodOptional = _Expect<
  _Extends<undefined, CreditDisposalPayload['method']>
>
// D-03/F-03：筛选 slug 四值联合（双向锁定）；行 type 为数字 1|2|3|4。
type _RecordTypeSlugFourValues = _Expect<
  _Extends<CreditRecordType, 'credit' | 'repayment' | 'settle' | 'disposal'>
>
type _RecordTypeSlugHasSettleAndDisposal = _Expect<
  _Extends<'settle' | 'disposal', CreditRecordType>
>
type _RowTypeNumeric = _Expect<_Extends<CreditRecordRow['type'], 1 | 2 | 3 | 4>>
// F-03：13 字段中可空字段与必填数值字段形状。
type _RowBusinessNoNullable = _Expect<_Extends<null, CreditRecordRow['business_no']>>
type _RowAppliedNullable = _Expect<_Extends<null, CreditRecordRow['applied_amount']>>
type _RowSettleKeyNullable = _Expect<_Extends<null, CreditRecordRow['settle_key']>>
type _RowPendingNumber = _Expect<_Extends<CreditRecordRow['pending_amount'], number>>
type _RowCycleNoNumber = _Expect<_Extends<CreditRecordRow['cycle_no'], number>>
type _RowParentIdNumber = _Expect<_Extends<CreditRecordRow['parent_id'], number>>

// 引用全部编译期断言，避免 tsgo -b noUnusedLocals 对未使用类型的报错
// （export 使引用元组自身也视为已使用；测试文件导出类型无副作用）。
export type _T009AAssertionsReferenced = [
  _PayloadUserIdNumber,
  _PayloadAmountNumber,
  _PayloadRemarkOptional,
  _PayloadBusinessNoRequired,
  _DisposalNoRequired,
  _DisposalMethodOptional,
  _RecordTypeSlugFourValues,
  _RecordTypeSlugHasSettleAndDisposal,
  _RowTypeNumeric,
  _RowBusinessNoNullable,
  _RowAppliedNullable,
  _RowSettleKeyNullable,
  _RowPendingNumber,
  _RowCycleNoNumber,
  _RowParentIdNumber,
]

describe('t009a credit-stats types/api contract (先行落盘)', () => {
  test('已落契约字段形状保持（business_no/六字段处置/records 13 字段/type 双语义，编译期）', () => {
    // 类型级断言已由上方 conditional types 承担；运行时无外部依赖可执行。
    assert.ok(true)
  })

  // ===== CP09-02/05 运行时契约断言（schema 纯逻辑，D-009 交付后实跑） =====
  test('回款表单不再校验 business_no（strip）；处置流 business_no 边界保持', () => {
    // CR-003 方案A：repaymentFormSchema 移除 business_no——携带未知键不报错、data 被 strip。
    const stripped = repaymentFormSchema.safeParse({ business_no: ' ', amount: '40', remark: '' })
    assert.equal(stripped.success, true)
    if (stripped.success) {
      assert.equal('business_no' in stripped.data, false)
    }
    assert.equal(
      repaymentFormSchema.safeParse({
        business_no: 'x'.repeat(65),
        amount: '40',
        remark: '',
      }).success,
      true,
      '回款表单不再校验单号长度（65 码点也通过）'
    )
    // 处置流回归：business_no 仍必填 + 64/65 码点边界转移到处置流。
    for (const bad of ['', '   ', '\t ']) {
      const r = disposalFormSchema.safeParse({
        business_no: bad,
        disposal_no: 'D-1',
        amount: '40',
        method: '',
        remark: '',
      })
      assert.equal(r.success, false, `business_no=${JSON.stringify(bad)} 应拒绝`)
    }
    const at64 = disposalFormSchema.safeParse({
      business_no: `${'a'.repeat(63)}😀`, // 64 code points（Array.from 口径与后端 rune 一致）
      disposal_no: 'D-1',
      amount: '40',
      method: '',
      remark: '',
    })
    assert.equal(at64.success, true)
    const at65 = disposalFormSchema.safeParse({
      business_no: `${'a'.repeat(64)}😀`,
      disposal_no: 'D-1',
      amount: '40',
      method: '',
      remark: '',
    })
    assert.equal(at65.success, false, '65 码点应字段级拒绝')
  })

  test('amount：0/负/非数/超 1e9 拒绝；1e9 通过；trim 后合法值通过', () => {
    for (const bad of ['0', '-1', 'abc', 'NaN', '1e10', '']) {
      const r = repaymentFormSchema.safeParse({ business_no: 'R-1', amount: bad, remark: '' })
      assert.equal(r.success, false, `amount=${bad} 应拒绝`)
    }
    assert.equal(
      repaymentFormSchema.safeParse({ business_no: 'R-1', amount: '1e9', remark: '' }).success,
      true
    )
    assert.equal(
      repaymentFormSchema.safeParse({ business_no: 'R-1', amount: ' 40 ', remark: '' }).success,
      true,
      'trim 后合法金额应通过'
    )
  })

  test('disposal_no：必填/64 码点边界；amount 同回款口径', () => {
    assert.equal(
      disposalFormSchema.safeParse({
        business_no: 'R-1',
        disposal_no: '',
        amount: '10',
        method: '',
        remark: '',
      }).success,
      false,
      '处置凭据号必填'
    )
    assert.equal(
      disposalFormSchema.safeParse({
        business_no: 'R-1',
        disposal_no: 'd'.repeat(64),
        amount: '10',
        method: '',
        remark: '',
      }).success,
      true
    )
    assert.equal(
      disposalFormSchema.safeParse({
        business_no: 'R-1',
        disposal_no: 'd'.repeat(65),
        amount: '10',
        method: '',
        remark: '',
      }).success,
      false,
      '处置凭据号超 64 拒绝'
    )
  })

  // TODO(待 T-009 弹窗组件交付后转运行断言) —— CP09-02/03 组件行为：
  //   repayment-dialog：回款单号由系统生成、表单不再校验（strip 语义）、提交体携带 business_no、
  //   按 code 映射 409 CREDIT_BIZNO_CONFLICT / 403 CREDIT_NO_ACTIVE_ROUND /
  //   403 CREDIT_CONFIRMATION_FROZEN（服务端 message），无双 toast。
  // TODO(待处置弹窗交付后) —— CP09-05：disposal-dialog 双单号 label（源回款单号 vs 处置凭据号）、
  //   金额>0≤1e9、400 CREDIT_DISPOSAL_EXCEED 映射。
  // TODO(待 records 弹窗交付后) —— CP09-06/07：四筛选、settle/disposal 行、pending 列、
  //   类型文案按 row.type 走 t()。
  // TODO(CP09-04 运行断言) —— createCreditDisposal 存在且 POST /api/credit_stats/disposal、
  //   成功返回 {id}；createCreditRepayment 请求体含 business_no；两 mutation 失败抛出
  //   携带 code 的业务错误（W133 预检偏差项修复后锁定）。
})

// ===== 来源：t009-validation.test.ts =====

const t = (key: string) => key

describe('T-009 repayment and disposal validation', () => {
  test('repayment ignores a stray business_no and strips it from parsed data', () => {
    // CR-003 方案A：repaymentFormSchema 移除 business_no；携带未知键不报错、data 被 strip。
    // 修前（schema 仍含 business_no）此断言必红，开发B 交付后转绿。
    const result = repaymentFormSchema.safeParse({
      business_no: 'X',
      amount: '12.5',
      remark: '',
    })
    assert.equal(result.success, true)
    if (result.success) {
      assert.equal('business_no' in result.data, false)
    }
  })

  test('disposal source business number accepts 64 Unicode code points and rejects 65', () => {
    // CR-003 方案A：64/65 码点边界转移到 disposalFormSchema.business_no（处置流回归保留）。
    const base = { disposal_no: 'D-1', amount: '12.5', method: '', remark: '' }
    assert.equal(
      disposalFormSchema.safeParse({
        ...base,
        business_no: '😀'.repeat(64),
      }).success,
      true
    )
    assert.equal(
      disposalFormSchema.safeParse({
        ...base,
        business_no: '😀'.repeat(65),
      }).success,
      false
    )
  })

  test('repayment amount accepts the cap and rejects zero or above cap', () => {
    const parse = (amount: string) =>
      repaymentFormSchema.safeParse({ business_no: 'R-1', amount, remark: '' })
        .success
    assert.equal(parse('1000000000'), true)
    assert.equal(parse('0'), false)
    assert.equal(parse('1000000000.01'), false)
  })

  test('disposal requires its own voucher number within 64 code points', () => {
    const base = {
      business_no: 'R-1',
      amount: '12.5',
      method: '',
      remark: '',
    }
    assert.equal(
      disposalFormSchema.safeParse({ ...base, disposal_no: '' }).success,
      false
    )
    assert.equal(
      disposalFormSchema.safeParse({
        ...base,
        disposal_no: '凭'.repeat(64),
      }).success,
      true
    )
    assert.equal(
      disposalFormSchema.safeParse({
        ...base,
        disposal_no: '凭'.repeat(65),
      }).success,
      false
    )
  })
})

describe('T-009 credit mutation error normalization', () => {
  test('normalizes Axios business errors without exposing Axios English text', () => {
    const error = normalizeCreditError({
      message: 'Request failed with status code 409',
      isAxiosError: true,
      response: {
        status: 409,
        data: {
          code: 'CREDIT_BIZNO_CONFLICT',
          message: '后端原始提示',
        },
      },
    })
    assert.equal(error.code, 'CREDIT_BIZNO_CONFLICT')
    assert.equal(error.status, 409)
    assert.equal(
      getCreditMutationErrorMessage(error, 'Unknown failure', t),
      'Repayment business number already exists with a different amount'
    )
  })

  test('keeps the disputed-customer frozen message in a localized form', () => {
    const error = normalizeCreditError({
      response: {
        status: 403,
        data: {
          code: 'CREDIT_CONFIRMATION_FROZEN',
          message: '该客户历史待核对',
        },
      },
    })
    assert.equal(
      getCreditMutationErrorMessage(error, 'Unknown failure', t),
      'This customer requires historical credit verification'
    )
  })

  test('maps the remaining confirmation codes to localized messages', () => {
    const expected = [
      ['CREDIT_NO_ACTIVE_ROUND', 'No active credit round'],
      ['CREDIT_DISPOSAL_EXCEED', 'Disposal amount exceeds pending amount'],
      ['CREDIT_CONFIRMATION_ENABLED', 'Credit confirmation is already enabled'],
      [
        'CREDIT_CONFIRMATION_VERSION_CONFLICT',
        'Credit confirmation has changed. Refresh and try again',
      ],
      ['CREDIT_CONFIRMATION_INVALID_USER', 'Selected customers cannot be confirmed'],
      ['CREDIT_CH_UNSUPPORTED', 'Credit confirmation is unavailable with ClickHouse'],
    ] as const

    for (const [code, message] of expected) {
      assert.equal(
        getCreditMutationErrorMessage(
          new CreditMutationError(code, 'backend detail'),
          'Unknown failure',
          t
        ),
        message
      )
    }
  })

  test('uses server text when no recognized business code is present', () => {
    const error = normalizeCreditError({
      response: { status: 400, data: { message: 'Invalid amount' } },
    })
    assert.equal(
      getCreditMutationErrorMessage(error, 'Unknown failure', t),
      'Invalid amount'
    )
  })
})
