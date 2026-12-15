import assert from 'node:assert/strict'
import { after, test } from 'node:test'

import { Window } from 'happy-dom'

const dom = new Window({ url: 'http://localhost' })
for (const key of [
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
] as const) {
  Object.defineProperty(globalThis, key, {
    configurable: true,
    value: dom[key],
  })
}
Object.defineProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT', {
  configurable: true,
  // 其他测试文件也会给同一个全局赋值：不可写时合并运行会抛
  // Attempted to assign to readonly property。
  writable: true,
  value: true,
})
after(() => dom.close())

const { act } = await import('react')
const { createRoot } = await import('react-dom/client')
const { QueryClient, QueryClientProvider } =
  await import('@tanstack/react-query')
const { createInstance } = await import('i18next')
const { I18nextProvider } = await import('react-i18next')
const { toast } = await import('sonner')
const { api } = await import('@/lib/api')
const { ROLE } = await import('@/lib/roles')
const { useAuthStore } = await import('@/stores/auth-store')
const { SettingsPageProvider } =
  await import('../../components/settings-page-context')
const { useSystemOptions } = await import('../../hooks/use-system-options')
const { RatioSettingsCard } = await import('../ratio-settings-card')

const i18n = createInstance()
await i18n.init({ lng: 'en', resources: { en: { translation: {} } } })

const modelDefaults = {
  ModelPrice: '{}',
  ModelRatio: '{}',
  CacheRatio: '{}',
  CreateCacheRatio: '{}',
  CompletionRatio: '{}',
  ImageRatio: '{}',
  AudioRatio: '{}',
  AudioCompletionRatio: '{}',
  ExposeRatioEnabled: false,
  BillingMode: '{}',
  BillingExpr: '{}',
}

function FormFixture() {
  const { data } = useSystemOptions()
  const options = new Map(
    data?.data.map((option) => [option.key, option.value])
  )
  return (
    <RatioSettingsCard
      visibleTabs={['groups']}
      modelDefaults={modelDefaults}
      toolPricesDefault='{}'
      groupDefaults={{
        GroupRatio: '{}',
        TopupGroupRatio: '{}',
        UserUsableGroups: '{}',
        GroupGroupRatio: '{}',
        AutoGroups: '[]',
        DefaultUseAutoGroup: options.get('DefaultUseAutoGroup') === 'true',
        DisplayUserSelfGroup: options.get('DisplayUserSelfGroup') === 'true',
        GroupSpecialUsableGroup: '{}',
        UserGroupVisibleGroups: '{}',
      }}
    />
  )
}

