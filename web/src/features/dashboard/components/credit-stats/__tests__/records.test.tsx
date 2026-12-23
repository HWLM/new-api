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
// R-012 合并文件：credit-stats/__tests__/records.test.tsx（原 2 个文件合并；断言原样搬移，未删用例）
// 来源与用例清单：
//   fix-f10-records-pending.test.tsx（4）→ F-10/BUG-016+BUG-017 pending 1e-6 容差、Fully repaid 文案与 7 语
//   t-cr004-records.test.tsx（7）→ CR-004 records-dialog 仅回款 Tab 隐藏 Business No（5）+ disposal-dialog 隐藏源单号（2）
// 合并说明：仅合并公共夹具/helper（happy-dom 全局、dayjs 月份范围、QueryClient 预置、tabButton/loadLocale/waitFor）；
//   原 t-cr004 的 tabButton(doc, label) 统一为 tabButton(label)（内部查 document，行为不变）；断言与条件未改。
//
// 原文件说明（保留）：
// F-10（BUG-016 + BUG-017）独立复验（测试B owner，2026-12-21）：pending 1e-6 容差（残差<=1e-6 显示 0.00、
//   不显示处置按钮；>1e-6 保留按钮）；全额核销/已处置差额统一显示 Fully repaid、不再出现 Fully disposed；
//   Fully repaid / Confirm credit history 七语非空 + static-keys 登记。
// CR-004 前端行为红测契约（测试A owner，2026-12-19）：回款 Records Tab 隐藏 Business No 表头与行值
//   （空态/加载占位 colSpan 对齐 repayment=7、其他=8）；处置弹窗隐藏只读源单号 Field，submit 仍携带
//   business_no=target.business_no。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { after, afterEach, describe, test } from 'node:test'
import { Window } from 'happy-dom'
import { act, type ReactElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { createInstance } from 'i18next'
import { I18nextProvider } from 'react-i18next'
import dayjs from '@/lib/dayjs'
import type { CreditRecordRow, CreditRecordType } from '../types'

const UUID = '550e8400-e29b-41d4-a716-446655440000'
const EN_LOCALE = 'en'

type RecordsSeed = { rows: CreditRecordRow[]; total: number }
const EMPTY_SEED: RecordsSeed = { rows: [], total: 0 }

// 固定行 fixture（来源 t-cr004-records）：四类型各一行，覆盖结清标注/处置凭据号/父记录/处置按钮断言。
const SEED_ROWS: CreditRecordRow[] = [
  {
    id: 1,
    type: 1,
    cycle_no: 1,
    business_no: 'C-1',
    parent_id: 0,
    applied_amount: null,
    settle_key: null,
    pending_amount: 0,
    created_at: 1760000000,
    quota_type: '授信',
    amount: 100,
    remark: '',
  },
  {
    id: 2,
    type: 2,
    cycle_no: 1,
    business_no: UUID,
    parent_id: 0,
    applied_amount: 100,
    settle_key: null,
    pending_amount: 20,
    created_at: 1760000100,
    quota_type: '回款',
    amount: 120,
    remark: '',
  },
  {
    id: 3,
    type: 3,
    cycle_no: 1,
    business_no: null,
    parent_id: 0,
    applied_amount: null,
    settle_key: 1,
    pending_amount: 0,
    created_at: 1760000200,
    quota_type: '结清',
    amount: 0,
    remark: '',
  },
  {
    id: 4,
    type: 4,
    cycle_no: 1,
    business_no: 'D-1',
    parent_id: 2,
    applied_amount: null,
    settle_key: null,
    pending_amount: 0,
    method: '线下退款',
    created_at: 1760000300,
    quota_type: '处置',
    amount: 10,
    remark: '',
  },
]
const SEEDED: RecordsSeed = { rows: SEED_ROWS, total: 4 }

function recentMonthRange(): { start: string; end: string } {
  const now = dayjs()
  return {
    start: now.subtract(1, 'month').format('YYYY-MM'),
    end: now.format('YYYY-MM'),
  }
}

const browser = new Window()
const globals = [
  'window',
  'document',
  'navigator',
  'HTMLElement',
  'Element',
  'Node',
  'IS_REACT_ACT_ENVIRONMENT',
  'requestAnimationFrame',
  'cancelAnimationFrame',
] as const
const originals = globals.map(
  (key) => [key, Object.getOwnPropertyDescriptor(globalThis, key)] as const
)
Object.defineProperties(globalThis, {
  window: { value: browser, configurable: true },
  document: { value: browser.document, configurable: true },
  navigator: { value: browser.navigator, configurable: true },
  HTMLElement: { value: browser.HTMLElement, configurable: true },
  Element: { value: browser.Element, configurable: true },
  Node: { value: browser.Node, configurable: true },
  IS_REACT_ACT_ENVIRONMENT: { value: true, configurable: true },
  // Base UI Dialog 的 useAnimationFrame 需要 rAF（happy-dom Window 未暴露到 globalThis）。
  requestAnimationFrame: {
    value: (callback: FrameRequestCallback) =>
      setTimeout(() => callback(Date.now()), 16) as unknown as number,
    configurable: true,
  },
  cancelAnimationFrame: { value: (id: number) => clearTimeout(id), configurable: true },
})

const { RecordsDialog } = await import('../records-dialog')

function loadLocale(locale: string): Record<string, string> {
  const url = new URL(`../../../../../i18n/locales/${locale}.json`, import.meta.url)
  const data = JSON.parse(readFileSync(url, 'utf8')) as {
    translation?: Record<string, string>
  }
  return data.translation ?? (data as unknown as Record<string, string>)
}

const enDict = loadLocale(EN_LOCALE)
const i18n = createInstance()
await i18n.init({ lng: EN_LOCALE, fallbackLng: EN_LOCALE, resources: { en: { translation: enDict } } })

let root: Root | undefined
let client: QueryClient | undefined
let container: HTMLDivElement | undefined

function unmount(): void {
  if (root) {
    act(() => root?.unmount())
    root = undefined
  }
  container?.remove()
  container = undefined
  client?.clear()
  client = undefined
}

afterEach(async () => {
  unmount()
  // 等待 query notify 完成，避免恢复 globals 后 React 再触 window 引用。
  await new Promise((resolve) => setTimeout(resolve, 0))
})

after(() => {
  browser.happyDOM.abort()
  for (const [key, descriptor] of originals) {
    if (descriptor) Object.defineProperty(globalThis, key, descriptor)
    else Reflect.deleteProperty(globalThis, key)
  }
})

async function waitFor(cond: () => boolean, message: string, timeoutMs = 3000): Promise<void> {
  const start = Date.now()
  while (!cond()) {
    if (Date.now() - start > timeoutMs) throw new Error(`waitFor timeout: ${message}`)
    await new Promise((resolve) => setTimeout(resolve, 10))
  }
}

function tabButton(label: string): HTMLButtonElement {
  const found = [...document.querySelectorAll('button[aria-pressed]')].find(
    (item) => item.textContent?.trim() === label
  ) as HTMLButtonElement | undefined
  assert.ok(found, `Missing tab button: ${label}`)
  return found
}

function tableHeadLabels(doc: Document): string[] {
  return [...doc.querySelectorAll('thead th')].map(
    (th) => th.textContent?.trim() ?? ''
  )
}

function placeholderColSpan(doc: Document): string | null {
  return doc.querySelector('td[colspan]')?.getAttribute('colspan') ?? null
}

// ===== 来源：fix-f10-records-pending.test.tsx =====

function repaymentRow(overrides: Partial<CreditRecordRow> & { id: number; remark: string }): CreditRecordRow {
  return {
    type: 2,
    cycle_no: 1,
    business_no: UUID,
    parent_id: 0,
    applied_amount: 100,
    settle_key: null,
    pending_amount: 0,
    created_at: 1760000100,
    quota_type: '回款',
    amount: 100,
    ...overrides,
  }
}

async function mountRepayment(
  rows: CreditRecordRow[],
  onDisposal: (row: CreditRecordRow, target: { user_id: number; username: string }) => void = () => {}
): Promise<HTMLDivElement> {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  })
  client = queryClient
  const { start, end } = recentMonthRange()
  const seed: Partial<Record<CreditRecordType, RecordsSeed>> = {
    credit: EMPTY_SEED,
    repayment: { rows, total: rows.length },
  }
  for (const [type, data] of Object.entries(seed)) {
    queryClient.setQueryData(['credit-records', 1, type, start, end, 1], data)
  }
  container = document.createElement('div')
  document.body.append(container)
  root = createRoot(container)
  const element: ReactElement = (
    <I18nextProvider i18n={i18n}>
      <QueryClientProvider client={queryClient}>
        <RecordsDialog
          target={{ user_id: 1, username: 'u1' }}
          onOpenChange={() => {}}
          canDisposal
          onDisposal={onDisposal}
        />
      </QueryClientProvider>
    </I18nextProvider>
  )
  await act(async () => {
    root?.render(element)
  })
  await waitFor(() => document.querySelectorAll('thead th').length === 8, 'credit header')
  act(() => {
    tabButton('Repayment Records').click()
  })
  await waitFor(
    () => document.querySelectorAll('tbody tr td').length === rows.length * 7,
    'repayment rows rendered'
  )
  return container
}

