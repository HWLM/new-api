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
// R-012 合并文件：users/components/__tests__/user-quota-dialog.test.ts
// 原 8 个 fix-* 授信测试文件合并为 1（断言原样搬移、未删用例，共 63 用例；测试B owner）。
// 来源与用例清单：
//   fix-blk01-user-quota-dialog.test.ts（4）→ BLK01-01..04：BLOCKER-01 授信冲回前端口径（USD 展示 + Price）
//   fix-ratio-tokens-user-quota-dialog.test.ts（10）→ T027-01..10：T-027 比例对称锚点 / 减少+授信无比例与 ratio / TOKENS quota_delta_target
//   fix-r003-quota-delta-dialog.test.ts（17）→ R003-01..17：R-003 移除比例输入与 value 预览 / TOKENS 权威 / 非授信回归 / 极小 token 边界
//   fix-r006-credit-reversal.test.ts（6）→ R006-01..06：R-006 价格边界与回款金额校验
//   fix-r007-quota-error-toast.test.ts（6）→ R007-B6-01..06：R-007 B6 失败仅 1 条本地化错误提示 + 守卫
//   fix-r007-tokens-target-dialog.test.ts（7）→ R007-A1-01..07：R-007 A1 TOKENS quota_delta_target 权威 + 非 TOKENS/非授信回归
//   fix-r008-credit-reversal-feedback.test.ts（6）→ R008-F-01..06：R-008 估算标注 + 实际扣减成功提示 + 7 语/static-keys
//   fix-r009-dialog-cny.test.ts（7）→ R009-2-01..04、R009-P1-01、R010-2-02、R009-P1-02：R-009 #2 CNY 标注 + 成功 toast 固定 ¥（含 R-010 #2）
// 合并说明：
//   - 仅去重公共夹具/helper：happy-dom 全局、React Query/i18n 初始化、axios adapter、toast 记录、挂载与查询 helper；
//   - 命名冲突处理：原 fix-blk01 的 reverseQuota(amount, price) 重命名为 reverseQuotaBlk01(amount, price)
//     （内部仍调用 creditReverseQuota(amount, 1, price)，语义不变）；原 fix-ratio-tokens 的
//     reverseQuota(amount, ratio, price) 保持原名；其余 helper 名称保持一致；
//   - 统一 axios adapter（原各文件适配器行为等价）：success（可带响应 applied_quota/applied_amount）/
//     business 失败（HTTP 200 success:false）/ HTTP 4xx 错误三种形态；mountDialog 默认 currentQuota=5_000_000
//     （原 r003/ratio-tokens 默认 500_000 的用例均显式传 currentQuota 或为非 TOKENS 用例）；
//   - 断言与条件未改；未删除任何用例。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { after, afterEach, describe, test } from 'node:test'
import type { AxiosAdapter } from 'axios'
import { Window } from 'happy-dom'
import type { ReactElement } from 'react'
import type { Root } from 'react-dom/client'
import type { QueryClient } from '@tanstack/react-query'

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

// React DOM 的事件支持依赖导入时的 DOM 全局，必须在 happy-dom 全局就位后再动态导入。
const { act, createElement } = await import('react')
const { createRoot } = await import('react-dom/client')
const { QueryClient: QueryClientCtor, QueryClientProvider } = await import(
  '@tanstack/react-query'
)
const { createInstance } = await import('i18next')
const { I18nextProvider } = await import('react-i18next')
const { api } = await import('../../../../lib/http-client')
const { manageUser } = await import('../../api')
const { DEFAULT_CURRENCY_CONFIG, useSystemConfigStore } = await import(
  '../../../../stores/system-config-store'
)
const { toast } = await import('sonner')

type DialogModule = typeof import('../user-quota-dialog') & {
  creditReverseQuota?: (amount: number, ratio: number, price: number) => number
}
const dialogModule = (await import('../user-quota-dialog')) as DialogModule
const UserQuotaDialog = dialogModule.UserQuotaDialog
const creditReverseQuota = dialogModule.creditReverseQuota

const source = readFileSync(
  new URL('../user-quota-dialog.tsx', import.meta.url),
  'utf8'
)

