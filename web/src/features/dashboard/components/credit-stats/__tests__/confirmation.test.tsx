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
// R-012 合并文件：credit-stats/__tests__/confirmation.test.tsx（原 6 个文件合并；断言原样搬移，未删用例）
// 来源与用例清单：
//   fix-f9-confirmation.test.tsx（6）→ F-9/BUG-015+BUG-018 确认契约与 frozen/enabled 状态
//   fix-r009-confirmation-panel.test.tsx（9）→ R-009 #8 确认面板 4 业务码分流 + Enable 禁用 + 新键七语（6）
//       + R-009 #9 mutation meta.skipGlobalError / main.tsx 全局 onError 跳过（2，含 R010-5-01）
//   r004-6-credit-mutation-error-baseline.test.ts（3）→ R-004-6 第 9 码 CREDIT_QUOTA_BASELINE_MISSING 映射与七语
//   t017a-confirmation.test.tsx（11）→ T-017 确认管理前端契约（12-18 撞卡裁定恢复版；CP17-01..06）
//   t017-confirmation-contract.test.ts（4）→ T-017 确认 API 与错误契约
//   t017-confirmation-panel.test.tsx（4）→ T-017 确认面板交互（空态/只读、未冻结、争议排除、版本冲突刷新）
// 合并说明：
//   - 仅合并公共夹具/helper：happy-dom 全局、i18n（统一加载完整 en 字典；en 值与源键一致）、
//     axios adapter（GET 返回 getData / POST 返回 posts+postError，原 fix-r009 适配器为超集；
//     mount 在 api.defaults.adapter 仍为原始 adapter 时才安装默认 adapter，保留各用例自定义 adapter）、
//     toast 记录、mount/unmount/button/checkbox/waitFor/类型断言；
//   - 命名冲突处理：原 fix-f9 的 ROW 与 fix-r009 的 PENDING_ROW 同值，统一为 PENDING_ROW；
//     fixture 默认 frozen 取 true（原 fix-f9 用例均显式传 frozen/enabled；fix-r009 用例全部显式或依赖 enabled:false）；
//     原 r004-6 的 t 重命名为 r004IdentityT；原 t017-confirmation-contract 的 successResponse 统一为 apiResponse；
//     原 t017-confirmation-panel 的 mount 返回值由 element 改为 { element, queryClient }（同 fix-f9/fix-r009 统一 mount）；
//   - 断言与条件未改；未删除任何用例。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { after, afterEach, describe, test } from 'node:test'
import { Window } from 'happy-dom'
import type { AxiosResponse, InternalAxiosRequestConfig } from 'axios'
import type { ReactElement } from 'react'
import type { Root } from 'react-dom/client'
import type { QueryClient } from '@tanstack/react-query'

import {
  confirmCreditConfirmation,
  enableCreditConfirmation,
  fetchCreditConfirmation,
  freezeCreditConfirmation,
} from '../api'
import {
  CreditMutationError,
  getCreditMutationErrorMessage,
  normalizeCreditError,
} from '../lib/credit-mutation-error'
import type {
  CreditConfirmationConfirmPayload,
  CreditConfirmationResponse,
  CreditConfirmationRow,
  CreditConfirmationVersion,
} from '../types'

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

const { act, createElement } = await import('react')
const { createRoot } = await import('react-dom/client')
const {
  notifyManager,
  QueryClient: QueryClientCtor,
  QueryClientProvider,
} = await import('@tanstack/react-query')
const { createInstance } = await import('i18next')
const { I18nextProvider } = await import('react-i18next')
const { AxiosHeaders } = await import('axios')
const { toast } = await import('sonner')
const { api } = await import('../../../../../lib/api')
const { ConfirmationPanel } = await import('../confirmation-panel')

const PANEL_SRC = readFileSync(new URL('../confirmation-panel.tsx', import.meta.url), 'utf8')
const API_SRC = readFileSync(new URL('../api.ts', import.meta.url), 'utf8')
const TYPES_SRC = readFileSync(new URL('../types.ts', import.meta.url), 'utf8')
const ENTRY_SRC = readFileSync(new URL('../credit-stats.tsx', import.meta.url), 'utf8')

const LOCALES = ['en', 'zh', 'zh-TW', 'fr', 'ja', 'ru', 'vi'] as const

function loadLocale(locale: string): Record<string, string> {
  const url = new URL(
    `../../../../../i18n/locales/${locale}.json`,
    import.meta.url
  )
  const data = JSON.parse(readFileSync(url, 'utf8')) as {
    translation?: Record<string, string>
  }
  return data.translation ?? (data as unknown as Record<string, string>)
}

function loadStaticKeys(): string {
  const url = new URL('../../../../../i18n/static-keys.ts', import.meta.url)
  return readFileSync(url, 'utf8')
}

const enDict = loadLocale('en')
const i18n = createInstance()
await i18n.init({
  lng: 'en',
  fallbackLng: 'en',
  resources: { en: { translation: enDict } },
})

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

// ---- 共享编译期断言 helper ----
type _Expect<T extends true> = T
type _Equal<X, Y> = (<T>() => T extends X ? 1 : 2) extends (<T>() => T extends Y ? 1 : 2)
  ? true
  : false
type _Extends<X, Y> = X extends Y ? true : false

// 来源 fix-f9：CreditConfirmationResponse 保留 frozen/enabled。
type _HasFrozen = _Expect<_Extends<CreditConfirmationResponse['frozen'], boolean | undefined>>
type _HasEnabled = _Expect<_Extends<CreditConfirmationResponse['enabled'], boolean | undefined>>
export type _FixF9TypeAssertions = [_HasFrozen, _HasEnabled]

// ---- 共享 fixture（来源 fix-f9 的 ROW 与 fix-r009 的 PENDING_ROW 同值，统一为 PENDING_ROW） ----
const PENDING_ROW: CreditConfirmationRow = {
  user_id: 7,
  total_credit: 100,
  total_repayment: 20,
  outstanding: 80,
  excess: 0,
  disputed: false,
  confirmed: false,
}

function fixture(
  overrides: Partial<CreditConfirmationResponse> = {}
): CreditConfirmationResponse {
  return {
    version: { count: 2, max_id: 2 },
    rows: [PENDING_ROW],
    frozen: true,
    enabled: false,
    ...overrides,
  }
}

// ---- 来源 fix-r009 面板夹具 ----
const CONFIRMED_ROW: CreditConfirmationRow = {
  user_id: 8,
  total_credit: 100,
  total_repayment: 100,
  outstanding: 0,
  excess: 0,
  disputed: false,
  confirmed: true,
}
const DISPUTED_ROW: CreditConfirmationRow = {
  user_id: 9,
  total_credit: 100,
  total_repayment: 20,
  outstanding: 80,
  excess: 0,
  disputed: true,
  confirmed: false,
}
const CONFIRMED_ROW2: CreditConfirmationRow = {
  user_id: 10,
  total_credit: 50,
  total_repayment: 50,
  outstanding: 0,
  excess: 0,
  disputed: false,
  confirmed: true,
}

const originalAdapter = api.defaults.adapter
let getCalls = 0
let getData: CreditConfirmationResponse = fixture()
let postError: { code: string; message: string } | null = null
const posts: Array<{ url: string; payload: unknown }> = []

