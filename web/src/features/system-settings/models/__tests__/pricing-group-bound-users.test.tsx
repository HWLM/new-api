import assert from 'node:assert/strict'
import { after, test } from 'node:test'

import { Window } from 'happy-dom'
import { createInstance } from 'i18next'
import { renderToStaticMarkup } from 'react-dom/server'
import { I18nextProvider } from 'react-i18next'

import { PricingGroupBoundUsers } from '../pricing-group-bound-users'
import type { PricingGroupBoundUser } from '../pricing-groups-api'

const window = new Window()
const i18n = createInstance()
await i18n.init({ lng: 'en', resources: { en: { translation: {} } } })

after(() => window.close())

function renderBoundUsers(users: PricingGroupBoundUser[]) {
  const container = window.document.createElement('div')
  container.innerHTML = renderToStaticMarkup(
    <I18nextProvider i18n={i18n}>
      <PricingGroupBoundUsers users={users} />
    </I18nextProvider>
  )
  return container
}

test('shows authorized users in a named, keyboard-focusable scroll region', () => {
  const username = 'customer-with-a-long-username'
  const view = renderBoundUsers([
    { id: 9, username, display_name: 'Customer', status: 1 },
    { id: 11, username: 'paused-customer', display_name: '', status: 2 },
  ])

  const region = view.querySelector('[role="region"]')
  const heading = view.querySelector('h4')
  assert.ok(region)
  assert.ok(heading)
  assert.equal(region.getAttribute('aria-labelledby'), heading.id)
  assert.equal(region.getAttribute('tabindex'), '0')
  assert.ok(region.classList.contains('overflow-auto'))
  assert.equal(
    region.querySelector('table')?.getAttribute('aria-labelledby'),
    heading.id
  )
  const rows = [...region.querySelectorAll('tbody tr')].map((row) =>
    [...row.querySelectorAll('td')].map((cell) => cell.textContent)
  )
  assert.deepEqual(rows, [
    ['9', username, 'Customer', 'Enabled'],
    ['11', 'paused-customer', '—', 'Disabled'],
  ])
  assert.equal(
    region.querySelector(`td[title="${username}"]`)?.textContent,
    username
  )
})

test('shows an empty state when a group has no bound users', () => {
  const view = renderBoundUsers([])

  assert.equal(view.querySelector('p')?.textContent, 'No users')
  assert.equal(view.querySelector('table'), null)
})