function loadLocale(locale: string): Record<string, string> {
  const url = new URL(`../../../../i18n/locales/${locale}.json`, import.meta.url)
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

// 记录 toast 副作用（全局拦截器与对话框都会调用 sonner toast）；afterEach 清空，after 恢复。
const toastErrors: string[] = []
const toastSuccesses: string[] = []
const originalToastError = toast.error
const originalToastSuccess = toast.success
toast.error = ((message: unknown) => {
  toastErrors.push(typeof message === 'string' ? message : String(message))
  return 0
}) as unknown as typeof toast.error
toast.success = ((message: unknown) => {
  toastSuccesses.push(typeof message === 'string' ? message : String(message))
  return 0
}) as unknown as typeof toast.success

// ---- 契约常量 ----
const REVERSAL_EXCEED_KEY = 'Credit reversal exceeds outstanding amount'
const ROUND_SETTLED_KEY = 'This credit round is already settled'
const BASELINE_MISSING_KEY =
  'Credit quota baseline is missing; cannot reverse. Please check the historical credit records'
const LOCALES = ['en', 'zh', 'zh-TW', 'fr', 'ja', 'ru', 'vi'] as const
const R008_ESTIMATE_KEY =
  'Estimated: based on the original credit grant; the actual deduction is shown after submission'
const R008_SUCCESS_KEY = 'Credit reversal succeeded: {{quota}} quota ({{amount}})'
const R008_NEW_KEYS = [R008_ESTIMATE_KEY, R008_SUCCESS_KEY] as const
const GENERIC_SUCCESS = 'Quota adjusted successfully'
const R009_AMOUNT_CNY_KEY = 'Amount (CNY)'
const R009_SUCCESS_KEY = 'Credit reversal succeeded: {{quota}} quota ({{amount}})'

interface QuotaPayload {
  id: number
  action: string
  mode?: string
  quota_type?: string
  value?: number
  recharge_amount?: number
  quota_delta_target?: number
  ratio?: number
  remark?: string
}

interface ResponseSpec {
  success: boolean
  message?: string
}

interface SuccessDataExtra {
  applied_quota?: number
  applied_amount?: number
}

type Outcome =
  | { kind: 'success'; extra?: SuccessDataExtra }
  | { kind: 'business'; message: string }
  | { kind: 'http-error'; status: number; code?: string; message: string }

const originalAdapter = api.defaults.adapter
const captured: QuotaPayload[] = []
let outcome: Outcome = { kind: 'success' }
let successCalls = 0
let openChangeCalls: boolean[] = []

function installAdapter(): void {
  const adapter: AxiosAdapter = async (config) => {
    if (
      (config.method ?? '').toLowerCase() !== 'post' ||
      config.url !== '/api/user/manage'
    ) {
      throw new Error(
        `Unexpected request in test: ${config.method} ${config.url}`
      )
    }
    const data =
      typeof config.data === 'string'
        ? (JSON.parse(config.data) as QuotaPayload)
        : (config.data as QuotaPayload)
    captured.push(data)
    if (outcome.kind === 'success') {
      return {
        data: {
          success: true,
          message: '',
          data: { id: data.id, ...outcome.extra },
        },
        status: 200,
        statusText: 'OK',
        headers: {},
        config,
      }
    }
    if (outcome.kind === 'business') {
      return {
        data: { success: false, message: outcome.message },
        status: 200,
        statusText: 'OK',
        headers: {},
        config,
      }
    }
    const body: Record<string, unknown> = {
      success: false,
      message: outcome.message,
    }
    if (outcome.code) body.code = outcome.code
    const statusText = outcome.status === 403 ? 'Forbidden' : 'Bad Request'
    // 自定义 adapter 不会自动走 axios settle：按真实 HTTP 4xx 形态 reject（含
    // error.response.data 与英文 Axios 通用 message），复现 axios 拦截器错误分支链路。
    const response = {
      data: body,
      status: outcome.status,
      statusText,
      headers: {},
      config,
    }
    const error = new Error(
      `Request failed with status code ${outcome.status}`
    ) as Error & { config?: unknown; response?: unknown }
    error.config = config
    error.response = response
    throw error
  }
  api.defaults.adapter = adapter
}

let root: Root | undefined
let queryClient: QueryClient | undefined
let container: HTMLDivElement | undefined

function unmount(): void {
  if (root) {
    act(() => root?.unmount())
    root = undefined
  }
  container?.remove()
  container = undefined
  queryClient?.clear()
  queryClient = undefined
}

afterEach(async () => {
  unmount()
  captured.length = 0
  outcome = { kind: 'success' }
  successCalls = 0
  openChangeCalls = []
  toastErrors.length = 0
  toastSuccesses.length = 0
  api.defaults.adapter = originalAdapter
  useSystemConfigStore.getState().setConfig({
    currency: { ...DEFAULT_CURRENCY_CONFIG },
  })
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
})

after(() => {
  toast.error = originalToastError
  toast.success = originalToastSuccess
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

interface MountOptions {
  price?: number
  quotaDisplayType?: 'USD' | 'CNY' | 'TOKENS' | 'CUSTOM'
  topupGroupRatio?: number
  currentQuota?: number
  response?: ResponseSpec
  responseData?: SuccessDataExtra
  outcome?: Outcome
}

async function mountDialog(options: MountOptions = {}): Promise<void> {
  if (options.outcome) {
    outcome = options.outcome
  } else if (options.response) {
    outcome = options.response.success
      ? { kind: 'success', extra: options.responseData ?? {} }
      : {
          kind: 'business',
          message: options.response.message ?? 'request rejected',
        }
  } else if (options.responseData) {
    outcome = { kind: 'success', extra: options.responseData }
  }
  installAdapter()
  useSystemConfigStore.getState().setConfig({
    currency: {
      ...DEFAULT_CURRENCY_CONFIG,
      quotaDisplayType: options.quotaDisplayType ?? 'USD',
      quotaPerUnit: 500_000,
    },
  })
  queryClient = new QueryClientCtor({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  })
  // useStatus 的 queryKey=['status']；预置缓存后组件直接读取 price，不触发 /api/status 请求。
  queryClient.setQueryData(['status'], { price: options.price ?? 7.3 })
  container = document.createElement('div')
  document.body.append(container)
  root = createRoot(container)
  const element: ReactElement = createElement(
    I18nextProvider,
    { i18n },
    createElement(
      QueryClientProvider,
      { client: queryClient },
      createElement(UserQuotaDialog, {
        open: true,
        onOpenChange: (open: boolean) => {
          openChangeCalls.push(open)
        },
        userId: 42,
        currentQuota: options.currentQuota ?? 5_000_000,
        topupGroupRatio: options.topupGroupRatio,
        onSuccess: () => {
          successCalls += 1
        },
      })
    )
  )
  await act(async () => {
    root?.render(element)
  })
  await waitFor(
    () => (document.body.textContent ?? '').includes('Adjust Quota'),
    'UserQuotaDialog rendered'
  )
}

function bodyText(): string {
  return document.body.textContent ?? ''
}

function alertText(): string | undefined {
  const alert = document.querySelector('[role="alert"]')
  return alert?.textContent?.trim() || undefined
}

function findAlertText(): string | undefined {
  return alertText()
}

function labels(): string[] {
  return [...document.querySelectorAll('label')].map((label) =>
    (label.textContent ?? '').trim()
  )
}

function findButton(label: string): HTMLButtonElement {
  const found = [...document.querySelectorAll('button')].find(
    (button) => button.textContent?.trim() === label
  )
  assert.ok(found, `找不到按钮：${label}`)
  return found as HTMLButtonElement
}

function clickButton(label: string): void {
  const button = findButton(label)
  act(() => {
    button.click()
  })
}

function findInputByPlaceholder(placeholder: string): HTMLInputElement {
  const found = [...document.querySelectorAll('input')].find(
    (input) => input.placeholder === placeholder
  )
  assert.ok(found, `找不到输入框（placeholder=${placeholder}）`)
  return found as HTMLInputElement
}

function findAmountInput(kind: 'USD' | 'TOKENS'): HTMLInputElement {
  // R-009 #2：非 TOKENS 授信冲回 placeholder 改标 CNY；非授信仍为 USD，均接受。
  if (kind === 'TOKENS') return findInputByPlaceholder('Enter amount in tokens')
  const found = [...document.querySelectorAll('input')].find(
    (input) =>
      input.placeholder === 'Enter amount in USD' ||
      input.placeholder === 'Enter amount in CNY'
  )
  assert.ok(found, '找不到金额输入框（placeholder=Enter amount in USD/CNY）')
  return found as HTMLInputElement
}

function numericInputs(): HTMLInputElement[] {
  return [...document.querySelectorAll('input')].filter(
    (input) => input.type === 'number'
  ) as HTMLInputElement[]
}

// 减少模式下除金额框外的数字输入即比例框（不依赖 label/placeholder 文案）；
// R-003 后减少+授信必须不再出现比例输入。返回简短描述（非 DOM 元素），
// 避免断言失败时 node:assert 序列化整个 happy-dom 节点导致测试超时。
function findSubtractRatioInput(
  kind: 'USD' | 'TOKENS'
): string | undefined {
  const amountInput = findAmountInput(kind)
  const extra = numericInputs().find((input) => input !== amountInput)
  if (!extra) return undefined
  return `unexpected-ratio-input(value=${extra.value},placeholder=${extra.placeholder || '-'})`
}

// add 模式：除充值金额框外的数字输入即比例框（应保留）。
function findAddRatioInput(): HTMLInputElement | undefined {
  const rechargeInput = findInputByPlaceholder('Enter recharge amount in USD')
  return numericInputs().find((input) => input !== rechargeInput)
}

// 减少模式下金额输入是唯一 number input（授信冲回已无比例输入）；不依赖 placeholder 文案。
function findOnlyAmountInput(): HTMLInputElement {
  const inputs = numericInputs()
  assert.equal(
    inputs.length,
    1,
    `减少模式应恰有 1 个数字输入框，实际 ${inputs.length}（${inputs.map((i) => i.placeholder).join(' | ')}）`
  )
  return inputs[0]
}

function setInputValue(input: HTMLInputElement, value: string): void {
  const setter = Object.getOwnPropertyDescriptor(
    domWindow.HTMLInputElement.prototype,
    'value'
  )?.set
  assert.ok(setter, 'HTMLInputElement value setter 不可用')
  act(() => {
    setter.call(input, value)
    input.dispatchEvent(new Event('input', { bubbles: true }))
  })
}

async function clickConfirmAndSettle(waitMs = 60): Promise<void> {
  await act(async () => {
    findButton('Confirm').click()
    await new Promise((resolve) => setTimeout(resolve, waitMs))
  })
}

async function submitAndCapture(): Promise<QuotaPayload> {
  await act(async () => {
    findButton('Confirm').click()
    await waitFor(() => captured.length === 1, 'POST /api/user/manage 已提交')
    await new Promise((resolve) => setTimeout(resolve, 20))
  })
  return captured[0]
}

function assertNoRatio(payload: QuotaPayload, context: string): void {
  assert.equal(
    Object.hasOwn(payload, 'ratio'),
    false,
    `${context} payload 不得携带 ratio 字段，实际 ${JSON.stringify(payload)}`
  )
}

// 预览沿用项目 formatQuota 的千位缩写（34,247→-34.2k 等）；同时接受未缩写形式。
function assertTokenPreview(token: number, pattern: RegExp): void {
  const text = bodyText()
  assert.ok(
    pattern.test(text),
    `TOKENS 预览应展示 token 数 ${token}（而非按价格折算的元），实际文本：${text}`
  )
}

function assertNoRoundingAlert(context: string): void {
  assert.equal(
    alertText(),
    undefined,
    `${context} 不得再显示「折算不足 1 元」字段级错误（role=alert）`
  )
  const text = bodyText()
  assert.ok(
    !/less than 1 yuan|cannot be reversed|不足\s*1\s*元|无法冲回/i.test(text),
    `${context} 页面不得出现折算不足 1 元提示，实际文本：${text}`
  )
}

async function submitCancelAndSettle(
  code: string | undefined,
  message: string,
  status: number | 'business'
): Promise<void> {
  outcome =
    status === 'business'
      ? { kind: 'business', message }
      : { kind: 'http-error', status, code, message }
  await mountDialog({ topupGroupRatio: 1 })
  clickButton('Subtract')
  clickButton('Credit')
  setInputValue(findAmountInput('USD'), '100')
  await act(async () => {
    findButton('Confirm').click()
    await new Promise((resolve) => setTimeout(resolve, 80))
  })
}

function assertSingleLocalizedToast(expected: string, context: string): void {
  assert.equal(
    captured.length,
    1,
    `${context}：应提交 1 次 POST /api/user/manage，实际 ${captured.length} 次`
  )
  assert.equal(successCalls, 0, `${context}：失败不得调用 onSuccess`)
  assert.deepEqual(openChangeCalls, [], `${context}：失败不得关闭弹窗`)
  assert.equal(
    toastErrors.length,
    1,
    `${context}：失败只能弹 1 次错误提示，实际 ${toastErrors.length} 次：${JSON.stringify(toastErrors)}`
  )
  assert.equal(
    toastErrors[0],
    expected,
    `${context}：提示文案应为本地化映射/服务端 message，实际 ${JSON.stringify(toastErrors)}`
  )
  assert.equal(
    toastErrors.some((item) =>
      /Request failed with status code|AxiosError|Network Error/i.test(item)
    ),
    false,
    `${context}：不得出现英文 Axios 通用错误提示，实际 ${JSON.stringify(toastErrors)}`
  )
}

function reverseQuota(amount: number, ratio: number, price: number): number {
  const fn = creditReverseQuota
  assert.equal(
    typeof fn,
    'function',
    'user-quota-dialog.tsx 必须导出纯函数 creditReverseQuota(amount, ratio, price)'
  )
  if (typeof fn !== 'function') {
    throw new Error('缺少 creditReverseQuota 导出')
  }
  return fn(amount, ratio, price)
}

function reverseQuotaBlk01(amount: number, price: number): number {
  const fn = creditReverseQuota
  assert.equal(
    typeof fn,
    'function',
    'user-quota-dialog.tsx 必须导出纯函数 creditReverseQuota(amount, ratio, price)'
  )
  if (typeof fn !== 'function') {
    throw new Error('缺少 creditReverseQuota 导出')
  }
  // BLOCKER-01 默认比例锚点为 1：等价于旧两参调用 (amount, price)。
  return fn(amount, 1, price)
}


describe('BLOCKER-01 授信冲回前端口径（USD 展示 + Price）', () => {
  test('BLK01-01 Price=7.3 时 100 元冲回 value=6,849,315（与后端 F-2 权威一致）', () => {
    assert.equal(reverseQuotaBlk01(100, 7.3), 6849315)
  })

  test('BLK01-02 Price=1 时 100 元冲回 value=50,000,000（对称）', () => {
    assert.equal(reverseQuotaBlk01(100, 1), 50000000)
  })

  test('BLK01-03 仅授信 subtract 走新公式；非授信 subtract 仍保留 parseQuotaFromDollars', () => {
    assert.equal(
      typeof creditReverseQuota,
      'function',
      '缺少 creditReverseQuota 导出'
    )
    assert.match(
      source,
      /creditReverseQuota\s*\(/,
      '提交路径必须调用 creditReverseQuota'
    )
    assert.match(
      source,
      /quotaType\s*[!=]==?\s*['"]授信['"]/,
      '必须仅在授信类型分支使用新公式，非授信行为不变'
    )
    assert.match(
      source,
      /parseQuotaFromDollars\s*\(/,
      '非授信 subtract/override 必须保留 parseQuotaFromDollars'
    )
  })

  test('BLK01-04 Price<=0/非法价格拒绝，不产出可提交正值', () => {
    assert.equal(
      typeof creditReverseQuota,
      'function',
      '缺少 creditReverseQuota 导出'
    )
    for (const price of [0, -1, -7.3, Number.NaN]) {
      const value = reverseQuotaBlk01(100, price)
      assert.ok(
        Number.isFinite(value) && value <= 0,
        `Price=${price} 时 creditReverseQuota 必须返回 <=0 的拒绝值，实际 ${value}`
      )
    }
    assert.match(
      source,
      /localPrice\s*<=\s*0/,
      'Price<=0 时必须走与新增模式一致的拒绝提示'
    )
  })
})

describe('T-027 #1 creditReverseQuota(amount, ratio, price) 比例对称锚点', () => {
  test('T027-01 amount=100、ratio=1、price=7.3 -> 6,849,315（默认比例与旧锚点一致）', () => {
    assert.equal(reverseQuota(100, 1, 7.3), 6_849_315)
  })

  test('T027-02 amount=100、ratio=0.5、price=7.3 -> 13,698,630（低比例多授信）', () => {
    assert.equal(reverseQuota(100, 0.5, 7.3), 13_698_630)
  })

  test('T027-03 amount=100、ratio=2、price=7.3 -> 3,424,658（高比例少授信）', () => {
    assert.equal(reverseQuota(100, 2, 7.3), 3_424_658)
  })

  test('T027-04 ratio<=0/NaN/Inf 或 price<=0 拒绝，不产出可提交正值', () => {
    const invalidCases: Array<[number, number, string]> = [
      [100, 0, 'ratio=0'],
      [100, -1, 'ratio<0'],
      [100, Number.NaN, 'ratio=NaN'],
      [100, Number.POSITIVE_INFINITY, 'ratio=Infinity'],
      [100, Number.NEGATIVE_INFINITY, 'ratio=-Infinity'],
    ]
    for (const [amount, ratio, label] of invalidCases) {
      const value = reverseQuota(amount, ratio, 7.3)
      assert.ok(
        Number.isFinite(value) && value <= 0,
        `${label} 时必须返回 <=0 的拒绝值，实际 ${value}`
      )
    }
    for (const price of [0, -1, Number.NaN, Number.POSITIVE_INFINITY]) {
      const value = reverseQuota(100, 1, price)
      assert.ok(
        Number.isFinite(value) && value <= 0,
        `price=${price} 时必须返回 <=0 的拒绝值，实际 ${value}`
      )
    }
  })
})

describe('T-027 #1 减少+授信（R-003 口径）：无比例输入、payload 无 ratio', () => {
  test('T027-05 非 TOKENS（topupGroupRatio=0.5、price=7.3、金额 100）：无比例输入，value=13,698,630、recharge_amount=100、无 ratio', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 0.5 })
    clickButton('Subtract')
    clickButton('Credit')

    assert.equal(
      findSubtractRatioInput('USD'),
      undefined,
      'R-003：减少+授信（非 TOKENS）必须移除比例输入'
    )

    setInputValue(findAmountInput('USD'), '100')
    const payload = await submitAndCapture()
    assert.equal(payload.id, 42)
    assert.equal(payload.action, 'add_quota')
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '授信')
    assert.equal(payload.recharge_amount, 100)
    assert.equal(
      payload.value,
      13_698_630,
      'value 必须为 round(100 / 0.5 / 7.3 * 500000)（仅预览，服务端按原授予额度分摊）'
    )
    assertNoRatio(payload, '减少+授信（非 TOKENS、topupGroupRatio=0.5）')
  })

  test('T027-06 非 TOKENS（topupGroupRatio=2、price=7.3、金额 100）：无比例输入（UI 不再可编辑比例），value=3,424,658、无 ratio', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 2 })
    clickButton('Subtract')
    clickButton('Credit')

    assert.equal(
      findSubtractRatioInput('USD'),
      undefined,
      'R-003：减少+授信（非 TOKENS）不得再出现可编辑比例输入'
    )
    setInputValue(findAmountInput('USD'), '100')

    const payload = await submitAndCapture()
    assert.equal(payload.quota_type, '授信')
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.value, 3_424_658)
    assert.equal(payload.recharge_amount, 100)
    assertNoRatio(payload, '减少+授信（topupGroupRatio=2）')
  })

  test('T027-07 topupGroupRatio 缺省（按 1 计）：无比例输入，value=6,849,315、recharge_amount=100、无 ratio', async () => {
    await mountDialog({ price: 7.3 })
    clickButton('Subtract')
    clickButton('Credit')

    assert.equal(
      findSubtractRatioInput('USD'),
      undefined,
      'R-003：减少+授信（非 TOKENS）不得再出现可编辑比例输入'
    )

    setInputValue(findAmountInput('USD'), '100')
    const payload = await submitAndCapture()
    assert.equal(payload.quota_type, '授信')
    assert.equal(payload.value, 6_849_315)
    assert.equal(payload.recharge_amount, 100)
    assertNoRatio(payload, '减少+授信（topupGroupRatio 缺省）')
  })

  test('T027-10 非授信 subtract（充值）回归：不显示比例输入、不携带 ratio，仍按 parseQuotaFromDollars 扣减', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 0.5 })
    clickButton('Subtract')
    // 默认类型为「充值」，不切授信
    assert.equal(
      findSubtractRatioInput('USD'),
      undefined,
      '非授信 subtract 不得显示比例输入（保持原口径）'
    )
    setInputValue(findAmountInput('USD'), '100')

    const payload = await submitAndCapture()
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '充值')
    assert.equal(payload.value, 50_000_000)
    assert.equal(payload.recharge_amount, 100)
    assert.equal(payload.ratio, undefined, '非授信 subtract 不得新增 ratio 字段')
  })
})