async function withGroupForm(
  check: (
    view: HTMLElement,
    actions: HTMLElement,
    writes: Array<number | string>
  ) => Promise<void>,
  beforeGroupWrite?: () => Promise<void>,
  scenario: {
    costRatio?: number
    rejectSecond?: boolean
    userSelectable?: boolean
    beforeDetailRead?: () => Promise<void>
    /** PricingGroupV2Read：默认 true（v4 视图）；false 为回滚视图。 */
    v4Read?: boolean
  } = {}
) {
  const originalAdapter = api.defaults.adapter
  const originalUser = useAuthStore.getState().auth.user
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const view = document.createElement('div')
  const actions = document.createElement('div')
  document.body.append(view, actions)
  const root = createRoot(view)
  const writes: Array<number | string> = []
  const options = new Map<string, string>([
    ['PricingGroupV2Read', String(scenario.v4Read ?? true)],
  ])
  const groups = [1, 2].map((id) => ({
    id,
    name: `group-${id}`,
    default_ratio: 1,
    cost_ratio: scenario.costRatio ?? 0,
    user_selectable: scenario.userSelectable ?? true,
    status: 1,
    description: '',
    channel_count: 0,
    bound_user_count: 0,
    spread_user_count: 0,
  }))
  api.defaults.adapter = async (config) => {
    let data: unknown = { success: true }
    if (config.url === '/api/pricing_groups/') {
      data = { success: true, data: groups.map((group) => ({ ...group })) }
    } else if (config.url === '/api/option/' && config.method === 'get') {
      data = {
        success: true,
        data: [...options].map(([key, value]) => ({ key, value })),
      }
    } else if (config.url === '/api/option/' && config.method === 'put') {
      const { key, value } = JSON.parse(config.data) as {
        key: string
        value: boolean | string
      }
      writes.push(key)
      if (
        key === 'DisplayUserSelfGroup' &&
        writes.filter((write) => write === key).length === 1
      ) {
        data = { success: false, message: 'Option rejected' }
      } else {
        options.set(key, String(value))
      }
    } else if (/^\/api\/pricing_groups\/\d+$/.test(config.url ?? '')) {
      const id = Number(config.url?.split('/').at(-1))
      const group = groups.find((row) => row.id === id)
      assert.ok(group)
      if (config.method === 'get') {
        if (scenario.beforeDetailRead) await scenario.beforeDetailRead()
        data = {
          success: true,
          data: { group, channels: [], bound_users: [] },
        }
      } else {
        writes.push(id)
        if (beforeGroupWrite) await beforeGroupWrite()
        if (
          scenario.rejectSecond !== false &&
          id === 2 &&
          writes.filter((write) => write === 2).length === 1
        ) {
          data = { success: false, message: 'Group rejected' }
        } else {
          const payload = JSON.parse(config.data)
          group.default_ratio = payload.default_ratio
          group.cost_ratio = payload.cost_ratio ?? group.cost_ratio
          group.user_selectable =
            payload.user_selectable ?? group.user_selectable
          data = {
            success: true,
            data: { ...group },
            cost_warnings:
              group.default_ratio > 0 && group.default_ratio < group.cost_ratio
                ? ['Server cost warning']
                : [],
          }
        }
      }
    }
    return { config, data, headers: {}, status: 200, statusText: 'OK' }
  }
  useAuthStore
    .getState()
    .auth.setUser({ id: 1, username: 'admin', role: ROLE.SUPER_ADMIN })
  try {
    await act(async () => {
      root.render(
        <QueryClientProvider client={queryClient}>
          <I18nextProvider i18n={i18n}>
            <SettingsPageProvider actionsContainer={actions}>
              <FormFixture />
            </SettingsPageProvider>
          </I18nextProvider>
        </QueryClientProvider>
      )
    })
    await act(async () =>
      queryClient.refetchQueries({ queryKey: ['system-options'] })
    )
    await check(view, actions, writes)
  } finally {
    await act(async () => root.unmount())
    view.remove()
    actions.remove()
    queryClient.clear()
    api.defaults.adapter = originalAdapter
    useAuthStore.getState().auth.setUser(originalUser)
  }
}

function setRatio(input: HTMLInputElement, value: string) {
  const setter = Object.getOwnPropertyDescriptor(
    dom.HTMLInputElement.prototype,
    'value'
  )?.set
  assert.ok(setter)
  setter.call(input, value)
  input.dispatchEvent(new Event('input', { bubbles: true }))
}

/**
 * 保存按钮的位置随视图变化：
 *  - 回滚态在页面操作区（actions）里；
 *  - v4 下移到定价分组面板底部的吸附保存条里，没有草稿时整条不渲染。
 */
function findSaveButton(view: HTMLElement, actions: HTMLElement) {
  return (
    actions.querySelector<HTMLButtonElement>('button') ??
    ([...view.querySelectorAll('button')].find(
      (button) => button.textContent === 'Save pricing groups'
    ) as HTMLButtonElement | undefined) ??
    null
  )
}

