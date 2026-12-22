import assert from 'node:assert/strict'
import { after, test } from 'node:test'

import { Window } from 'happy-dom'

/**
 * BUG-056（用户终裁 2026-12-12 16:00：HEAD 完整原样恢复）验收用例先行。
 *
 * 终裁契约：旧表格布局、组名/定价倍率/充值倍率/可选性/可见关联全部可编辑；
 * 组间倍率编辑与 JSON 入口一并恢复；充值倍率编辑按原契约同批联写
 * GroupRatio / UserUsableGroups / TopupGroupRatio / UserGroupVisibleGroups 四字段
 * （用户明确授权突破「不误写旧定价快照」红线，存证 BUGS.md）；
 * auto 上下箭头只发 AutoGroups；四字段同批提交禁止半写；
 * 改动不波及无关分组的值；v4 新面板与 053/054 补丁不受影响。
 *
 * 组件当前未恢复：全部用例带 skip（组件落盘后自动启用，无需改本文件）。
 */

const window = new Window({ url: 'http://localhost' })
const domGlobals = [
  'window',
  'document',
  'navigator',
  'localStorage',
  'HTMLElement',
  'HTMLInputElement',
  'SVGElement',
  'Node',
  'Element',
  'Event',
  'CustomEvent',
  'MutationObserver',
  'ResizeObserver',
  'requestAnimationFrame',
  'cancelAnimationFrame',
  'getComputedStyle',
] as const
for (const key of domGlobals) {
  Object.defineProperty(globalThis, key, {
    configurable: true,
    value: window[key],
  })
}
if (!Object.hasOwn(globalThis, 'IS_REACT_ACT_ENVIRONMENT')) {
  Object.defineProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT', {
    value: true,
    configurable: true,
    writable: true,
  })
}

// 用变量 specifier 动态加载：组件缺失时 TS 不做静态解析，bun 运行时 catch → null。
const specifier: string = '../group-ratio-visual-editor'
const editorModule = (await import(specifier).catch(() => null)) as {
  GroupRatioVisualEditor?: unknown
} | null
const GroupRatioVisualEditor = (editorModule?.GroupRatioVisualEditor ??
  null) as ((props: Record<string, unknown>) => unknown) | null
const skip = GroupRatioVisualEditor
  ? false
  : 'BUG-056：旧可视编辑器尚未恢复，待开发B 按 HEAD 原样还原后自动启用'

after(() => {
  window.close()
})

const { act } = await import('react')
const { createRoot } = await import('react-dom/client')
const { createInstance } = await import('i18next')
const { I18nextProvider } = await import('react-i18next')

const i18n = createInstance()
await i18n.init({ lng: 'en', resources: { en: { translation: {} } } })

type EditorProps = {
  groupRatio: string
  topupGroupRatio: string
  userUsableGroups: string
  groupGroupRatio: string
  autoGroups: string
  groupSpecialUsableGroup: string
  userGroupVisibleGroups: string
}

function defaultProps(overrides: Partial<EditorProps> = {}): EditorProps {
  return {
    groupRatio: '{"vip":2,"base":1.5}',
    topupGroupRatio: '{"vip":3}',
    userUsableGroups: '{}',
    groupGroupRatio: '{}',
    autoGroups: '["vip","base"]',
    groupSpecialUsableGroup: '{}',
    userGroupVisibleGroups: '{}',
    ...overrides,
  }
}

type RenderResult = {
  container: HTMLDivElement
  calls: Array<[string, string]>
  setInput: (input: HTMLInputElement, value: string) => void
  rowOf: (name: string) => HTMLTableRowElement | null
  inputAt: (row: HTMLTableRowElement, index: number) => HTMLInputElement | null
  textOf: () => string
}