describe('T-027 #2 TOKENS 模式减少+授信（R-007 A1 适配）：token 预览与 quota_delta_target 权威', () => {
  test('T027-08 TOKENS 1000 token（topupGroupRatio=0.5、price=7.3）：保留预览 -1k，不再按 round<1 元拦截，提交 quota_delta_target=1000', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 0.5,
      currentQuota: 500_000,
    })
    clickButton('Subtract')
    clickButton('Credit')

    const amountInput = findAmountInput('TOKENS')
    assert.equal(
      findSubtractRatioInput('TOKENS'),
      undefined,
      'TOKENS 模式必须隐藏比例输入'
    )
    setInputValue(amountInput, '1000')

    const bodyText = document.body.textContent ?? ''
    assert.ok(
      bodyText.includes('-1k'),
      `TOKENS 预览应按 1000 token 展示（-1k），实际文本：${bodyText}`
    )
    assert.ok(
      !bodyText.includes('68493.2k'),
      'TOKENS 预览不得把 token 数当金额再按 Price 换算'
    )
    assert.equal(
      findAlertText(),
      undefined,
      'R-007 A1：TOKENS 不再因折算不足 1 元显示字段级错误'
    )

    const payload = await submitAndCapture()
    assert.equal(payload.id, 42)
    assert.equal(payload.action, 'add_quota')
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '授信')
    assert.equal(payload.value, 1_000)
    assert.equal(
      payload.quota_delta_target,
      1_000,
      'R-007 A1：1000 token 必须以 quota_delta_target=1000 提交'
    )
    assertNoRatio(payload, 'TOKENS 1000 减少+授信')
    await waitFor(() => successCalls === 1, '服务端成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false])
  })

  test('T027-09 TOKENS 极小值 1 token（topupGroupRatio=0.5、price=7.3）：保留预览 -1，不再拦截，提交 quota_delta_target=1', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 0.5,
      currentQuota: 500_000,
    })
    clickButton('Subtract')
    clickButton('Credit')

    const amountInput = findAmountInput('TOKENS')
    assert.equal(
      findSubtractRatioInput('TOKENS'),
      undefined,
      'TOKENS 模式必须隐藏比例输入'
    )
    setInputValue(amountInput, '1')

    const bodyText = document.body.textContent ?? ''
    assert.ok(
      /-1(\s|=)/.test(bodyText),
      `TOKENS 预览应按 1 token 展示（-1），实际文本：${bodyText}`
    )
    assert.equal(
      findAlertText(),
      undefined,
      'R-007 A1：1 token 不再因折算不足 1 元被拦截'
    )

    const payload = await submitAndCapture()
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '授信')
    assert.equal(payload.value, 1)
    assert.equal(payload.quota_delta_target, 1)
    assertNoRatio(payload, 'TOKENS 1 token 减少+授信')
    await waitFor(() => successCalls === 1, '服务端成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false])
  })
})