function installAdapter(): void {
  const adapter = async (config: InternalAxiosRequestConfig) => {
    const method = (config.method ?? '').toLowerCase()
    if (
      method === 'get' &&
      config.url === '/api/credit_stats/confirmation'
    ) {
      getCalls += 1
      return {
        data: { success: true, message: '', data: getData },
        status: 200,
        statusText: 'OK',
        headers: new AxiosHeaders(),
        config,
      }
    }
    if (method === 'post') {
      const payload =
        typeof config.data === 'string'
          ? (JSON.parse(config.data) as unknown)
          : config.data
      posts.push({ url: config.url ?? '', payload })
      if (postError) {
        return {
          data: {
            success: false,
            code: postError.code,
            message: postError.message,
          },
          status: 200,
          statusText: 'OK',
          headers: new AxiosHeaders(),
          config,
        }
      }
      return {
        data: { success: true, message: '', data: null },
        status: 200,
        statusText: 'OK',
        headers: new AxiosHeaders(),
        config,
      }
    }
    throw new Error(`Unexpected request in test: ${method} ${config.url}`)
  }
  api.defaults.adapter = adapter as unknown as typeof api.defaults.adapter
}

let root: Root | undefined
let client: QueryClient | undefined
let container: HTMLDivElement | undefined

async function unmount(): Promise<void> {
  if (root) {
    await act(async () => root?.unmount())
    root = undefined
  }
  container?.remove()
  container = undefined
  client?.clear()
  client = undefined
}