function renderedRows(): HTMLTableRowElement[] {
  return [...document.querySelectorAll<HTMLTableRowElement>('tbody tr')]
}

function cells(row: HTMLTableRowElement): string[] {
  return [...row.querySelectorAll('td')].map((cell) => cell.textContent?.trim() ?? '')
}

describe('F-10 pending tolerance and repayment labels (BUG-016 + BUG-017)', () => {
  test('residual pending (2.78e-17 and 9e-7) shows 0.00, no disposal button and no Fully disposed', async () => {
    const rows = [
      repaymentRow({
        id: 11,
        remark: 'residual-278e-17',
        amount: 0.2,
        applied_amount: 0.19999999999999998,
        pending_amount: 2.7755575615628914e-17,
      }),
      repaymentRow({
        id: 12,
        remark: 'residual-9e-7',
        amount: 100,
        applied_amount: 99.9999991,
        pending_amount: 9e-7,
      }),
    ]
    await mountRepayment(rows)
    const rowElements = renderedRows()
    assert.equal(rowElements.length, 2)
    for (const row of rowElements) {
      const text = cells(row)
      assert.equal(text.length, 7)
      assert.equal(text[4], '0.00', 'residual pending must render 0.00')
      assert.equal(row.querySelectorAll('button').length, 0, 'residual row must not render Disposal')
      assert.ok(!row.textContent?.includes('Fully disposed'), 'no Fully disposed')
    }
  })

  test('1e-6 boundary stays residual; >1e-6 keeps Disposal button and two-decimal display', async () => {
    const disposalCalls: Array<{ id: number; userId: number }> = []
    const rows = [
      repaymentRow({ id: 21, remark: 'p-1e-6', amount: 100, applied_amount: 99.999999, pending_amount: 1e-6 }),
      repaymentRow({ id: 22, remark: 'p-1.1e-6', amount: 100, applied_amount: 99.9999989, pending_amount: 1.1e-6 }),
      repaymentRow({ id: 23, remark: 'p-0.005', amount: 100, applied_amount: 99.995, pending_amount: 0.005 }),
      repaymentRow({ id: 24, remark: 'p-11', amount: 100, applied_amount: 89, pending_amount: 11 }),
    ]
    await mountRepayment(rows, (row, target) => {
      disposalCalls.push({ id: row.id, userId: target.user_id })
    })
    const rowElements = renderedRows()
    assert.equal(rowElements.length, 4)

    const boundary = cells(rowElements[0])
    assert.equal(boundary[4], '0.00')
    assert.equal(rowElements[0].querySelectorAll('button').length, 0, 'pending=1e-6 must not show button')

    const above = cells(rowElements[1])
    assert.equal(above[4], '0.00', 'existing two-decimal display boundary retained')
    assert.equal(rowElements[1].querySelectorAll('button').length, 1, 'pending>1e-6 shows Disposal')
    assert.equal(cells(rowElements[2])[4], '0.01')
    assert.equal(rowElements[2].querySelectorAll('button').length, 1)
    assert.equal(cells(rowElements[3])[4], '11.00')
    assert.equal(rowElements[3].querySelectorAll('button').length, 1)

    await act(async () => {
      rowElements[1].querySelector<HTMLButtonElement>('button')?.click()
    })
    assert.deepEqual(disposalCalls, [{ id: 22, userId: 1 }])
  })

  test('full repayment, disposed-difference and historical full rows unify on Fully repaid; never Fully disposed', async () => {
    const rows = [
      repaymentRow({ id: 31, remark: 'full', amount: 100, applied_amount: 100, pending_amount: 0 }),
      repaymentRow({ id: 32, remark: 'disposed-diff', amount: 100, applied_amount: 79, pending_amount: 0 }),
      repaymentRow({ id: 33, remark: 'history', amount: 100, applied_amount: null, pending_amount: 0 }),
      repaymentRow({ id: 34, remark: 'zero-applied', amount: 100, applied_amount: 0, pending_amount: 0 }),
    ]
    await mountRepayment(rows)
    const rowElements = renderedRows()
    assert.equal(rowElements.length, 4)
    for (const row of rowElements) {
      assert.equal(row.querySelectorAll('button').length, 0, 'no Disposal button on pending=0 rows')
      assert.ok(!row.textContent?.includes('Fully disposed'), 'Fully disposed must never render')
    }
    for (const row of rowElements.slice(0, 3)) {
      assert.ok(row.textContent?.includes('Fully repaid'), 'applied>0 and pending=0 must show Fully repaid')
    }
    assert.ok(!rowElements[3].textContent?.includes('Fully repaid'), 'applied=0 must not claim Fully repaid')
  })

  test('Fully repaid and Confirm credit history exist in all 7 locales and static-keys; component no longer uses Fully disposed', () => {
    const expectedRepaid: Record<string, string> = {
      en: 'Fully repaid',
      zh: '已全额核销',
      'zh-TW': '已全額核銷',
      fr: 'Entièrement remboursé',
      ja: '全額返済済み',
      ru: 'Погашено полностью',
      vi: 'Đã hoàn trả toàn bộ',
    }
    const expectedHistory: Record<string, string> = {
      en: 'Confirm credit history',
      zh: '确认授信历史',
      'zh-TW': '確認授信歷史',
      fr: "Confirmer l'historique du crédit",
      ja: '信用履歴を確認',
      ru: 'Подтвердить историю кредита',
      vi: 'Xác nhận lịch sử tín dụng',
    }
    for (const locale of ['en', 'zh', 'zh-TW', 'fr', 'ja', 'ru', 'vi']) {
      const dict = loadLocale(locale)
      assert.equal(dict['Fully repaid'], expectedRepaid[locale], `${locale} Fully repaid`)
      assert.equal(
        dict['Confirm credit history'],
        expectedHistory[locale],
        `${locale} Confirm credit history`
      )
      assert.ok(dict['Fully disposed'], `${locale} legacy Fully disposed key preserved`)
    }

    const staticKeys = readFileSync(
      new URL('../../../../../i18n/static-keys.ts', import.meta.url),
      'utf8'
    )
    assert.ok(staticKeys.includes("'Fully repaid'"))
    assert.ok(staticKeys.includes("'Confirm credit history'"))
    assert.ok(staticKeys.includes("'Fully disposed'"))

    const componentSource = readFileSync(
      new URL('../records-dialog.tsx', import.meta.url),
      'utf8'
    )
    assert.ok(componentSource.includes("t('Fully repaid')"))
    assert.ok(componentSource.includes('pendingTolerance = 1e-6'))
    assert.ok(!componentSource.includes('Fully disposed'), 'records dialog must not render Fully disposed')
  })
})