describe('T-035 R-003 ① 减少+授信：移除比例输入与 ratio，value 按分组比例预览', () => {
  test('R003-01 非 TOKENS（topupGroupRatio=0.5、price=7.3、金额 100）：无比例输入，payload value=13,698,630、recharge_amount=100、无 ratio', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 0.5 })
    clickButton('Subtract')
    clickButton('Credit')

    assert.equal(
      findSubtractRatioInput('USD'),
      undefined,
      'R-003：减少+授信（非 TOKENS）必须移除比例输入'
    )
    setInputValue(findAmountInput('USD'), '100')
    const payload = await submitAndCapture()
    assert.equal(payload.id, 42)
    assert.equal(payload.action, 'add_quota')
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '授信')
    assert.equal(payload.value, 13_698_630)
    assert.equal(payload.recharge_amount, 100)
    assertNoRatio(payload, '减少+授信（非 TOKENS）')
  })

  test('R003-02 非 TOKENS（topupGroupRatio=2、price=7.3、金额 100）：无比例输入，value 按分组比例=3,424,658、recharge_amount=100、无 ratio', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 2 })
    clickButton('Subtract')
    clickButton('Credit')

    assert.equal(
      findSubtractRatioInput('USD'),
      undefined,
      '减少+授信（非 TOKENS）不得再出现可编辑比例输入'
    )
    setInputValue(findAmountInput('USD'), '100')
    const payload = await submitAndCapture()
    assert.equal(payload.value, 3_424_658)
    assert.equal(payload.recharge_amount, 100)
    assertNoRatio(payload, '减少+授信（topupGroupRatio=2）')
  })

  test('R003-03 非 TOKENS（topupGroupRatio 缺省）：无比例输入，按默认分组比例 1 计 value=6,849,315、recharge_amount=100、无 ratio', async () => {
    await mountDialog({ price: 7.3 })
    clickButton('Subtract')
    clickButton('Credit')

    assert.equal(
      findSubtractRatioInput('USD'),
      undefined,
      '减少+授信（非 TOKENS）不得再出现比例输入'
    )
    setInputValue(findAmountInput('USD'), '100')
    const payload = await submitAndCapture()
    assert.equal(payload.value, 6_849_315)
    assert.equal(payload.recharge_amount, 100)
    assertNoRatio(payload, '减少+授信（topupGroupRatio 缺省）')
  })
})

describe('T-035 R-003 ① TOKENS 冲回（R-007 A1 适配）：quota_delta_target=token 为权威，预览按 token', () => {
  test('R003-04 原授信 ratio=0.5 整笔冲回：T=13,698,630、price=7.3 → 无比例输入，value=13,698,630、quota_delta_target=13,698,630、无 ratio，服务端成功后触发 onSuccess', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 0.5,
      currentQuota: 13_698_630,
    })
    clickButton('Subtract')
    clickButton('Credit')

    assert.equal(
      findSubtractRatioInput('TOKENS'),
      undefined,
      'TOKENS 模式必须隐藏比例输入'
    )
    setInputValue(findAmountInput('TOKENS'), '13698630')
    const payload = await submitAndCapture()
    assert.equal(payload.value, 13_698_630)
    assert.equal(
      payload.quota_delta_target,
      13_698_630,
      'R-007 A1：TOKENS 冲回以 token 数为权威（quota_delta_target）'
    )
    assertNoRatio(payload, 'TOKENS 减少+授信（ratio=0.5 整笔冲回）')
    await waitFor(() => successCalls === 1, '服务端成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false])
  })

  test('R003-05 原授信 ratio=2 整笔冲回：T=3,424,658、price=7.3 → quota_delta_target=3,424,658、无 ratio', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 2,
      currentQuota: 3_424_658,
    })
    clickButton('Subtract')
    clickButton('Credit')

    assert.equal(
      findSubtractRatioInput('TOKENS'),
      undefined,
      'TOKENS 模式必须隐藏比例输入'
    )
    setInputValue(findAmountInput('TOKENS'), '3424658')
    const payload = await submitAndCapture()
    assert.equal(payload.value, 3_424_658)
    assert.equal(payload.quota_delta_target, 3_424_658)
    assertNoRatio(payload, 'TOKENS 减少+授信（ratio=2 整笔冲回）')
  })

  test('R003-06 TOKENS 小数输入按 token 整数取整后以 target 提交：13,698,629.6 → value=13,698,630、quota_delta_target=13,698,630、无 ratio', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 0.5,
      currentQuota: 13_698_630,
    })
    clickButton('Subtract')
    clickButton('Credit')

    setInputValue(findAmountInput('TOKENS'), '13698629.6')
    const payload = await submitAndCapture()
    assert.equal(payload.value, 13_698_630)
    assert.equal(payload.quota_delta_target, 13_698_630)
    assertNoRatio(payload, 'TOKENS 小数输入取整')
  })

  test('R003-07 TOKENS 预览仍按 token 显示：输入 500 时预览为 -500，不因反算为元而变成金额', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 0.5,
      currentQuota: 1_000_000,
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('TOKENS'), '500')
    const bodyText = document.body.textContent ?? ''
    assert.ok(
      /-500(\s|=)/.test(bodyText),
      `TOKENS 预览仍应按 token 数展示（-500），实际文本：${bodyText}`
    )
  })
})

describe('T-035 R-003 ① 原授予额度/服务端权威处理', () => {
  test('R003-08 Price 变更（7.3→14.6）后非 TOKENS：金额元为权威提交 recharge_amount=100，value 仅按现价预览=3,424,658、无 ratio/比例输入', async () => {
    await mountDialog({ price: 14.6, topupGroupRatio: 1 })
    clickButton('Subtract')
    clickButton('Credit')

    assert.equal(
      findSubtractRatioInput('USD'),
      undefined,
      'Price 变更后减少+授信仍不得出现比例输入'
    )
    setInputValue(findAmountInput('USD'), '100')
    const payload = await submitAndCapture()
    assert.equal(
      payload.recharge_amount,
      100,
      '金额元（recharge_amount=100）必须作为权威提交，供服务端按原授予额度分摊'
    )
    assert.equal(
      payload.value,
      3_424_658,
      'value 仅按当前 Price 预览（round(100/1/14.6×500000)）'
    )
    assertNoRatio(payload, 'Price 变更后减少+授信')
    await waitFor(() => successCalls === 1, '服务端成功后 onSuccess 被调用')
  })

  test('R003-09 服务端校验失败（success:false）：请求已发出但不调用 onSuccess/onOpenChange，按钮恢复可重试', async () => {
    await mountDialog({
      price: 7.3,
      topupGroupRatio: 0.5,
      response: { success: false, message: 'Credit reversal rejected' },
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('USD'), '100')
    await act(async () => {
      findButton('Confirm').click()
      await waitFor(() => captured.length === 1, 'POST /api/user/manage 已提交')
    })
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0))
    })
    assert.equal(successCalls, 0, '服务端返回失败时不得调用 onSuccess')
    assert.deepEqual(openChangeCalls, [], '服务端返回失败时不得关闭弹窗')
    assert.equal(
      findAmountInput('USD').value,
      '100',
      '服务端返回失败后应保留输入供修正/重试'
    )
    await waitFor(() => {
      const btn = [...document.querySelectorAll('button')].find(
        (b) => b.textContent?.trim() === 'Confirm'
      ) as HTMLButtonElement | undefined
      return btn !== undefined && btn.disabled === false
    }, '失败后 Confirm 按钮恢复可点击')
  })
})

