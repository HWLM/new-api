import assert from 'node:assert/strict'
import { test } from 'node:test'

import { Window } from 'happy-dom'

/**
 * BUG-054 复现（修复后期望断言，现状预期 FAIL）：
 * 定价抽屉按「未保存的零倍率开关草稿」放行 0 输入，却不先持久化开关，保存被后端拒绝。
 * 修复后期望契约：若放行 default_ratio=0 的创建请求，必须先在创建前持久化
 * PricingGroupAllowZeroRatio=true（放行后保存不被拒）；或未持久化时干脆不发创建请求。
 *
 * 复现路径（确定性）：
 *   1) 开关初始 false（系统选项），打开「Allow zero base ratio」开关（仅草稿，未保存）；
 *   2) 打开 Add group 抽屉，名称填 zero-group、Base ratio 填 0；
 *   3) 点 Save group → 现状直接发 default_ratio=0 创建请求（mock 后端模拟成功），
 *      但全程没有 PUT /api/option/ 持久化开关。
 *   4) 断言（修复后期望）：不存在未持久化开关的 0 创建请求——要么被阻止，要么先持久化开关。
 */
test(
  'zero ratio save must not be allowed before the zero switch is persisted',
  { timeout: 30000 },
  async () => {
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
    const originalGlobals = new Map(
      domGlobals.map((key) => [
        key,
        Object.getOwnPropertyDescriptor(globalThis, key),
      ])
    )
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

    try {
      const { act } = await import('react')
      const { createRoot } = await import('react-dom/client')
      const { QueryClient, QueryClientProvider } =
        await import('@tanstack/react-query')
      const { createInstance } = await import('i18next')
      const { I18nextProvider } = await import('react-i18next')
      const { api } = await import('@/lib/api')
      const { ROLE } = await import('@/lib/roles')
      const { useAuthStore } = await import('@/stores/auth-store')
      const { PricingGroupsPanel } = await import('../pricing-groups-panel')

      const i18n = createInstance()
      await i18n.init({ lng: 'en', resources: { en: { translation: {} } } })

      type Write = {
        kind: 'option' | 'create'
        key?: string
        value?: string
        defaultRatio?: number
      }
      const writes: Write[] = []
      const options = new Map<string, string>([
        ['PricingGroupAllowZeroRatio', 'false'],
        // 定价分组表只在 v4 读路径下可编辑；旧路径已是只读，编辑类用例必须开启。
        ['PricingGroupV2Read', 'true'],
      ])

      const originalAdapter = api.defaults.adapter
      const originalUser = useAuthStore.getState().auth.user
      api.defaults.adapter = async (config) => {
        const url = config.url ?? ''
        let data: unknown = { success: true, data: [] }
        if (url === '/api/pricing_groups/' && config.method === 'get') {
          data = { success: true, data: [] }
        } else if (url === '/api/pricing_groups/' && config.method === 'post') {
          const payload =
            typeof config.data === 'string'
              ? JSON.parse(config.data)
              : config.data
          writes.push({ kind: 'create', defaultRatio: payload.default_ratio })
          data = {
            success: true,
            data: {
              name: payload.name,
              default_ratio: payload.default_ratio,
              cost_ratio: 0,
            },
          }
        } else if (url === '/api/pricing_groups/user_group_defaults') {
          data = { success: true, data: { rows: [], orphan_groups: [] } }
        } else if (url === '/api/pricing_groups/health') {
          data = { success: false, message: 'no health snapshot' }
        } else if (url === '/api/option/' && config.method === 'get') {
          data = {
            success: true,
            data: [...options].map(([key, value]) => ({ key, value })),
          }
        } else if (url === '/api/option/' && config.method === 'put') {
          const payload =
            typeof config.data === 'string'
              ? JSON.parse(config.data)
              : config.data
          options.set(payload.key, String(payload.value))
          writes.push({
            kind: 'option',
            key: payload.key,
            value: String(payload.value),
          })
          data = { success: true }
        }
        return { config, data, headers: {}, status: 200, statusText: 'OK' }
      }
      useAuthStore.getState().auth.setUser({
        id: 1,
        username: 'admin',
        role: ROLE.ADMIN,
        permissions: {
          admin_permissions: { pricing_group: { pricing_group_write: true } },
        },
      })

      const queryClient = new QueryClient({
        defaultOptions: { queries: { retry: false } },
      })
      const container = document.createElement('div')
      document.body.append(container)
      const root = createRoot(container)

      try {
        await act(async () => {
          root.render(
            <QueryClientProvider client={queryClient}>
              <I18nextProvider i18n={i18n}>
                <PricingGroupsPanel isSubmitting={false} />
              </I18nextProvider>
            </QueryClientProvider>
          )
        })
        await act(async () => {
          await Promise.resolve()
        })

        // 1) 打开零倍率开关（仅草稿）。
        const switchEl = container.querySelector(
          '[aria-label="Allow zero base ratio"]'
        )
        assert.ok(switchEl, '零倍率开关应存在')
        await act(async () => {
          ;(switchEl as HTMLElement).click()
        })

        // 2) Add group 抽屉：名称 + Base ratio 0。
        const addButton = [
          ...container.querySelectorAll<HTMLButtonElement>('button'),
        ].find((button) => (button.textContent ?? '').trim() === 'Add group')
        assert.ok(addButton, 'Add group 按钮应存在')
        await act(async () => {
          addButton.click()
        })

        const setInput = (labelText: string, value: string) => {
          // Sheet 内容 portal 到 document.body，用 document 级查询。
          const label = [...document.querySelectorAll('label')].find((node) =>
            (node.textContent ?? '').includes(labelText)
          )
          assert.ok(label, `label ${labelText} 应存在`)
          const input = label.querySelector('input')
          assert.ok(input, `label ${labelText} 内应有 input`)
          const setter = Object.getOwnPropertyDescriptor(
            window.HTMLInputElement.prototype,
            'value'
          )?.set
          assert.ok(setter)
          setter.call(input, value)
          input.dispatchEvent(
            new window.Event('input', { bubbles: true }) as never
          )
        }
        setInput('Group name', 'zero-group')
        setInput('Base ratio', '0')

        // 3) 点 Save group。
        const saveButton = [
          ...document.querySelectorAll<HTMLButtonElement>('button'),
        ].find((button) => (button.textContent ?? '').trim() === 'Save group')
        assert.ok(saveButton, 'Save group 按钮应存在')
        await act(async () => {
          saveButton.click()
          await Promise.resolve()
          await Promise.resolve()
        })

        // 4) 修复后期望契约。
        const createWrite = writes.find(
          (write) => write.kind === 'create' && write.defaultRatio === 0
        )
        const switchWrite = writes.find(
          (write) =>
            write.kind === 'option' &&
            write.key === 'PricingGroupAllowZeroRatio' &&
            write.value === 'true'
        )
        assert.ok(
          createWrite === undefined ||
            (switchWrite !== undefined &&
              writes.indexOf(switchWrite) < writes.indexOf(createWrite)),
          '修复后期望：零倍率开关未持久化时不得放行 0 创建请求（或必须先持久化开关再创建）'
        )
      } finally {
        await act(async () => root.unmount())
        queryClient.clear()
        api.defaults.adapter = originalAdapter
        useAuthStore.getState().auth.setUser(originalUser)
        container.remove()
      }
    } finally {
      for (const [key, descriptor] of originalGlobals) {
        if (descriptor) Object.defineProperty(globalThis, key, descriptor)
        else Reflect.deleteProperty(globalThis, key)
      }
      window.close()
    }
  }
)

