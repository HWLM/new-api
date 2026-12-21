import assert from 'node:assert/strict'
import { test } from 'node:test'

import { Window } from 'happy-dom'

const DOM_KEYS = [
  'window',
  'document',
  'navigator',
  'localStorage',
  'HTMLElement',
  'HTMLInputElement',
  'HTMLSelectElement',
  'SVGElement',
  'Node',
  'Element',
  'Event',
  'MutationObserver',
  'ResizeObserver',
  'requestAnimationFrame',
  'cancelAnimationFrame',
  'getComputedStyle',
] as const

const rows = [
  {
    group_name: 'vip',
    description: 'VIP',
    default_ratio: 1,
    cost_ratio: 0,
    status: 1,
    user_selectable: true,
    visible: true,
    pricing_mode: 'fixed',
    ratio_override: null,
    ratio_spread: null,
    effective_ratio: 1,
    has_ability: true,
    is_default: true,
    channel_count: 1,
    model_count: 1,
  },
  {
    group_name: 'svip',
    description: 'SVIP',
    default_ratio: 2,
    cost_ratio: 0,
    status: 1,
    user_selectable: true,
    visible: true,
    pricing_mode: 'fixed',
    ratio_override: null,
    ratio_spread: null,
    effective_ratio: 2,
    has_ability: true,
    is_default: false,
    channel_count: 1,
    model_count: 1,
  },
]

async function renderEditor() {
  const dom = new Window({ url: 'http://localhost' })
  const saved = DOM_KEYS.map((key) =>
    Object.getOwnPropertyDescriptor(globalThis, key)
  )
  for (const key of DOM_KEYS) {
    Object.defineProperty(globalThis, key, {
      configurable: true,
      value: dom[key],
    })
  }
  const actDescriptor = Object.getOwnPropertyDescriptor(
    globalThis,
    'IS_REACT_ACT_ENVIRONMENT'
  )
  Object.defineProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT', {
    configurable: true,
    value: true,
  })
  const { act } = await import('react')
  const { createRoot } = await import('react-dom/client')
  const { createInstance } = await import('i18next')
  const { I18nextProvider } = await import('react-i18next')
  const { QueryClient, QueryClientProvider } =
    await import('@tanstack/react-query')
  const { api } = await import('@/lib/api')
  const { UserPricingGroupsEditor } =
    await import('../user-pricing-groups-editor')
  const i18n = createInstance()
  await i18n.init({ lng: 'en', resources: { en: { translation: {} } } })
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  })
  const originalAdapter = api.defaults.adapter
  let savedBody: { rows?: Array<{ is_default?: boolean }> } | null = null
  api.defaults.adapter = async (config) => {
    const method = (config.method ?? 'GET').toUpperCase()
    if (config.url?.includes('/api/group/user_groups')) {
      return {
        config,
        status: 200,
        statusText: 'OK',
        headers: {},
        data: { success: true, data: [] },
      }
    }
    if (method === 'PUT') {
      savedBody =
        typeof config.data === 'string' ? JSON.parse(config.data) : config.data
      return {
        config,
        status: 200,
        statusText: 'OK',
        headers: {},
        data: { success: true, data: {} },
      }
    }
    return {
      config,
      status: 200,
      statusText: 'OK',
      headers: {},
      data: {
        success: true,
        data: rows,
        version: 1,
        allow_zero_ratio: false,
        hidden_group_count: 0,
      },
    }
  }
  const container = document.createElement('div')
  document.body.append(container)
  const root = createRoot(container)
  await act(async () => {
    root.render(
      <QueryClientProvider client={queryClient}>
        <I18nextProvider i18n={i18n}>
          <UserPricingGroupsEditor userId={1} />
        </I18nextProvider>
      </QueryClientProvider>
    )
  })
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  const cleanup = async () => {
    await act(async () => root.unmount())
    queryClient.clear()
    api.defaults.adapter = originalAdapter
    container.remove()
    await dom.close()
    for (const [index, key] of DOM_KEYS.entries()) {
      const descriptor = saved[index]
      if (descriptor) Object.defineProperty(globalThis, key, descriptor)
      else Reflect.deleteProperty(globalThis, key)
    }
    if (actDescriptor) {
      Object.defineProperty(
        globalThis,
        'IS_REACT_ACT_ENVIRONMENT',
        actDescriptor
      )
    } else Reflect.deleteProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT')
  }

  return { act, container, cleanup, getSavedBody: () => savedBody }
}

test('default pricing group can be cleared and saved without a default', { timeout: 30000 }, async () => {
  const view = await renderEditor()
  try {
    const controls = view.container.querySelectorAll(
      'button[aria-label="Default pricing group"]'
    )
    assert.equal(controls.length, 2)
    const defaultControl = controls[0] as HTMLElement
    assert.equal(defaultControl.getAttribute('aria-checked'), 'true')
    await view.act(async () => defaultControl.click())
    assert.equal(defaultControl.getAttribute('aria-checked'), 'false')
    assert.match(view.container.textContent ?? '', /Not set/)

    const save = [...view.container.querySelectorAll('button')].find(
      (button) => button.textContent?.includes('Save pricing groups')
    )
    assert.ok(save)
    await view.act(async () => (save as HTMLElement).click())
    await view.act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0))
    })

    const body = view.getSavedBody()
    assert.ok(body?.rows)
    assert.equal(body.rows.length, 2)
    assert.ok(body.rows.every((row) => row.is_default === false))
  } finally {
    await view.cleanup()
  }
})