afterEach(async () => {
  await unmount()
  api.defaults.adapter = originalAdapter
  getCalls = 0
  getData = fixture()
  postError = null
  posts.length = 0
  toastErrors.length = 0
  toastSuccesses.length = 0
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

async function mount(
  data: CreditConfirmationResponse,
  canEdit = true
): Promise<{ element: HTMLDivElement; queryClient: QueryClient }> {
  getData = data
  // 保留用例自定义 adapter（fix-f9 / t017-panel 会先设置 api.defaults.adapter）；
  // 仅当仍为原始 adapter 时安装统一的 GET/POST 适配器（fix-r009 用例）。
  if (api.defaults.adapter === originalAdapter) installAdapter()
  const queryClient = new QueryClientCtor({
    defaultOptions: {
      queries: { retry: false, staleTime: Infinity },
      mutations: { retry: false },
    },
  })
  client = queryClient
  queryClient.setQueryData(['credit-confirmation'], data)
  const panelRoot = document.createElement('div')
  container = panelRoot
  document.body.append(panelRoot)
  root = createRoot(panelRoot)
  const element: ReactElement = createElement(
    I18nextProvider,
    { i18n },
    createElement(
      QueryClientProvider,
      { client: queryClient },
      createElement(ConfirmationPanel, { canEdit, onClose: () => {} })
    )
  )
  await act(async () => {
    root?.render(element)
  })
  await waitFor(
    () => Boolean(findButtonOrUndefined(panelRoot, 'Freeze credit writes')),
    'ConfirmationPanel rendered'
  )
  return { element: panelRoot, queryClient }
}

function findButtonOrUndefined(
  element: HTMLElement,
  label: string
): HTMLButtonElement | undefined {
  return [...element.querySelectorAll('button')].find(
    (item) => item.textContent?.trim() === label
  ) as HTMLButtonElement | undefined
}

function button(element: HTMLElement, label: string): HTMLButtonElement {
  const found = findButtonOrUndefined(element, label)
  assert.ok(found, `找不到按钮：${label}`)
  return found
}

function checkbox(element: HTMLElement, userId = 7): HTMLInputElement {
  const found = element.querySelector<HTMLInputElement>(
    `input[aria-label="Select customer ${userId}"]`
  )
  assert.ok(found, `找不到客户 ${userId} 复选框`)
  return found
}

function apiResponse(config: InternalAxiosRequestConfig, data: unknown): AxiosResponse {
  return { config, status: 200, statusText: 'OK', headers: new AxiosHeaders(), data }
}

function mutationDone(queryClient: QueryClient): Promise<void> {
  return new Promise<void>((resolve) => {
    const unsubscribe = queryClient.getMutationCache().subscribe((event) => {
      if (event.mutation?.state.status === 'success') {
        unsubscribe?.()
        resolve()
      }
    })
  })
}

interface MutationLike {
  meta?: { skipGlobalError?: boolean }
  options?: { meta?: { skipGlobalError?: boolean } }
  state?: { status?: string }
}

function waitForMutationError(
  queryClient: QueryClient
): Promise<MutationLike> {
  return new Promise((resolve) => {
    const unsubscribe = queryClient
      .getMutationCache()
      .subscribe((event) => {
        if (event.mutation?.state.status === 'error') {
          unsubscribe()
          resolve(event.mutation as unknown as MutationLike)
        }
      })
  })
}

async function clickAndWaitMutationError(
  queryClient: QueryClient,
  action: () => void
): Promise<MutationLike> {
  const errorPromise = waitForMutationError(queryClient)
  await act(async () => {
    action()
  })
  let mutation: MutationLike | undefined
  await act(async () => {
    mutation = await errorPromise
    await new Promise((resolve) => setTimeout(resolve, 20))
  })
  assert.ok(mutation, '应捕获 mutation error')
  return mutation
}

function mutationSkipGlobalError(mutation: MutationLike): boolean | undefined {
  return mutation.meta?.skipGlobalError ?? mutation.options?.meta?.skipGlobalError
}

// ---- 来源 fix-r009 文案键常量 ----
const KEY_NOT_FROZEN =
  'Freeze credit writes before confirming selected customers'
const KEY_DISPUTED =
  'Selected customers include disputed records and cannot be confirmed'
const KEY_UNCONFIRMED =
  'Confirm all non-disputed customers before enabling credit rounds'
const KEY_VERSION_CONFLICT =
  'Credit confirmation has changed. Refresh and try again'
const KEY_ALREADY_ENABLED = 'Credit confirmation is already enabled'
const R009_PANEL_KEYS = [
  KEY_NOT_FROZEN,
  KEY_DISPUTED,
  KEY_UNCONFIRMED,
] as const

// ---- 来源 r004-6 常量 ----
const CODE = 'CREDIT_QUOTA_BASELINE_MISSING'
const KEY =
  'Credit quota baseline is missing; cannot reverse. Please check the historical credit records'
const r004IdentityT = (key: string): string => key

// ---- 来源 t017-confirmation-contract 常量 ----
const responseFixture: CreditConfirmationResponse = {
  version: { count: 2, max_id: 8 },
  rows: [
    {
      user_id: 7,
      total_credit: 100,
      total_repayment: 20,
      outstanding: 80,
      excess: 0,
      disputed: false,
      confirmed: false,
    },
  ],
}
const confirmPayload: CreditConfirmationConfirmPayload = {
  version: responseFixture.version,
  user_ids: [7],
}

// ---- 来源 t017a 常量/编译期断言/校验器 ----
const CONFIRMATION_LIST_PATH = '/api/credit_stats/confirmation'
const CONFIRMATION_ACTION_PATHS = {
  freeze: '/api/credit_stats/confirmation/freeze',
  confirm: '/api/credit_stats/confirmation/confirm',
  enable: '/api/credit_stats/confirmation/enable',
} as const
const PERMISSION_KEY = 'credit_stats_confirmation_edit'

type _VersionCountNumber = _Expect<_Equal<CreditConfirmationVersion['count'], number>>
type _VersionMaxIdNumber = _Expect<_Equal<CreditConfirmationVersion['max_id'], number>>
type _RowUserIdNumber = _Expect<_Equal<CreditConfirmationRow['user_id'], number>>
type _RowTotalCreditNumber = _Expect<_Equal<CreditConfirmationRow['total_credit'], number>>
type _RowTotalRepaymentNumber = _Expect<_Equal<CreditConfirmationRow['total_repayment'], number>>
type _RowOutstandingNumber = _Expect<_Equal<CreditConfirmationRow['outstanding'], number>>
type _RowExcessNumber = _Expect<_Equal<CreditConfirmationRow['excess'], number>>
type _RowDisputedBoolean = _Expect<_Equal<CreditConfirmationRow['disputed'], boolean>>
type _RowConfirmedBoolean = _Expect<_Equal<CreditConfirmationRow['confirmed'], boolean>>
type _RespHasVersion = _Expect<_Equal<CreditConfirmationResponse['version'], CreditConfirmationVersion>>
type _RespHasRows = _Expect<_Equal<CreditConfirmationResponse['rows'], CreditConfirmationRow[]>>
type _PayloadVersion = _Expect<
  _Equal<CreditConfirmationConfirmPayload['version'], CreditConfirmationVersion>
>
type _PayloadUserIds = _Expect<
  _Extends<CreditConfirmationConfirmPayload['user_ids'], number[]>
>
export type _T017AAssertionsReferenced = [
  _VersionCountNumber,
  _VersionMaxIdNumber,
  _RowUserIdNumber,
  _RowTotalCreditNumber,
  _RowTotalRepaymentNumber,
  _RowOutstandingNumber,
  _RowExcessNumber,
  _RowDisputedBoolean,
  _RowConfirmedBoolean,
  _RespHasVersion,
  _RespHasRows,
  _PayloadVersion,
  _PayloadUserIds,
]

function validateConfirmationList(data: unknown): CreditConfirmationResponse {
  assert.equal(typeof data, 'object', '响应 data 必须是对象')
  const d = data as { version?: unknown; rows?: unknown }
  const v = d.version as { count?: unknown; max_id?: unknown }
  assert.equal(typeof v?.count, 'number', 'version.count 必须是 number')
  assert.equal(typeof v?.max_id, 'number', 'version.max_id 必须是 number')
  assert.ok(Array.isArray(d.rows), 'rows 必须是数组')
  for (const row of d.rows as CreditConfirmationRow[]) {
    for (const f of [
      'user_id',
      'total_credit',
      'total_repayment',
      'outstanding',
      'excess',
      'disputed',
      'confirmed',
    ] as const) {
      assert.ok(f in row, `rows 行缺字段 ${f}`)
    }
    assert.equal(typeof row.user_id, 'number')
    assert.equal(typeof row.total_credit, 'number')
    assert.equal(typeof row.total_repayment, 'number')
    assert.equal(typeof row.outstanding, 'number')
    assert.equal(typeof row.excess, 'number')
    assert.equal(typeof row.disputed, 'boolean')
    assert.equal(typeof row.confirmed, 'boolean')
  }
  return data as CreditConfirmationResponse
}

function validateConfirmPayload(payload: unknown): CreditConfirmationConfirmPayload {
  assert.equal(typeof payload, 'object', 'confirm 请求体必须是对象')
  const p = payload as { version?: unknown; user_ids?: unknown }
  const v = p.version as { count?: unknown; max_id?: unknown }
  assert.equal(typeof v?.count, 'number', 'confirm.version.count 必填 number')
  assert.equal(typeof v?.max_id, 'number', 'confirm.version.max_id 必填 number')
  assert.ok(
    Array.isArray(p.user_ids) && p.user_ids.length > 0,
    'confirm.user_ids 必须非空数组'
  )
  for (const id of p.user_ids as unknown[]) {
    assert.equal(typeof id, 'number', 'user_ids 元素必须是 number')
    const n = id as number
    assert.ok(Number.isInteger(n) && n > 0, 'user_ids 元素必须正整数')
  }
  return payload as CreditConfirmationConfirmPayload
}

const ERROR_CODE_EXPECTED_MESSAGE_KEYS: Record<string, string> = {
  CREDIT_BIZNO_CONFLICT: 'Repayment business number already exists with a different amount',
  CREDIT_NO_ACTIVE_ROUND: 'No active credit round',
  CREDIT_DISPOSAL_EXCEED: 'Disposal amount exceeds pending amount',
  // FROZEN 走服务端 message 双文案：争议 → 专属键；空/冻结文案 → 冻结键
  CREDIT_CONFIRMATION_FROZEN: 'Credit writes are paused until historical confirmation is complete',
  CREDIT_CONFIRMATION_ENABLED: 'Credit confirmation is already enabled',
  CREDIT_CONFIRMATION_VERSION_CONFLICT: 'Credit confirmation has changed. Refresh and try again',
  CREDIT_CONFIRMATION_INVALID_USER: 'Selected customers cannot be confirmed',
  CREDIT_CH_UNSUPPORTED: 'Credit confirmation is unavailable with ClickHouse',
} as const

const identityT = (key: string): string => key


describe('F-9 confirmation contract and frozen state (BUG-015 + BUG-018)', () => {
  test('type/API contract keeps frozen and enabled through fetchCreditConfirmation', async () => {
    assert.ok(TYPES_SRC.includes('frozen?: boolean'))
    assert.ok(TYPES_SRC.includes('enabled?: boolean'))
    assert.ok(API_SRC.includes('return res.data.data'))
    const response = fixture({ frozen: true, enabled: false })
    api.defaults.adapter = async (config) =>
      apiResponse(config, { success: true, data: response })
    const fetched = await fetchCreditConfirmation()
    assert.equal(fetched.frozen, true)
    assert.equal(fetched.enabled, false)
  })

  test('GET frozen=true initializes frozen so selected row can confirm without clicking Freeze', async () => {
    const posts: Array<{ url: string; payload?: unknown }> = []
    api.defaults.adapter = async (config) => {
      if (config.method === 'post') {
        posts.push({
          url: String(config.url),
          payload: typeof config.data === 'string' ? JSON.parse(config.data) : config.data,
        })
        return apiResponse(config, { success: true, data: null })
      }
      return apiResponse(config, { success: true, data: fixture({ frozen: true, enabled: false }) })
    }
    const { element, queryClient } = await mount(fixture({ frozen: true, enabled: false }))
    await act(async () => checkbox(element).click())
    const confirmButton = button(element, 'Confirm selected customers')
    assert.equal(confirmButton.disabled, false, 'frozen=true from GET must enable confirm')
    const done = mutationDone(queryClient)
    await act(async () => confirmButton.click())
    await act(async () => {
      await done
    })
    assert.equal(posts.length, 1)
    assert.equal(posts[0].url, '/api/credit_stats/confirmation/confirm')
    assert.deepEqual(posts[0].payload, {
      version: { count: 2, max_id: 2 },
      user_ids: [7],
    })
  })

  test('enabled=true/frozen=false, pristine(false,false) and legacy response keep confirm disabled', async () => {
    const variants: Array<{ name: string; data: CreditConfirmationResponse }> = [
      { name: 'enabled', data: fixture({ frozen: false, enabled: true }) },
      { name: 'pristine', data: fixture({ frozen: false, enabled: false }) },
      {
        name: 'legacy',
        data: { version: { count: 2, max_id: 2 }, rows: [PENDING_ROW] },
      },
    ]
    for (const variant of variants) {
      const posts: string[] = []
      api.defaults.adapter = async (config) => {
        if (config.method === 'post') posts.push(String(config.url))
        return apiResponse(config, {
          success: true,
          data: variant.data,
        })
      }
      const { element } = await mount(variant.data)
      await act(async () => checkbox(element).click())
      const confirmButton = button(element, 'Confirm selected customers')
      assert.equal(confirmButton.disabled, true, `${variant.name} must disable confirm`)
      assert.equal(button(element, 'Freeze credit writes').disabled, false)
      await act(async () => confirmButton.click())
      assert.equal(posts.length, 0, `${variant.name} must not post confirm`)
      await unmount()
    }
  })

  test('confirm success invalidates credit-confirmation and credit-details-summary (and keeps credit-summary)', async () => {
    let confirmationGets = 0
    api.defaults.adapter = async (config) => {
      if (config.method === 'post') {
        return apiResponse(config, { success: true, data: null })
      }
      if (String(config.url) === '/api/credit_stats/confirmation') confirmationGets += 1
      return apiResponse(config, { success: true, data: fixture({ frozen: true, enabled: false }) })
    }
    const { element, queryClient } = await mount(fixture({ frozen: true, enabled: false }))
    queryClient.setQueryData(['credit-details-summary', { view: 'current' }], { rows: [] })
    queryClient.setQueryData(['credit-summary'], {})
    queryClient.setQueryData(['unrelated-key'], {})
    const detailKey = ['credit-details-summary', { view: 'current' }]
    assert.equal(queryClient.getQueryState(detailKey)?.isInvalidated, false)

    await act(async () => checkbox(element).click())
    const confirmButton = button(element, 'Confirm selected customers')
    const done = mutationDone(queryClient)
    await act(async () => confirmButton.click())
    await act(async () => {
      await done
    })
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0))
    })

    assert.ok(confirmationGets >= 1, 'credit-confirmation must be invalidated/refetched')
    assert.equal(
      queryClient.getQueryState(detailKey)?.isInvalidated,
      true,
      'credit-details-summary must be invalidated on confirm success'
    )
    assert.equal(
      queryClient.getQueryState(['credit-summary'])?.isInvalidated,
      true,
      'existing credit-summary invalidation retained'
    )
    assert.equal(
      queryClient.getQueryState(['unrelated-key'])?.isInvalidated,
      false,
      'unrelated query must stay untouched'
    )
  })

  test('remount/refetch keeps frozen state and server truth can override it', async () => {
    api.defaults.adapter = async (config) =>
      apiResponse(config, { success: true, data: fixture({ frozen: true, enabled: false }) })
    const first = await mount(fixture({ frozen: true, enabled: false }))
    await act(async () => checkbox(first.element).click())
    assert.equal(button(first.element, 'Confirm selected customers').disabled, false)
    await unmount()

    const second = await mount(fixture({ frozen: true, enabled: false }))
    await act(async () => checkbox(second.element).click())
    assert.equal(
      button(second.element, 'Confirm selected customers').disabled,
      false,
      'remount must initialize frozen=true from response'
    )

    await act(async () => {
      second.queryClient.setQueryData(
        ['credit-confirmation'],
        fixture({ frozen: false, enabled: true })
      )
      await new Promise<void>((resolve) => notifyManager.schedule(resolve))
    })
    assert.equal(
      button(second.element, 'Confirm selected customers').disabled,
      true,
      'server truth frozen=false/enabled=true must override local state'
    )
  })

  test('source wiring keeps both invalidations and reads frozen from GET response', () => {
    assert.ok(PANEL_SRC.includes("invalidateQueries({ queryKey: ['credit-confirmation'] })"))
    assert.ok(PANEL_SRC.includes("invalidateQueries({ queryKey: ['credit-details-summary'] })"))
    assert.ok(PANEL_SRC.includes('query.data?.frozen !== undefined'))
    assert.ok(PANEL_SRC.includes('setFrozen(query.data.frozen)'))
  })
})