// ============================================================
// BUG-054 验收补验（测试A）：已持久化开关门控的四个定向场景。
//   a) 草稿开启未保存 → 0 输入被阻断 + 原提示；
//   b) 已持久化开启 → 0 输入放行、保存成功；
//   c) 非零值路径不受草稿开关状态影响；
//   d) 编辑已有分组（按已保存开关状态）行为不变。
// ============================================================

type ZeroWrite = {
  kind: 'option' | 'create' | 'update'
  key?: string
  value?: string
  defaultRatio?: number
}

type ZeroGroupRow = {
  id: number
  name: string
  default_ratio: number
  status: number
  user_selectable: boolean
  description: string
  cost_ratio: number
}

async function setupZeroScenario(
  optionsInit: Record<string, string>,
  groups: ZeroGroupRow[]
) {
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
  const originalGlobals = new Map(
    domGlobals.map((key) => [
      key,
      Object.getOwnPropertyDescriptor(globalThis, key),
    ])
  )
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

  const { act } = await import('react')
  const { createRoot } = await import('react-dom/client')
  const { QueryClient, QueryClientProvider } =
    await import('@tanstack/react-query')
  const { createInstance } = await import('i18next')
  const { I18nextProvider } = await import('react-i18next')
  const { api } = await import('@/lib/api')
  const { ROLE } = await import('@/lib/roles')
  const { useAuthStore } = await import('@/stores/auth-store')
  const { PricingGroupsPanel } = await import('../pricing-groups-panel')

  const i18n = createInstance()
  await i18n.init({ lng: 'en', resources: { en: { translation: {} } } })

  const writes: ZeroWrite[] = []
  const options = new Map<string, string>(Object.entries(optionsInit))

  const originalAdapter = api.defaults.adapter
  const originalUser = useAuthStore.getState().auth.user
  api.defaults.adapter = async (config) => {
    const url = config.url ?? ''
    const method = config.method ?? 'get'
    let data: unknown = { success: true, data: [] }
    if (url === '/api/pricing_groups/' && method === 'get') {
      data = { success: true, data: groups }
    } else if (url === '/api/pricing_groups/' && method === 'post') {
      const payload =
        typeof config.data === 'string' ? JSON.parse(config.data) : config.data
      writes.push({ kind: 'create', defaultRatio: payload.default_ratio })
      data = {
        success: true,
        data: {
          name: payload.name,
          default_ratio: payload.default_ratio,
          cost_ratio: 0,
        },
      }
    } else if (/^\/api\/pricing_groups\/\d+$/.test(url) && method === 'get') {
      const id = Number(url.slice(url.lastIndexOf('/') + 1))
      const row = groups.find((candidate) => candidate.id === id)
      data = {
        success: true,
        data: {
          group: row ?? {
            name: 'existing',
            default_ratio: 2,
            description: '',
            status: 1,
            user_selectable: true,
            cost_ratio: 0,
          },
          channels: [],
          bound_users: [],
        },
      }
    } else if (/^\/api\/pricing_groups\/\d+$/.test(url) && method === 'put') {
      const payload =
        typeof config.data === 'string' ? JSON.parse(config.data) : config.data
      writes.push({ kind: 'update', defaultRatio: payload.default_ratio })
      data = {
        success: true,
        data: {
          name: payload.name,
          default_ratio: payload.default_ratio,
          cost_ratio: 0,
        },
      }
    } else if (url === '/api/pricing_groups/user_group_defaults') {
      data = { success: true, data: { rows: [], orphan_groups: [] } }
    } else if (url === '/api/pricing_groups/health') {
      data = { success: false, message: 'no health snapshot' }
    } else if (url === '/api/option/' && method === 'get') {
      data = {
        success: true,
        data: [...options].map(([key, value]) => ({ key, value })),
      }
    } else if (url === '/api/option/' && method === 'put') {
      const payload =
        typeof config.data === 'string' ? JSON.parse(config.data) : config.data
      options.set(payload.key, String(payload.value))
      writes.push({
        kind: 'option',
        key: payload.key,
        value: String(payload.value),
      })
      data = { success: true }
    }
    return { config, data, headers: {}, status: 200, statusText: 'OK' }
  }
  useAuthStore.getState().auth.setUser({
    id: 1,
    username: 'admin',
    role: ROLE.ADMIN,
    permissions: {
      admin_permissions: { pricing_group: { pricing_group_write: true } },
    },
  })

  // 用 sonner 的 toast.error 记录错误提示，避免依赖 Toaster 的 DOM 渲染。
  const { toast } = await import('sonner')
  const originalToastError = toast.error
  const toastErrors: string[] = []
  ;(toast as { error: (message: unknown) => unknown }).error = ((
    message: unknown
  ) => {
    toastErrors.push(String(message))
    return ''
  }) as never

  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const container = document.createElement('div')
  document.body.append(container)
  const root = createRoot(container)

  const render = () =>
    act(async () => {
      root.render(
        <QueryClientProvider client={queryClient}>
          <I18nextProvider i18n={i18n}>
            <PricingGroupsPanel isSubmitting={false} />
          </I18nextProvider>
        </QueryClientProvider>
      )
    })
  const settle = () =>
    act(async () => {
      await Promise.resolve()
    })
  const clickSwitch = () => {
    const switchEl = container.querySelector(
      '[aria-label="Allow zero base ratio"]'
    )
    assert.ok(switchEl, '零倍率开关应存在')
    return act(async () => {
      ;(switchEl as HTMLElement).click()
    })
  }
  const clickAdd = () => {
    const addButton = [
      ...container.querySelectorAll<HTMLButtonElement>('button'),
    ].find((button) => (button.textContent ?? '').trim() === 'Add group')
    assert.ok(addButton, 'Add group 按钮应存在')
    return act(async () => {
      addButton.click()
    })
  }
  const clickEdit = () => {
    const editButton = [
      ...document.querySelectorAll<HTMLButtonElement>('button'),
    ].find((button) => (button.textContent ?? '').trim() === 'Configure')
    assert.ok(editButton, 'Configure 按钮应存在')
    return act(async () => {
      editButton.click()
    })
  }
  const setInput = (labelText: string, value: string) => {
    const label = [...document.querySelectorAll('label')].find((node) =>
      (node.textContent ?? '').includes(labelText)
    )
    assert.ok(label, `label ${labelText} 应存在`)
    const input = label.querySelector('input')
    assert.ok(input, `label ${labelText} 内应有 input`)
    const setter = Object.getOwnPropertyDescriptor(
      window.HTMLInputElement.prototype,
      'value'
    )?.set
    assert.ok(setter)
    setter.call(input, value)
    input.dispatchEvent(new window.Event('input', { bubbles: true }) as never)
  }
  const clickSave = () => {
    const saveButton = [
      ...document.querySelectorAll<HTMLButtonElement>('button'),
    ].find((button) => (button.textContent ?? '').trim() === 'Save group')
    assert.ok(saveButton, 'Save group 按钮应存在')
    return act(async () => {
      saveButton.click()
      await Promise.resolve()
      await Promise.resolve()
    })
  }

  return {
    act,
    window,
    container,
    document,
    render,
    settle,
    clickSwitch,
    clickAdd,
    clickEdit,
    setInput,
    clickSave,
    writes,
    toastErrors,
    restore: async () => {
      await act(async () => root.unmount())
      queryClient.clear()
      api.defaults.adapter = originalAdapter
      useAuthStore.getState().auth.setUser(originalUser)
      ;(toast as { error: typeof originalToastError }).error =
        originalToastError
      container.remove()
      for (const [key, descriptor] of originalGlobals) {
        if (descriptor) Object.defineProperty(globalThis, key, descriptor)
        else Reflect.deleteProperty(globalThis, key)
      }
      window.close()
    },
  }
}

