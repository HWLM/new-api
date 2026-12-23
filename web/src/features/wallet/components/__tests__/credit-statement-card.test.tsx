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
// T-044 R-005 钱包页「授信账期」只读卡片前端红测（测试B owner，2026-12-22）。
// 契约依据：TASKS-授信.md「技术负责人 · R-005 客户自助账期拆解」：
//   - GET /api/user/credit/statement（UserAuth，无任何参数/user_id，仅本人）；前端不传 user_id。
//   - 响应 {current: {cycle_no, credit, repayment, outstanding} | null,
//           history: [{cycle_no, credit, repayment, outstanding, settled}], has_any}。
//   - 钱包页展示当前账期（授信/已回款/剩余）+ 历史账期每轮汇总（轮次/结清状态/三值）；只读无操作；
//     两档空态（从未授信 has_any=false；有授信但无进行中轮 current=null 且历史保留）；
//     失败态明确告警且不得展示空态/金额；7 语 i18n + static-keys。
// 预期红基线：实现（组件/钱包页挂载/文案键）未落盘前，本文件 import 组件/渲染断言必红。
// 口径：node:test + happy-dom + react-dom/client 渲染真实组件，网络经 axios adapter 捕获
// GET /api/user/credit/statement（不 mock 被测模块）。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { after, afterEach, describe, test } from 'node:test'
import type { AxiosAdapter } from 'axios'
import { Window } from 'happy-dom'
import type { Root } from 'react-dom/client'

const domWindow = new Window()
const domGlobals = [
  'window',
  'document',
  'navigator',
  'HTMLElement',
  'HTMLInputElement',
  'HTMLTextAreaElement',
  'HTMLButtonElement',
  'SVGElement',
  'Node',
  'Element',
  'Event',
  'CustomEvent',
  'MutationObserver',
  'requestAnimationFrame',
  'cancelAnimationFrame',
  'getComputedStyle',
  'IS_REACT_ACT_ENVIRONMENT',
] as const
const originals = domGlobals.map(
  (key) => [key, Object.getOwnPropertyDescriptor(globalThis, key)] as const
)
for (const key of domGlobals) {
  let value: unknown
  if (key === 'IS_REACT_ACT_ENVIRONMENT') {
    value = true
  } else if (key === 'requestAnimationFrame') {
    value = (callback: FrameRequestCallback) =>
      setTimeout(() => callback(Date.now()), 16) as unknown as number
  } else if (key === 'cancelAnimationFrame') {
    value = (id: number) => clearTimeout(id)
  } else {
    value = (domWindow as unknown as Record<string, unknown>)[key]
  }
  Object.defineProperty(globalThis, key, {
    configurable: true,
    value,
  })
}

// React DOM 依赖导入时的 DOM 全局，必须在 happy-dom 全局就位后再动态导入。
const { act, createElement } = await import('react')
const { createRoot } = await import('react-dom/client')
const { createInstance } = await import('i18next')
const { I18nextProvider } = await import('react-i18next')
const { api } = await import('../../../../lib/api')
const { CreditStatementCard } = await import('../credit-statement-card')

const LOCALES = ['en', 'zh', 'zh-TW', 'fr', 'ja', 'ru', 'vi'] as const

// R-005 新增文案键（账期卡片专用；7 语 + static-keys 登记）。
const R005_NEW_KEYS = [
  'Credit Statement',
  'Current credit period',
  'Credit history',
  'Round {{cycle}}',
  'In progress',
  'You have no credit records yet',
  'Failed to load credit statement',
] as const

// 组件实际使用的全部文案键（含既有复用键），7 语都必须存在且非空。
const CARD_KEYS = [
  'Credit Statement',
  'Current credit period',
  'Credit history',
  'Round {{cycle}}',
  'No active credit round',
  'Settlement',
  'In progress',
  'You have no credit records yet',
  'Failed to load credit statement',
  'Total Credit',
  'Total Repayment',
  'Outstanding',
] as const