describe('R-009 #8 确认面板：4 业务码分流 + Enable 禁用条件 + 新键七语', () => {
  test('R009-8-01 未冻结（!frozen）时 Enable 按钮必须禁用（即使无待确认客户）', async () => {
    const { element } = await mount(
      fixture({
        rows: [CONFIRMED_ROW, DISPUTED_ROW],
        frozen: false,
        enabled: false,
      })
    )
    assert.equal(
      button(element, 'Enable credit rounds').disabled,
      true,
      '!frozen 时 Enable 必须禁用'
    )
    assert.equal(
      button(element, 'Freeze credit writes').disabled,
      false,
      '可编辑且未冻结时 Freeze 应可用'
    )
  })

  test('R009-8-02 已冻结但存在未确认非争议客户时 Enable 按钮必须禁用', async () => {
    const { element } = await mount(
      fixture({
        rows: [CONFIRMED_ROW, CONFIRMED_ROW2, PENDING_ROW],
        frozen: true,
        enabled: false,
      })
    )
    assert.equal(
      button(element, 'Enable credit rounds').disabled,
      true,
      '存在 !confirmed && !disputed 的待确认客户时 Enable 必须禁用'
    )
  })

  test('R009-8-03 守卫：已冻结且仅剩已确认/争议客户时 Enable 按钮可用', async () => {
    const { element } = await mount(
      fixture({
        rows: [CONFIRMED_ROW, DISPUTED_ROW],
        frozen: true,
        enabled: false,
      })
    )
    assert.equal(
      button(element, 'Enable credit rounds').disabled,
      false,
      '冻结且无未确认非争议客户时 Enable 应可用'
    )
  })

  test('R009-8-04 守卫：真 VERSION_CONFLICT 仍刷新并清空勾选、禁用确认（既有行为不回归）', async () => {
    const initial = fixture({
      version: { count: 1, max_id: 1 },
      rows: [PENDING_ROW],
      frozen: true,
      enabled: false,
    })
    postError = {
      code: 'CREDIT_CONFIRMATION_VERSION_CONFLICT',
      message: 'RAW_BACKEND_VERSION_REASON',
    }
    const { element, queryClient } = await mount(initial)
    getData = fixture({
      version: { count: 2, max_id: 2 },
      rows: [PENDING_ROW],
      frozen: false,
      enabled: false,
    })
    await act(async () => {
      checkbox(element).click()
    })
    assert.equal(
      button(element, 'Confirm selected customers').disabled,
      false,
      '冻结且已勾选时可确认'
    )
    await clickAndWaitMutationError(queryClient, () => {
      button(element, 'Confirm selected customers').click()
    })
    await waitFor(() => getCalls >= 1, '真冲突后应刷新确认列表')
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 20))
    })
    assert.equal(
      checkbox(element).checked,
      false,
      '真 VERSION_CONFLICT 后应清空勾选'
    )
    assert.equal(
      button(element, 'Confirm selected customers').disabled,
      true,
      '真 VERSION_CONFLICT 后应禁用确认直到重新冻结/勾选'
    )
    assert.equal(toastErrors.length, 1, '仅 1 条本地错误提示')
    assert.equal(toastErrors[0], KEY_VERSION_CONFLICT)
    assert.equal(
      toastErrors[0].includes('RAW_BACKEND_VERSION_REASON'),
      false,
      '不显示后端原始 message'
    )
  })

  test('R010-5-01 CREDIT_CONFIRMATION_ENABLED 同路径：刷新列表、重置 frozen 并清空勾选', async () => {
    const initial = fixture({
      version: { count: 1, max_id: 1 },
      rows: [PENDING_ROW],
      frozen: true,
      enabled: false,
    })
    postError = {
      code: 'CREDIT_CONFIRMATION_ENABLED',
      message: 'RAW_BACKEND_ALREADY_ENABLED',
    }
    const { element, queryClient } = await mount(initial)
    getData = fixture({
      version: { count: 2, max_id: 2 },
      rows: [PENDING_ROW],
      frozen: false,
      enabled: true,
    })
    await act(async () => {
      checkbox(element).click()
    })
    assert.equal(
      button(element, 'Confirm selected customers').disabled,
      false,
      '冻结且已勾选时可确认'
    )
    await clickAndWaitMutationError(queryClient, () => {
      button(element, 'Confirm selected customers').click()
    })
    await waitFor(
      () => getCalls >= 1,
      'ENABLED（另一会话已启用）后应刷新确认列表',
      500
    )
    await waitFor(
      () => (element.textContent ?? '').includes('2 / 2'),
      'ENABLED 后应刷新到最新版本 2 / 2',
      500
    )
    assert.equal(
      checkbox(element).checked,
      false,
      'ENABLED 后应清空勾选'
    )
    assert.equal(
      button(element, 'Confirm selected customers').disabled,
      true,
      'ENABLED 后应禁用确认（frozen 已重置且选中已清空）'
    )
    assert.equal(
      button(element, 'Enable credit rounds').disabled,
      true,
      'ENABLED 后刷新为 enabled=true/frozen=false，Enable 仍禁用'
    )
    assert.equal(toastErrors.length, 1, '仅 1 条本地错误提示')
    assert.equal(toastErrors[0], KEY_ALREADY_ENABLED)
    assert.equal(
      toastErrors[0].includes('RAW_BACKEND_ALREADY_ENABLED'),
      false,
      '不显示后端原始 message'
    )
  })

  test('R009-8-05 NOT_FROZEN/DISPUTED/UNCONFIRMED 三码：本地化新键提示、不刷新/不清空/保留冻结态与勾选', async () => {
    const cases: Array<{ code: string; key: string }> = [
      { code: 'CREDIT_CONFIRMATION_NOT_FROZEN', key: KEY_NOT_FROZEN },
      { code: 'CREDIT_CONFIRMATION_DISPUTED', key: KEY_DISPUTED },
      { code: 'CREDIT_CONFIRMATION_UNCONFIRMED', key: KEY_UNCONFIRMED },
    ]
    for (const item of cases) {
      await unmount()
      getCalls = 0
      posts.length = 0
      toastErrors.length = 0
      postError = { code: item.code, message: `RAW_BACKEND_${item.code}` }
      const { element, queryClient } = await mount(
        fixture({
          version: { count: 1, max_id: 1 },
          rows: [PENDING_ROW],
          frozen: true,
          enabled: false,
        })
      )
      await act(async () => {
        checkbox(element).click()
      })
      assert.equal(
        button(element, 'Confirm selected customers').disabled,
        false,
        `${item.code}: 冻结且已勾选时可确认`
      )
      await clickAndWaitMutationError(queryClient, () => {
        button(element, 'Confirm selected customers').click()
      })
      assert.equal(
        toastErrors.length,
        1,
        `${item.code}: 失败应仅弹 1 条本地 toast，实际 ${JSON.stringify(toastErrors)}`
      )
      assert.equal(
        toastErrors[0],
        item.key,
        `${item.code}: 应展示本地化新键文案，实际 ${JSON.stringify(toastErrors)}`
      )
      assert.equal(
        toastErrors[0].includes('RAW_BACKEND_'),
        false,
        `${item.code}: 不得直接显示后端原始 message`
      )
      assert.equal(
        getCalls,
        0,
        `${item.code}: 非刷新类业务码不得刷新确认列表（实际 GET ${getCalls} 次）`
      )
      assert.equal(
        checkbox(element).checked,
        true,
        `${item.code}: 非刷新类业务码不得清空勾选`
      )
      assert.equal(
        button(element, 'Confirm selected customers').disabled,
        false,
        `${item.code}: 非刷新类业务码不得重置冻结态/确认按钮`
      )
    }
  })

  test('R009-8-06 i18n：3 个确认业务码新键在 7 语存在、非空、非英文原样，并登记 static-keys', () => {
    const staticKeys = loadStaticKeys()
    for (const key of R009_PANEL_KEYS) {
      assert.ok(
        staticKeys.includes(key),
        `static-keys.ts 未登记 R-009 文案键「${key}」`
      )
      for (const locale of LOCALES) {
        const dict = loadLocale(locale)
        assert.ok(
          Object.hasOwn(dict, key),
          `${locale} 缺少 R-009 文案键「${key}」`
        )
        const value = dict[key]
        assert.ok(
          typeof value === 'string' && value.trim().length > 0,
          `${locale} 的「${key}」译文为空`
        )
        if (locale === 'en') {
          assert.equal(value, key)
        } else {
          assert.notEqual(
            value,
            key,
            `${locale} 的「${key}」仍为英文原样，未翻译`
          )
        }
      }
    }
  })
})

