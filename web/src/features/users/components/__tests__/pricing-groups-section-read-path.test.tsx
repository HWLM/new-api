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

async function renderSection(v4ReadEnabled: boolean) {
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
  const { UserPricingGroupsSection } =
    await import('../user-pricing-groups-section')
  const i18n = createInstance()
  await i18n.init({ lng: 'en', resources: { en: { translation: {} } } })
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  })
  queryClient.setQueryData(['user-pricing-groups-read-path', 1], {
    success: true,
    data: [],
    version: 0,
    pricing_group_v2_read: v4ReadEnabled,
  })
  const originalAdapter = api.defaults.adapter
  const requests: string[] = []
  api.defaults.adapter = async (config) => {
    requests.push(config.url ?? '')
    let data: unknown = {
      success: true,
      data: [],
      version: 0,
      pricing_group_v2_read: v4ReadEnabled,
    }
    if (config.url?.includes('/api/group/user_groups')) {
      data = { success: true, data: [] }
    }
    return { config, status: 200, statusText: 'OK', headers: {}, data }
  }
  const container = document.createElement('div')
  document.body.append(container)
  const root = createRoot(container)
  await act(async () =>
    root.render(
      <QueryClientProvider client={queryClient}>
        <I18nextProvider i18n={i18n}>
          <UserPricingGroupsSection
            userId={1}
            userGroup='default'
            onDirtyChange={() => undefined}
          />
        </I18nextProvider>
      </QueryClientProvider>
    )
  )
  return {
    container,
    requests,
    cleanup: async () => {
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
    },
  }
}

test('v4 read path on shows visible pricing groups for an authorized admin', async () => {
  const view = await renderSection(true)
  try {
    assert.match(view.container.textContent ?? '', /Visible pricing groups/)
  } finally {
    await view.cleanup()
  }
})

test('v4 read path off hides the visible pricing groups section', async () => {
  const view = await renderSection(false)
  try {
    assert.doesNotMatch(
      view.container.textContent ?? '',
      /Visible pricing groups/
    )
    assert.ok(
      view.requests.every((url) => !url.includes('/api/option')),
      '普通管理员不应通过 /api/option/ 读取 v4 开关'
    )
  } finally {
    await view.cleanup()
  }
})