// R-007 B4 新增空态文案键（仅 cycle_no=0 历史数据 → has_any=true 且过滤后无账期轮）。
const R007_EMPTY_HISTORY_KEY = 'Credit history pending confirmation'

function loadLocale(locale: string): Record<string, string> {
  const url = new URL(
    `../../../../i18n/locales/${locale}.json`,
    import.meta.url
  )
  const data = JSON.parse(readFileSync(url, 'utf8')) as {
    translation?: Record<string, string>
  }
  return data.translation ?? (data as unknown as Record<string, string>)
}

function loadStaticKeys(): string {
  const url = new URL('../../../../i18n/static-keys.ts', import.meta.url)
  return readFileSync(url, 'utf8')
}

const enDict = loadLocale('en')
const i18n = createInstance()
await i18n.init({
  lng: 'en',
  fallbackLng: 'en',
  resources: { en: { translation: enDict } },
})

interface StatementCycle {
  cycle_no: number
  credit: number
  repayment: number
  outstanding: number
}

interface StatementHistoryItem extends StatementCycle {
  settled: boolean
}

interface StatementData {
  current: StatementCycle | null
  history: StatementHistoryItem[]
  has_any: boolean
}

interface StatementResponseBody {
  success: boolean
  message?: string
  data?: StatementData
}

interface CapturedRequest {
  method: string
  url: string
  params: unknown
  data: unknown
}

const FULL_STATEMENT: StatementData = {
  current: { cycle_no: 3, credit: 521, repayment: 123, outstanding: 398 },
  history: [
    { cycle_no: 1, credit: 311, repayment: 311, outstanding: 0, settled: true },
    { cycle_no: 2, credit: 407, repayment: 407, outstanding: 0, settled: true },
    {
      cycle_no: 3,
      credit: 521,
      repayment: 123,
      outstanding: 398,
      settled: false,
    },
  ],
  has_any: true,
}

const SETTLED_STATEMENT: StatementData = {
  current: null,
  history: [
    { cycle_no: 1, credit: 311, repayment: 311, outstanding: 0, settled: true },
    { cycle_no: 2, credit: 407, repayment: 407, outstanding: 0, settled: true },
  ],
  has_any: true,
}

const EMPTY_STATEMENT: StatementData = {
  current: null,
  history: [],
  has_any: false,
}

type MockMode = 'success' | 'business-failure' | 'network-error' | 'deferred'

const originalAdapter = api.defaults.adapter
const capturedRequests: CapturedRequest[] = []
let mockMode: MockMode = 'success'
let mockData: StatementData = FULL_STATEMENT
let pendingResolver: ((payload: StatementResponseBody) => void) | undefined

function installAdapter(): void {
  const adapter: AxiosAdapter = async (config) => {
    const method = (config.method ?? '').toLowerCase()
    capturedRequests.push({
      method,
      url: config.url ?? '',
      params: config.params,
      data: config.data,
    })
    if (method !== 'get' || config.url !== '/api/user/credit/statement') {
      throw new Error(`Unexpected request: ${method} ${config.url}`)
    }
    if (mockMode === 'network-error') {
      throw new Error('Network Error')
    }
    if (mockMode === 'deferred') {
      const payload = await new Promise<StatementResponseBody>((resolve) => {
        pendingResolver = resolve
      })
      return {
        data: payload,
        status: 200,
        statusText: 'OK',
        headers: {},
        config,
      }
    }
    if (mockMode === 'business-failure') {
      return {
        data: { success: false, message: 'forbidden' },
        status: 200,
        statusText: 'OK',
        headers: {},
        config,
      }
    }
    return {
      data: { success: true, message: '', data: mockData },
      status: 200,
      statusText: 'OK',
      headers: {},
      config,
    }
  }
  api.defaults.adapter = adapter
}

let root: Root | undefined
let container: HTMLDivElement | undefined