test('only the top save button submits group drafts and failed rows remain retryable', async () => {
  await withGroupForm(async (view, actions, writes) => {
    const [first, second] = view.querySelectorAll<HTMLInputElement>(
      'input[aria-label="Base ratio"]'
    )
    const save = findSaveButton(view, actions)
    assert.ok(first && second && save)

    await act(async () => {
      first.focus()
      setRatio(first, '1.5')
      second.focus()
      setRatio(second, '2')
      second.blur()
    })
    assert.deepEqual(writes, [])
    assert.equal(save.disabled, false)
    assert.match(view.textContent ?? '', /Unsaved changes/)

    await act(async () => save.click())
    assert.deepEqual(writes, [1, 2])
    assert.equal(view.querySelector('input[aria-label="Base ratio"]'), first)
    assert.equal(first.value, '1.5')
    assert.equal(second.value, '2')
    assert.equal(second.getAttribute('aria-invalid'), 'true')

    await act(async () => save.click())
    assert.deepEqual(writes, [1, 2, 2])
    assert.equal(save.disabled, true)
    assert.equal(second.getAttribute('aria-invalid'), null)
  })
})

test('an empty base-ratio draft is preserved without writing zero', async () => {
  await withGroupForm(async (view, actions, writes) => {
    const input = view.querySelector<HTMLInputElement>(
      'input[aria-label="Base ratio"]'
    )
    const save = findSaveButton(view, actions)
    assert.ok(input && save)
    assert.equal(save.disabled, true)
    await act(async () => setRatio(input, ''))
    await act(async () => save.click())
    assert.deepEqual(writes, [])
    assert.equal(input.value, '')
    assert.equal(input.getAttribute('aria-invalid'), 'true')
  })
})

test('keeps the visible rows and scroll position while a save is in flight', async () => {
  let finishSave = () => {}
  const pendingSave = new Promise<void>((resolve) => {
    finishSave = resolve
  })
  try {
    await withGroupForm(
      async (view, actions, writes) => {
        const rows = view.querySelectorAll<HTMLInputElement>(
          'input[aria-label="Base ratio"]'
        )
        const save = findSaveButton(view, actions)
        assert.ok(rows[0] && save)

        await act(async () => setRatio(rows[0], '1.5'))
        view.scrollTop = 120
        await act(async () => save.click())
        assert.deepEqual(writes, [1])
        assert.equal(save.disabled, true)
        assert.equal(
          view.querySelectorAll('input[aria-label="Base ratio"]').length,
          2
        )
        assert.equal(view.scrollTop, 120)

        await act(async () => finishSave())
        assert.equal(
          view.querySelector('input[aria-label="Base ratio"]'),
          rows[0]
        )
        assert.equal(view.scrollTop, 120)
      },
      () => pendingSave
    )
  } finally {
    finishSave()
  }
})

test('saves the zero-ratio switch before a zero multiplier', async () => {
  await withGroupForm(async (view, actions, writes) => {
    const input = view.querySelector<HTMLInputElement>(
      'input[aria-label="Base ratio"]'
    )
    const allowZero = view.querySelector<HTMLElement>(
      '[role="switch"][aria-label="Allow zero base ratio"]'
    )
    const save = findSaveButton(view, actions)
    assert.ok(input && allowZero && save)
    // v4 视图下旧配置只读、默认收起：页面上只剩「允许 0 倍率」一个开关。
    assert.equal(view.querySelectorAll('[role="switch"]').length, 1)

    await act(async () => {
      allowZero.click()
      setRatio(input, '0')
    })
    assert.deepEqual(writes, [])

    await act(async () => save.click())
    assert.deepEqual(writes, ['PricingGroupAllowZeroRatio', 1])
    assert.equal(save.disabled, true)
  })
})