async function renderEditor(
  props: EditorProps,
  onChange?: (f: string, v: string) => void
): Promise<RenderResult> {
  assert.ok(GroupRatioVisualEditor, '组件未恢复，测试应被 skip 拦截')
  const calls: Array<[string, string]> = []
  const { createElement } = await import('react')
  const container = document.createElement('div')
  document.body.append(container)
  const root = createRoot(container)
  await act(async () => {
    root.render(
      createElement(
        I18nextProvider,
        { i18n },
        createElement(GroupRatioVisualEditor as never, {
          ...props,
          onChange: (field: string, value: string) => {
            calls.push([field, value])
            onChange?.(field, value)
          },
          onSaveVisibleGroups: async () => true,
        })
      )
    )
  })
  return {
    container,
    calls,
    setInput: (input, value) => {
      Object.getOwnPropertyDescriptor(
        window.HTMLInputElement.prototype,
        'value'
      )?.set?.call(input, value)
      input.dispatchEvent(new window.Event('input', { bubbles: true }) as never)
    },
    rowOf: (name) =>
      ([...container.querySelectorAll('table tbody tr')].find((row) => {
        const nameInput = row.querySelector('input')
        return nameInput && (nameInput as HTMLInputElement).value === name
      }) as HTMLTableRowElement | null) ?? null,
    inputAt: (row, index) =>
      (row.querySelectorAll('input')[index] as HTMLInputElement | undefined) ??
      null,
    textOf: () => container.textContent ?? '',
  }
}

// 1. 入口可访问：卡片渲染编辑器面板（表格 + 自动分组区）。
test('restored visual editor renders entry panels', { skip }, async () => {
  const view = await renderEditor(defaultProps())
  try {
    assert.match(view.textOf(), /Top-up ratio/, '表格应含充值倍率列')
    assert.match(view.textOf(), /Auto assignment order/, '自动分组卡应渲染')
    assert.match(view.textOf(), /vip/, '现有分组应出现在表格')
  } finally {
    view.container.remove()
  }
})

// 2. 现有配置正确回显：groupRatio / topupGroupRatio 填入对应输入框。
test(
  'restored visual editor echoes existing ratios into inputs',
  { skip },
  async () => {
    const view = await renderEditor(defaultProps())
    try {
      const vipRow = view.rowOf('vip')
      assert.ok(vipRow, 'vip 行应存在')
      assert.equal(
        view.inputAt(vipRow, 1)?.value,
        '2',
        'ratio 输入回显 groupRatio 值'
      )
      assert.equal(
        view.inputAt(vipRow, 2)?.value,
        '3',
        '充值倍率输入回显 topupGroupRatio 值'
      )
      const baseRow = view.rowOf('base')
      assert.ok(baseRow, 'base 行应存在')
      assert.equal(
        view.inputAt(baseRow, 2)?.value,
        '',
        '未配置充值倍率的分组应为空输入'
      )
    } finally {
      view.container.remove()
    }
  }
)

// 3. 充值倍率编辑保存并刷新一致：编辑后发出 TopupGroupRatio，重渲染回显新值。
test(
  'topup ratio edit emits TopupGroupRatio and survives refresh',
  { skip },
  async () => {
    let props = defaultProps()
    const view = await renderEditor(props)
    try {
      const vipRow = view.rowOf('vip')
      assert.ok(vipRow)
      const topupInput = view.inputAt(vipRow, 2)
      assert.ok(topupInput)
      await act(async () => {
        view.setInput(topupInput, '4')
      })
      const topupCall = view.calls.find(
        ([field]) => field === 'TopupGroupRatio'
      )
      assert.ok(topupCall, '编辑充值倍率必须发出 TopupGroupRatio')
      assert.equal(JSON.parse(topupCall[1]).vip, 4, '序列化后 vip 充值倍率=4')
      // 终裁口径：一次充值倍率编辑按原契约联发四字段（同批）。
      const fields = view.calls.map(([field]) => field)
      for (const field of [
        'GroupRatio',
        'UserUsableGroups',
        'TopupGroupRatio',
        'UserGroupVisibleGroups',
      ]) {
        assert.ok(fields.includes(field), `充值倍率编辑必须联发 ${field}`)
      }

      // 模拟父级保存后刷新：用新 props 重渲染，输入应回显 4。
      props = { ...props, topupGroupRatio: topupCall[1] }
      view.container.remove()
      const refreshed = await renderEditor(props)
      try {
        const vipRow2 = refreshed.rowOf('vip')
        assert.ok(vipRow2)
        assert.equal(
          refreshed.inputAt(vipRow2, 2)?.value,
          '4',
          '刷新后回显编辑值'
        )
      } finally {
        refreshed.container.remove()
      }
    } finally {
      view.container.remove()
    }
  }
)