describe('R-009 #9 确认面板失败单 toast：mutation meta skipGlobalError + 全局 onError 跳过', () => {
  test('R009-9-01 三个 mutation 失败均携带 meta.skipGlobalError=true 且仅 1 条本地 toast', async () => {
    const scenarios: Array<{
      name: string
      data: CreditConfirmationResponse
      code: string
      select: boolean
      actionLabel: string
    }> = [
      {
        name: 'freeze',
        data: fixture({ rows: [PENDING_ROW], frozen: true }),
        code: 'CREDIT_CONFIRMATION_ENABLED',
        select: false,
        actionLabel: 'Freeze credit writes',
      },
      {
        name: 'confirm',
        data: fixture({ rows: [PENDING_ROW], frozen: true }),
        code: 'CREDIT_CONFIRMATION_DISPUTED',
        select: true,
        actionLabel: 'Confirm selected customers',
      },
      {
        name: 'enable',
        data: fixture({
          rows: [CONFIRMED_ROW, DISPUTED_ROW],
          frozen: true,
        }),
        code: 'CREDIT_CONFIRMATION_UNCONFIRMED',
        select: false,
        actionLabel: 'Enable credit rounds',
      },
    ]
    for (const scenario of scenarios) {
      await unmount()
      posts.length = 0
      toastErrors.length = 0
      postError = {
        code: scenario.code,
        message: `RAW_MUTATION_${scenario.name}`,
      }
      const { element, queryClient } = await mount(scenario.data)
      if (scenario.select) {
        await act(async () => {
          checkbox(element).click()
        })
      }
      const actionButton = button(element, scenario.actionLabel)
      assert.equal(
        actionButton.disabled,
        false,
        `${scenario.name}: 触发前按钮应可用`
      )
      const failedMutation = await clickAndWaitMutationError(
        queryClient,
        () => {
          actionButton.click()
        }
      )
      assert.equal(
        posts.length,
        1,
        `${scenario.name}: 应发出 1 次 POST，实际 ${posts.length}`
      )
      assert.equal(
        mutationSkipGlobalError(failedMutation),
        true,
        `${scenario.name}: mutation 必须携带 meta.skipGlobalError=true，避免全局 onError 再弹一条`
      )
      assert.equal(
        toastErrors.length,
        1,
        `${scenario.name}: 面板失败仅 1 条本地提示，实际 ${JSON.stringify(toastErrors)}`
      )
    }
  })

  test('R009-9-02 main.tsx 全局 mutations.onError 识别 skipGlobalError 且检查先于 handleServerError', () => {
    const mainSrc = readFileSync(
      new URL('../../../../../main.tsx', import.meta.url),
      'utf8'
    )
    const mutationsStart = mainSrc.indexOf('mutations: {')
    assert.ok(mutationsStart >= 0, 'main.tsx 应存在默认 mutations 配置')
    const queryCacheStart = mainSrc.indexOf('queryCache:', mutationsStart)
    const block = mainSrc.slice(
      mutationsStart,
      queryCacheStart > mutationsStart ? queryCacheStart : undefined
    )
    assert.match(
      block,
      /\bskipGlobalError\b/,
      'main.tsx 全局 mutations.onError 必须读取 meta.skipGlobalError 跳过确认面板等 mutation 的全局提示'
    )
    const skipIndex = block.search(/\bskipGlobalError\b/)
    const handlerIndex = block.indexOf('handleServerError')
    assert.ok(handlerIndex >= 0, '全局 mutations.onError 仍应保留 handleServerError 兜底')
    assert.ok(
      skipIndex >= 0 && skipIndex < handlerIndex,
      'skipGlobalError 判断必须先于 handleServerError，否则仍会弹全局 Something went wrong'
    )
  })
})