test('rollback view edits legacy switches and retries only the failed setting', async () => {
  await withGroupForm(
    async (view, actions, writes) => {
      // 回滚视图回到改造前：不渲染定价分组表，旧配置可编辑。
      assert.equal(
        view.querySelectorAll('input[aria-label="Base ratio"]').length,
        0
      )
      const [auto, displaySelf] = [
        ...view.querySelectorAll<HTMLElement>('[role="switch"]'),
      ]
      const save = findSaveButton(view, actions)
      assert.ok(auto && displaySelf && save)

      await act(async () => {
        auto.click()
        displaySelf.click()
      })
      assert.deepEqual(writes, [])

      await act(async () => save.click())
      assert.deepEqual(writes, ['DefaultUseAutoGroup', 'DisplayUserSelfGroup'])
      assert.equal(displaySelf.getAttribute('aria-checked'), 'true')
      assert.equal(save.disabled, false)

      await act(async () => save.click())
      assert.deepEqual(writes, [
        'DefaultUseAutoGroup',
        'DisplayUserSelfGroup',
        'DisplayUserSelfGroup',
      ])
      assert.equal(save.disabled, true)
    },
    undefined,
    { v4Read: false }
  )
})

test('shows draft warnings inline and summarizes multiple below-cost saves in one warning', async () => {
  await withGroupForm(
    async (view, actions, writes) => {
      const [first, second] = view.querySelectorAll<HTMLInputElement>(
        'input[aria-label="Base ratio"]'
      )
      const save = findSaveButton(view, actions)
      assert.ok(first && second && save)
      const toastStart = toast.getHistory().length

      await act(async () => {
        setRatio(first, '0.91')
        setRatio(second, '0.8')
      })
      assert.deepEqual(writes, [])
      assert.equal(
        view.querySelectorAll('[title*="below cost ratio"]').length,
        2
      )
      assert.equal(toast.getHistory().length, toastStart)

      await act(async () => save.click())
      assert.deepEqual(writes, [1, 2])
      assert.equal(
        view.querySelectorAll('[title*="below cost ratio"]').length,
        2
      )
      const notifications = toast.getHistory().slice(toastStart)
      assert.equal(notifications.length, 1)
      const [notice] = notifications
      assert.ok('type' in notice && notice.type === 'warning')
      assert.equal(notice.title, '2 pricing groups saved below cost')
    },
    undefined,
    { costRatio: 1, rejectSecond: false }
  )
})

test('drawer inherits row drafts and clears only its saved row', async () => {
  await withGroupForm(
    async (view, actions, writes) => {
      const [first, second] = view.querySelectorAll<HTMLInputElement>(
        'input[aria-label="Base ratio"]'
      )
      const selectable = view.querySelector<HTMLElement>(
        '[role="checkbox"][aria-label="User selectable"]'
      )
      const configure = [...view.querySelectorAll('button')].find(
        (button) => button.textContent === 'Configure'
      )
      assert.ok(first && second && selectable && configure)
      await act(async () => {
        setRatio(first, '0.9')
        setRatio(second, '1.2')
        selectable.click()
      })
      await act(async () => configure.click())
      const drawer = document.querySelector('[role="dialog"]')
      const baseRatio = drawer?.querySelector<HTMLInputElement>(
        'input[type="number"]'
      )
      const switches = drawer?.querySelectorAll('[role="switch"]')
      const save = [...(drawer?.querySelectorAll('button') ?? [])].find(
        (button) => button.textContent === 'Save group'
      )
      assert.ok(baseRatio && save && switches?.[1])
      assert.equal(baseRatio.value, '0.9')
      assert.equal(switches[1].getAttribute('aria-checked'), 'true')
      await act(async () => setRatio(baseRatio, '0.8'))
      await act(async () => save.click())
      const ratios = view.querySelectorAll<HTMLInputElement>(
        'input[aria-label="Base ratio"]'
      )
      assert.equal(ratios[0]?.value, '0.8')
      assert.equal(ratios[1]?.value, '1.2')
      assert.equal(
        view
          .querySelector('[aria-label="User selectable"]')
          ?.getAttribute('aria-checked'),
        'true'
      )
      const saveAll = actions.querySelector('button')
      assert.ok(saveAll)
      await act(async () => saveAll.click())
      assert.deepEqual(writes, [1, 2])
    },
    undefined,
    { rejectSecond: false, userSelectable: false }
  )
})