// 4. auto 顺序上下箭头：调整后发出重排 AutoGroups；边界按钮 disabled。
test('auto group arrows reorder and emit AutoGroups', { skip }, async () => {
  let props = defaultProps()
  const view = await renderEditor(props)
  try {
    // 自动分组行：组名 span.font-medium + ↑/↓ 按钮。
    const autoRowOf = (root: HTMLElement, name: string) =>
      [...root.querySelectorAll('span.font-medium')].find(
        (span) => span.textContent === name
      )?.parentElement
    const vipAutoRow = autoRowOf(view.container, 'vip')
    assert.ok(vipAutoRow, '自动分组卡应含 vip 行')
    const vipButtons = [...vipAutoRow.querySelectorAll('button')]
    const vipUp = vipButtons.find((b) => b.textContent?.includes('↑'))
    const vipDown = vipButtons.find((b) => b.textContent?.includes('↓'))
    assert.equal(
      (vipUp as HTMLButtonElement).disabled,
      true,
      '首行 ↑ 必须禁用（vip 在 index 0）'
    )
    assert.ok(vipDown, '↓ 按钮应存在')
    await act(async () => {
      vipDown!.click()
    })
    const autoCall = view.calls
      .filter(([field]) => field === 'AutoGroups')
      .at(-1)
    assert.ok(autoCall, '点击 ↓ 必须发出 AutoGroups')
    assert.deepEqual(
      JSON.parse(autoCall[1]),
      ['base', 'vip'],
      'vip 下移后顺序应为 base, vip'
    )
    // 终裁口径：auto 操作只发 AutoGroups，不碰四字段。
    assert.deepEqual(
      view.calls.map(([field]) => field),
      ['AutoGroups'],
      'auto 排序不得联发 GroupRatio/TopupGroupRatio 等四字段'
    )

    // 用父级保存后的新顺序重渲染：base 成为首行且 ↑ 禁用、显示顺序与发出值一致。
    view.container.remove()
    props = { ...props, autoGroups: autoCall[1] }
    const refreshed = await renderEditor(props)
    try {
      const rowsText = [
        ...refreshed.container.querySelectorAll('span.font-medium'),
      ].map((span) => span.textContent)
      assert.deepEqual(
        rowsText,
        ['base', 'vip'],
        '重渲染后自动分组顺序与发出值一致'
      )
      const baseAutoRow = autoRowOf(refreshed.container, 'base')
      assert.ok(baseAutoRow)
      const baseUp = [...baseAutoRow.querySelectorAll('button')].find((b) =>
        b.textContent?.includes('↑')
      )
      assert.equal(
        (baseUp as HTMLButtonElement).disabled,
        true,
        '重渲染后首行 base 的 ↑ 必须禁用'
      )
    } finally {
      refreshed.container.remove()
    }
  } finally {
    view.container.remove()
  }
})

// 5. JSON 与可视值互转一致：编辑表格行后序列化往返，其它字段不丢。
test(
  'visual edits round-trip through JSON serialization',
  { skip },
  async () => {
    const view = await renderEditor(defaultProps())
    try {
      const baseRow = view.rowOf('base')
      assert.ok(baseRow)
      const ratioInput = view.inputAt(baseRow, 1)
      assert.ok(ratioInput)
      await act(async () => {
        view.setInput(ratioInput, '2.5')
      })
      const ratioCall = view.calls
        .filter(([field]) => field === 'GroupRatio')
        .at(-1)
      assert.ok(ratioCall, '编辑倍率必须发出 GroupRatio')
      const parsed = JSON.parse(ratioCall[1])
      assert.equal(parsed.base, 2.5, 'base 倍率序列化为 2.5')
      assert.equal(parsed.vip, 2, 'vip 倍率不受影响')
      const topupCall = view.calls
        .filter(([field]) => field === 'TopupGroupRatio')
        .at(-1)
      assert.ok(topupCall)
      assert.equal(JSON.parse(topupCall[1]).vip, 3, '充值倍率往返不丢值')
    } finally {
      view.container.remove()
    }
  }
)

// 6. 非法 JSON：不崩溃、不自发 onChange（保存拦截是卡片层 B11 已测，组件层只锁无隐式提交）。
test(
  'invalid JSON does not crash and never emits spontaneously',
  { skip },
  async () => {
    const view = await renderEditor(defaultProps({ groupRatio: '{broken' }))
    try {
      assert.equal(view.calls.length, 0, '非法 JSON 不得产生自发 onChange')
      assert.match(view.textOf(), /Auto assignment order/, '组件降级渲染仍可用')
    } finally {
      view.container.remove()
    }
  }
)