describe('T-035 R-003 ① 非授信路径回归', () => {
  test('R003-10 非授信 subtract（充值）：无比例输入、payload 无 ratio，value=50,000,000、recharge_amount=100', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 0.5 })
    clickButton('Subtract')
    assert.equal(
      findSubtractRatioInput('USD'),
      undefined,
      '非授信 subtract 不得显示比例输入'
    )
    setInputValue(findAmountInput('USD'), '100')
    const payload = await submitAndCapture()
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '充值')
    assert.equal(payload.value, 50_000_000)
    assert.equal(payload.recharge_amount, 100)
    assertNoRatio(payload, '非授信 subtract')
  })

  test('R003-11 add+授信回归：add 模式仍保留比例输入默认 0.5，payload 带 ratio=0.5、recharge_amount=100', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 0.5 })
    clickButton('Credit')
    const ratioInput = findAddRatioInput()
    assert.ok(ratioInput, 'add 模式必须保留比例输入（移除仅限减少+授信）')
    assert.equal(ratioInput.value, '0.5')
    setInputValue(findInputByPlaceholder('Enter recharge amount in USD'), '100')
    const payload = await submitAndCapture()
    assert.equal(payload.mode, 'add')
    assert.equal(payload.quota_type, '授信')
    assert.equal(payload.recharge_amount, 100)
    assert.equal(payload.ratio, 0.5, 'add 模式 payload 仍须带 ratio')
    assert.equal(payload.value, undefined, 'add 模式不发送 value')
  })

  test('R003-12 override 回归：无比例/类型输入，value=50,000,000、无 ratio/recharge_amount/quota_type', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 0.5 })
    clickButton('Override')
    assert.equal(
      findSubtractRatioInput('USD'),
      undefined,
      'override 不得显示比例输入'
    )
    setInputValue(findAmountInput('USD'), '100')
    const payload = await submitAndCapture()
    assert.equal(payload.mode, 'override')
    assert.equal(payload.value, 50_000_000)
    assertNoRatio(payload, 'override')
    assert.equal(
      Object.hasOwn(payload, 'recharge_amount'),
      false,
      'override 不得新增 recharge_amount 字段'
    )
    assert.equal(
      Object.hasOwn(payload, 'quota_type'),
      false,
      'override 不得发送 quota_type'
    )
  })

  test('R003-13 非授信 add（充值）回归：保留比例输入默认 0.5，payload 带 ratio=0.5、recharge_amount=100、无 value', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 0.5 })
    // 默认模式 add、默认类型「充值」
    const ratioInput = findAddRatioInput()
    assert.ok(ratioInput, 'add 模式必须保留比例输入')
    assert.equal(ratioInput.value, '0.5')
    setInputValue(findInputByPlaceholder('Enter recharge amount in USD'), '100')
    const payload = await submitAndCapture()
    assert.equal(payload.mode, 'add')
    assert.equal(payload.quota_type, '充值')
    assert.equal(payload.recharge_amount, 100)
    assert.equal(payload.ratio, 0.5)
    assert.equal(payload.value, undefined)
  })
})

// R-007 A1（取代 R-003 卡A 的 TOKENS 取整口径）：TOKENS 以 token 数（quota_delta_target）为权威，
// 不再按 round(T×分组比例×price÷500000) 折算为整数元并拦截「折算不足 1 元」；
// 34,246 等极小 token（折算约 0.499985 元）同样可提交；预览仍按 token 展示。
describe('T-035 R-003 ① TOKENS 极小 token 边界（R-007 A1：不再按整数元拦截）', () => {
  function findAlertText(): string | undefined {
    const alert = document.querySelector('[role="alert"]')
    return alert?.textContent?.trim()
  }

  test('R003-14 极小 token 边界可提交：T=34,247、ratio=1、price=7.3 → quota_delta_target=34,247，无拦截提示并成功提交', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 1,
      currentQuota: 34_247,
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('TOKENS'), '34247')
    assert.equal(
      findAlertText(),
      undefined,
      'R-007 A1：不再显示不足 1 元错误'
    )
    const payload = await submitAndCapture()
    assert.equal(payload.value, 34_247)
    assert.equal(payload.quota_delta_target, 34_247)
    assertNoRatio(payload, 'TOKENS 极小值可提交')
    await waitFor(() => successCalls === 1, '服务端成功后 onSuccess 被调用')
  })

  test('R003-15 极小 token 边界不再拦截：T=34,246、ratio=1、price=7.3 → 可提交 quota_delta_target=34,246，无字段级错误', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 1,
      currentQuota: 6_849_315,
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('TOKENS'), '34246')
    assert.equal(
      findAlertText(),
      undefined,
      'R-007 A1：34,246 token 折算约 0.499985 元，不得归零拦截'
    )
    const payload = await submitAndCapture()
    assert.equal(payload.value, 34_246)
    assert.equal(payload.quota_delta_target, 34_246)
    assertNoRatio(payload, 'TOKENS 34,246 可提交')
    await waitFor(() => successCalls === 1, '服务端成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false])
  })

  test('R003-16 price 变更后不再按新价拦截：price=14.6、ratio=1、T=17,123 → 可提交 quota_delta_target=17,123，无字段级错误', async () => {
    await mountDialog({
      price: 14.6,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 1,
      currentQuota: 17_123,
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('TOKENS'), '17123')
    assert.equal(
      findAlertText(),
      undefined,
      'R-007 A1：价格变更后 TOKENS 仍按 token 权威，不按新价归零拦截'
    )
    const payload = await submitAndCapture()
    assert.equal(payload.value, 17_123)
    assert.equal(payload.quota_delta_target, 17_123)
    assertNoRatio(payload, 'price 变更后 TOKENS 17,123 可提交')
    await waitFor(() => successCalls === 1, '服务端成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false])
  })

  test('R003-17 price 变更后 token 边界仍可提交：price=14.6、ratio=1、T=17,124 → quota_delta_target=17,124，无拦截并成功提交', async () => {
    await mountDialog({
      price: 14.6,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 1,
      currentQuota: 17_124,
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('TOKENS'), '17124')
    assert.equal(
      findAlertText(),
      undefined,
      'R-007 A1：不再显示不足 1 元错误'
    )
    const payload = await submitAndCapture()
    assert.equal(payload.value, 17_124)
    assert.equal(payload.quota_delta_target, 17_124)
    assertNoRatio(payload, 'price 变更后 TOKENS 极小值可提交')
    await waitFor(() => successCalls === 1, '服务端成功后 onSuccess 被调用')
  })
})

describe('R-006 #4 授信冲回价格边界（R-007 收口③）：非 TOKENS 与 TOKENS 均不再受 price 拦截', () => {
  test('R006-01 非 TOKENS 授信冲回 price=0：放行提交，按回款金额 100 元提交、预览 value=0、无 ratio', async () => {
    await mountDialog({ price: 0, topupGroupRatio: 1 })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('USD'), '100')

    await clickConfirmAndSettle()
    assert.equal(
      captured.length,
      1,
      '非 TOKENS 授信冲回 price=0 不得被价格未配置拦截，应提交 1 次 POST（#4）'
    )
    const payload = captured[0]
    assert.equal(payload.id, 42)
    assert.equal(payload.action, 'add_quota')
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '授信')
    assert.equal(payload.recharge_amount, 100, '金额（元）是服务端分摊权威，必须提交 100')
    assert.equal(payload.value, 0, 'price=0 时预览 value=0；服务端不依赖该预览值')
    assertNoRatio(payload, '非 TOKENS price=0 授信冲回')
    assert.equal(
      toastErrors.some((message) => /Payment gateway price/i.test(message)),
      false,
      `非 TOKENS 不得弹出价格未配置拦截提示，实际 toast=${JSON.stringify(toastErrors)}`
    )
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })

  test('R006-02 TOKENS 授信冲回 price=0：R-007 A1 后不再依赖 price，放行提交 quota_delta_target=1,000,000，无价格未配置提示', async () => {
    await mountDialog({
      price: 0,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 1,
      currentQuota: 5_000_000,
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('TOKENS'), '1000000')

    await clickConfirmAndSettle()
    assert.equal(
      captured.length,
      1,
      'R-007 收口③：TOKENS 授信冲回以 quota_delta_target 为权威、不再需要 price 反算，price=0 应放行提交 1 次 POST'
    )
    const payload = captured[0]
    assert.equal(payload.id, 42)
    assert.equal(payload.action, 'add_quota')
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '授信')
    assert.equal(
      payload.quota_delta_target,
      1_000_000,
      'TOKENS 冲回必须带 quota_delta_target=1,000,000（token 为权威）'
    )
    assertNoRatio(payload, 'TOKENS price=0 授信冲回')
    assert.equal(
      toastErrors.some(
        (message) =>
          /Payment gateway price/i.test(message) ||
          /price.*not configured/i.test(message) ||
          /未配置/.test(message)
      ),
      false,
      `R-007 收口③：不得再弹价格未配置拦截提示，实际 toast=${JSON.stringify(toastErrors)}`
    )
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })
})