function unmount(): void {
  if (root) {
    act(() => root?.unmount())
    root = undefined
  }
  container?.remove()
  container = undefined
}

afterEach(async () => {
  unmount()
  capturedRequests.length = 0
  pendingResolver = undefined
  mockMode = 'success'
  mockData = FULL_STATEMENT
  api.defaults.adapter = originalAdapter
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
})

after(() => {
  domWindow.happyDOM.abort()
  for (const [key, descriptor] of originals) {
    if (descriptor === undefined) {
      delete (globalThis as unknown as Record<string, unknown>)[key]
    } else {
      Object.defineProperty(globalThis, key, descriptor)
    }
  }
})

async function waitFor(
  condition: () => boolean,
  message: string,
  timeoutMs = 3000
): Promise<void> {
  const start = Date.now()
  while (!condition()) {
    if (Date.now() - start > timeoutMs) {
      throw new Error(`waitFor timeout: ${message}`)
    }
    await new Promise((resolve) => setTimeout(resolve, 10))
  }
}

async function mountCard(): Promise<void> {
  installAdapter()
  container = document.createElement('div')
  document.body.append(container)
  root = createRoot(container)
  await act(async () => {
    root?.render(
      createElement(
        I18nextProvider,
        { i18n },
        createElement(CreditStatementCard)
      )
    )
  })
}

function bodyText(): string {
  return document.body.textContent ?? ''
}

function alertText(): string {
  return document.querySelector('[role="alert"]')?.textContent?.trim() ?? ''
}

// 统计独立数值出现的次数（允许 ¥/$ 前缀、两位小数、千分位等展示格式差异）。
function countNumber(text: string, value: number): number {
  const pattern = new RegExp(`(?<!\\d)${value}(?!\\d)`, 'g')
  return text.match(pattern)?.length ?? 0
}

function countText(text: string, needle: string): number {
  return text.split(needle).length - 1
}

function assertNoStatementData(text: string): void {
  for (const value of [521, 123, 398, 311, 407]) {
    assert.equal(
      countNumber(text, value),
      0,
      `失败/加载态不得展示账期金额 ${value}，实际文本：${text}`
    )
  }
  assert.ok(!text.includes('Round 1'), '失败/加载态不得展示历史轮次')
  assert.ok(!text.includes('Round 3'), '失败/加载态不得展示当前轮次')
  assert.ok(!text.includes('Current credit period'), '不得展示当前账期区块')
  assert.ok(!text.includes('Credit history'), '不得展示历史账期区块')
  assert.ok(
    !text.includes('You have no credit records yet'),
    '失败/加载态不得误显示「无授信」空态'
  )
  assert.ok(
    !text.includes('No active credit round'),
    '失败/加载态不得误显示「无进行中轮」空态'
  )
  assert.ok(
    !text.includes('Settlement') && !text.includes('In progress'),
    '失败/加载态不得展示轮次状态标签'
  )
}