// 7.（终裁口径）充值倍率编辑按原契约联写四字段且值正确；不改其它分组的值；
// 不误发 AutoGroups（auto 操作才发）。
test(
  'topup edit emits the four-field contract with correct values',
  { skip },
  async () => {
    const view = await renderEditor(defaultProps())
    try {
      const vipRow = view.rowOf('vip')
      assert.ok(vipRow)
      const topupInput = view.inputAt(vipRow, 2)
      assert.ok(topupInput)
      await act(async () => {
        view.setInput(topupInput, '9')
      })
      const byField = new Map(view.calls)
      for (const field of [
        'GroupRatio',
        'UserUsableGroups',
        'TopupGroupRatio',
        'UserGroupVisibleGroups',
      ]) {
        assert.ok(byField.has(field), `终裁口径：充值倍率编辑必须联发 ${field}`)
      }
      const groupRatio = JSON.parse(byField.get('GroupRatio')!)
      assert.equal(
        groupRatio.vip,
        2,
        '联写的 GroupRatio 中 vip 基础倍率保持原值'
      )
      assert.equal(groupRatio.base, 1.5, '改动不得波及无关分组 base 的倍率')
      const topup = JSON.parse(byField.get('TopupGroupRatio')!)
      assert.equal(topup.vip, 9, 'TopupGroupRatio 与输入一致')
      assert.equal(
        view.calls.filter(([field]) => field === 'AutoGroups').length,
        0,
        '充值倍率编辑不得发出 AutoGroups（auto 操作才发）'
      )
    } finally {
      view.container.remove()
    }
  }
)

// 9.（终裁硬约束）四字段联写必须同批一次性发出，禁止半写——
// 一次编辑 = 恰好一批四字段（每字段一次），不存在只发部分字段的中间状态。
test(
  'four-field writes are atomic batches without partial emission',
  { skip },
  async () => {
    const view = await renderEditor(defaultProps())
    try {
      const expectedFields = [
        'GroupRatio',
        'UserUsableGroups',
        'TopupGroupRatio',
        'UserGroupVisibleGroups',
      ]
      const vipRow = view.rowOf('vip')
      assert.ok(vipRow)
      const topupInput = view.inputAt(vipRow, 2)
      assert.ok(topupInput)

      // 第一次编辑：恰好 4 次回调、四字段各一次（无半写批次）。
      await act(async () => {
        view.setInput(topupInput, '5')
      })
      assert.equal(view.calls.length, 4, '一次编辑必须恰好一批四字段')
      assert.deepEqual(
        view.calls.map(([field]) => field).sort(),
        [...expectedFields].sort(),
        '批次内容必须恰为四字段各一次'
      )

      // 第二次编辑：再补一批四字段，不出现 1~3 个字段的部分批次。
      await act(async () => {
        view.setInput(topupInput, '6')
      })
      assert.equal(view.calls.length, 8, '两次编辑=两批完整四字段')
      assert.deepEqual(
        view.calls
          .slice(4)
          .map(([field]) => field)
          .sort(),
        [...expectedFields].sort(),
        '第二批同样四字段完整'
      )
    } finally {
      view.container.remove()
    }
  }
)

// 8. 无隐式提交：仅渲染/blur 不产生 onChange；卸载不补发。
test('no implicit submits on render, blur or unmount', { skip }, async () => {
  const view = await renderEditor(defaultProps())
  try {
    assert.equal(view.calls.length, 0, '渲染阶段不得产生 onChange')
    const vipRow = view.rowOf('vip')
    assert.ok(vipRow)
    const nameInput = view.inputAt(vipRow, 0)
    assert.ok(nameInput)
    await act(async () => {
      nameInput.focus()
      nameInput.blur()
    })
    assert.equal(view.calls.length, 0, 'blur 不得隐式提交')
  } finally {
    const before = view.calls.length
    view.container.remove()
    await act(async () => {
      await Promise.resolve()
    })
    assert.equal(view.calls.length, before, '卸载不得补发 onChange')
  }
})