describe('R-006 #5 授信冲回按回款金额校验：预览 value 为 0 仍可提交；非授信不变', () => {
  test('R006-03 非 TOKENS 授信冲回金额 0.000001 元（预览 value 舍入为 0）：仍可提交，不再静默拦截', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 1 })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('USD'), '0.000001')

    await clickConfirmAndSettle()
    assert.equal(
      captured.length,
      1,
      '回款金额 0.000001>0、预览 value=round(0.000001/1/7.3*500000)=0 时应可提交（#5）'
    )
    const payload = captured[0]
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '授信')
    assert.equal(payload.value, 0, '预览 value 舍入为 0')
    assert.ok(
      typeof payload.recharge_amount === 'number' &&
        Math.abs(payload.recharge_amount - 0.000001) < 1e-12,
      `recharge_amount 必须保留正的回款金额 0.000001，实际 ${payload.recharge_amount}`
    )
    assertNoRatio(payload, '预览 value=0 的授信冲回')
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })

  test('R006-04 非 TOKENS 授信冲回金额 0：按回款金额校验拦截，0 请求、不回调', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 1 })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('USD'), '0')

    await clickConfirmAndSettle()
    assert.equal(
      captured.length,
      0,
      '回款金额 0 不满足 RechargeAmount>0，不得提交请求'
    )
    assert.equal(successCalls, 0)
    assert.deepEqual(openChangeCalls, [])
  })

  test('R006-05 非授信 subtract 金额 0：保持原 value>0 门槛拦截，0 请求、不回调', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 0.5 })
    clickButton('Subtract')
    // 默认类型为「充值」，非授信
    setInputValue(findAmountInput('USD'), '0')

    await clickConfirmAndSettle()
    assert.equal(
      captured.length,
      0,
      '非授信 subtract 金额 0 仍须被拦截（#5 非授信不变）'
    )
    assert.equal(successCalls, 0)
    assert.deepEqual(openChangeCalls, [])
  })

  test('R006-06 非授信 subtract 金额 100：回归照常提交 value=50,000,000、recharge_amount=100、无 ratio', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 0.5 })
    clickButton('Subtract')
    setInputValue(findAmountInput('USD'), '100')

    await clickConfirmAndSettle()
    assert.equal(captured.length, 1, '非授信 subtract 正常金额应提交')
    const payload = captured[0]
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '充值')
    assert.equal(payload.value, 50_000_000)
    assert.equal(payload.recharge_amount, 100)
    assertNoRatio(payload, '非授信 subtract')
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })
})

describe('R-007 B6 授信冲回失败：只弹一次本地化错误提示', () => {
  test('R007-B6-01 HTTP 400 CREDIT_REVERSAL_EXCEED：仅 1 条映射文案（不弹英文 Axios 第二条）', async () => {
    await submitCancelAndSettle(
      'CREDIT_REVERSAL_EXCEED',
      '冲回金额超过当前可冲回上限 100',
      400
    )
    assertSingleLocalizedToast(REVERSAL_EXCEED_KEY, 'CREDIT_REVERSAL_EXCEED')
  })

  test('R007-B6-02 HTTP 403 CREDIT_ROUND_SETTLED：仅 1 条映射文案', async () => {
    await submitCancelAndSettle(
      'CREDIT_ROUND_SETTLED',
      '该授信轮已结清，当前可冲回上限为 0，请登记待核',
      403
    )
    assertSingleLocalizedToast(ROUND_SETTLED_KEY, 'CREDIT_ROUND_SETTLED')
  })

  test('R007-B6-03 HTTP 400 CREDIT_QUOTA_BASELINE_MISSING：仅 1 条基线缺失映射文案', async () => {
    await submitCancelAndSettle(
      'CREDIT_QUOTA_BASELINE_MISSING',
      '该授信轮缺少授予额度记录，无法计算冲回额度，请核对历史授信记录',
      400
    )
    assertSingleLocalizedToast(
      BASELINE_MISSING_KEY,
      'CREDIT_QUOTA_BASELINE_MISSING'
    )
  })

  test('R007-B6-04 HTTP 400 未知错误码：回退服务端 message，仅 1 条（非英文 Axios）', async () => {
    await submitCancelAndSettle(
      'CREDIT_R007_UNKNOWN_CODE',
      '服务端补充错误说明',
      400
    )
    assertSingleLocalizedToast('服务端补充错误说明', '未知错误码')
  })

  test('R007-B6-05 HTTP 200 业务失败（success:false）：仅 1 条服务端 message，不重复弹两次', async () => {
    await submitCancelAndSettle(undefined, '该用户不存在', 'business')
    assertSingleLocalizedToast('该用户不存在', 'HTTP 200 业务失败')
  })

  test('R007-B6-06 守卫：其它接口（manageUser）仍保留全局错误 toast，未被一并关闭', async () => {
    installAdapter()
    outcome = {
      kind: 'http-error',
      status: 400,
      message: 'other-api-error',
    }
    await assert.rejects(
      () => manageUser(42, 'enable'),
      'manageUser 应向上抛出 HTTP 错误'
    )
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20))
    })
    assert.equal(
      toastErrors.length,
      1,
      `其它接口应仍由全局拦截器提示 1 次，实际 ${JSON.stringify(toastErrors)}`
    )
    assert.equal(toastErrors[0], 'other-api-error')
    assert.equal(captured.length, 1, 'manageUser 应发出 1 次请求')
    assert.equal(captured[0].action, 'enable')
  })
})

describe('R-007 A1 TOKENS 授信冲回以 quota_delta_target(token) 为权威', () => {
  test('R007-A1-01 TOKENS 34,247 token（ratio=1、price=7.3）：预览 -34.2k、无拦截，payload 带 quota_delta_target=34,247', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 1,
      currentQuota: 6_849_315,
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('TOKENS'), '34247')

    assertTokenPreview(34_247, /-34\.2k(\s|=)/)
    assertNoRoundingAlert('TOKENS 34,247')

    const payload = await submitAndCapture()
    assert.equal(payload.id, 42)
    assert.equal(payload.action, 'add_quota')
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '授信')
    assert.equal(
      payload.quota_delta_target,
      34_247,
      'TOKENS 授信冲回必须以 token 数为权威传入 quota_delta_target=34,247（不得按当前比例/价格取整为 1 元）'
    )
    assertNoRatio(payload, 'TOKENS 34,247 授信冲回')
    assert.deepEqual(toastErrors, [], '成功提交不得弹错误提示')
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })

  test('R007-A1-02 TOKENS 34,246 token（ratio=1、price=7.3）：不再因 round<1 元拦截，可提交 quota_delta_target=34,246', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 1,
      currentQuota: 6_849_315,
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('TOKENS'), '34246')

    assertTokenPreview(34_246, /-34\.2k(\s|=)/)
    assertNoRoundingAlert('TOKENS 34,246')

    const payload = await submitAndCapture()
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '授信')
    assert.equal(
      payload.quota_delta_target,
      34_246,
      '34,246 token 折算约 0.499985 元、不得归零拒绝；必须带 quota_delta_target=34,246 提交'
    )
    assertNoRatio(payload, 'TOKENS 34,246 授信冲回')
    assert.deepEqual(toastErrors, [], '不得再弹「折算不足 1 元」或其他错误提示')
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })

  test('R007-A1-03 TOKENS 100,000 token（ratio=1、price=7.3）：预览 -100k，payload 带 quota_delta_target=100,000（不得取整为 1 元）', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 1,
      currentQuota: 6_849_315,
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('TOKENS'), '100000')

    assertTokenPreview(100_000, /-100k(\s|=)/)
    assertNoRoundingAlert('TOKENS 100,000')

    const payload = await submitAndCapture()
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '授信')
    assert.equal(
      payload.quota_delta_target,
      100_000,
      '100,000 token 必须以 quota_delta_target=100,000 提交；旧口径取整为 1 元会导致实扣 68,493 额度'
    )
    assertNoRatio(payload, 'TOKENS 100,000 授信冲回')
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })

  test('R007-A1-04 TOKENS 全部 6,849,315 token（¥100 授信）：预览 -6849.3k 且归零，payload 带 quota_delta_target=6,849,315', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 1,
      currentQuota: 6_849_315,
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('TOKENS'), '6849315')

    const text = bodyText()
    assertTokenPreview(6_849_315, /-6849\.3k(\s|=)/)
    assert.match(
      text,
      /=\s*0(?:\s|$)/,
      `全量 token 冲回预览结果应为 0，实际文本：${text}`
    )
    assertNoRoundingAlert('TOKENS 6,849,315')

    const payload = await submitAndCapture()
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '授信')
    assert.equal(
      payload.quota_delta_target,
      6_849_315,
      '全部 token 冲回应带 quota_delta_target=6,849,315，由后端收口结清'
    )
    assertNoRatio(payload, 'TOKENS 全部 token 授信冲回')
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })

  test('R007-A1-05 当前分组比例/价格变化（ratio=3、price=14.6）后 TOKENS 34,247：仍按 token 34,247 提交，不随价格比例偏移', async () => {
    await mountDialog({
      price: 14.6,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 3,
      currentQuota: 6_849_315,
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('TOKENS'), '34247')

    assertTokenPreview(34_247, /-34\.2k(\s|=)/)
    assertNoRoundingAlert('TOKENS 价格/比例变化')

    const payload = await submitAndCapture()
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '授信')
    assert.equal(
      payload.quota_delta_target,
      34_247,
      'token 数即权威，不因当前分组比例/价格变化而偏离原授予基线'
    )
    assertNoRatio(payload, 'TOKENS 价格/比例变化')
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })
})