describe('R-005 钱包页授信账期卡片：当前账期 + 历史每轮汇总', () => {
  test('R005-01 当前账期三值与历史每轮三值/轮次/结清标签渲染；只发一次无参数 GET /api/user/credit/statement', async () => {
    mockMode = 'success'
    mockData = FULL_STATEMENT
    await mountCard()
    await waitFor(() => capturedRequests.length === 1, 'GET 已发出')
    await waitFor(() => bodyText().includes('Round 3'), '账期数据已渲染')

    assert.equal(capturedRequests.length, 1, '挂载后只应请求一次本人账期接口')
    assert.equal(capturedRequests[0].method, 'get')
    assert.equal(capturedRequests[0].url, '/api/user/credit/statement')
    assert.equal(
      capturedRequests[0].params,
      undefined,
      '前端不得向接口传递任何参数（不受理 user_id）'
    )
    assert.equal(
      capturedRequests[0].data,
      undefined,
      'GET 账期接口不得发送请求体（无 user_id 注入面）'
    )

    const text = bodyText()
    for (const label of [
      'Current credit period',
      'Credit history',
      'Total Credit',
      'Total Repayment',
      'Outstanding',
    ]) {
      assert.ok(text.includes(label), `应渲染文案「${label}」，实际文本：${text}`)
    }

    // 当前账期三值：历史含当前轮（history 全部轮），故当前轮三值至少出现 2 次
    // （当前账期卡片 + 历史 cycle3 行），保证当前账期区块真实渲染而非仅历史列表。
    assert.ok(
      countNumber(text, 521) >= 2,
      `应渲染当前授信 521（当前+历史含当前轮），实际出现 ${countNumber(text, 521)} 次`
    )
    assert.ok(
      countNumber(text, 123) >= 2,
      `应渲染当前已回款 123，实际出现 ${countNumber(text, 123)} 次`
    )
    assert.ok(
      countNumber(text, 398) >= 2,
      `应渲染当前剩余 398，实际出现 ${countNumber(text, 398)} 次`
    )

    // 历史轮次与各轮三值：cycle1（311/311/0）、cycle2（407/407/0）
    assert.ok(text.includes('Round 1'), '历史应展示第 1 期')
    assert.ok(text.includes('Round 2'), '历史应展示第 2 期')
    assert.ok(text.includes('Round 3'), '历史应展示第 3 期（含当前轮）')
    assert.ok(countNumber(text, 311) >= 1, '历史第 1 期应展示 311')
    assert.ok(countNumber(text, 407) >= 1, '历史第 2 期应展示 407')

    // 结清标签：cycle1/cycle2 已结清各 1 个，cycle3 进行中 1 个。
    assert.equal(
      countText(text, 'Settlement'),
      2,
      `已结清轮应各展示 1 个 Settlement 标签，实际 ${countText(text, 'Settlement')} 次`
    )
    assert.equal(
      countText(text, 'In progress'),
      1,
      `进行中轮应展示 1 个 In progress 标签，实际 ${countText(text, 'In progress')} 次`
    )
    assert.equal(alertText(), '', '成功响应不得展示错误告警')
    assert.ok(
      !text.includes('You have no credit records yet'),
      '有授信记录时不得显示无授信空态'
    )
    assert.ok(
      !text.includes('No active credit round'),
      '存在进行中轮时不得显示无进行中轮空态'
    )

    const controls = container?.querySelectorAll(
      'button, a, input, select, textarea, [role="button"], [role="link"]'
    )
    assert.equal(
      controls?.length ?? 0,
      0,
      '账期卡片必须只读，不得渲染任何操作按钮/链接/输入控件'
    )
  })

  test('R005-02 有授信但当前已结清：current=null 显示无进行中轮，历史轮次与结清标签保留', async () => {
    mockMode = 'success'
    mockData = SETTLED_STATEMENT
    await mountCard()
    await waitFor(() => bodyText().includes('Round 1'), '已结清历史已渲染')

    const text = bodyText()
    assert.ok(
      text.includes('No active credit round'),
      `无进行中轮应显示空态提示，实际文本：${text}`
    )
    assert.ok(text.includes('Round 1'), '已结清历史第 1 期仍应保留')
    assert.ok(text.includes('Round 2'), '已结清历史第 2 期仍应保留')
    assert.equal(
      countText(text, 'Settlement'),
      2,
      '两轮均已结清，应各展示 Settlement 标签'
    )
    assert.equal(
      countText(text, 'In progress'),
      0,
      '无进行中轮时不得出现 In progress 标签'
    )
    assert.ok(countNumber(text, 311) >= 1, '已结清第 1 期金额应保留展示')
    assert.ok(countNumber(text, 407) >= 1, '已结清第 2 期金额应保留展示')
    assert.ok(
      !text.includes('You have no credit records yet'),
      '有授信记录（仅全部结清）不得误显示无授信空态'
    )
    assert.equal(alertText(), '', '成功响应不得展示错误告警')
  })

  test('R005-10 超回未结清轮不进当前账期（current=null）但保留在历史：outstanding=0、历史轮显示 Settlement（R-006 #6）', async () => {
    mockMode = 'success'
    mockData = {
      current: null,
      history: [
        { cycle_no: 1, credit: 311, repayment: 311, outstanding: 0, settled: true },
        { cycle_no: 2, credit: 420, repayment: 500, outstanding: 0, settled: false },
      ],
      has_any: true,
    }
    await mountCard()
    await waitFor(() => bodyText().includes('Round 2'), '超回历史轮已渲染')

    const text = bodyText()
    assert.ok(
      text.includes('No active credit round'),
      '超回未结清轮不进当前账期，应显示无进行中轮'
    )
    assert.ok(text.includes('Round 2'), '超回轮仍须保留在历史账期')
    assert.equal(
      countText(text, 'Settlement'),
      2,
      `无当前轮时：第 1 期已结清与第 2 期超回轮（非当前轮）均显示 Settlement，实际 Settlement=${countText(text, 'Settlement')}`
    )
    assert.equal(
      countText(text, 'In progress'),
      0,
      `无当前轮时不得出现 In progress（超回轮不再显示进行中），实际 In progress=${countText(text, 'In progress')}`
    )
    assert.ok(countNumber(text, 420) >= 1, '超回轮授信 420 应展示')
    assert.ok(countNumber(text, 500) >= 1, '超回轮回款 500 应展示')
    assert.ok(countNumber(text, 0) >= 1, '超回轮剩余应展示 0（不显示负数）')
    assert.ok(
      !text.includes('You have no credit records yet'),
      '有授信记录不得误显示无授信空态'
    )
    assert.equal(alertText(), '', '成功响应不得展示错误告警')
  })

  test('R005-11 仅当前轮（current.cycle_no）显示 In progress，其余未结清历史轮显示 Settlement', async () => {
    mockMode = 'success'
    mockData = {
      current: { cycle_no: 3, credit: 521, repayment: 123, outstanding: 398 },
      history: [
        { cycle_no: 1, credit: 311, repayment: 311, outstanding: 0, settled: true },
        { cycle_no: 2, credit: 407, repayment: 200, outstanding: 207, settled: false },
        { cycle_no: 3, credit: 521, repayment: 123, outstanding: 398, settled: false },
      ],
      has_any: true,
    }
    await mountCard()
    await waitFor(() => bodyText().includes('Round 3'), '当前轮历史已渲染')

    const text = bodyText()
    assert.ok(text.includes('Round 1') && text.includes('Round 2') && text.includes('Round 3'))
    assert.equal(
      countText(text, 'In progress'),
      1,
      '仅当前轮 cycle3 显示 In progress；cycle2 虽 settled=false 但非当前轮，应显示 Settlement'
    )
    assert.equal(
      countText(text, 'Settlement'),
      2,
      'cycle1（已结清）与 cycle2（非当前未结清历史轮）均应显示 Settlement'
    )
    assert.ok(countNumber(text, 521) >= 2, '当前轮三值应渲染（当前+历史 cycle3）')
    assert.ok(countNumber(text, 123) >= 2, '当前轮已回款应渲染')
    assert.ok(countNumber(text, 398) >= 2, '当前轮剩余应渲染')
    assert.ok(countNumber(text, 407) >= 1 && countNumber(text, 200) >= 1 && countNumber(text, 207) >= 1, '非当前历史轮三值应渲染')
    assert.ok(!text.includes('No active credit round'), '存在当前轮时不得显示无进行中轮')
    assert.equal(alertText(), '', '成功响应不得展示错误告警')
  })

  test('R005-12 cycle_no=0 不渲染（前端防御过滤；后端 history 亦过滤 cycle_no=0）', async () => {
    mockMode = 'success'
    mockData = {
      current: { cycle_no: 2, credit: 521, repayment: 123, outstanding: 398 },
      history: [
        { cycle_no: 0, credit: 999, repayment: 0, outstanding: 999, settled: false },
        { cycle_no: 1, credit: 311, repayment: 311, outstanding: 0, settled: true },
        { cycle_no: 2, credit: 521, repayment: 123, outstanding: 398, settled: false },
      ],
      has_any: true,
    }
    await mountCard()
    await waitFor(() => bodyText().includes('Round 2'), '历史已渲染')

    const text = bodyText()
    assert.ok(!text.includes('Round 0'), 'cycle_no=0 不得出现在账期卡片中')
    assert.equal(countNumber(text, 999), 0, 'cycle_no=0 的金额不得渲染')
    assert.ok(text.includes('Round 1') && text.includes('Round 2'), '正常 cycle1/2 应保留')
    assert.equal(countText(text, 'Settlement'), 1, 'cycle1 已结清显示 Settlement')
    assert.equal(countText(text, 'In progress'), 1, '仅当前轮 cycle2 显示 In progress')
    assert.equal(alertText(), '', '成功响应不得展示错误告警')
  })

  test('R005-03 从未授信：has_any=false 显示明确空态，不显示无进行中轮/历史/错误', async () => {
    mockMode = 'success'
    mockData = EMPTY_STATEMENT
    await mountCard()
    await waitFor(
      () => bodyText().includes('You have no credit records yet'),
      '未授信空态已渲染'
    )

    const text = bodyText()
    assert.ok(
      text.includes('Credit Statement'),
      '空态仍应显示授信账期卡片标题'
    )
    assert.ok(
      text.includes('You have no credit records yet'),
      '从未授信应显示明确空态文案'
    )
    assert.ok(
      !text.includes('No active credit round'),
      '从未授信与「无进行中轮」是两档空态，不得混淆'
    )
    assert.ok(!text.includes('Round 1'), '从未授信不得渲染历史轮次')
    assert.equal(alertText(), '', '未授信空态不是错误态，不得显示告警')
    for (const value of [521, 123, 398, 311, 407]) {
      assert.equal(
        countNumber(text, value),
        0,
        `空态不得展示金额 ${value}`
      )
    }
    assert.ok(
      !text.includes('Settlement') && !text.includes('In progress'),
      '空态不得展示轮次状态标签'
    )
  })

  test('R005-04 加载中不误显示空态/错误/金额，完成后正常渲染', async () => {
    mockMode = 'deferred'
    await mountCard()
    await waitFor(() => capturedRequests.length === 1, 'GET 已发出')

    const loadingText = bodyText()
    assertNoStatementData(loadingText)
    assert.equal(alertText(), '', '加载中不得显示错误告警')

    assert.ok(pendingResolver, '应挂起 GET 请求等待响应')
    await act(async () => {
      pendingResolver?.({
        success: true,
        message: '',
        data: FULL_STATEMENT,
      })
      await new Promise((resolve) => setTimeout(resolve, 0))
    })
    await waitFor(() => bodyText().includes('Round 3'), '响应后正常渲染')
    assert.ok(
      countNumber(bodyText(), 521) >= 2,
      '加载完成后当前账期三值应正常渲染'
    )
    assert.ok(
      !bodyText().includes('You have no credit records yet'),
      '加载完成后不得误显示空态'
    )
    assert.equal(alertText(), '', '加载成功不得显示错误告警')
  })

  test('R005-05 业务失败（success:false）：失败告警且不误放行空态/金额', async () => {
    mockMode = 'business-failure'
    await mountCard()
    await waitFor(() => alertText().length > 0, '失败告警已渲染')

    assert.ok(
      alertText().includes('Failed to load credit statement'),
      `失败态应给出加载失败告警，实际：${alertText()}`
    )
    assertNoStatementData(bodyText())
  })

  test('R005-06 网络失败：失败告警且不误放行空态/金额', async () => {
    mockMode = 'network-error'
    await mountCard()
    await waitFor(() => alertText().length > 0, '网络失败告警已渲染')

    assert.ok(
      alertText().includes('Failed to load credit statement'),
      `网络失败应给出加载失败告警，实际：${alertText()}`
    )
    assertNoStatementData(bodyText())
  })

  test('R005-07 i18n：R-005 新增文案键在 7 语非空且已译（非英文原样），并登记 static-keys', () => {
    const staticKeys = loadStaticKeys()
    for (const locale of LOCALES) {
      const dict = loadLocale(locale)
      for (const key of R005_NEW_KEYS) {
        assert.ok(
          Object.hasOwn(dict, key),
          `${locale} 缺少 R-005 文案键「${key}」`
        )
        const value = dict[key]
        assert.ok(
          typeof value === 'string' && value.trim().length > 0,
          `${locale} 的「${key}」译文为空`
        )
        if (locale !== 'en') {
          assert.notEqual(
            value,
            key,
            `${locale} 的「${key}」仍为英文原样，未翻译`
          )
        }
      }
    }
    for (const key of R005_NEW_KEYS) {
      assert.ok(
        staticKeys.includes(key),
        `static-keys.ts 未登记 R-005 文案键「${key}」`
      )
    }
  })

  test('R005-08 i18n：卡片使用的全部文案键在 7 语存在且非空', () => {
    const missing: string[] = []
    const empty: string[] = []
    for (const locale of LOCALES) {
      const dict = loadLocale(locale)
      for (const key of CARD_KEYS) {
        if (!Object.hasOwn(dict, key)) {
          missing.push(`${locale}:${key}`)
        } else if (
          typeof dict[key] !== 'string' ||
          dict[key].trim().length === 0
        ) {
          empty.push(`${locale}:${key}`)
        }
      }
    }
    assert.deepEqual(missing, [], `缺失文案键：${missing.join(', ')}`)
    assert.deepEqual(empty, [], `空译文：${empty.join(', ')}`)
  })

  test('R005-09 钱包页挂载：wallet/index.tsx 引入并渲染 CreditStatementCard', () => {
    const walletSource = readFileSync(
      new URL('../../index.tsx', import.meta.url),
      'utf8'
    )
    assert.ok(
      walletSource.includes('credit-statement-card'),
      '钱包页 index.tsx 应引入 credit-statement-card 组件'
    )
    assert.match(
      walletSource,
      /<CreditStatementCard\b/,
      '钱包页 index.tsx 应渲染 <CreditStatementCard />（只读账期卡片）'
    )
  })
})

