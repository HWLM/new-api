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
// R-012 合并文件：credit-stats/__tests__/repayment.test.tsx（原 4 个文件合并；断言原样搬移，未删用例）
// 来源与用例清单：
//   fix-f8-repayment-key.test.ts（5）→ F-8/BUG-010 回款键兜底（HTTP 非安全上下文 randomUUID 缺失）
//   t-cr003-repayment-key.test.ts（5）→ CR-003 内部幂等键 + repaymentFormSchema 无 business_no + disposal schema 回归
//   t-cr003-boundary.test.ts（4）→ CR-003 边界红测（1000 键唯一 / strip / amount / remark 边界）
//   t009a-repayment-dialog.test.tsx（4）→ T-009 repayment-dialog 契约（类型 + 错误码映射）
// 合并说明：仅合并 import 与公共类型断言 helper（`_Expect`/`_Equal` 两处定义相同，保留一处）；
//   UUID_V4_RE 与 UUID_RE 各自保留；断言与条件未改。
//
// 原文件说明（保留）：
// F-8（BUG-010）独立复验（测试B owner，2026-12-21）：HTTP 非安全上下文回款键兜底。
// CR-003 方案A 前端红测（测试A owner，2026-12-19）：回款弹窗移除手填单号，改为每次打开生成
//   内部幂等键；lib/repayment-key.ts 导出 newRepaymentKey(): string；repaymentFormSchema 仅含
//   amount/remark（business_no 移除，未知键按 zod 默认 strip）。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { afterEach, describe, test } from 'node:test'

import { getCreditMutationErrorMessage } from '../lib/credit-mutation-error'
import { newRepaymentKey } from '../lib/repayment-key'
import {
  disposalFormSchema,
  repaymentFormSchema,
  type RepaymentFormValues,
} from '../lib/repayment-schema'
import type { RepaymentTarget } from '../repayment-dialog'

type _Expect<T extends true> = T
type _Equal<X, Y> = (<T>() => T extends X ? 1 : 2) extends (<T>() => T extends Y ? 1 : 2)
  ? true
  : false

// ===== 来源：fix-f8-repayment-key.test.ts =====
// F-8（BUG-010）独立复验（测试B owner，2026-12-21）：HTTP 非安全上下文回款键兜底。
// 仅验证 lib/repayment-key.ts 的 observable 契约；实现已先落盘，按清单如实记录「未能取修前红基线」。

const UUID_V4_RE =
  /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/
const cryptoDescriptor = Object.getOwnPropertyDescriptor(globalThis, 'crypto')
const keySource = readFileSync(new URL('../lib/repayment-key.ts', import.meta.url), 'utf8')

function restoreCrypto(): void {
  if (cryptoDescriptor) {
    Object.defineProperty(globalThis, 'crypto', cryptoDescriptor)
  } else {
    Reflect.deleteProperty(globalThis, 'crypto')
  }
}

function installCrypto(value: unknown): void {
  Object.defineProperty(globalThis, 'crypto', {
    value,
    configurable: true,
    writable: true,
  })
}

function assertUuidV4(key: string): void {
  assert.equal(typeof key, 'string')
  assert.equal(key.length, 36)
  assert.ok([...key].length <= 64, '36 <= 64')
  assert.match(key, UUID_V4_RE)
}

afterEach(() => {
  restoreCrypto()
})

