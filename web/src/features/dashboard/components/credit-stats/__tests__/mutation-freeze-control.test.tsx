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
import assert from 'node:assert/strict'
import { test } from 'node:test'
import { Window } from 'happy-dom'

test('freeze button confirms, updates state and unfreezes only after a second confirmation', async () => {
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
  const { QueryClient, QueryClientProvider } = await import(
    '@tanstack/react-query'
  )
  const { toast } = await import('sonner')
  const { api } = await import('@/lib/api')
  const { CreditV5MutationFreezeControl } = await import(
    '../mutation-freeze-control'
  )

  const i18n = createInstance()
  await i18n.init({ lng: 'en', resources: { en: { translation: {} } } })
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  })
  const originalAdapter = api.defaults.adapter
  const successToast = toast.success
  const errorToast = toast.error
  const successes: unknown[] = []
  toast.success = ((message: unknown) => {
    successes.push(message)
    return 1
  }) as typeof toast.success
  toast.error = ((message: unknown) => {
    throw new Error(`unexpected error toast: ${String(message)}`)
  }) as typeof toast.error

  let frozen = false
  const writes: boolean[] = []
  api.defaults.adapter = async (config) => {
    if (config.url === '/api/credit_stats/mutation_freeze') {
      if (config.method === 'put') {
        const payload = JSON.parse(String(config.data)) as { frozen: boolean }
        frozen = payload.frozen
        writes.push(payload.frozen)
      }
      return {
        config,
        status: 200,
        statusText: 'OK',
        headers: {},
        data: { success: true, data: { frozen } },
      }
    }
    throw new Error(`unexpected request: ${config.method} ${config.url}`)
  }

  const container = document.createElement('div')
  document.body.append(container)
  const root = createRoot(container)
  const buttonWithText = (text: string): HTMLButtonElement | undefined => {
    const buttons = [...document.querySelectorAll<HTMLButtonElement>('button')]
    for (let i = buttons.length - 1; i >= 0; i--) {
      if (buttons[i].textContent?.trim() === text) return buttons[i]
    }
    return undefined
  }
  const waitForButton = async (text: string) => {
    for (let i = 0; i < 100; i++) {
      const button = buttonWithText(text)
      if (button) return button
      await act(async () => {
        await new Promise((resolve) => setTimeout(resolve, 10))
      })
    }
    throw new Error(`button not found: ${text}`)
  }

  try {
    await act(async () => {
      root.render(
        <QueryClientProvider client={queryClient}>
          <I18nextProvider i18n={i18n}>
            <CreditV5MutationFreezeControl />
          </I18nextProvider>
        </QueryClientProvider>
      )
    })

    const freezeButton = await waitForButton('Freeze Credit Writes')
    await act(async () => freezeButton.click())
    assert.ok(
      document.body.textContent?.includes('Freeze credit writes?'),
      'opening freeze confirms first'
    )
    assert.equal(writes.length, 0, 'freeze is not sent before confirmation')

    const confirmFreeze = buttonWithText('Freeze Credit Writes')
    assert.ok(confirmFreeze)
    await act(async () => confirmFreeze.click())
    await waitForButton('Unfreeze Credit Writes')
    assert.deepEqual(writes, [true])
    assert.equal(frozen, true)
    assert.deepEqual(successes, ['Credit write freeze status updated'])

    const unfreezeButton = await waitForButton('Unfreeze Credit Writes')
    await act(async () => unfreezeButton.click())
    assert.ok(
      document.body.textContent?.includes('Unfreeze credit writes?'),
      'unfreezing confirms first'
    )
    assert.deepEqual(writes, [true], 'unfreeze is not sent before confirmation')
    const confirmUnfreeze = buttonWithText('Unfreeze Credit Writes')
    assert.ok(confirmUnfreeze)
    await act(async () => confirmUnfreeze.click())
    await waitForButton('Freeze Credit Writes')
    assert.deepEqual(writes, [true, false])
    assert.equal(frozen, false)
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