// ===== 来源：t-cr004-records.test.tsx =====
// 网络数据经 QueryClient 预置缓存注入（staleTime Infinity）：不 mock 任何模块。
// queryKey 与 RecordsDialog 内部一致：['credit-records', user_id, recordType, start, end, page]。

async function mount(
  element: ReactElement,
  seed: Partial<Record<CreditRecordType, RecordsSeed>>
): Promise<HTMLDivElement> {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  })
  client = queryClient
  // 预置缓存：queryKey 与 RecordsDialog 内部完全一致（['credit-records', user_id, type, start, end, page]，
  // user_id=1、page=1）；staleTime Infinity → 切 Tab 直接用缓存、不触发网络。
  const { start, end } = recentMonthRange()
  for (const [type, data] of Object.entries(seed)) {
    queryClient.setQueryData(['credit-records', 1, type, start, end, 1], data)
  }
  container = document.createElement('div')
  document.body.append(container)
  root = createRoot(container)
  await act(async () => {
    root?.render(
      <I18nextProvider i18n={i18n}>
        <QueryClientProvider client={queryClient}>{element}</QueryClientProvider>
      </I18nextProvider>
    )
  })
  return container
}

describe('CR-004 records dialog: Business No hidden only on Repayment Records tab', () => {
  test('default credit tab keeps 8-column header with Business No and colSpan=8 placeholder', async () => {
    await mount(
      <RecordsDialog
        target={{ user_id: 1, username: 'u1' }}
        onOpenChange={() => {}}
        canDisposal
        onDisposal={() => {}}
      />,
      { credit: EMPTY_SEED }
    )
    await waitFor(
      () => document.querySelectorAll('thead th').length === 8,
      'credit tab header rendered'
    )
    const labels = tableHeadLabels(document)
    assert.ok(labels.includes('Business No'), 'credit tab header contains Business No')
    await waitFor(() => placeholderColSpan(document) === '8', 'credit empty colSpan=8')
  })

  test('repayment tab hides the Business No header and the UUID row value; 7 cells per row', async () => {
    await mount(
      <RecordsDialog
        target={{ user_id: 1, username: 'u1' }}
        onOpenChange={() => {}}
        canDisposal
        onDisposal={() => {}}
      />,
      { credit: EMPTY_SEED, repayment: SEEDED }
    )
    await waitFor(() => document.querySelectorAll('thead th').length === 8, 'initial header')
    act(() => {
      tabButton('Repayment Records').click()
    })
    // 表头不依赖查询：点击后同步重渲染（实现前恒 8=必红，实现后 7=绿）。
    assert.equal(document.querySelectorAll('thead th').length, 7, 'repayment tab header shrinks to 7')
    const labels = tableHeadLabels(document)
    assert.ok(!labels.includes('Business No'), 'repayment tab has no Business No header')
    await waitFor(
      () => document.querySelectorAll('tbody tr td').length === SEED_ROWS.length * 7,
      'repayment rows render 7 cells',
      1500
    )
    assert.ok(!document.body.textContent?.includes(UUID), 'UUID business_no value not rendered')
    assert.ok(document.body.textContent?.includes('Disposal'), 'pending>0 row keeps Disposal button')
  })

  test('settlement tab keeps 8-column header and the (Settlement) marker', async () => {
    await mount(
      <RecordsDialog
        target={{ user_id: 1, username: 'u1' }}
        onOpenChange={() => {}}
        canDisposal
        onDisposal={() => {}}
      />,
      { credit: EMPTY_SEED, settle: SEEDED }
    )
    await waitFor(() => document.querySelectorAll('thead th').length === 8, 'initial header')
    act(() => {
      tabButton('Settlement').click()
    })
    await waitFor(
      () => document.querySelectorAll('tbody tr td').length === SEED_ROWS.length * 8,
      'settlement rows render'
    )
    const labels = tableHeadLabels(document)
    assert.ok(labels.includes('Business No'), 'settlement tab keeps Business No header')
    assert.ok(
      document.body.textContent?.includes(' (Settlement)'),
      'settle row keeps (Settlement) marker'
    )
  })

  test('disposal tab keeps 8-column header, voucher no value and parent record', async () => {
    await mount(
      <RecordsDialog
        target={{ user_id: 1, username: 'u1' }}
        onOpenChange={() => {}}
        canDisposal
        onDisposal={() => {}}
      />,
      { credit: EMPTY_SEED, disposal: SEEDED }
    )
    await waitFor(() => document.querySelectorAll('thead th').length === 8, 'initial header')
    act(() => {
      tabButton('Disposal').click()
    })
    await waitFor(
      () => document.querySelectorAll('tbody tr td').length === SEED_ROWS.length * 8,
      'disposal rows render'
    )
    const labels = tableHeadLabels(document)
    assert.ok(labels.includes('Business No'), 'disposal tab keeps Business No header')
    assert.ok(document.body.textContent?.includes('D-1'), 'disposal voucher no value kept')
    assert.ok(document.body.textContent?.includes('2'), 'parent record column kept (parent_id=2)')
  })

  test('repayment tab empty state aligns colSpan=7', async () => {
    await mount(
      <RecordsDialog
        target={{ user_id: 1, username: 'u1' }}
        onOpenChange={() => {}}
        canDisposal
        onDisposal={() => {}}
      />,
      { credit: EMPTY_SEED, repayment: EMPTY_SEED }
    )
    await waitFor(() => placeholderColSpan(document) === '8', 'credit empty colSpan=8 first')
    act(() => {
      tabButton('Repayment Records').click()
    })
    // 占位行在 isLoading 期间即渲染（不依赖查询完成）：实现前恒 8=必红，实现后 7=绿。
    assert.equal(placeholderColSpan(document), '7', 'repayment empty colSpan=7')
  })
})

describe('CR-004 disposal dialog: read-only source Business No hidden', () => {
  // radix Dialog 的 focus trap 在 happy-dom 下会无限递归（环境限制）——按派工「或静态断言」
  // 改用源码级静态断言：实现前源码含 id='disposal-business-no'（必红），实现后删除（转绿）。
  const disposalSrc = readFileSync(new URL('../disposal-dialog.tsx', import.meta.url), 'utf8')

  test('no disposal-business-no input/label remains in source; voucher input kept', () => {
    assert.ok(
      !disposalSrc.includes("id='disposal-business-no'"),
      'source business no input must be removed'
    )
    assert.ok(
      !disposalSrc.includes("htmlFor='disposal-business-no'"),
      'source business no label must be removed'
    )
    assert.ok(disposalSrc.includes("id='disposal-no'"), 'Disposal Voucher No input kept')
  })

  test('submit payload still carries business_no=target.business_no', () => {
    assert.ok(
      disposalSrc.includes('business_no: target.business_no'),
      'submit keeps source business_no from target'
    )
  })
})