describe('F-8 repayment key fallback (BUG-010)', () => {
  test('randomUUID missing: getRandomValues fallback returns UUID v4 and two keys differ', () => {
    let calls = 0
    let seed = 0
    installCrypto({
      getRandomValues(bytes: Uint8Array) {
        calls += 1
        for (let index = 0; index < bytes.length; index++) {
          bytes[index] = (seed + index * 17 + 3) & 0xff
        }
        seed = (seed + 31) & 0xff
        return bytes
      },
    })
    const first = newRepaymentKey()
    const second = newRepaymentKey()
    assertUuidV4(first)
    assertUuidV4(second)
    assert.notEqual(first, second)
    assert.equal(calls, 2, 'each key must call getRandomValues once')
  })

  test('globalThis.crypto missing entirely: no throw, UUID v4, two keys differ', () => {
    installCrypto(undefined)
    let first = ''
    let second = ''
    assert.doesNotThrow(() => {
      first = newRepaymentKey()
      second = newRepaymentKey()
    })
    assertUuidV4(first)
    assertUuidV4(second)
    assert.notEqual(first, second)
  })

  test('1000 generated keys are unique UUID v4 values within 64 code points', () => {
    installCrypto(undefined)
    const keys = new Set<string>()
    for (let index = 0; index < 1000; index++) {
      const key = newRepaymentKey()
      assertUuidV4(key)
      keys.add(key)
    }
    assert.equal(keys.size, 1000)
  })

  test('normal environment still returns UUID v4 keys and two calls differ', () => {
    restoreCrypto()
    assert.equal(typeof globalThis.crypto?.randomUUID, 'function')
    const first = newRepaymentKey()
    const second = newRepaymentKey()
    assertUuidV4(first)
    assertUuidV4(second)
    assert.notEqual(first, second)
  })

  test('module keeps no external uuid dependency', () => {
    assert.ok(keySource.includes('getRandomValues'))
    assert.ok(!/from\s+['"](node:)?crypto['"]/.test(keySource))
    assert.ok(!/from\s+['"]uuid['"]/.test(keySource))
  })
})

// ===== 来源：t-cr003-repayment-key.test.ts =====
// CR-003 方案A 前端功能红测（测试A，2026-12-19 先行落盘；只写测试、不改生产）。
// 被测：lib/repayment-key.ts（newRepaymentKey）与 lib/repayment-schema.ts
// （repaymentFormSchema 移除 business_no；disposalFormSchema 不变）。

// 编译期契约：RepaymentFormValues 恰为 { amount: string; remark: string }（不含 business_no）。
// Equal 产出 boolean + Expect 约束，条件失败时 tsgo 红（真实保护）。
type _RepaymentValuesWithoutBusinessNo = _Expect<
  _Equal<RepaymentFormValues, { amount: string; remark: string }>
>

// 引用全部编译期断言，避免 tsgo -b noUnusedLocals 对未使用类型的报错
// （house style 同 t009a-types-api.test.ts）。
export type _TCr003AssertionsReferenced = [_RepaymentValuesWithoutBusinessNo]

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

describe('CR-003 internal repayment key (方案A)', () => {
  test('newRepaymentKey returns a 36-character UUID-style key within 64 code points', () => {
    const key = newRepaymentKey()
    assert.equal(typeof key, 'string')
    assert.equal(key.length, 36)
    assert.ok([...key].length <= 64, '36 ≤ 64')
    assert.match(key, UUID_RE)
  })

  test('two consecutive calls produce different keys (reopen/switch = new operation)', () => {
    assert.notEqual(newRepaymentKey(), newRepaymentKey())
  })
})

describe('CR-003 repayment form schema without business_no', () => {
  test('parses amount+remark and the parsed data has exactly those two keys', () => {
    const result = repaymentFormSchema.safeParse({ amount: '40', remark: '' })
    assert.equal(result.success, true)
    if (result.success) {
      assert.deepEqual(Object.keys(result.data).sort(), ['amount', 'remark'])
    }
  })

  test('amount stays required: empty amount fails', () => {
    assert.equal(repaymentFormSchema.safeParse({ amount: '', remark: '' }).success, false)
  })
})

describe('CR-003 disposal schema regression (business_no preserved)', () => {
  test('disposal still requires a non-blank business_no and keeps it in parsed data', () => {
    assert.equal(
      disposalFormSchema.safeParse({
        business_no: '  ',
        disposal_no: 'D-1',
        amount: '10',
        method: '',
        remark: '',
      }).success,
      false
    )
    const ok = disposalFormSchema.safeParse({
      business_no: 'R-1',
      disposal_no: 'D-1',
      amount: '10',
      method: '',
      remark: '',
    })
    assert.equal(ok.success, true)
    if (ok.success) {
      assert.equal(ok.data.business_no, 'R-1')
    }
  })
})

// ===== 来源：t-cr003-boundary.test.ts =====
// CR-003 方案A 边界红测先行（测试B owner，T-019，2026-12-19）。
// 用户已选 A：回款弹窗移除手填单号，改为每次打开生成内部幂等键（同一弹窗重试复用、关闭重开/切换客户为新操作），
// 复用现有后端 business_no 契约与唯一约束；不改后端/DDL、不加二次确认、不新增依赖。

describe('CR-003 方案A 内部幂等键与回款表单边界（T-019 边界红测）', () => {
  test('CR-003-B01 键契约批量唯一性：1000 次生成无重复、非空且不超过后端 64 字符上限', () => {
    const keys: string[] = []
    for (let i = 0; i < 1000; i++) {
      keys.push(newRepaymentKey())
    }
    for (const key of keys) {
      assert.equal(typeof key, 'string')
      assert.ok(key.length > 0, '内部幂等键不能为空')
      assert.ok(
        key.length <= 64,
        `内部幂等键长度必须 ≤64（后端列/唯一索引上限），实际 ${key.length}`
      )
    }
    assert.equal(
      new Set(keys).size,
      1000,
      '1000 次生成必须全部唯一（Set 大小应为 1000）'
    )
  })

  test('CR-003-B02 strip 边界：携带 business_no 及多余未知键仍解析成功，data 键集合恰为 amount+remark', () => {
    const result = repaymentFormSchema.safeParse({
      business_no: 'LEGACY-REPAY-001',
      amount: '40',
      remark: '备注',
      legacy_field: 'should-be-stripped',
      extra: 123,
    })
    assert.equal(result.success, true)
    if (result.success) {
      assert.deepEqual(
        Object.keys(result.data).sort(),
        ['amount', 'remark'],
        '解析后的 data 不得保留 business_no 或任何未知键'
      )
      assert.equal(result.data.amount, '40')
      assert.equal(result.data.remark, '备注')
    }
  })

  test('CR-003-B03 amount 补充边界：0.01 与带空白 trim 通过；负数、Infinity、NaN、超上限科学计数、非数字拒绝', () => {
    const parse = (amount: string) =>
      repaymentFormSchema.safeParse({ amount, remark: '' }).success
    assert.equal(parse('0.01'), true, 'amount=0.01 应通过')
    assert.equal(parse(' 40 '), true, 'amount= 40 （前后空白）应 trim 后通过')
    for (const amount of ['-40', 'Infinity', 'NaN', '1e10', 'abc']) {
      assert.equal(parse(amount), false, `amount=${amount} 应被拒绝`)
    }
  })

  test('CR-003-B04 remark 边界：空串通过；200 字符长串通过（备注选填、不限长现状锁定）', () => {
    const longRemark = '备'.repeat(200)
    for (const remark of ['', longRemark]) {
      const result = repaymentFormSchema.safeParse({ amount: '40', remark })
      assert.equal(
        result.success,
        true,
        `remark 长度 ${remark.length} 应通过`
      )
      if (result.success) {
        assert.equal(result.data.remark, remark)
      }
    }
  })
})

// ===== 来源：t009a-repayment-dialog.test.tsx =====
// R-001 T-009 前端验收测试（测试A，先行落盘 2026-12-17）。
// 被测：credit-stats/repayment-dialog.tsx（RepaymentDialog / RepaymentTarget）。
// 口径：node:test 纯逻辑契约 + 编译期类型断言（组件级 RTL 用例以 TODO 块保留）。

// 编译期契约：RepaymentTarget 字段形状（与后端 creditRepaymentRequest 对齐）。
type _TargetUserIdIsNumber = _Expect<_Equal<RepaymentTarget['user_id'], number>>
type _TargetUsernameIsString = _Expect<_Equal<RepaymentTarget['username'], string>>
type _TargetOutstandingIsNumber = _Expect<_Equal<RepaymentTarget['outstanding'], number>>

// 引用全部编译期断言，避免 tsgo -b noUnusedLocals 对未使用类型的报错
// （export 使引用元组自身也视为已使用；测试文件导出类型无副作用）。
export type _T009ARepaymentAssertionsReferenced = [
  _TargetUserIdIsNumber,
  _TargetUsernameIsString,
  _TargetOutstandingIsNumber,
]

describe('t009a repayment dialog contract (先行落盘)', () => {
  test('RepaymentTarget 契约字段形状保持（编译期，交付后继续有效）', () => {
    // 类型级断言已由上方 conditional types 承担；运行时无外部依赖可执行。
    assert.ok(true)
  })

  // ===== CP09-03 错误归一化运行时断言（D-009 交付后实跑，纯逻辑） =====
  const t = (k: string) => k

  test('按 code 映射三业务码（4xx axios 形态）', () => {
    const bizno = getCreditMutationErrorMessage(
      { response: { data: { code: 'CREDIT_BIZNO_CONFLICT', message: 'x' } } },
      'fb',
      t
    )
    assert.equal(bizno, 'Repayment business number already exists with a different amount')
    const noround = getCreditMutationErrorMessage(
      { response: { data: { code: 'CREDIT_NO_ACTIVE_ROUND', message: 'x' } } },
      'fb',
      t
    )
    assert.equal(noround, 'No active credit round')
    const exceed = getCreditMutationErrorMessage(
      { response: { data: { code: 'CREDIT_DISPOSAL_EXCEED', message: 'x' } } },
      'fb',
      t
    )
    assert.equal(exceed, 'Disposal amount exceeds pending amount')
  })

  test('CREDIT_CONFIRMATION_FROZEN 双文案：争议 message 走 i18n 键', () => {
    const disputed = getCreditMutationErrorMessage(
      {
        response: {
          data: { code: 'CREDIT_CONFIRMATION_FROZEN', message: '该客户历史待核对' },
        },
      },
      'fb',
      t
    )
    assert.equal(disputed, 'This customer requires historical credit verification')
    const frozen = getCreditMutationErrorMessage(
      {
        response: {
          data: { code: 'CREDIT_CONFIRMATION_FROZEN', message: '' },
        },
      },
      'fb',
      t
    )
    assert.equal(frozen, 'Credit writes are paused until historical confirmation is complete')
  })

  test('无 code 兜底：不露 axios 英文，落回 fallback 键', () => {
    const result = getCreditMutationErrorMessage(
      { response: { data: {} }, isAxiosError: true, message: 'Request failed with status code 409' },
      'Failed to record repayment',
      t
    )
    assert.equal(result, 'Failed to record repayment', 'axios 英文不得作为用户文案')
  })

  // TODO(待 T-009 交付 + 引入 RTL 后启用) —— CP09-02 回款单号必填（完整用例占位）：
  //   import { render, screen, fireEvent, waitFor } from '@testing-library/react'
  //   import { RepaymentDialog } from '../repayment-dialog'
  //   beforeEach：i18n 实例 + sonner toast spy（vi.fn）+ happy-dom matchMedia polyfill
  //   用例 1「空单号提交不发出请求并给字段级错误」：
  //     render(<RepaymentDialog target={targetFixture} onOpenChange={noop} onSuccess={noop} />)
  //     填金额 40 → 点击 Confirm（单号留空）→ 断言 api.post 未被调用；
  //     断言 screen.getByText(/回款单号/i 语义键) 附近出现必填错误提示；
  //   用例 2「64 字符单号通过、65 字符字段级报错」：依次输入 64/65 位单号，断言请求发出/未发出；
  //   用例 3「提交体携带 business_no」：输入单号 R-001+金额 40 → Confirm →
  //     断言 api.post 调用参数 payload = {user_id, amount:40, remark:'', business_no:'R-001'}；
  //
  // TODO(同上) —— CP09-03 错误码映射（完整用例占位）：
  //   前置：mock '@/lib/api' 的 post 按 code reject（保持被测模块真实，仅 mock 网络边界）：
  //     409 CREDIT_BIZNO_CONFLICT → toast「单号已存在且金额不一致」（i18n 键，7 locale 齐全）；
  //     403 CREDIT_NO_ACTIVE_ROUND → toast「当前无未结清授信」；
  //     400 CREDIT_DISPOSAL_EXCEED → 处置弹窗场景「处置金额超过待处理余额」（本文件仅回款，该码归 t009a-disposal-dialog）；
  //     403 CREDIT_CONFIRMATION_FROZEN → 展示服务端 message（兼容「该客户历史待核对」）；
  //   每码断言 toast 恰一次（无双 toast，D-06：请求走 skipErrorHandler 或统一 helper）。
})