describe('R-004-6 第 9 码 CREDIT_QUOTA_BASELINE_MISSING 前端映射与七语', () => {
  test('Business 错误与 axios 响应形态均映射到专用文案键，不退化为后端原文或 fallback', () => {
    const fromBusinessError = getCreditMutationErrorMessage(
      new CreditMutationError(CODE, 'backend detail', 400),
      'Fallback failure',
      r004IdentityT
    )
    const fromAxiosResponse = getCreditMutationErrorMessage(
      normalizeCreditError({
        response: {
          status: 400,
          data: {
            code: CODE,
            message: '该授信轮缺少授予额度记录，无法计算冲回额度，请核对历史授信记录',
          },
        },
      }),
      'Fallback failure',
      r004IdentityT
    )

    assert.equal(fromBusinessError, KEY)
    assert.equal(fromAxiosResponse, KEY)
    assert.notEqual(fromBusinessError, 'backend detail')
    assert.notEqual(fromBusinessError, 'Fallback failure')
  })

  test('7 个 locale 均存在该键、值非空且非英文原样', () => {
    const missing: string[] = []
    const empty: string[] = []
    const untranslated: string[] = []
    for (const locale of LOCALES) {
      const dict = loadLocale(locale)
      const value = dict[KEY]
      if (!(KEY in dict)) {
        missing.push(locale)
      } else if (typeof value !== 'string' || value.trim().length === 0) {
        empty.push(locale)
      } else if (locale !== 'en' && value === KEY) {
        untranslated.push(locale)
      }
    }

    assert.deepEqual(missing, [], `缺失该键的 locale：${missing.join(', ')}`)
    assert.deepEqual(empty, [], `译文为空的 locale：${empty.join(', ')}`)
    assert.deepEqual(
      untranslated,
      [],
      `仍为英文原样的 locale：${untranslated.join(', ')}`
    )
    assert.equal(loadLocale('en')[KEY], KEY)
  })

  test('static-keys.ts 已登记该文案键', () => {
    const url = new URL(
      '../../../../../i18n/static-keys.ts',
      import.meta.url
    )
    const staticKeys = readFileSync(url, 'utf8')
    assert.ok(
      staticKeys.includes(KEY),
      'i18n/static-keys.ts 必须登记第 9 码文案键，供 i18n 提取与同步'
    )
  })
})

