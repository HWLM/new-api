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
import { describe, expect, it } from 'bun:test'

import { ERROR_MESSAGES } from '../../constants'
import type { Channel } from '../../types'
import {
  CHANNEL_FORM_DEFAULT_VALUES,
  buildSettingJSON,
  channelFormSchema,
  transformChannelToFormDefaults,
} from '../channel-form'
import {
  ENFORCE_MAX_TOKENS_DEFAULT_LIMIT,
  ENFORCE_MAX_TOKENS_SETTING_KEYS,
  normalizeEnforceMaxTokensThreshold,
} from '../enforce-max-tokens'

function settingFrom(values: Partial<typeof CHANNEL_FORM_DEFAULT_VALUES>) {
  return JSON.parse(
    buildSettingJSON({ ...CHANNEL_FORM_DEFAULT_VALUES, ...values })
  ) as Record<string, unknown>
}

function defaultsFromSetting(setting: Record<string, unknown>) {
  return transformChannelToFormDefaults({
    setting: JSON.stringify(setting),
    channel_info: {},
  } as Channel)
}

describe('enforce max tokens: form defaults', () => {
  it('is disabled with limit 64 for a new channel', () => {
    expect(CHANNEL_FORM_DEFAULT_VALUES.enforce_max_tokens).toBe(false)
    expect(CHANNEL_FORM_DEFAULT_VALUES.enforce_max_tokens_threshold).toBe(64)
  })

  it('shows disabled and 64 when an existing channel has no enforce fields', () => {
    const defaults = defaultsFromSetting({ pure_claude: true })

    expect(defaults.enforce_max_tokens).toBe(false)
    expect(defaults.enforce_max_tokens_threshold).toBe(64)
  })
})

describe('enforce max tokens: read from channel setting', () => {
  it('restores a saved switch and limit', () => {
    const defaults = defaultsFromSetting({
      [ENFORCE_MAX_TOKENS_SETTING_KEYS.enabled]: true,
      [ENFORCE_MAX_TOKENS_SETTING_KEYS.threshold]: 128,
    })

    expect(defaults.enforce_max_tokens).toBe(true)
    expect(defaults.enforce_max_tokens_threshold).toBe(128)
  })

  it('treats a non-boolean switch value as off', () => {
    const defaults = defaultsFromSetting({
      [ENFORCE_MAX_TOKENS_SETTING_KEYS.enabled]: 'yes',
    })

    expect(defaults.enforce_max_tokens).toBe(false)
  })

  it.each([0, -5, 1.5, '128', null, Number.NaN])(
    'falls back to 64 when the saved limit is %s',
    (limit: unknown) => {
      const defaults = defaultsFromSetting({
        [ENFORCE_MAX_TOKENS_SETTING_KEYS.threshold]: limit,
      })

      expect(defaults.enforce_max_tokens_threshold).toBe(64)
    }
  )
})

describe('enforce max tokens: write to channel setting', () => {
  it('writes the switch and the limit the form shows', () => {
    const setting = settingFrom({
      enforce_max_tokens: true,
      enforce_max_tokens_threshold: 32,
    })

    expect(setting[ENFORCE_MAX_TOKENS_SETTING_KEYS.enabled]).toBe(true)
    expect(setting[ENFORCE_MAX_TOKENS_SETTING_KEYS.threshold]).toBe(32)
  })

  it('writes an untouched channel as disabled with the default limit', () => {
    const setting = settingFrom({})

    expect(setting[ENFORCE_MAX_TOKENS_SETTING_KEYS.enabled]).toBe(false)
    expect(setting[ENFORCE_MAX_TOKENS_SETTING_KEYS.threshold]).toBe(64)
  })

  it('keeps the other extra settings alongside the new fields', () => {
    const setting = settingFrom({
      pure_claude: true,
      force_format: true,
      enforce_max_tokens: true,
      enforce_max_tokens_threshold: 8,
    })

    expect(setting).toMatchObject({
      pure_claude: true,
      force_format: true,
      [ENFORCE_MAX_TOKENS_SETTING_KEYS.enabled]: true,
      [ENFORCE_MAX_TOKENS_SETTING_KEYS.threshold]: 8,
    })
  })

  it('round-trips through save and load', () => {
    const setting = settingFrom({
      enforce_max_tokens: true,
      enforce_max_tokens_threshold: 256,
    })
    const defaults = defaultsFromSetting(setting)

    expect(defaults.enforce_max_tokens).toBe(true)
    expect(defaults.enforce_max_tokens_threshold).toBe(256)
  })
})

describe('enforce max tokens: validation', () => {
  it.each([1, 64, 4096])(
    'accepts the positive integer limit %s',
    (limit: unknown) => {
      const result = channelFormSchema.safeParse({
        ...CHANNEL_FORM_DEFAULT_VALUES,
        enforce_max_tokens: true,
        enforce_max_tokens_threshold: limit,
      })

      expect(result.error?.issues ?? []).not.toContainEqual(
        expect.objectContaining({ path: ['enforce_max_tokens_threshold'] })
      )
    }
  )

  it.each([0, -1, 1.5])(
    'rejects the limit %s when the switch is on',
    (limit: unknown) => {
      const result = channelFormSchema.safeParse({
        ...CHANNEL_FORM_DEFAULT_VALUES,
        enforce_max_tokens: true,
        enforce_max_tokens_threshold: limit,
      })

      expect(result.error?.issues).toContainEqual(
        expect.objectContaining({
          path: ['enforce_max_tokens_threshold'],
          message: ERROR_MESSAGES.INVALID_ENFORCE_MAX_TOKENS_THRESHOLD,
        })
      )
    }
  )

  it('rejects an empty limit when the switch is on', () => {
    const result = channelFormSchema.safeParse({
      ...CHANNEL_FORM_DEFAULT_VALUES,
      enforce_max_tokens: true,
      enforce_max_tokens_threshold: undefined,
    })

    expect(result.error?.issues).toContainEqual(
      expect.objectContaining({ path: ['enforce_max_tokens_threshold'] })
    )
  })

  it('accepts an empty limit when the switch is off', () => {
    const result = channelFormSchema.safeParse({
      ...CHANNEL_FORM_DEFAULT_VALUES,
      enforce_max_tokens: false,
      enforce_max_tokens_threshold: undefined,
    })

    expect(result.error?.issues ?? []).not.toContainEqual(
      expect.objectContaining({ path: ['enforce_max_tokens_threshold'] })
    )
  })
})

describe('normalizeEnforceMaxTokensThreshold', () => {
  it('keeps a positive integer', () => {
    expect(normalizeEnforceMaxTokensThreshold(128)).toBe(128)
  })

  it('returns the default for undefined', () => {
    expect(normalizeEnforceMaxTokensThreshold(undefined)).toBe(
      ENFORCE_MAX_TOKENS_DEFAULT_LIMIT
    )
  })
})
