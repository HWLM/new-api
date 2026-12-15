import assert from 'node:assert/strict'
import { test } from 'node:test'

import { Window } from 'happy-dom'

test('partial batch copy shows both the committed count and the failure', async () => {
  const dom = new Window({ url: 'http://localhost' })
  const keys = [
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
  const saved = keys.map((key) =>
    Object.getOwnPropertyDescriptor(globalThis, key)
  )
  for (const key of keys) {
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
  const { toast } = await import('sonner')
  const { api } = await import('@/lib/api')
  const { UserPricingGroupsEditor } =
    await import('../user-pricing-groups-editor')
  const i18n = createInstance()
  await i18n.init({ lng: 'en', resources: { en: { translation: {} } } })
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const originalAdapter = api.defaults.adapter
  const successToast = toast.success
  const errorToast = toast.error
  const successes: unknown[] = []
  const errors: unknown[] = []
  toast.success = ((message: unknown) => {
    successes.push(message)
    return 1
  }) as typeof toast.success
  toast.error = ((message: unknown) => {
    errors.push(message)
    return 1
  }) as typeof toast.error
  const posts: unknown[] = []
  api.defaults.adapter = async (config) => {
    let data: unknown = { success: true, data: [], version: 0 }
    if (config.method === 'post') {
      posts.push(config.url)
      data = {
        success: false,
        message: 'User 3 failed',
        applied: 1,
        applied_user_ids: [2],
      }
    } else if (config.url?.includes('/api/group/user_groups')) {
      data = { success: true, data: ['default', 'vip'] }
    }
    return { config, status: 200, statusText: 'OK', headers: {}, data }
  }
  const container = document.createElement('div')
  document.body.append(container)
  const root = createRoot(container)
  try {
    await act(async () =>
      root.render(
        <QueryClientProvider client={queryClient}>
          <I18nextProvider i18n={i18n}>
            <UserPricingGroupsEditor userId={1} />
          </I18nextProvider>
        </QueryClientProvider>
      )
    )
    const select = container.querySelector<HTMLSelectElement>(
      'select[aria-label="User group"]'
    )
    assert.ok(select)
    assert.ok(
      [...select.options].some((option) => option.value === 'vip'),
      'user group options come from the read-only user group endpoint'
    )
    await act(async () => {
      select.value = 'vip'
      select.dispatchEvent(new Event('change', { bubbles: true }))
    })
    const apply = [...container.querySelectorAll('button')].find(
      (button) => button.textContent === 'Apply to group'
    )
    assert.ok(apply)
    await act(async () => apply.click())
    assert.equal(posts.length, 0, 'batch apply waits for confirmation')
    const confirm = [...document.querySelectorAll('button')].find(
      (button) => button.textContent === 'Continue'
    )
    assert.ok(confirm, 'batch apply asks for confirmation')
    await act(async () => confirm.click())
    assert.equal(posts.length, 1)
    assert.deepEqual(successes, ['Applied to 1 user(s)'])
    assert.ok(errors.includes('User 3 failed'))
  } finally {
    await act(async () => root.unmount())
    queryClient.clear()
    api.defaults.adapter = originalAdapter
    toast.success = successToast
    toast.error = errorToast
    container.remove()
    await dom.close()
    for (const [index, key] of keys.entries()) {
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
})
