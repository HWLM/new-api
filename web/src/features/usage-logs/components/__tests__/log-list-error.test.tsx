import assert from 'node:assert/strict'
import { test } from 'node:test'
import { createInstance } from 'i18next'
import { renderToStaticMarkup } from 'react-dom/server'
import { I18nextProvider } from 'react-i18next'

import { LogListError } from '../log-list-error'

test('a range rejection shows translated guidance and a retry action instead of an empty list', async () => {
  const i18n = createInstance()
  await i18n.init({
    lng: 'en',
    resources: {
      en: {
        translation: {
          'Historical log details can span at most 31 days. Narrow the time range or use export instead.':
            'Narrow or export',
        },
      },
    },
  })
  const html = renderToStaticMarkup(
    <I18nextProvider i18n={i18n}>
      <LogListError
        error={new Error('历史日志明细单次最多查询 31 天，请缩小时间范围或改用导出')}
        onRetry={() => {}}
      />
    </I18nextProvider>
  )
  assert.match(html, /Failed to load logs/)
  assert.match(html, /Narrow or export/)
  assert.match(html, /Retry/)
})

test('retained logs show a previous-results warning with retry', async () => {
  const i18n = createInstance()
  await i18n.init({ lng: 'en', resources: {} })
  const html = renderToStaticMarkup(
    <I18nextProvider i18n={i18n}>
      <LogListError error={new Error('network')} showingPrevious onRetry={() => {}} />
    </I18nextProvider>
  )
  assert.match(html, /Showing results from the last successful query/)
  assert.match(html, /Retry/)
})