describe('R-007 A1 回归守卫：非 TOKENS / 非授信金额路径不变', () => {
  test('R007-A1-06 非 TOKENS 授信冲回 100 元：payload 不带 quota_delta_target，仍按 recharge_amount=100 提交', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 1 })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('USD'), '100')

    const payload = await submitAndCapture()
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '授信')
    assert.equal(
      Object.hasOwn(payload, 'quota_delta_target'),
      false,
      '非 TOKENS 金额路径不得携带 quota_delta_target 字段'
    )
    assert.equal(payload.recharge_amount, 100)
    assert.equal(payload.value, 6_849_315)
    assertNoRatio(payload, '非 TOKENS 授信冲回 100 元')
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })

  test('R007-A1-07 非授信 subtract（充值）100 元：payload 不带 quota_delta_target，value=50,000,000、recharge_amount=100', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 0.5 })
    clickButton('Subtract')
    setInputValue(findAmountInput('USD'), '100')

    const payload = await submitAndCapture()
    assert.equal(payload.mode, 'subtract')
    assert.equal(payload.quota_type, '充值')
    assert.equal(
      Object.hasOwn(payload, 'quota_delta_target'),
      false,
      '非授信 subtract 不得携带 quota_delta_target 字段'
    )
    assert.equal(payload.value, 50_000_000)
    assert.equal(payload.recharge_amount, 100)
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })
})

describe('R-008 F 非 TOKENS 授信冲回：估算标注 + 实际扣减成功提示', () => {
  test('R008-F-01 非 TOKENS 减少+授信：预览区显示估算标注新键（按原授予额度分摊、以提交结果为准）', async () => {
    await mountDialog({ price: 14.6, topupGroupRatio: 1 })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('USD'), '100')

    const text = bodyText()
    assert.ok(
      text.includes('Current quota'),
      `原余额预览应保留，实际文本：${text}`
    )
    assert.ok(
      text.includes(R008_ESTIMATE_KEY),
      `非 TOKENS 授信冲回预览区应显示估算标注「${R008_ESTIMATE_KEY}」，实际文本：${text}`
    )
    assert.equal(alertText(), undefined, '估算标注不是错误告警（role=alert）')
  })

  test('R008-F-02 非 TOKENS 授信冲回成功：toast 显示响应 applied_quota/applied_amount 实际值，不用通用文案/估算值', async () => {
    // price=14.6：当前价估算预览 3,424,658；原授予比例 1、price=7.3 的实际扣减 6,849,315 / 100 元。
    await mountDialog({
      price: 14.6,
      topupGroupRatio: 1,
      responseData: { applied_quota: 6_849_315, applied_amount: 100 },
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('USD'), '100')

    await clickConfirmAndSettle()
    assert.equal(captured.length, 1, '应提交 1 次 POST /api/user/manage')
    assert.equal(
      toastSuccesses.length,
      1,
      `成功应只弹 1 条 toast，实际 ${JSON.stringify(toastSuccesses)}`
    )
    const toast = toastSuccesses[0]
    assert.notEqual(
      toast,
      GENERIC_SUCCESS,
      '响应带回 applied_quota/applied_amount 时不得继续使用通用成功文案'
    )
    assert.ok(
      toast.includes('Credit reversal succeeded'),
      `成功 toast 应使用新键「${R008_SUCCESS_KEY}」的文案，实际：${toast}`
    )
    assert.equal(
      toast.includes('{{'),
      false,
      `成功 toast 不得残留未替换占位符，实际：${toast}`
    )
    assert.match(
      toast,
      /(?:6,?849,?315|6,?849\.3k|6849\.3k)/,
      `成功 toast 应显示响应实际冲回额度 6,849,315，实际：${toast}`
    )
    assert.match(
      toast,
      /(?<!\d)100(?:\.0+)?(?!\d)/,
      `成功 toast 应显示响应实际冲回金额 100 元，实际：${toast}`
    )
    assert.equal(
      /3[,\s]?424[,\s]?658|3424\.7k/.test(toast),
      false,
      `成功 toast 不得显示当前价估算预览值 3,424,658，实际：${toast}`
    )
    assert.deepEqual(toastErrors, [], '成功提交不得弹错误提示')
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })

  test('R008-F-03 守卫：授信冲回成功但响应缺少 applied_quota/applied_amount 时回退通用成功文案', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 1, responseData: {} })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('USD'), '100')

    await clickConfirmAndSettle()
    assert.equal(captured.length, 1)
    assert.equal(toastSuccesses.length, 1)
    assert.equal(
      toastSuccesses[0],
      GENERIC_SUCCESS,
      `响应缺失实际扣减字段时应回退通用文案，实际：${JSON.stringify(toastSuccesses)}`
    )
    assert.equal(
      toastSuccesses[0].includes('undefined') ||
        toastSuccesses[0].includes('NaN'),
      false,
      '回退文案不得出现 undefined/NaN'
    )
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })

  test('R008-F-04 守卫：非授信 subtract（充值）不显示估算标注，成功仍用通用文案', async () => {
    await mountDialog({ price: 7.3, topupGroupRatio: 0.5 })
    clickButton('Subtract')
    setInputValue(findAmountInput('USD'), '100')

    const text = bodyText()
    assert.equal(
      text.includes(R008_ESTIMATE_KEY),
      false,
      '非授信 subtract 不得显示授信冲回估算标注'
    )
    await clickConfirmAndSettle()
    assert.equal(toastSuccesses.length, 1)
    assert.equal(toastSuccesses[0], GENERIC_SUCCESS)
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
  })

  test('R008-F-05 守卫：TOKENS 授信冲回预览是精确 token 目标，不显示非 TOKENS 估算标注', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 1,
      currentQuota: 5_000_000,
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findAmountInput('TOKENS'), '1000')

    const text = bodyText()
    assert.equal(
      text.includes(R008_ESTIMATE_KEY),
      false,
      'TOKENS 授信冲回预览是 token 权威目标，不得显示非 TOKENS 估算标注'
    )
    assert.ok(
      text.includes('-1k'),
      `TOKENS 预览仍按 token 展示（-1k），实际文本：${text}`
    )
  })

  test('R008-F-06 i18n：R-008 两个新键在 7 语存在、非空、非英文原样、占位符保留，并登记 static-keys', () => {
    const staticKeys = loadStaticKeys()
    for (const key of R008_NEW_KEYS) {
      assert.ok(
        staticKeys.includes(key),
        `static-keys.ts 未登记 R-008 文案键「${key}」`
      )
      for (const locale of LOCALES) {
        const dict = loadLocale(locale)
        assert.ok(
          Object.hasOwn(dict, key),
          `${locale} 缺少 R-008 文案键「${key}」`
        )
        const value = dict[key]
        assert.ok(
          typeof value === 'string' && value.trim().length > 0,
          `${locale} 的「${key}」译文为空`
        )
        if (locale === 'en') {
          assert.equal(value, key, 'en 的 R-008 新键值应为英文源串')
        } else {
          assert.notEqual(
            value,
            key,
            `${locale} 的「${key}」仍为英文原样，未翻译`
          )
        }
        if (key === R008_SUCCESS_KEY) {
          assert.ok(
            value.includes('{{quota}}'),
            `${locale} 的「${key}」缺少 {{quota}} 占位符`
          )
          assert.ok(
            value.includes('{{amount}}'),
            `${locale} 的「${key}」缺少 {{amount}} 占位符`
          )
        }
      }
    }
  })
})