describe('t017a confirmation frontend contract (D-017 交付后实跑，撞卡裁定恢复版)', () => {
  test('CP17 契约常量与接口函数存在性：GET 清单/三 POST 路径/权限 key/4 个 api 函数', () => {
    assert.equal(CONFIRMATION_LIST_PATH, '/api/credit_stats/confirmation')
    assert.deepEqual(CONFIRMATION_ACTION_PATHS, {
      freeze: '/api/credit_stats/confirmation/freeze',
      confirm: '/api/credit_stats/confirmation/confirm',
      enable: '/api/credit_stats/confirmation/enable',
    })
    assert.equal(PERMISSION_KEY, 'credit_stats_confirmation_edit')
    for (const fn of [
      fetchCreditConfirmation,
      freezeCreditConfirmation,
      confirmCreditConfirmation,
      enableCreditConfirmation,
    ]) {
      assert.equal(typeof fn, 'function')
    }
  })

  test('CP17-01：GET 清单响应校验器接受后端契约形状（fixture）', () => {
    const fixture = {
      version: { count: 5, max_id: 42 },
      rows: [
        {
          user_id: 1,
          total_credit: 100,
          total_repayment: 150,
          outstanding: -50,
          excess: 50,
          disputed: true,
          confirmed: false,
        },
        {
          user_id: 2,
          total_credit: 80,
          total_repayment: 0,
          outstanding: 80,
          excess: 0,
          disputed: false,
          confirmed: false,
        },
      ],
    }
    const parsed = validateConfirmationList(fixture)
    assert.equal(parsed.version.max_id, 42)
    assert.equal(parsed.rows.length, 2)
    assert.equal(parsed.rows[0].disputed, true)
  })

  test('CP17-01：清单行缺 7 字段之一 → 校验器拒绝', () => {
    const bad = { version: { count: 1, max_id: 1 }, rows: [{ user_id: 1, total_credit: 100 }] }
    assert.throws(() => validateConfirmationList(bad), /缺字段|number/)
  })

  test('CP17-03：confirm 请求体校验器接受 {version,user_ids} 并拒绝 4 类非法', () => {
    const good = { version: { count: 5, max_id: 42 }, user_ids: [1, 2, 3] }
    assert.deepEqual(validateConfirmPayload(good).user_ids, [1, 2, 3])
    assert.throws(() => validateConfirmPayload({ version: { count: 5 }, user_ids: [1] }), /max_id/)
    assert.throws(() => validateConfirmPayload({ version: { count: 5, max_id: 42 }, user_ids: [] }), /非空/)
    assert.throws(
      () => validateConfirmPayload({ version: { count: 5, max_id: 42 }, user_ids: [1, 0] }),
      /正整数/
    )
    assert.throws(
      () => validateConfirmPayload({ version: { count: 5, max_id: 42 }, user_ids: [1, '2'] }),
      /number/
    )
  })

  test('CP17-05：真实 getCreditMutationErrorMessage 按码映射 8 码与期望表一致（含 FROZEN 双文案）', () => {
    for (const [code, key] of Object.entries(ERROR_CODE_EXPECTED_MESSAGE_KEYS)) {
      if (code === 'CREDIT_CONFIRMATION_FROZEN') {
        // 双文案：争议 message → 专属键；空/默认冻结 → 冻结键
        assert.equal(
          getCreditMutationErrorMessage(
            { response: { data: { code, message: '该客户历史待核对' } } },
            'fb',
            identityT
          ),
          'This customer requires historical credit verification'
        )
        assert.equal(
          getCreditMutationErrorMessage(
            { response: { data: { code, message: '' } } },
            'fb',
            identityT
          ),
          key
        )
        continue
      }
      assert.equal(
        getCreditMutationErrorMessage(
          { response: { data: { code, message: 'x' } } },
          'fb',
          identityT
        ),
        key,
        `${code} 映射文案键应与交付实现一致`
      )
    }
  })

  test('CP17-05：无 code 错误走通用兜底（不出现 axios 英文错误；单 toast 来源唯一）', () => {
    assert.equal(
      getCreditMutationErrorMessage(
        { response: { data: {} }, isAxiosError: true, message: 'Request failed with status code 409' },
        'Confirmation operation failed',
        identityT
      ),
      'Confirmation operation failed',
      '无 code 且无 message 用 fallback 键，不露 axios 英文'
    )
    const withMsg = new CreditMutationError('', '版本与清单不匹配', 400)
    assert.equal(
      getCreditMutationErrorMessage(withMsg, 'Confirmation operation failed', identityT),
      '版本与清单不匹配',
      '有 message 透传'
    )
  })

  test('CP17-04 自动化面：VERSION_CONFLICT 归一化保留 code（panel showError 据此 refresh 后单 toast）', () => {
    const normalized = normalizeCreditError({
      response: { data: { code: 'CREDIT_CONFIRMATION_VERSION_CONFLICT', message: 'x' } },
    })
    assert.ok(normalized instanceof CreditMutationError)
    assert.equal(normalized.code, 'CREDIT_CONFIRMATION_VERSION_CONFLICT')
  })

  test('CP17-02/03：面板源码接线——权限提示不含内部 key、争议不可选、版本冲突刷新、空态、版本展示', () => {
    // O-1 裁定最小修后：面板不再展示内部权限 key 字面量（权限 key 只留在入口 credit-stats.tsx 接线）
    assert.ok(
      !PANEL_SRC.includes('credit_stats_confirmation_edit'),
      '面板不展示内部权限 key 字面量（O-1）'
    )
    assert.ok(
      PANEL_SRC.includes('.filter((row) => !row.disputed && !row.confirmed)'),
      '可选行过滤争议/已确认'
    )
    assert.ok(
      PANEL_SRC.includes('disabled={!props.canEdit || row.disputed || row.confirmed}'),
      '争议/已确认行勾选禁用'
    )
    assert.ok(
      PANEL_SRC.includes("error.code === 'CREDIT_CONFIRMATION_VERSION_CONFLICT'") &&
        PANEL_SRC.includes('refresh()'),
      '版本冲突后清空选择并刷新'
    )
    assert.ok(PANEL_SRC.includes("t('No data available')"), '空清单提示存在')
    assert.ok(
      PANEL_SRC.includes('{query.data?.version.count ?? 0} / {query.data?.version.max_id ?? 0}'),
      '版本 count/max_id 展示'
    )
  })

  test('CP17-03/04：F-05 冻结态禁用 confirm + R17-A1 交集提交（12-18 裁定最小修行为）', () => {
    // F-05：freeze 成功置 frozen；confirm 按钮与提交守卫均要求 frozen，未冻结不可确认
    assert.ok(PANEL_SRC.includes('setFrozen(true)'), 'freeze 成功置冻结态')
    assert.ok(
      PANEL_SRC.includes(
        'disabled={!props.canEdit || !frozen || busy || query.isFetching || selectedUserIds.length === 0}'
      ),
      'confirm 按钮未冻结禁用（F-05）'
    )
    assert.ok(
      PANEL_SRC.includes(
        'if (!props.canEdit || !frozen || busy || !query.data || selectedUserIds.length === 0) return'
      ),
      '提交守卫要求冻结态且交集非空'
    )
    // R17-A1：提交 user_ids=当前可选行交集，失效选中项不提交
    assert.ok(
      PANEL_SRC.includes('.filter((row) => selectedIds.includes(row.user_id))'),
      '选中项按当前可选行求交集'
    )
    assert.ok(
      PANEL_SRC.includes(
        'confirmMutation.mutate({ version: query.data.version, user_ids: selectedUserIds })'
      ),
      'confirm 提交体={version, user_ids: 交集}'
    )
  })

  test('CP17-01/04：api 层四函数路径与方法（GET 清单 + 三 POST）+ 双 skip 单 toast 接线', () => {
    assert.ok(API_SRC.includes("api.get<ApiResp<CreditConfirmationResponse>>("), '清单走 GET')
    assert.ok(API_SRC.includes("'/api/credit_stats/confirmation',"), 'GET 路径正确')
    assert.ok(API_SRC.includes("api.post<ApiResp<null>>("), '三写操作走 api.post')
    assert.ok(API_SRC.includes("'/api/credit_stats/confirmation/freeze',"), 'freeze POST 路径')
    assert.ok(API_SRC.includes("'/api/credit_stats/confirmation/confirm',"), 'confirm POST 路径')
    assert.ok(API_SRC.includes("'/api/credit_stats/confirmation/enable',"), 'enable POST 路径')
    assert.ok(
      API_SRC.includes('skipBusinessError: true, skipErrorHandler: true'),
      '四请求跳过全局错误处理（弹窗统一映射，无双 toast）'
    )
  })

  test('CP17-02：入口权限接线——hasPermission 使用 credit_stats_confirmation_edit 并传入面板', () => {
    assert.ok(ENTRY_SRC.includes("'credit_stats_confirmation_edit'"), '入口经权限目录判断该 key')
    assert.ok(ENTRY_SRC.includes('canEdit={canEditConfirmation}'), '权限态传入面板')
  })

  // TODO(浏览器 UAT，无 RTL 口径) —— CP17-02 权限 UI（入口可见性/三写按钮禁用/无权限提示）、
  //   CP17-03/04 交互流转（freeze 成功重取清单、confirm 后刷新标记、enable 仅点击触发、
  //   失败不报成功）、CP17-06 七语呈现——按 UAT-T017-01..08 执行；i18n 键静态面已由
  //   交付说明（i18n:sync 七语 missing/extras=0）与测试B W125（175/175 非空）覆盖。
})

