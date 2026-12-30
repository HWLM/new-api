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
// R-012 合并文件：credit-stats/__tests__/current-round.test.tsx（原 2 个文件合并；断言原样搬移，未删用例）
// 来源与用例清单：
//   t-cr002-current-round.test.tsx（8）→ CR-002 当前授信仅当前轮（前端行为契约：隐藏消耗/应收两列与合计、
//       保留人数/合计范围/跨页合计、月度视图回归、说明文案 7 语与接线、colSpan 8/11）
//   t-r02-current-view.test.ts（9）→ R-002 当前授信视图静态/纯逻辑契约（F-01..F-22：Tab/queryKey/页码/门控/失效/文案）
// 合并说明：仅合并 import 与公共夹具/helper（LOCALES/loadLocale 同名同实现保留一处）；断言与条件未改。

import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { after, afterEach, describe, test } from 'node:test'
import { Window } from 'happy-dom'
import { act, type ReactElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { createInstance } from 'i18next'
import { I18nextProvider } from 'react-i18next'
import type {
  CreditMonthlyListResp,
  CreditSummaryListResp,
} from '../types'

const LOCALES = ['en', 'zh', 'zh-TW', 'fr', 'ja', 'ru', 'vi'] as const

// ===== 来源：t-cr002-current-round.test.tsx =====
// CR-002 前端行为红测契约（测试B owner，2026-12-19）。
// 用户已选 A：仅「当前授信」Tab 统计当前有效轮金额，并隐藏「累计总消耗」「总授信消耗金额」「剩余应收金额」
// 两列及对应合计（不显示保留期部分金额、不填 0 伪装）；汇总/详情（summary/monthly）保持原样。
// 说明文案（PM 定稿）：仅显示当前存在未结清授信轮的客户；金额仅统计各客户当前授信轮，不含历史轮及历史补录记录。

// 新说明文案：英文源键（7 语共用键；与开发B 拟定键一致），zh 值必须等于 PM 定稿。
const NEW_DESC_KEY =
  'Only customers with an outstanding credit round are shown. Amounts cover only each customer\'s current credit round, excluding past rounds and historical backfill records.'
const OLD_DESC_KEY =
  'Only current credit customers are shown. Amounts are their historical totals, not only the current round.'
const ZH_DESC =
  '仅显示当前存在未结清授信轮的客户；金额仅统计各客户当前授信轮，不含历史轮及历史补录记录。'

const HIDDEN_LABELS = [
  'Cumulative Total Consumption', // 累计总消耗（全时间）
  'Total Credit Consumption Amount', // 总授信消耗金额（表头 + 合计条）
  'Receivable Amount', // 剩余应收金额（表头 + 合计条）
] as const

// 隐藏列/合计所对应的数值：current 视图不得以任何形式展示（含 0 伪装/保留期部分金额）。
const HIDDEN_VALUES = ['888.88', '123.45', '67.89', '333.33', '222.22'] as const

const browser = new Window()
const globals = ['window', 'document', 'navigator', 'HTMLElement', 'Element', 'Node', 'IS_REACT_ACT_ENVIRONMENT'] as const
const originals = globals.map((key) => [key, Object.getOwnPropertyDescriptor(globalThis, key)] as const)
Object.defineProperties(globalThis, {
  window: { value: browser, configurable: true },
  document: { value: browser.document, configurable: true },
  navigator: { value: browser.navigator, configurable: true },
  HTMLElement: { value: browser.HTMLElement, configurable: true },
  Element: { value: browser.Element, configurable: true },
  Node: { value: browser.Node, configurable: true },
  IS_REACT_ACT_ENVIRONMENT: { value: true, configurable: true },
})

const { DetailsSummaryTable } = await import('../details-summary-table')
const { DetailsMonthlyTable } = await import('../details-monthly-table')

function loadLocale(locale: string): Record<string, string> {
  const url = new URL(`../../../../../i18n/locales/${locale}.json`, import.meta.url)
  const data = JSON.parse(readFileSync(url, 'utf8')) as {
    translation?: Record<string, string>
  }
  return data.translation ?? (data as unknown as Record<string, string>)
}

const enDict = loadLocale('en')
const i18n = createInstance()
await i18n.init({ lng: 'en', fallbackLng: 'en', resources: { en: { translation: enDict } } })

let root: Root | undefined
let container: HTMLDivElement | undefined

function unmount() {
  if (root) {
    act(() => root?.unmount())
    root = undefined
  }
  container?.remove()
  container = undefined
}

afterEach(() => {
  unmount()
})

after(() => {
  browser.happyDOM.abort()
  for (const [key, descriptor] of originals) {
    if (descriptor) Object.defineProperty(globalThis, key, descriptor)
    else Reflect.deleteProperty(globalThis, key)
  }
})

async function mount(element: ReactElement): Promise<HTMLDivElement> {
  container = document.createElement('div')
  document.body.append(container)
  root = createRoot(container)
  await act(async () => {
    root?.render(<I18nextProvider i18n={i18n}>{element}</I18nextProvider>)
  })
  return container
}

const summaryRows: CreditSummaryListResp['rows'] = [
  {
    user_id: 7,
    username: 'u7',
    display_name: 'U7',
    business_channel: 'ch',
    inviter_display_name: 'sales',
    total_credit: 100,
    total_repayment: 40,
    outstanding: 60,
    cumulative_consumption: 888.88,
    total_consumption: 333.33,
    receivable: 222.22,
  },
]

// 跨页数据：total=25（>本页 1 行，3 页），第 2 页；合计为全筛选范围，不随分页变化。
const summaryData: CreditSummaryListResp = {
  rows: summaryRows,
  total: 25,
  page: 2,
  page_size: 10,
  summary_credit: 300,
  summary_repayment: 130,
  summary_outstanding: 170,
  summary_consumption: 123.45,
  summary_receivable: 67.89,
}

const emptySummaryData: CreditSummaryListResp = {
  rows: [],
  total: 0,
  page: 1,
  page_size: 10,
  summary_credit: 0,
  summary_repayment: 0,
  summary_outstanding: 0,
  summary_consumption: 0,
  summary_receivable: 0,
}

function summaryTable(
  currentView: boolean,
  data: CreditSummaryListResp = summaryData,
  isLoading = false
): ReactElement {
  return (
    <DetailsSummaryTable
      data={data}
      isLoading={isLoading}
      page={data.page}
      pageSize={data.page_size}
      onPageChange={() => {}}
      sortBy=''
      sortDir='desc'
      onSort={() => {}}
      onRepay={() => {}}
      onViewRecords={() => {}}
      canRepay={false}
      currentView={currentView}
    />
  )
}

const monthlyData: CreditMonthlyListResp = {
  rows: [
    {
      month: '2026-12',
      user_id: 7,
      username: 'u7',
      display_name: 'U7',
      business_channel: 'ch',
      inviter_display_name: 'sales',
      beginning_outstanding: 10,
      month_credit: 100,
      month_repayment: 40,
      ending_outstanding: 70,
      month_consumption: 55.55,
    },
  ],
  total: 1,
  page: 1,
  page_size: 10,
  summary_credit: 100,
  summary_repayment: 40,
  summary_consumption: 55.55,
}

describe('CR-002 当前授信仅当前轮（前端红测契约 · 测试B）', () => {
  test('CR-002-01 current 视图隐藏「累计总消耗」「总授信消耗金额」「剩余应收金额」三列及对应合计，不显示部分金额或 0 伪装', async () => {
    const el = await mount(summaryTable(true))
    const text = el.textContent ?? ''

    // 保留项：其余三项合计与列、行值、操作列仍在
    for (const keep of [
      'Total Credit Amount',
      'Total Repayment Amount',
      'Outstanding Amount',
      'Outstanding Credit Amount',
      'Actions',
      'View Details',
    ]) {
      assert.ok(text.includes(keep), `current 视图应保留「${keep}」`)
    }
    for (const keepVal of ['300.00', '130.00', '170.00', '100.00', '40.00', '60.00']) {
      assert.ok(text.includes(keepVal), `current 视图应保留金额 ${keepVal}`)
    }

    // 隐藏项：两列及对应合计不得渲染，也不得以 0/部分金额替代
    for (const hidden of HIDDEN_LABELS) {
      assert.equal(
        text.includes(hidden),
        false,
        `current 视图不应渲染「${hidden}」列或合计（不得显示保留期部分金额/0 伪装）`
      )
    }
    for (const hiddenVal of HIDDEN_VALUES) {
      assert.equal(
        text.includes(hiddenVal),
        false,
        `current 视图不应展示消耗/应收金额 ${hiddenVal}`
      )
    }

    // 列数：summary 11 列（含累计总消耗）→ current 8 列
    const headers = el.querySelectorAll('th')
    assert.equal(headers.length, 8, `current 表头应为 8 列（实际 ${headers.length}）`)
    const cells = el.querySelectorAll('tbody tr td')
    assert.equal(cells.length, 8, `current 行应为 8 个单元格（实际 ${cells.length}）`)
  })

  test('CR-002-02 summary 视图（currentView=false）保留全部 11 列与 5 项合计（回归）', async () => {
    const el = await mount(summaryTable(false))
    const text = el.textContent ?? ''

    for (const label of [
      'Total Credit Amount',
      'Total Repayment Amount',
      'Outstanding Amount',
      'Outstanding Credit Amount',
      'Cumulative Total Consumption',
      'Total Credit Consumption Amount',
      'Receivable Amount',
    ]) {
      assert.ok(text.includes(label), `summary 视图应保留「${label}」`)
    }
    for (const value of ['300.00', '130.00', '170.00', '888.88', '123.45', '67.89', '333.33', '222.22']) {
      assert.ok(text.includes(value), `summary 视图应保留金额 ${value}`)
    }
    assert.equal(el.querySelectorAll('th').length, 11, 'summary 表头应保持 11 列')
    assert.equal(el.querySelectorAll('tbody tr td').length, 11, 'summary 行应保持 11 个单元格')
    // 原视图不出现当前视图专属说明
    assert.equal(text.includes('Current credit customers'), false, 'summary 不显示当前视图人数')
    assert.equal(text.includes('Totals cover all filtered results'), false, 'summary 不显示当前视图合计范围标注')
  })

  test('CR-002-03 current 视图保留人数（data.total，非本页行数）、全筛选合计范围与跨页合计（回归）', async () => {
    const el = await mount(summaryTable(true))
    const text = el.textContent ?? ''

    assert.ok(text.includes('Current credit customers: 25'), '人数必须取后端 total=25')
    assert.equal(text.includes('Current credit customers: 1'), false, '人数不得取本页行数/rows.length')
    assert.ok(text.includes('Totals cover all filtered results'), '全筛选结果合计范围标注保留')
    assert.ok(text.includes('Total 25'), '分页底部总数=25')
    assert.ok(text.includes('2 / 3'), '第 2 页 / 共 3 页（total 25, page_size 10）')
    // 合计条展示全筛选合计（300/130/170），不是本页唯一行的 100/40/60
    assert.ok(text.includes('300.00'), '合计=全筛选授信合计 300.00')
    assert.ok(text.includes('130.00'), '合计=全筛选回款合计 130.00')
    assert.ok(text.includes('170.00'), '合计=全筛选未结清合计 170.00')
  })

  test('CR-002-04 详情（monthly）视图保持原列与消耗合计（回归）', async () => {
    const el = await mount(
      <DetailsMonthlyTable
        data={monthlyData}
        isLoading={false}
        page={1}
        pageSize={10}
        onPageChange={() => {}}
        onRepay={() => {}}
        onViewRecords={() => {}}
        canRepay={false}
      />
    )
    const text = el.textContent ?? ''
    for (const label of ['Credit Consumption Amount', 'Credit Consumption This Month', 'Credit Amount This Month']) {
      assert.ok(text.includes(label), `详情（monthly）视图应保留「${label}」`)
    }
    assert.ok(text.includes('55.55'), '详情视图保留消耗金额 55.55')
    assert.equal(el.querySelectorAll('th').length, 11, '详情（monthly）表头保持 11 列')
  })

  test('CR-002-05 新说明文案：7 语新键存在且非空；zh 等于 PM 定稿；6 非 en 为独立译文', () => {
    const missing: string[] = []
    const empty: string[] = []
    const sameAsEn: string[] = []
    const dicts: Record<string, Record<string, string>> = {}
    for (const locale of LOCALES) {
      const dict = loadLocale(locale)
      dicts[locale] = dict
      const value = dict[NEW_DESC_KEY]
      if (!(NEW_DESC_KEY in dict)) missing.push(locale)
      else if (typeof value !== 'string' || !value.trim()) empty.push(locale)
      else if (locale !== 'en' && value === NEW_DESC_KEY) sameAsEn.push(locale)
    }
    assert.deepEqual(missing, [], `7 语缺少新说明键（以 en 源键为键）：${missing.join(', ')}`)
    assert.deepEqual(empty, [], `7 语新说明键存在但为空：${empty.join(', ')}`)
    assert.equal(dicts.zh?.[NEW_DESC_KEY], ZH_DESC, 'zh 说明文案必须等于 PM 定稿原文')
    assert.deepEqual(sameAsEn, [], `非 en 语言不得照抄英文源键：${sameAsEn.join(', ')}`)
  })

  test('CR-002-06 新说明文案接线：credit-stats.tsx 当前视图使用新键（旧键移除）且 static-keys 登记', () => {
    const src = readFileSync(new URL('../credit-stats.tsx', import.meta.url), 'utf8')
    assert.equal(src.includes(OLD_DESC_KEY), false, '旧说明键不应再在 credit-stats.tsx 使用')
    const idx = src.indexOf(NEW_DESC_KEY)
    assert.ok(idx >= 0, 'credit-stats.tsx 必须使用新说明键')
    const before = src.slice(Math.max(0, idx - 320), idx)
    assert.ok(before.includes("detailsTab === 'current'"), '新说明只能由 detailsTab === current 门控渲染')
    const staticKeys = readFileSync(new URL('../../../../../i18n/static-keys.ts', import.meta.url), 'utf8')
    const registered =
      staticKeys.includes(`"${NEW_DESC_KEY}"`) || staticKeys.includes(`'${NEW_DESC_KEY}'`)
    assert.ok(registered, 'static-keys.ts 未登记新说明键（单/双引号字面量均可，键必须完整一致）')
  })

  test('CR-002-07 保留断言：refreshAfterRepayment 含 credit-details-summary、分页钳位仅 current、currentView 由 Tab 传入（回归）', () => {
    const src = readFileSync(new URL('../credit-stats.tsx', import.meta.url), 'utf8')
    assert.ok(
      src.includes("invalidateQueries({ queryKey: ['credit-details-summary'] })"),
      '结清/回款后失效 credit-details-summary 必须保留'
    )
    assert.ok(
      src.includes("if (detailsTab !== 'current' || total === undefined) return"),
      '分页钳位仅 current 生效必须保留'
    )
    assert.ok(src.includes('setCurrentPage(lastPage)'), '页码回退必须保留')
    assert.ok(src.includes("currentView={detailsTab === 'current'}"), 'currentView 必须由当前 Tab 传入')
    const tableSrc = readFileSync(new URL('../details-summary-table.tsx', import.meta.url), 'utf8')
    assert.ok(
      tableSrc.includes("t('Current credit customers: {{count}}', { count: total })"),
      '人数必须继续取 data.total'
    )
    assert.ok(tableSrc.includes("t('Totals cover all filtered results')"), '合计范围标注必须保留')
  })

  test('CR-002-08 current 视图空态/加载态占位行 colSpan=8；summary 保持 colSpan=11（红）', async () => {
    const currentEmpty = await mount(summaryTable(true, emptySummaryData, false))
    const currentEmptyTd = currentEmpty.querySelector('tbody td')
    assert.ok(currentEmptyTd, '空态应有占位行')
    assert.equal(
      currentEmptyTd.getAttribute('colspan'),
      '8',
      'current 空态占位行 colSpan 应为 8（隐藏两列后）'
    )
    unmount()

    const currentLoading = await mount(summaryTable(true, emptySummaryData, true))
    const loadingTd = currentLoading.querySelector('tbody td')
    assert.ok(loadingTd, '加载态应有骨架行')
    assert.equal(
      loadingTd.getAttribute('colspan'),
      '8',
      'current 加载态骨架行 colSpan 应为 8'
    )
    unmount()

    const summaryEmpty = await mount(summaryTable(false, emptySummaryData, false))
    const summaryEmptyTd = summaryEmpty.querySelector('tbody td')
    assert.ok(summaryEmptyTd, 'summary 空态应有占位行')
    assert.equal(
      summaryEmptyTd.getAttribute('colspan'),
      '11',
      'summary 空态占位行 colSpan 应保持 11'
    )
  })
})

// ===== 来源：t-r02-current-view.test.ts =====
// R-002 T-R02-04 当前授信 Tab 静态/纯逻辑复核用例（测试B owner，2026-12-19）。
// 口径：node:test + fs 只读源码/文案断言（无 RTL、无新增依赖、不 mock 被测模块）。
// 对应清单：D:\test\R-002\T-R02-04-复核清单与方言核验-测试B.md（R02-F-01..26）。
// 交互面（点击 Tab、结清后自动刷新、分页回退、Toast/文案展示）按 14:20 裁定留浏览器人工 UAT。

const NEW_KEYS = [
  'Current Credit',
  'Current credit customers: {{count}}',
  'Totals cover all filtered results',
] as const
// 注（CR-002，2026-12-19）：说明文案已按 CR-002 改为新键（仅统计当前轮 + 隐藏消耗/应收），
// 旧说明键与归属断言移至 CR-002-05/06 段，本段不再引用旧说明键。

function readSibling(name: string): string {
  return readFileSync(new URL(`../${name}`, import.meta.url), 'utf8')
}

function readSrcFile(relative: string): string {
  return readFileSync(new URL(`../../../../../${relative}`, import.meta.url), 'utf8')
}

function compact(src: string): string {
  return src.replaceAll(/\s+/g, ' ')
}

// 取 `<Button ...>{t('LABEL')}</Button>` 的完整块，用于核对各 Tab 的 onClick 接线。
function tabButtonBody(src: string, label: string): string {
  const idx = src.indexOf(`{t('${label}')}`)
  assert.ok(idx >= 0, `未找到 Tab 文案 ${label}`)
  const start = src.lastIndexOf('<Button', idx)
  const end = src.indexOf('</Button>', idx)
  assert.ok(start >= 0 && end > idx, `未找到 ${label} 的 Button 块`)
  return src.slice(start, end)
}

const creditStats = readSibling('credit-stats.tsx')
const detailsTable = readSibling('details-summary-table.tsx')
const apiSource = readSibling('api.ts')

describe('R-002 当前授信视图静态/纯逻辑契约（测试B T-R02-04）', () => {
  test('F-01/F-02：detailsTab 含 current 且默认仍 summary；三个 Tab 入口与原文案保持', () => {
    assert.match(
      creditStats,
      /useState<\s*'summary' \| 'monthly' \| 'current'\s*>\('summary'\)/,
      'detailsTab 类型含 current 且初始值必须是 summary'
    )
    assert.ok(creditStats.includes("t('Summary')"), '原 Summary Tab 文案保留')
    assert.ok(creditStats.includes("t('Details')"), '原 Details Tab 文案保留')
    assert.ok(creditStats.includes("t('Current Credit')"), '新增 Current Credit Tab 入口')
  })

  test('F-03/F-04/F-08：仅 current 传 view=current；原视图不传；api 仅严格 current 写参', () => {
    assert.ok(
      compact(creditStats).includes(
        "...(detailsTab === 'current' ? { view: 'current' as const } : {}),"
      ),
      'queryFn 仅 current 展开 view:current'
    )
    assert.equal(
      (creditStats.match(/view:\s*'current'/g) ?? []).length,
      1,
      'credit-stats.tsx 仅允许 1 处 view:current'
    )
    assert.ok(
      creditStats.includes("...(detailsTab === 'current' ? ['current'] : []),"),
      'queryKey 仅 current 插入 current 标记'
    )
    assert.ok(
      apiSource.includes("if (filter.view === 'current') params.view = 'current'"),
      'api.ts 仅 filter.view === current 写 params.view'
    )
    assert.equal(
      (apiSource.match(/params\.view\s*=/g) ?? []).length,
      1,
      'api.ts 仅 1 处写 params.view'
    )
    assert.equal(
      (apiSource.match(/filter\.view/g) ?? []).length,
      1,
      'api.ts 仅严格 equals 判断一次'
    )
  })

  test('F-07（裁定修正）：原两 Tab 切换不重置页码（onClick 仅 setDetailsTab，与 HEAD 原样一致）；仅 current 按钮重置 currentPage', () => {
    const summary = tabButtonBody(creditStats, 'Summary')
    const details = tabButtonBody(creditStats, 'Details')
    const current = tabButtonBody(creditStats, 'Current Credit')

    // R-001/HEAD 原行为：原 Summary/Details 按钮 onClick 仅 setDetailsTab，不重置页码。
    assert.ok(summary.includes("setDetailsTab('summary')"))
    assert.equal(summary.includes('setSummaryPage'), false, '原 Summary Tab 切换不重置页码（HEAD 原行为）')
    assert.equal(summary.includes('setCurrentPage'), false, 'Summary 不触碰 current 页码')
    assert.equal(summary.includes('setMonthlyPage'), false, 'Summary 不触碰 monthly 页码')

    assert.ok(details.includes("setDetailsTab('monthly')"))
    assert.equal(details.includes('setMonthlyPage'), false, '原 Details Tab 切换不重置页码（HEAD 原行为）')
    assert.equal(details.includes('setCurrentPage'), false, 'Details 不触碰 current 页码')
    assert.equal(details.includes('setSummaryPage'), false, 'Details 不触碰 summary 页码')

    // 新增 current 按钮：重置独立 currentPage（新视图自有约定，不属原页面）。
    assert.ok(current.includes('setCurrentPage(1)'), 'Current 点击重置 currentPage=1')
    assert.ok(current.includes("setDetailsTab('current')"))
    assert.equal(current.includes('setSummaryPage'), false, 'Current 不触碰原汇总页码')
    assert.equal(current.includes('setMonthlyPage'), false, 'Current 不触碰原月度页码')

    // onClick 与 HEAD 原样字面一致（仅 setDetailsTab）。
    assert.match(
      creditStats,
      /onClick=\{\(\) => setDetailsTab\('summary'\)\}/,
      'Summary 按钮 onClick 与 HEAD 原样（仅 setDetailsTab）'
    )
    assert.match(
      creditStats,
      /onClick=\{\(\) => setDetailsTab\('monthly'\)\}/,
      'Details 按钮 onClick 与 HEAD 原样（仅 setDetailsTab）'
    )

    // 页码重置点与 HEAD 原样：仅在排序/筛选处理 + 新增 current 自有重置。
    assert.equal(
      (creditStats.match(/setSummaryPage\(1\)/g) ?? []).length,
      2,
      'setSummaryPage(1) 仅 toggleSummarySort + applyDetailsFilter（HEAD 同款）'
    )
    assert.equal(
      (creditStats.match(/setMonthlyPage\(1\)/g) ?? []).length,
      1,
      'setMonthlyPage(1) 仅 applyDetailsFilter（HEAD 同款）'
    )
    assert.equal(
      (creditStats.match(/setCurrentPage\(1\)/g) ?? []).length,
      3,
      'setCurrentPage(1)：toggleCurrentSort + applyDetailsFilter + Current 按钮'
    )
  })

  test('F-06：汇总 queryKey 形状保持原样；current 独立页码/排序进入 key 与 queryFn', () => {
    const c = compact(creditStats)
    assert.ok(
      c.includes(
        "queryKey: [ 'credit-details-summary', ...(detailsTab === 'current' ? ['current'] : []), detailsFilter.username, detailsFilter.channel.join(','), detailsFilter.sales.join(','), ...(detailsTab === 'current' ? [currentSort.by, currentSort.dir, currentPage] : [summarySort.by, summarySort.dir, summaryPage]), ],"
      ),
      'queryKey 前缀/原 summary 形状保持不变，仅 current 插入标记与独立状态'
    )
    assert.ok(
      c.includes("sort_by: detailsTab === 'current' ? currentSort.by : summarySort.by,"),
      'current 使用独立排序，原视图用 summarySort'
    )
    assert.ok(
      c.includes("sort_dir: detailsTab === 'current' ? currentSort.dir : summarySort.dir,")
    )
    assert.ok(c.includes("page: detailsTab === 'current' ? currentPage : summaryPage,"))
    assert.ok(c.includes('enabled: detailsTab !== \'monthly\','))
  })

  test('F-10/F-11/F-12：人数/合计范围仅 current 视图渲染，原视图零新文案（说明文案见 CR-002 红测）', () => {
    assert.ok(detailsTable.includes('currentView = false,'), 'currentView 默认 false')
    const guardStart = detailsTable.indexOf('{currentView && (')
    assert.ok(guardStart >= 0, '人数/合计范围必须由 currentView 门控')
    const guardEnd = detailsTable.indexOf('</div>', guardStart)
    assert.ok(guardEnd > guardStart)
    const guarded = detailsTable.slice(guardStart, guardEnd)
    assert.ok(
      contains(guarded, "t('Current credit customers: {{count}}', { count: total })"),
      '人数行（取 total）在 currentView 门控内'
    )
    assert.ok(
      contains(guarded, "t('Totals cover all filtered results')"),
      '合计范围标注在 currentView 门控内'
    )
    assert.equal(
      (detailsTable.match(/Current credit customers: \{\{count\}\}/g) ?? []).length,
      1,
      '人数文案全文仅 1 处（不泄漏到原视图）'
    )
    assert.equal(
      (detailsTable.match(/Totals cover all filtered results/g) ?? []).length,
      1,
      '合计范围文案全文仅 1 处（不泄漏到原视图）'
    )
    assert.ok(detailsTable.includes("t('Total Credit Amount')"), '原汇总列文案保留')
    assert.ok(detailsTable.includes("t('Outstanding Credit Amount')"), '原汇总列文案保留')
    assert.ok(detailsTable.includes("t('Receivable Amount')"), '原汇总列文案保留')
  })

  test('F-16/F-20：人数取后端 total（非 rows.length）；空/加载与末页收缩边界公式', () => {
    assert.ok(
      detailsTable.includes('const total = data?.total ?? 0'),
      '人数/分页使用后端 total，data 缺失兜底 0'
    )
    assert.ok(
      detailsTable.includes('const totalPages = Math.max(1, Math.ceil(total / pageSize))'),
      'totalPages 至少 1（空集不出现 0/0）'
    )
    assert.ok(detailsTable.includes('const rows = data?.rows ?? []'), 'rows 缺省兜底空数组')
    assert.ok(
      detailsTable.includes("{t('Current credit customers: {{count}}', { count: total })}"),
      '人数渲染参数必须是 total，不是 rows.length'
    )

    // 验收边界（清单 R02-F-20）：末页公式与回退结果。
    const lastPage = (total: number, pageSize = 10): number =>
      Math.max(1, Math.ceil(total / pageSize))
    assert.deepEqual(
      [0, 1, 10, 11, 20, 15].map((total) => lastPage(total)),
      [1, 1, 1, 2, 2, 2],
      'lastPage 边界：total=0/10 为 1 页，11/15/20 为 2 页'
    )
    const clampPage = (page: number, total: number): number =>
      page > lastPage(total) ? lastPage(total) : page
    assert.deepEqual(
      [
        clampPage(1, 0),
        clampPage(3, 15),
        clampPage(2, 5),
        clampPage(2, 20),
        clampPage(1, 11),
      ],
      [1, 2, 1, 2, 1],
      'page 超末页时回退 lastPage；未超页保持不变'
    )
  })

  test('F-19/F-21：分页钳位仅 current 视图生效，回退只 setCurrentPage，不触碰原汇总页码', () => {
    const effIdx = creditStats.indexOf(
      'const lastPage = Math.max(1, Math.ceil(total / PAGE_SIZE))'
    )
    assert.ok(effIdx >= 0, '未找到分页钳位 effect')
    const effStart = creditStats.lastIndexOf('useEffect(() => {', effIdx)
    const depsEnd = creditStats.indexOf('])', effIdx)
    assert.ok(effStart >= 0 && depsEnd > effIdx)
    const eff = creditStats.slice(effStart, depsEnd + 2)
    assert.ok(
      contains(eff, "if (detailsTab !== 'current' || total === undefined) return"),
      '钳位 effect 仅 current 生效，total undefined 时跳过'
    )
    assert.ok(contains(eff, 'if (currentPage > lastPage) setCurrentPage(lastPage)'))
    assert.equal(contains(eff, 'setSummaryPage'), false, '钳位不得改动原汇总页码')
    assert.ok(
      contains(eff, '[detailsSummaryQuery.data?.total, detailsTab, currentPage]'),
      'effect 依赖 total/detailsTab/currentPage（回退后收敛，无循环）'
    )
    assert.ok(
      bottomIncludes(creditStats, 'toggleCurrentSort', 'setCurrentPage(1)'),
      'current 排序重置 currentPage'
    )
    assert.equal(
      bottomIncludes(creditStats, 'toggleSummarySort', 'setCurrentPage'),
      false,
      '原汇总排序不触碰 current 页码'
    )
    assert.ok(
      bottomIncludes(creditStats, 'toggleSummarySort', 'setSummaryPage(1)'),
      '原汇总排序保持重置 summaryPage=1'
    )
    const applyFilterIdx = creditStats.indexOf('const applyDetailsFilter')
    assert.ok(applyFilterIdx >= 0)
    const applyFilterBlock = creditStats.slice(
      applyFilterIdx,
      creditStats.indexOf('}', applyFilterIdx) + 1
    )
    assert.ok(contains(applyFilterBlock, 'setSummaryPage(1)'))
    assert.ok(contains(applyFilterBlock, 'setCurrentPage(1)'))
    assert.ok(contains(applyFilterBlock, 'setMonthlyPage(1)'))
  })

  test('F-17/F-18/F-22：refreshAfterRepayment 失效 credit-details-summary 前缀（覆盖 current）且三处 onSuccess 保留', () => {
    const rfIdx = creditStats.indexOf('const refreshAfterRepayment = () => {')
    assert.ok(rfIdx >= 0)
    const rfEnd = creditStats.indexOf('\n  }', rfIdx)
    const block = creditStats.slice(rfIdx, rfEnd)
    for (const key of [
      'credit-summary',
      'credit-trend',
      'credit-details-summary',
      'credit-details-monthly',
      'credit-records',
      'amount-details',
    ]) {
      assert.ok(
        contains(block, `invalidateQueries({ queryKey: ['${key}'] })`),
        `refreshAfterRepayment 必须失效 ${key}`
      )
    }
    assert.equal(
      (creditStats.match(/invalidateQueries\(/g) ?? []).length,
      6,
      '无多余重复 invalidate（每个 key 一次）'
    )
    assert.equal(
      (creditStats.match(/onSuccess=\{refreshAfterRepayment\}/g) ?? []).length,
      3,
      'RepaymentDialog/DisposalDialog/BackfillDialog 三处 onSuccess 仍接线'
    )
    // current 查询 key 以 credit-details-summary 为前缀，前缀失效必然命中。
    const qkIdx = creditStats.indexOf('const detailsSummaryQuery = useQuery({')
    const qkBlock = creditStats.slice(qkIdx, qkIdx + 400)
    assert.ok(contains(qkBlock, "'credit-details-summary',"))
  })

  test('F-13/F-14/F-15：七语新增键非空（R-002 3 键；说明文案见 CR-002 红测）、占位符保留、独立译文；t() 字面量键均在 en；static-keys 已登记', () => {
    const en = loadLocale('en')
    for (const locale of LOCALES) {
      const dict = loadLocale(locale)
      for (const key of NEW_KEYS) {
        const value = dict[key]
        assert.equal(typeof value, 'string', `${locale} 缺键 ${key}`)
        assert.ok((value ?? '').trim().length > 0, `${locale} 空值 ${key}`)
        if (key.includes('{{count}}')) {
          assert.ok(value.includes('{{count}}'), `${locale} 占位符 {{count}} 丢失`)
        }
        if (locale !== 'en') {
          assert.notEqual(value, en[key], `${locale} 不得照抄英文源值：${key}`)
        }
      }
    }
    const zh = loadLocale('zh')
    assert.equal(zh['Current Credit'], '当前授信')
    assert.ok(zh['Current credit customers: {{count}}'].includes('当前授信客户'))
    assert.ok(zh['Current credit customers: {{count}}'].includes('{{count}}'))
    assert.ok(zh['Totals cover all filtered results'].includes('筛选结果'))
    // 说明文案口径（新键/旧键）已移至 CR-002-05/06 段。

    const used = new Set<string>()
    for (const src of [creditStats, detailsTable]) {
      for (const m of src.matchAll(/\bt\(\s*'((?:[^'\\]|\\.)*)'/g)) {
        used.add(m[1])
      }
    }
    const missing = [...used].filter(
      (key) => typeof en[key] !== 'string' || en[key].trim().length === 0
    )
    assert.deepEqual(missing, [], '两文件 t() 字面量键必须全部在 en 存在非空')
    for (const key of NEW_KEYS) {
      assert.ok(used.has(key), `新增键未在两文件 t() 中使用：${key}`)
    }

    const staticKeys = readSrcFile('i18n/static-keys.ts')
    for (const key of NEW_KEYS) {
      assert.ok(staticKeys.includes(`'${key}',`), `static-keys.ts 未登记：${key}`)
    }
  })
})

// 单一存在性判断辅助（避免同一字符串上反复 .includes 触发 lint 规则冲突）。
function contains(haystack: string, needle: string): boolean {
  return haystack.includes(needle)
}

// 取某个函数/常量声明块（到下一个顶层 `  }` 或 `  const ` 为止）内是否包含片段。
function bottomIncludes(src: string, marker: string, needle: string): boolean {
  const idx = src.indexOf(marker)
  if (idx < 0) return false
  const endIdx = src.indexOf('\n  }', idx)
  const block = endIdx > idx ? src.slice(idx, endIdx) : src.slice(idx, idx + 600)
  return block.includes(needle)
}