describe('R-009 #2 授信冲回输入固定标注人民币 CNY', () => {
  test('R009-2-01 默认 USD 展示：减少+授信（非 TOKENS）label 为 Amount (CNY)，placeholder 标 CNY 且不含 USD', async () => {
    await mountDialog({ price: 7.3, quotaDisplayType: 'USD', topupGroupRatio: 1 })
    clickButton('Subtract')
    clickButton('Credit')

    const labelTexts = labels()
    assert.ok(
      labelTexts.some((text) => text.includes(R009_AMOUNT_CNY_KEY)),
      `非 TOKENS 授信冲回金额 label 应固定为「${R009_AMOUNT_CNY_KEY}」，实际 labels=${JSON.stringify(labelTexts)}`
    )
    assert.equal(
      labelTexts.some((text) => text.includes('Amount (USD)')),
      false,
      `USD 展示下授信冲回不得再标 Amount (USD)，实际 labels=${JSON.stringify(labelTexts)}`
    )

    const input = findOnlyAmountInput()
    assert.equal(
      /USD/i.test(input.placeholder),
      false,
      `授信冲回输入 placeholder 不得再出现 USD，实际：${input.placeholder}`
    )
    assert.match(
      input.placeholder,
      /(CNY|¥|人民币)/,
      `授信冲回输入 placeholder 应固定标注人民币 CNY/¥，实际：${input.placeholder}`
    )
  })

  test('R009-2-02 守卫：TOKENS 授信冲回仍按 token 标注，不显示 Amount (CNY)', async () => {
    await mountDialog({
      price: 7.3,
      quotaDisplayType: 'TOKENS',
      topupGroupRatio: 1,
      currentQuota: 5_000_000,
    })
    clickButton('Subtract')
    clickButton('Credit')

    const labelTexts = labels()
    assert.ok(
      labelTexts.some((text) => text.includes('Amount (Tokens)')),
      `TOKENS 分支应保持 Amount (Tokens)，实际 labels=${JSON.stringify(labelTexts)}`
    )
    assert.equal(
      labelTexts.some((text) => text.includes(R009_AMOUNT_CNY_KEY)),
      false,
      'TOKENS 分支不应显示 Amount (CNY)'
    )
    assert.equal(
      findOnlyAmountInput().placeholder,
      'Enter amount in tokens',
      'TOKENS placeholder 保持 Enter amount in tokens'
    )
  })

  test('R009-2-03 守卫：非授信 subtract（USD 充值）仍按展示币种标注 Amount (USD)', async () => {
    await mountDialog({ price: 7.3, quotaDisplayType: 'USD', topupGroupRatio: 1 })
    clickButton('Subtract')

    const labelTexts = labels()
    assert.ok(
      labelTexts.some((text) => text.includes('Amount (USD)')),
      `非授信 subtract 应保持 Amount (USD)，实际 labels=${JSON.stringify(labelTexts)}`
    )
    assert.equal(
      labelTexts.some((text) => text.includes(R009_AMOUNT_CNY_KEY)),
      false,
      '非授信 subtract 不应显示 Amount (CNY)'
    )
    assert.equal(findOnlyAmountInput().placeholder, 'Enter amount in USD')
  })

  test('R009-2-04 i18n：新键 Amount (CNY) 在 7 语存在、非空且非英文原样，并登记 static-keys', () => {
    const staticKeys = loadStaticKeys()
    assert.ok(
      staticKeys.includes(R009_AMOUNT_CNY_KEY),
      `static-keys.ts 未登记 R-009 文案键「${R009_AMOUNT_CNY_KEY}」`
    )
    for (const locale of LOCALES) {
      const dict = loadLocale(locale)
      assert.ok(
        Object.hasOwn(dict, R009_AMOUNT_CNY_KEY),
        `${locale} 缺少 R-009 文案键「${R009_AMOUNT_CNY_KEY}」`
      )
      const value = dict[R009_AMOUNT_CNY_KEY]
      assert.ok(
        typeof value === 'string' && value.trim().length > 0,
        `${locale} 的「${R009_AMOUNT_CNY_KEY}」译文为空`
      )
      if (locale === 'en') {
        assert.equal(value, R009_AMOUNT_CNY_KEY)
      } else {
        assert.notEqual(
          value,
          R009_AMOUNT_CNY_KEY,
          `${locale} 的「${R009_AMOUNT_CNY_KEY}」仍为英文原样，未翻译`
        )
      }
    }
  })
})

describe('R-009 P1 / R-010 #2 授信冲回成功 toast 金额固定按人民币 CNY 格式化', () => {
  test('R009-P1-01（R-010 #2 修订）USD 展示：成功提示固定显示 ¥100（非 $100，applied_amount 恒为元）', async () => {
    await mountDialog({
      price: 14.6,
      quotaDisplayType: 'USD',
      topupGroupRatio: 1,
      responseData: { applied_quota: 6_849_315, applied_amount: 100 },
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findOnlyAmountInput(), '100')

    await clickConfirmAndSettle()
    assert.equal(captured.length, 1, '应提交 1 次 POST /api/user/manage')
    assert.equal(
      toastSuccesses.length,
      1,
      `成功应仅 1 条 toast，实际 ${JSON.stringify(toastSuccesses)}`
    )
    const toast = toastSuccesses[0]
    assert.ok(
      toast.includes('Credit reversal succeeded'),
      `成功 toast 应使用 R-008 新键文案，实际：${toast}`
    )
    assert.match(
      toast,
      /¥\s?100(?:\.0+)?/,
      `USD 展示下成功提示应固定按人民币 CNY 格式化显示 ¥100，实际：${toast}`
    )
    assert.equal(
      toast.includes('$'),
      false,
      `USD 展示下成功提示不得跟随展示币种显示 $，实际：${toast}`
    )
    assert.match(
      toast,
      /6,?849,?315/,
      `成功 toast 仍应显示实际冲回额度 6,849,315，实际：${toast}`
    )
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })

  test('R010-2-02 CUSTOM 展示（¤）：成功提示仍固定显示 ¥100，不跟随自定义币种符号', async () => {
    await mountDialog({
      price: 14.6,
      quotaDisplayType: 'CUSTOM',
      topupGroupRatio: 1,
      responseData: { applied_quota: 6_849_315, applied_amount: 100 },
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findOnlyAmountInput(), '100')

    await clickConfirmAndSettle()
    assert.equal(captured.length, 1, '应提交 1 次 POST /api/user/manage')
    assert.equal(
      toastSuccesses.length,
      1,
      `成功应仅 1 条 toast，实际 ${JSON.stringify(toastSuccesses)}`
    )
    const toast = toastSuccesses[0]
    assert.ok(
      toast.includes('Credit reversal succeeded'),
      `成功 toast 应使用 R-008 新键文案，实际：${toast}`
    )
    assert.match(
      toast,
      /¥\s?100(?:\.0+)?/,
      `CUSTOM 展示下成功提示应固定按人民币 CNY 格式化显示 ¥100，实际：${toast}`
    )
    assert.equal(
      toast.includes('¤'),
      false,
      `CUSTOM 展示下成功提示不得跟随自定义币种符号 ¤，实际：${toast}`
    )
    assert.equal(
      toast.includes('$'),
      false,
      `CUSTOM 展示下成功提示不得出现 $，实际：${toast}`
    )
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
    assert.deepEqual(openChangeCalls, [false], '成功后关闭弹窗')
  })

  test('R009-P1-02 守卫：CNY 展示：成功 toast 仍显示 ¥100（格式化后口径保持）', async () => {
    await mountDialog({
      price: 14.6,
      quotaDisplayType: 'CNY',
      topupGroupRatio: 1,
      responseData: { applied_quota: 6_849_315, applied_amount: 100 },
    })
    clickButton('Subtract')
    clickButton('Credit')
    setInputValue(findOnlyAmountInput(), '100')

    await clickConfirmAndSettle()
    assert.equal(captured.length, 1)
    assert.equal(toastSuccesses.length, 1)
    const toast = toastSuccesses[0]
    assert.ok(toast.includes(R009_SUCCESS_KEY.split(':')[0]))
    assert.match(
      toast,
      /¥\s?100(?:\.0+)?/,
      `CNY 展示下成功 toast 应显示 ¥100，实际：${toast}`
    )
    assert.equal(
      toast.includes('$'),
      false,
      `CNY 展示下成功 toast 不应出现 $，实际：${toast}`
    )
    await waitFor(() => successCalls === 1, '成功后 onSuccess 被调用')
  })
})