describe('R-007 B4 仅有 cycle_no=0 历史数据时的明确空态文案', () => {
  test('R007B4-01 has_any=true、history=[]（仅 cycle0 已被后端过滤）：历史区块显示明确空态文案，不误显示无授信/金额/告警', async () => {
    mockMode = 'success'
    mockData = { current: null, history: [], has_any: true }
    await mountCard()
    await waitFor(
      () => bodyText().includes(R007_EMPTY_HISTORY_KEY),
      'B4 空态文案已渲染'
    )

    const text = bodyText()
    assert.ok(
      text.includes('Credit Statement'),
      '空态仍应显示授信账期卡片标题'
    )
    assert.ok(
      text.includes('Credit history'),
      '历史账期区块标题仍应显示'
    )
    assert.ok(
      text.includes(R007_EMPTY_HISTORY_KEY),
      `仅有 cycle_no=0 历史数据时应显示明确空态文案「${R007_EMPTY_HISTORY_KEY}」，实际文本：${text}`
    )
    assert.ok(
      !text.includes('You have no credit records yet'),
      '有授信记录（has_any=true）不得误显示「从未授信」空态'
    )
    assert.ok(!text.includes('Round 0'), 'cycle_no=0 不得渲染轮次')
    assert.equal(countText(text, 'Settlement'), 0, '无账期轮不得显示 Settlement')
    assert.equal(countText(text, 'In progress'), 0, '无账期轮不得显示 In progress')
    assert.equal(alertText(), '', '空态不是错误态，不得显示告警')
  })

  test('R007B4-02 has_any=true、history 仅含 cycle_no=0（前端过滤后为空）：同样显示 B4 空态，cycle0 金额不得渲染', async () => {
    mockMode = 'success'
    mockData = {
      current: null,
      history: [
        { cycle_no: 0, credit: 999, repayment: 0, outstanding: 999, settled: false },
      ],
      has_any: true,
    }
    await mountCard()
    await waitFor(
      () => bodyText().includes(R007_EMPTY_HISTORY_KEY),
      '仅 cycle0 时 B4 空态文案已渲染'
    )

    const text = bodyText()
    assert.ok(
      text.includes(R007_EMPTY_HISTORY_KEY),
      `仅 cycle_no=0 历史数据应显示明确空态文案，实际文本：${text}`
    )
    assert.ok(!text.includes('Round 0'), 'cycle_no=0 不得渲染轮次')
    assert.equal(countNumber(text, 999), 0, 'cycle_no=0 的金额不得渲染')
    assert.ok(
      !text.includes('You have no credit records yet'),
      'has_any=true 不得误显示「从未授信」空态'
    )
    assert.equal(alertText(), '', '成功响应不得展示错误告警')
  })

  test('R007B4-03 正常历史轮（history 非空）：不得显示 B4 空态文案', async () => {
    mockMode = 'success'
    mockData = SETTLED_STATEMENT
    await mountCard()
    await waitFor(() => bodyText().includes('Round 1'), '正常历史轮已渲染')

    const text = bodyText()
    assert.ok(text.includes('Round 1') && text.includes('Round 2'))
    assert.ok(
      !text.includes(R007_EMPTY_HISTORY_KEY),
      '有已确认历史轮时不得显示「历史授信待确认」空态'
    )
  })

  test('R007B4-04 从未授信（has_any=false、history=[]）：仍显示原无授信空态，不得显示 B4 空态', async () => {
    mockMode = 'success'
    mockData = EMPTY_STATEMENT
    await mountCard()
    await waitFor(
      () => bodyText().includes('You have no credit records yet'),
      '未授信空态已渲染'
    )

    const text = bodyText()
    assert.ok(
      !text.includes(R007_EMPTY_HISTORY_KEY),
      '从未授信与「仅 cycle0 历史」是两档空态，不得混淆'
    )
    assert.equal(alertText(), '', '未授信空态不是错误态，不得显示告警')
  })

  test('R007B4-05 i18n：B4 新键在 7 语存在、非空且非英文原样，并登记 static-keys', () => {
    const staticKeys = loadStaticKeys()
    assert.ok(
      staticKeys.includes(R007_EMPTY_HISTORY_KEY),
      `static-keys.ts 未登记 B4 文案键「${R007_EMPTY_HISTORY_KEY}」`
    )
    const missing: string[] = []
    const empty: string[] = []
    const untranslated: string[] = []
    for (const locale of LOCALES) {
      const dict = loadLocale(locale)
      if (!Object.hasOwn(dict, R007_EMPTY_HISTORY_KEY)) {
        missing.push(locale)
        continue
      }
      const value = dict[R007_EMPTY_HISTORY_KEY]
      if (typeof value !== 'string' || value.trim().length === 0) {
        empty.push(locale)
      } else if (locale !== 'en' && value === R007_EMPTY_HISTORY_KEY) {
        untranslated.push(locale)
      }
    }
    assert.deepEqual(missing, [], `缺失 B4 文案键的 locale：${missing.join(', ')}`)
    assert.deepEqual(empty, [], `B4 译文为空的 locale：${empty.join(', ')}`)
    assert.deepEqual(
      untranslated,
      [],
      `B4 译文仍为英文原样的 locale：${untranslated.join(', ')}`
    )
    assert.equal(loadLocale('en')[R007_EMPTY_HISTORY_KEY], R007_EMPTY_HISTORY_KEY)
  })
})