// 补验 a：草稿开启但未持久化 → 0 输入被阻断，且提示原错误文案、不发任何请求。
test(
  'zero ratio save is blocked with original message while the zero switch is only drafted',
  { timeout: 30000 },
  async () => {
    const ctx = await setupZeroScenario(
      { PricingGroupAllowZeroRatio: 'false' },
      []
    )
    try {
      await ctx.render()
      await ctx.settle()
      await ctx.clickSwitch()
      await ctx.clickAdd()
      ctx.setInput('Group name', 'zero-group')
      ctx.setInput('Base ratio', '0')
      await ctx.clickSave()

      assert.equal(
        ctx.writes.some(
          (write) => write.kind === 'create' || write.kind === 'option'
        ),
        false,
        '草稿开关未持久化时不得发创建请求、也不得借保存抽屉持久化开关'
      )
      assert.ok(
        ctx.toastErrors.some((message) =>
          message.includes(
            'Enable zero base ratios before saving a base ratio of 0'
          )
        ),
        '应提示原错误文案'
      )
    } finally {
      await ctx.restore()
    }
  }
)

// 补验 b：已持久化开启 → 0 输入放行、创建请求带 default_ratio=0。
test(
  'zero ratio save is allowed when the zero switch is already persisted',
  { timeout: 30000 },
  async () => {
    const ctx = await setupZeroScenario(
      { PricingGroupAllowZeroRatio: 'true' },
      []
    )
    try {
      await ctx.render()
      await ctx.settle()
      await ctx.clickAdd()
      ctx.setInput('Group name', 'zero-ok')
      ctx.setInput('Base ratio', '0')
      await ctx.clickSave()

      assert.ok(
        ctx.writes.some(
          (write) => write.kind === 'create' && write.defaultRatio === 0
        ),
        '已持久化开关时 0 创建请求应放行'
      )
      assert.ok(
        ctx.toastErrors.every(
          (message) =>
            !message.includes('Enable zero base ratios before saving')
        ),
        '已持久化开关时不得出现零倍率阻断提示'
      )
    } finally {
      await ctx.restore()
    }
  }
)