describe('T-017 confirmation API and error contracts', () => {
  test('GET confirmation returns the version and seven-field customer rows', async () => {
    const requests: InternalAxiosRequestConfig[] = []
    api.defaults.adapter = async (config) => {
      requests.push(config)
      return apiResponse(config, { success: true, data: responseFixture })
    }

    assert.deepEqual(await fetchCreditConfirmation(), responseFixture)
    assert.equal(requests[0]?.url, '/api/credit_stats/confirmation')
    assert.equal(requests[0]?.method, 'get')
  })

  test('freeze, confirm and enable use the three POST paths and confirm payload', async () => {
    const requests: InternalAxiosRequestConfig[] = []
    api.defaults.adapter = async (config) => {
      requests.push(config)
      return apiResponse(config, { success: true, data: null })
    }

    await freezeCreditConfirmation()
    await confirmCreditConfirmation(confirmPayload)
    await enableCreditConfirmation()

    assert.deepEqual(
      requests.map((config) => [config.method, config.url]),
      [
        ['post', '/api/credit_stats/confirmation/freeze'],
        ['post', '/api/credit_stats/confirmation/confirm'],
        ['post', '/api/credit_stats/confirmation/enable'],
      ]
    )
    assert.deepEqual(JSON.parse(String(requests[1]?.data)), confirmPayload)
  })

  test('HTTP-200 business failure retains its backend code without global toast', async () => {
    api.defaults.adapter = async (config) =>
      apiResponse(config, {
        success: false,
        code: 'CREDIT_CONFIRMATION_ENABLED',
        message: 'already enabled',
        data: null,
      })

    await assert.rejects(
      fetchCreditConfirmation(),
      (error: unknown) =>
        error instanceof CreditMutationError &&
        error.code === 'CREDIT_CONFIRMATION_ENABLED'
    )
  })

  test('confirmation errors map to localized copy and preserve no-code fallback', () => {
    const t = (key: string) => `translated:${key}`
    const cases = [
      ['CREDIT_CONFIRMATION_ENABLED', 'Credit confirmation is already enabled'],
      ['CREDIT_CONFIRMATION_VERSION_CONFLICT', 'Credit confirmation has changed. Refresh and try again'],
      ['CREDIT_CONFIRMATION_INVALID_USER', 'Selected customers cannot be confirmed'],
      ['CREDIT_CH_UNSUPPORTED', 'Credit confirmation is unavailable with ClickHouse'],
      ['CREDIT_CONFIRMATION_FROZEN', 'Credit writes are paused until historical confirmation is complete'],
    ] as const

    for (const [code, key] of cases) {
      assert.equal(
        getCreditMutationErrorMessage(new CreditMutationError(code, ''), 'Confirmation operation failed', t),
        `translated:${key}`
      )
    }
    assert.equal(
      getCreditMutationErrorMessage(new CreditMutationError('', ''), 'Confirmation operation failed', t),
      'translated:Confirmation operation failed'
    )
    assert.equal(
      getCreditMutationErrorMessage(new CreditMutationError('CREDIT_CONFIRMATION_FROZEN', '该客户历史待核对'), 'Confirmation operation failed', t),
      'translated:This customer requires historical credit verification'
    )
  })
})

test('empty confirmation list shows an empty state and read-only users cannot mutate', async () => {
  const { element } = await mount({ version: { count: 0, max_id: 0 }, rows: [] }, false)
  assert.ok(element.textContent?.includes('No data available'))
  assert.equal(button(element, 'Freeze credit writes').disabled, true)
  assert.equal(button(element, 'Confirm selected customers').disabled, true)
  assert.equal(button(element, 'Enable credit rounds').disabled, true)
  assert.equal(element.textContent?.includes('credit_stats_confirmation_edit'), false)
})

test('before freezing selected customers cannot be confirmed', async () => {
  const data: CreditConfirmationResponse = {
    version: { count: 1, max_id: 1 },
    rows: [{ user_id: 7, total_credit: 100, total_repayment: 20, outstanding: 80, excess: 0, disputed: false, confirmed: false }],
  }
  const { element } = await mount(data, true)
  const checkbox = element.querySelector<HTMLInputElement>('input[aria-label="Select customer 7"]')
  assert.ok(checkbox)
  await act(async () => checkbox.click())
  assert.equal(button(element, 'Confirm selected customers').disabled, true)
})

test('after refreshing disputed or confirmed selections are excluded from confirmation', async () => {
  const row = { user_id: 7, total_credit: 100, total_repayment: 20, outstanding: 80, excess: 0, disputed: false, confirmed: false }
  const data: CreditConfirmationResponse = { version: { count: 1, max_id: 1 }, rows: [row] }
  const posts: string[] = []
  api.defaults.adapter = async (config) => {
    if (config.method === 'post') posts.push(String(config.url))
    return { config, status: 200, statusText: 'OK', headers: new AxiosHeaders(), data: { success: true, data } }
  }
  const { element } = await mount(data, true)
  const frozen = new Promise<void>((resolve) => {
    const unsubscribe = client?.getMutationCache().subscribe((event) => {
      if (event.mutation?.state.status === 'success') { unsubscribe?.(); resolve() }
    })
  })
  await act(async () => button(element, 'Freeze credit writes').click())
  await act(async () => frozen)
  const checkbox = element.querySelector<HTMLInputElement>('input[aria-label="Select customer 7"]')
  assert.ok(checkbox)
  await act(async () => checkbox.click())
  assert.equal(button(element, 'Confirm selected customers').disabled, false)
  await act(async () => {
    client?.setQueryData(['credit-confirmation'], { ...data, rows: [{ ...row, disputed: true }] })
    await new Promise<void>((resolve) => notifyManager.schedule(resolve))
  })
  await act(async () => button(element, 'Confirm selected customers').click())
  assert.deepEqual(posts, ['/api/credit_stats/confirmation/freeze'])
  assert.equal(checkbox.checked, false)
  assert.equal(button(element, 'Confirm selected customers').disabled, true)
})

test('version conflict clears selection and refreshes the list before another confirmation', async () => {
  const data: CreditConfirmationResponse = {
    version: { count: 1, max_id: 1 },
    rows: [{ user_id: 7, total_credit: 100, total_repayment: 20, outstanding: 80, excess: 0, disputed: false, confirmed: false }],
  }
  let resolveRefresh!: () => void
  const refreshRequest = new Promise<void>((resolve) => {
    resolveRefresh = resolve
  })
  let refreshed = false
  api.defaults.adapter = async (config) => {
    if (config.method === 'get') {
      refreshed = true
      resolveRefresh()
    }
    return {
      config, status: 200, statusText: 'OK', headers: new AxiosHeaders(),
      data: config.method === 'post'
        ? { success: false, code: 'CREDIT_CONFIRMATION_VERSION_CONFLICT', message: '' }
        : { success: true, data: { ...data, version: { count: 2, max_id: 2 } } },
    }
  }
  const { element } = await mount(data, true)
  const frozen = new Promise<void>((resolve) => {
    const unsubscribe = client?.getMutationCache().subscribe((event) => {
      if (event.mutation?.state.status === 'success') {
        unsubscribe?.()
        resolve()
      }
    })
  })
  const errorAdapter = api.defaults.adapter
  api.defaults.adapter = async (config) => ({
    config, status: 200, statusText: 'OK', headers: new AxiosHeaders(),
    data: { success: true, data },
  })
  await act(async () => button(element, 'Freeze credit writes').click())
  await act(async () => frozen)
  api.defaults.adapter = errorAdapter
  const checkbox = element.querySelector<HTMLInputElement>('input[aria-label="Select customer 7"]')
  assert.ok(checkbox)
  await act(async () => checkbox.click())
  assert.equal(button(element, 'Confirm selected customers').disabled, false)
  await act(async () => {
    button(element, 'Confirm selected customers').click()
  })
  await act(async () => refreshRequest)
  assert.equal(refreshed, true)
  assert.equal(checkbox.checked, false)
  assert.equal(button(element, 'Confirm selected customers').disabled, true)
  assert.ok(element.textContent?.includes('2 / 2'))
  await act(async () => checkbox.click())
  assert.equal(checkbox.checked, true)
  assert.equal(button(element, 'Confirm selected customers').disabled, true)
})
