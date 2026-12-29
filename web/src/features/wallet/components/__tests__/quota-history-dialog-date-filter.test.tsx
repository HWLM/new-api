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
import { readFileSync } from 'node:fs'
import { after, test } from 'node:test'

import { Window } from 'happy-dom'
import type { AxiosRequestConfig } from 'axios'

const domWindow = new Window({ url: 'http://localhost' })
const domGlobals = [
  'window',
  'document',
  'navigator',
  'localStorage',
  'HTMLElement',
  'HTMLInputElement',
  'HTMLButtonElement',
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
    value: (domWindow as unknown as Record<string, unknown>)[key],
  })
}

const reactTestGlobals = globalThis as typeof globalThis & {
  IS_REACT_ACT_ENVIRONMENT?: boolean
}
reactTestGlobals.IS_REACT_ACT_ENVIRONMENT = true

const { act, createElement } = await import('react')
const { createRoot } = await import('react-dom/client')
const { QueryClient, QueryClientProvider } = await import('@tanstack/react-query')
const { createInstance } = await import('i18next')
const { I18nextProvider } = await import('react-i18next')
const { api } = await import('@/lib/api')
const { QuotaHistoryDialog } = await import('../dialogs/quota-history-dialog')

function loadLocale(locale: string): Record<string, string> {
  const url = new URL(`../../../../i18n/locales/${locale}.json`, import.meta.url)
  const data = JSON.parse(readFileSync(url, 'utf8')) as {
    translation?: Record<string, string>
  }
  return data.translation ?? (data as unknown as Record<string, string>)
}

const i18n = createInstance()
await i18n.init({
  lng: 'en',
  fallbackLng: 'en',
  resources: { en: { translation: loadLocale('en') } },
})

async function waitFor(condition: () => boolean, message: string) {
  const deadline = Date.now() + 3000
  while (!condition()) {
    if (Date.now() > deadline) throw new Error(`waitFor timeout: ${message}`)
    await new Promise((resolve) => setTimeout(resolve, 10))
  }
}

after(() => {
  domWindow.close()
})

test('in UTC, wallet quota history sends dates only for a selected preset and resets on reopen', async () => {
  const previousTZ = process.env.TZ
  const originalAdapter = api.defaults.adapter
  const requests: AxiosRequestConfig[] = []
  api.defaults.adapter = async (config) => {
    requests.push(config)
    return {
      config,
      status: 200,
      statusText: 'OK',
      headers: {},
      data: {
        success: true,
        data: {
          items: [],
          total: 0,
          page: 1,
          page_size: 10,
          current_quota: 100,
        },
      },
    }
  }
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
  const container = document.createElement('div')
  document.body.append(container)
  const root = createRoot(container)
  const renderDialog = (open: boolean) =>
    act(async () => {
      root.render(
        createElement(
          QueryClientProvider,
          { client: queryClient },
          createElement(
            I18nextProvider,
            { i18n },
            createElement(QuotaHistoryDialog, {
              open,
              onOpenChange: () => undefined,
              currentQuota: 100,
            })
          )
        )
      )
    })
  try {
    process.env.TZ = 'UTC'
    assert.equal(new Date().getTimezoneOffset(), 0)
    await renderDialog(true)
    await waitFor(
      () => requests.length === 1,
      'initial self quota-history request'
    )

    assert.equal(requests[0].url, '/api/user/self/quota-history')
    const initialParams = requests[0].params as Record<string, number>
    assert.equal(initialParams.type, 3)
    assert.ok(!('start_timestamp' in initialParams))
    assert.ok(!('end_timestamp' in initialParams))

    const trigger = document.body.querySelector<HTMLButtonElement>(
      'button[data-slot="popover-trigger"]'
    )
    assert.ok(trigger, '钱包额度历史弹窗应显示日期范围选择器')
    assert.equal(trigger.textContent?.trim(), i18n.t('Date Range'))
    await act(async () => {
      trigger.dispatchEvent(new Event('click', { bubbles: true }))
    })
    const preset = [...document.body.querySelectorAll('button')].find(
      (button) => button.textContent?.trim() === '7 Days'
    )
    assert.ok(preset, '日期筛选应提供 7 天预设')
    await act(async () => {
      preset.dispatchEvent(new Event('click', { bubbles: true }))
    })
    await waitFor(() => requests.length === 2, 'preset refresh request')

    const filteredParams = requests[1].params as Record<string, number>
    assert.ok(filteredParams.start_timestamp > 0)
    assert.equal(
      filteredParams.end_timestamp - filteredParams.start_timestamp,
      7 * 86400 - 1
    )

    await renderDialog(false)
    await renderDialog(true)
    await waitFor(() => requests.length === 3, 'reopened quota history')
    assert.deepEqual(requests[2].params, initialParams)
  } finally {
    if (previousTZ === undefined) delete process.env.TZ
    else process.env.TZ = previousTZ
    await act(async () => root.unmount())
    api.defaults.adapter = originalAdapter
    queryClient.clear()
    container.remove()
  }
})