test('drawer fields stay disabled until detail loads and failed loads can be retried', async () => {
  let finishRead: () => void = () => {}
  const pending = new Promise<void>((resolve) => {
    finishRead = resolve
  })
  let firstRead = true
  await withGroupForm(
    async (view, _actions, writes) => {
      const configure = [...view.querySelectorAll('button')].find(
        (button) => button.textContent === 'Configure'
      )
      assert.ok(configure)
      await act(async () => configure.click())
      const drawer = document.querySelector('[role="dialog"]')
      assert.ok(drawer)
      const input = drawer.querySelector<HTMLInputElement>('input')
      const save = [...drawer.querySelectorAll('button')].find(
        (button) => button.textContent === 'Save group'
      )
      assert.ok(input && save)
      assert.equal(input.disabled, true)
      assert.equal(save.disabled, true)
      assert.match(drawer.textContent ?? '', /Loading/)
      await act(async () => finishRead())
      assert.equal(input.disabled, true)
      const retry = [...drawer.querySelectorAll('button')].find(
        (button) => button.textContent === 'Retry'
      )
      assert.ok(retry)
      await act(async () => retry.click())
      assert.equal(input.disabled, false)
      assert.equal(save.disabled, false)
      await act(async () => setRatio(input, 'edited-group'))
      assert.equal(input.value, 'edited-group')
      assert.deepEqual(writes, [])
    },
    undefined,
    {
      beforeDetailRead: async () => {
        if (firstRead) {
          firstRead = false
          await pending
          throw new Error('Detail unavailable')
        }
      },
    }
  )
})

test('canceling the drawer preserves the original row draft', async () => {
  await withGroupForm(async (view, _actions, writes) => {
    const first = view.querySelector<HTMLInputElement>(
      'input[aria-label="Base ratio"]'
    )
    const configure = [...view.querySelectorAll('button')].find(
      (button) => button.textContent === 'Configure'
    )
    assert.ok(first && configure)
    await act(async () => setRatio(first, '0.9'))
    await act(async () => configure.click())
    const drawer = document.querySelector('[role="dialog"]')
    const baseRatio = drawer?.querySelector<HTMLInputElement>(
      'input[type="number"]'
    )
    const cancel = [...(drawer?.querySelectorAll('button') ?? [])].find(
      (button) => button.textContent === 'Cancel'
    )
    assert.ok(baseRatio && cancel)
    await act(async () => setRatio(baseRatio, '0.8'))
    await act(async () => cancel.click())
    assert.equal(first.value, '0.9')
    assert.deepEqual(writes, [])
  })
})

test('shows the drawer warning before saving and keeps the saved warning on the list after reload', async () => {
  await withGroupForm(
    async (view, _actions, writes) => {
      const configure = [...view.querySelectorAll('button')].find(
        (button) => button.textContent === 'Configure'
      )
      assert.ok(configure)
      await act(async () => configure.click())
      const drawer = document.querySelector('[role="dialog"]')
      assert.ok(drawer)
      const [baseRatio] = drawer.querySelectorAll<HTMLInputElement>(
        'input[type="number"]'
      )
      const save = [...drawer.querySelectorAll('button')].find(
        (button) => button.textContent === 'Save group'
      )
      assert.ok(baseRatio && save)
      const toastStart = toast.getHistory().length

      await act(async () => setRatio(baseRatio, '0.91'))
      assert.match(
        drawer.textContent ?? '',
        /Base ratio 0\.91 is below cost ratio 1\./
      )
      assert.deepEqual(writes, [])

      await act(async () => save.click())
      assert.deepEqual(writes, [1])
      assert.ok(view.querySelector('[title*="0.91 is below cost ratio 1"]'))
      const notifications = toast.getHistory().slice(toastStart)
      assert.equal(notifications.length, 1)
      const [notice] = notifications
      assert.ok('type' in notice && notice.type === 'warning')
      assert.equal(notice.title, 'group-1 saved with a base ratio below cost')
    },
    undefined,
    { costRatio: 1 }
  )
})