// 补验 c：非零值路径不受草稿开关状态影响（草稿开启、开关持久化仍为 false）。
test(
  'non-zero ratio save is unaffected by the zero switch draft state',
  { timeout: 30000 },
  async () => {
    const ctx = await setupZeroScenario(
      { PricingGroupAllowZeroRatio: 'false' },
      []
    )
    try {
      await ctx.render()
      await ctx.settle()
      await ctx.clickSwitch()
      await ctx.clickAdd()
      ctx.setInput('Group name', 'five-group')
      ctx.setInput('Base ratio', '5')
      await ctx.clickSave()

      assert.ok(
        ctx.writes.some(
          (write) => write.kind === 'create' && write.defaultRatio === 5
        ),
        '非零倍率创建请求应正常发出（不受草稿开关状态干预）'
      )
      assert.ok(
        ctx.toastErrors.every(
          (message) =>
            !message.includes('Enable zero base ratios before saving')
        ),
        '非零路径不得出现零倍率阻断提示'
      )
    } finally {
      await ctx.restore()
    }
  }
)

// 补验 d：编辑已有分组按已保存开关状态判定（持久化开启 → 0 更新放行，不发创建请求）。
test(
  'editing an existing group to zero ratio respects the persisted switch state',
  { timeout: 30000 },
  async () => {
    const existing: ZeroGroupRow = {
      id: 1,
      name: 'existing',
      default_ratio: 2,
      status: 1,
      user_selectable: true,
      description: '',
      cost_ratio: 0,
    }
    const ctx = await setupZeroScenario(
      { PricingGroupAllowZeroRatio: 'true' },
      [existing]
    )
    try {
      await ctx.render()
      await ctx.settle()
      await ctx.clickEdit()
      await ctx.settle()
      ctx.setInput('Base ratio', '0')
      await ctx.clickSave()

      assert.ok(
        ctx.writes.some(
          (write) => write.kind === 'update' && write.defaultRatio === 0
        ),
        '已持久化开关时编辑分组为 0 应放行（PUT 更新）'
      )
      assert.equal(
        ctx.writes.some((write) => write.kind === 'create'),
        false,
        '编辑路径不得发创建请求'
      )
    } finally {
      await ctx.restore()
    }
  }
)

// 旧读路径下定价分组表只读：数据仍可见，但建组、改倍率、打开编辑配置全部收掉，
// 避免管理员在这里改完以为生效、实际不参与路由与计费。
test(
  'legacy read path renders pricing groups read-only',
  { timeout: 30000 },
  async () => {
    const existing: ZeroGroupRow = {
      id: 1,
      name: 'existing',
      default_ratio: 2,
      status: 1,
      user_selectable: true,
      description: '',
      cost_ratio: 0,
    }
    const ctx = await setupZeroScenario(
      { PricingGroupV2Read: 'false' },
      [existing]
    )
    try {
      await ctx.render()
      await ctx.settle()

      const buttons = [
        ...ctx.container.querySelectorAll<HTMLButtonElement>('button'),
      ]
      const labels = new Set(
        buttons.map((button) => (button.textContent ?? '').trim())
      )
      assert.equal(
        labels.has('Add group'),
        false,
        '旧读路径不得出现 Add group'
      )
      assert.ok(
        labels.has('View'),
        '只读时操作列应显示 View 而不是 Configure'
      )
      assert.equal(
        labels.has('Configure'),
        false,
        '旧读路径不得出现可编辑的 Configure'
      )

      const ratio = ctx.container.querySelector<HTMLInputElement>(
        'input[aria-label="Base ratio"]'
      )
      assert.ok(ratio, '分组行应照常渲染倍率输入框')
      assert.equal(ratio.disabled, true, '旧读路径下倍率输入必须只读')

      assert.match(
        ctx.container.textContent ?? '',
        /this table is read-only/,
        '应提示该表在旧读路径下只读'
      )
    } finally {
      await ctx.restore()
    }
  }
)
