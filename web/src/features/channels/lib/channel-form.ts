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
import { z } from 'zod'

import {
  CHANNEL_TYPE_NEW_API,
  CHANNEL_STATUS,
  ERROR_MESSAGES,
  MODEL_FETCHABLE_TYPES,
} from '../constants'
import type { Channel } from '../types'
import {
  CHANNEL_TYPE_ADVANCED_CUSTOM,
  advancedCustomConfigUsesRelativeUpstreamPath,
  hasValidAdvancedCustomModelListRoute,
  parseAdvancedCustomConfig,
  stringifyAdvancedCustomConfig,
  validateAdvancedCustomConfig,
} from './advanced-custom'
import {
  ENFORCE_MAX_TOKENS_DEFAULT_ENABLED,
  ENFORCE_MAX_TOKENS_DEFAULT_LIMIT,
  ENFORCE_MAX_TOKENS_SETTING_KEYS,
  isPositiveInteger,
  normalizeEnforceMaxTokensThreshold,
} from './enforce-max-tokens'
import {
  DEFAULT_TEST_ROUTE_JUDGE_PROMPT,
  DEFAULT_TEST_ROUTE_JUDGE_THRESHOLD,
  DEFAULT_TEST_ROUTE_RULES,
  TEST_ROUTE_JUDGE_QUESTION_LIMITS,
  cloneDefaultTestRouteJudgeQuestions,
  normalizeTestRouteJudgeQuestionsForStorage,
  normalizeTestRouteJudgeThreshold,
  normalizeTestRouteRulesForStorage,
  resolveTestRouteJudgeQuestionsForForm,
} from './test-route-rules'

// ============================================================================
// Form Validation Schema
// ============================================================================

const SUPPORTED_PROXY_PROTOCOLS = new Set([
  'http:',
  'https:',
  'socks5:',
  'socks5h:',
])

function isOptionalProxyURL(value: string | undefined): boolean {
  const trimmedValue = value?.trim() || ''
  if (!trimmedValue) return true

  const schemeSeparatorIndex = trimmedValue.indexOf('://')
  if (schemeSeparatorIndex <= 0) return false

  const authorityAndSuffix = trimmedValue.slice(schemeSeparatorIndex + 3)
  const suffixIndex = authorityAndSuffix.search(/[/?#]/)
  if (suffixIndex >= 0 && authorityAndSuffix.slice(suffixIndex) !== '/') {
    return false
  }

  try {
    const parsedURL = new URL(trimmedValue)
    return (
      SUPPORTED_PROXY_PROTOCOLS.has(parsedURL.protocol) &&
      Boolean(parsedURL.hostname) &&
      parsedURL.port !== '0'
    )
  } catch {
    return false
  }
}

export const HTTP_PROTOCOL_AUTO = 'auto'
export const HTTP_PROTOCOL_HTTP1 = 'http1'
export const MAX_HTTP2_CONNECTION_SHARDS = 8

export function normalizeHttpProtocol(
  value: string | undefined | null
): 'auto' | 'http1' {
  const normalized = String(value || '')
    .trim()
    .toLowerCase()
  if (normalized === HTTP_PROTOCOL_HTTP1) {
    return HTTP_PROTOCOL_HTTP1
  }
  return HTTP_PROTOCOL_AUTO
}

export function normalizeHttp2ConnectionShards(
  value: number | undefined | null
): number {
  if (value == null || Number.isNaN(value) || value === 0) {
    return 1
  }
  if (value < 1) {
    return 1
  }
  if (value > MAX_HTTP2_CONNECTION_SHARDS) {
    return MAX_HTTP2_CONNECTION_SHARDS
  }
  return value
}

function parseOptionalJson(value: string | undefined): unknown {
  if (!value?.trim()) return undefined
  return JSON.parse(value)
}

function isJsonObjectValue(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isOptionalJsonObject(value: string | undefined): boolean {
  try {
    const parsed = parseOptionalJson(value)
    return parsed === undefined || isJsonObjectValue(parsed)
  } catch {
    return false
  }
}

function isOptionalModelMapping(value: string | undefined): boolean {
  try {
    const parsed = parseOptionalJson(value)
    if (parsed === undefined) return true
    if (!isJsonObjectValue(parsed)) return false
    return Object.values(parsed).every((item) => typeof item === 'string')
  } catch {
    return false
  }
}

function isOptionalVideoRequestFormatMapping(
  value: string | undefined
): boolean {
  try {
    const parsed = parseOptionalJson(value)
    if (parsed === undefined) return true
    if (!isJsonObjectValue(parsed)) return false
    return Object.entries(parsed).every(
      ([model, format]) =>
        model.trim().length > 0 &&
        (format === 'openai' || format === 'seedance_v3')
    )
  } catch {
    return false
  }
}

function isOptionalStatusCodeMapping(value: string | undefined): boolean {
  try {
    const parsed = parseOptionalJson(value)
    if (parsed === undefined) return true
    if (!isJsonObjectValue(parsed)) return false
    return Object.entries(parsed).every(([from, to]) => {
      const fromCode = Number(from)
      const toCode = Number(to)
      return (
        Number.isInteger(fromCode) &&
        Number.isInteger(toCode) &&
        fromCode >= 100 &&
        fromCode <= 599 &&
        toCode >= 100 &&
        toCode <= 599
      )
    })
  } catch {
    return false
  }
}

function isCodexCredential(value: string | undefined): boolean {
  try {
    const parsed = parseOptionalJson(value)
    if (parsed === undefined) return true
    return (
      isJsonObjectValue(parsed) &&
      typeof parsed.access_token === 'string' &&
      parsed.access_token.trim().length > 0 &&
      typeof parsed.account_id === 'string' &&
      parsed.account_id.trim().length > 0
    )
  } catch {
    return false
  }
}

function isVertexJsonKey(value: string | undefined): boolean {
  try {
    const parsed = parseOptionalJson(value)
    if (parsed === undefined) return true
    if (Array.isArray(parsed)) {
      return parsed.every((item) => isJsonObjectValue(item))
    }
    return isJsonObjectValue(parsed)
  } catch {
    return false
  }
}

function addRequiredIssue(
  ctx: z.RefinementCtx,
  path: string,
  message: string
): void {
  ctx.addIssue({
    code: z.ZodIssueCode.custom,
    path: [path],
    message,
  })
}

export const channelFormSchema = z
  .object({
    name: z.string().min(1, ERROR_MESSAGES.REQUIRED_NAME),
    type: z.number().min(0, ERROR_MESSAGES.REQUIRED_TYPE),
    base_url: z.string().optional(),
    key: z.string(),
    openai_organization: z.string().optional(),
    models: z.string().min(1, ERROR_MESSAGES.REQUIRED_MODELS),
    group: z.array(z.string()).min(1, ERROR_MESSAGES.REQUIRED_GROUP),
    fallback_channel_id: z.number().int().min(0).optional(),
    model_mapping: z
      .string()
      .optional()
      .refine(
        isOptionalModelMapping,
        'Model mapping must be a JSON object with string values'
      ),
    priority: z.number().optional(),
    weight: z.number().optional(),
    test_model: z.string().optional(),
    auto_ban: z.number().optional(),
    status: z.number(),
    status_code_mapping: z
      .string()
      .optional()
      .refine(
        isOptionalStatusCodeMapping,
        'Status code mapping must use valid HTTP status codes'
      ),
    tag: z.string().optional(),
    remark: z
      .string()
      .max(255, 'Remark must be less than 255 characters')
      .optional(),
    setting: z
      .string()
      .optional()
      .refine(isOptionalJsonObject, ERROR_MESSAGES.INVALID_JSON),
    param_override: z
      .string()
      .optional()
      .refine(isOptionalJsonObject, ERROR_MESSAGES.INVALID_JSON),
    header_override: z
      .string()
      .optional()
      .refine(isOptionalJsonObject, ERROR_MESSAGES.INVALID_JSON),
    settings: z
      .string()
      .optional()
      .refine(isOptionalJsonObject, ERROR_MESSAGES.INVALID_JSON),
    advanced_custom: z.string().optional(),
    other: z.string().optional(),
    // Multi-key options (not sent to backend directly)
    multi_key_mode: z.enum(['single', 'batch', 'multi_to_single']).optional(),
    multi_key_type: z.enum(['random', 'polling']).optional(),
    batch_add_set_key_prefix_2_name: z.boolean().optional(),
    key_mode: z.enum(['append', 'replace']).optional(), // For editing multi-key channels
    // Channel extra settings (stored in setting JSON, not sent directly)
    force_format: z.boolean().optional(),
    thinking_to_content: z.boolean().optional(),
    proxy: z
      .string()
      .optional()
      .refine(isOptionalProxyURL, ERROR_MESSAGES.INVALID_PROXY),
    http_protocol: z.enum(['auto', 'http1']).optional(),
    http2_connection_shards: z.number().int().optional(),
    pass_through_body_enabled: z.boolean().optional(),
    pure_claude: z.boolean().optional(),
    pure_claude_kiro_compat: z.boolean().optional(),
    claude_id_sanitization: z.boolean().optional(),
    identity_override: z.boolean().optional(),
    signature_guard: z.enum(['off', 'observe', 'enforce']).optional(),
    use_db_claude_signature: z.boolean().optional(),
    save_claude_signature: z.boolean().optional(),
    enforce_max_tokens: z.boolean().optional(),
    enforce_max_tokens_threshold: z.number().optional(),
    test_route_enabled: z.boolean().optional(),
    test_route_channel_id: z.number().int().optional(),
    test_route_fallback_on_error: z.boolean().optional(),
    test_route_strip_thinking_signature: z.boolean().optional(),
    test_route_rules: z.string().optional(),
    test_route_judge_enabled: z.boolean().optional(),
    test_route_judge_all_turns: z.boolean().optional(),
    test_route_judge_prompt: z.string().optional(),
    test_route_judge_questions: z
      .array(
        z.object({
          id: z.string().optional(),
          name: z.string().optional(),
          prompt: z.string(),
        })
      )
      .optional(),
    test_route_judge_threshold: z.number().optional(),
    system_prompt: z.string().optional(),
    system_prompt_override: z.boolean().optional(),
    // Type-specific settings (stored in settings JSON)
    is_enterprise_account: z.boolean().optional(), // OpenRouter specific
    vertex_key_type: z.enum(['json', 'api_key']).optional(), // Vertex AI specific
    aws_key_type: z.enum(['ak_sk', 'api_key']).optional(), // AWS specific
    azure_responses_version: z.string().optional(), // Azure specific
    asset_base_url: z.string().optional(), // Byteplus (type 81) asset endpoint override
    seedance_asset_create_method: z
      .enum(['GET', 'POST', 'PUT', 'PATCH'])
      .optional(),
    seedance_asset_create_target: z.string().optional(),
    seedance_asset_create_parameters: z
      .string()
      .optional()
      .refine(isOptionalJsonObject, ERROR_MESSAGES.INVALID_JSON),
    seedance_asset_create_response_mapping: z
      .string()
      .optional()
      .refine(isOptionalJsonObject, ERROR_MESSAGES.INVALID_JSON),
    seedance_asset_get_method: z
      .enum(['GET', 'POST', 'PUT', 'PATCH'])
      .optional(),
    seedance_asset_get_target: z.string().optional(),
    seedance_asset_get_parameters: z
      .string()
      .optional()
      .refine(isOptionalJsonObject, ERROR_MESSAGES.INVALID_JSON),
    seedance_asset_get_response_mapping: z
      .string()
      .optional()
      .refine(isOptionalJsonObject, ERROR_MESSAGES.INVALID_JSON),
    seedance_task_create_method: z
      .enum(['GET', 'POST', 'PUT', 'PATCH'])
      .optional(),
    seedance_task_create_target: z.string().optional(),
    seedance_task_create_parameters: z
      .string()
      .optional()
      .refine(isOptionalJsonObject, ERROR_MESSAGES.INVALID_JSON),
    seedance_task_create_response_mapping: z
      .string()
      .optional()
      .refine(isOptionalJsonObject, ERROR_MESSAGES.INVALID_JSON),
    seedance_task_get_method: z
      .enum(['GET', 'POST', 'PUT', 'PATCH'])
      .optional(),
    seedance_task_get_target: z.string().optional(),
    seedance_task_get_parameters: z
      .string()
      .optional()
      .refine(isOptionalJsonObject, ERROR_MESSAGES.INVALID_JSON),
    seedance_task_get_response_mapping: z
      .string()
      .optional()
      .refine(isOptionalJsonObject, ERROR_MESSAGES.INVALID_JSON),
    video_request_format_by_model: z
      .string()
      .optional()
      .refine(isOptionalVideoRequestFormatMapping, ERROR_MESSAGES.INVALID_JSON),
    // Field passthrough controls (stored in settings JSON)
    allow_service_tier: z.boolean().optional(), // OpenAI/Anthropic
    disable_store: z.boolean().optional(), // OpenAI only
    allow_safety_identifier: z.boolean().optional(), // OpenAI only
    allow_include_obfuscation: z.boolean().optional(), // OpenAI: include usage obfuscation
    allow_inference_geo: z.boolean().optional(), // OpenAI/Anthropic: inference geography
    allow_speed: z.boolean().optional(), // Anthropic: speed mode control
    claude_beta_query: z.boolean().optional(), // Anthropic: beta query passthrough
    disable_task_polling_sleep: z.boolean().optional(),
    // Upstream model update settings (stored in settings JSON)
    upstream_model_update_check_enabled: z.boolean().optional(),
    upstream_model_update_auto_sync_enabled: z.boolean().optional(),
    upstream_model_update_ignored_models: z.string().optional(),
  })
  .superRefine((data, ctx) => {
    if (
      [3, 8, 36, 45, CHANNEL_TYPE_NEW_API].includes(data.type) &&
      !data.base_url?.trim()
    ) {
      addRequiredIssue(
        ctx,
        'base_url',
        'Base URL is required for this channel type'
      )
    }

    if (data.type === CHANNEL_TYPE_ADVANCED_CUSTOM) {
      const advancedCustomConfig = parseAdvancedCustomConfig(
        data.advanced_custom
      )
      const advancedCustomError =
        validateAdvancedCustomConfig(advancedCustomConfig)
      if (advancedCustomError) {
        addRequiredIssue(ctx, 'advanced_custom', advancedCustomError.message)
      }
      if (
        advancedCustomConfigUsesRelativeUpstreamPath(advancedCustomConfig) &&
        !data.base_url?.trim()
      ) {
        addRequiredIssue(
          ctx,
          'base_url',
          'Base URL is required when an advanced route uses an upstream path'
        )
      }
      if (
        data.upstream_model_update_check_enabled === true &&
        !hasValidAdvancedCustomModelListRoute(advancedCustomConfig)
      ) {
        addRequiredIssue(
          ctx,
          'upstream_model_update_check_enabled',
          'OpenAI Models route is required to enable upstream model checks'
        )
      }
    }

    if ([3, 18, 21, 39, 41, 49].includes(data.type) && !data.other?.trim()) {
      addRequiredIssue(
        ctx,
        'other',
        'This channel type requires additional configuration'
      )
    }

    if (data.type === 57) {
      if (data.multi_key_mode && data.multi_key_mode !== 'single') {
        addRequiredIssue(
          ctx,
          'multi_key_mode',
          'Codex channels do not support batch creation'
        )
      }
      if (data.key?.trim() && !isCodexCredential(data.key)) {
        addRequiredIssue(
          ctx,
          'key',
          'Codex credential must be a JSON object with access_token and account_id'
        )
      }
    }

    if (
      data.type === 41 &&
      data.vertex_key_type === 'json' &&
      data.key?.trim() &&
      !isVertexJsonKey(data.key)
    ) {
      addRequiredIssue(
        ctx,
        'key',
        'Vertex AI service account key must be valid JSON'
      )
    }

    if (
      data.type === 41 &&
      data.vertex_key_type === 'api_key' &&
      data.multi_key_mode &&
      data.multi_key_mode !== 'single'
    ) {
      addRequiredIssue(
        ctx,
        'multi_key_mode',
        'Vertex AI API Key mode does not support batch creation'
      )
    }

    const protocol = normalizeHttpProtocol(data.http_protocol)
    const shards = data.http2_connection_shards ?? 1
    if (shards < 1 || shards > MAX_HTTP2_CONNECTION_SHARDS) {
      addRequiredIssue(
        ctx,
        'http2_connection_shards',
        ERROR_MESSAGES.INVALID_HTTP2_CONNECTION_SHARDS
      )
    }
    if (protocol === HTTP_PROTOCOL_HTTP1 && shards > 1) {
      addRequiredIssue(
        ctx,
        'http2_connection_shards',
        ERROR_MESSAGES.INVALID_HTTP1_WITH_SHARDS
      )
    }

    // 强制截断阈值：开关打开时必填；填了就必须是大于 0 的整数。
    const enforceMaxTokensThreshold = data.enforce_max_tokens_threshold
    const enforceMaxTokensThresholdMissing =
      data.enforce_max_tokens === true && enforceMaxTokensThreshold == null
    const enforceMaxTokensThresholdInvalid =
      enforceMaxTokensThreshold != null &&
      !isPositiveInteger(enforceMaxTokensThreshold)
    if (enforceMaxTokensThresholdMissing || enforceMaxTokensThresholdInvalid) {
      addRequiredIssue(
        ctx,
        ENFORCE_MAX_TOKENS_SETTING_KEYS.threshold,
        ERROR_MESSAGES.INVALID_ENFORCE_MAX_TOKENS_THRESHOLD
      )
    }

    // 测试类请求改路由：开关打开时必须选择目标渠道。
    if (
      data.test_route_enabled === true &&
      (data.test_route_channel_id == null || data.test_route_channel_id <= 0)
    ) {
      addRequiredIssue(
        ctx,
        'test_route_channel_id',
        ERROR_MESSAGES.INVALID_TEST_ROUTE_CHANNEL
      )
    }

    if (data.test_route_judge_enabled === true) {
      const threshold = data.test_route_judge_threshold
      if (
        threshold != null &&
        (Number.isNaN(threshold) || threshold <= 0 || threshold > 1)
      ) {
        addRequiredIssue(
          ctx,
          'test_route_judge_threshold',
          ERROR_MESSAGES.INVALID_TEST_ROUTE_JUDGE_THRESHOLD
        )
      }
      const questions = data.test_route_judge_questions ?? []
      if (
        questions.length < TEST_ROUTE_JUDGE_QUESTION_LIMITS.minCount ||
        questions.length > TEST_ROUTE_JUDGE_QUESTION_LIMITS.maxCount
      ) {
        addRequiredIssue(
          ctx,
          'test_route_judge_questions',
          ERROR_MESSAGES.INVALID_TEST_ROUTE_JUDGE_QUESTIONS_COUNT
        )
      } else {
        let totalRunes = 0
        for (const q of questions) {
          const nameRunes = [...(q.name ?? '').trim()].length
          if (nameRunes > TEST_ROUTE_JUDGE_QUESTION_LIMITS.maxNameLen) {
            addRequiredIssue(
              ctx,
              'test_route_judge_questions',
              ERROR_MESSAGES.INVALID_TEST_ROUTE_JUDGE_QUESTION_NAME_LEN
            )
            break
          }
          const promptTrimmed = (q.prompt ?? '').trim()
          if (!promptTrimmed) {
            addRequiredIssue(
              ctx,
              'test_route_judge_questions',
              ERROR_MESSAGES.INVALID_TEST_ROUTE_JUDGE_QUESTION_PROMPT_REQUIRED
            )
            break
          }
          const promptRunes = [...promptTrimmed].length
          if (promptRunes > TEST_ROUTE_JUDGE_QUESTION_LIMITS.maxPromptLen) {
            addRequiredIssue(
              ctx,
              'test_route_judge_questions',
              ERROR_MESSAGES.INVALID_TEST_ROUTE_JUDGE_QUESTION_PROMPT_LEN
            )
            break
          }
          totalRunes += promptRunes
        }
        if (totalRunes > TEST_ROUTE_JUDGE_QUESTION_LIMITS.maxTotalRunes) {
          addRequiredIssue(
            ctx,
            'test_route_judge_questions',
            ERROR_MESSAGES.INVALID_TEST_ROUTE_JUDGE_QUESTIONS_TOTAL_LEN
          )
        }
      }
    }
  })

export type ChannelFormValues = z.infer<typeof channelFormSchema>

// ============================================================================
// Default Form Values
// ============================================================================

export const CHANNEL_FORM_DEFAULT_VALUES: ChannelFormValues = {
  name: '',
  type: 1,
  base_url: '',
  key: '',
  openai_organization: '',
  models: '',
  group: ['default'],
  fallback_channel_id: 0,
  model_mapping: '',
  priority: 0,
  weight: 0,
  test_model: '',
  auto_ban: 1,
  status: CHANNEL_STATUS.ENABLED,
  status_code_mapping: '',
  tag: '',
  remark: '',
  setting: '',
  param_override: '',
  header_override: '',
  settings: '{}',
  other: '',
  multi_key_mode: 'single',
  multi_key_type: 'random',
  batch_add_set_key_prefix_2_name: false,
  key_mode: 'append',
  // Channel extra settings
  force_format: false,
  thinking_to_content: false,
  proxy: '',
  http_protocol: HTTP_PROTOCOL_AUTO,
  http2_connection_shards: 1,
  pass_through_body_enabled: false,
  pure_claude: false,
  pure_claude_kiro_compat: false,
  claude_id_sanitization: false,
  identity_override: false,
  signature_guard: 'off',
  use_db_claude_signature: false,
  save_claude_signature: false,
  enforce_max_tokens: ENFORCE_MAX_TOKENS_DEFAULT_ENABLED,
  enforce_max_tokens_threshold: ENFORCE_MAX_TOKENS_DEFAULT_LIMIT,
  test_route_enabled: false,
  test_route_channel_id: 0,
  test_route_fallback_on_error: false,
  test_route_strip_thinking_signature: false,
  test_route_rules: DEFAULT_TEST_ROUTE_RULES,
  test_route_judge_enabled: false,
  test_route_judge_all_turns: false,
  test_route_judge_prompt: DEFAULT_TEST_ROUTE_JUDGE_PROMPT,
  test_route_judge_questions: cloneDefaultTestRouteJudgeQuestions(),
  test_route_judge_threshold: DEFAULT_TEST_ROUTE_JUDGE_THRESHOLD,
  system_prompt: '',
  system_prompt_override: false,
  // Type-specific settings
  is_enterprise_account: false,
  vertex_key_type: 'json',
  aws_key_type: 'ak_sk',
  azure_responses_version: '',
  asset_base_url: '',
  seedance_asset_create_method: 'POST',
  seedance_asset_create_target: '',
  seedance_asset_create_parameters: '{}',
  seedance_asset_create_response_mapping: '{}',
  seedance_asset_get_method: 'POST',
  seedance_asset_get_target: '',
  seedance_asset_get_parameters: '{}',
  seedance_asset_get_response_mapping: '{}',
  seedance_task_create_method: 'POST',
  seedance_task_create_target: '',
  seedance_task_create_parameters: '{}',
  seedance_task_create_response_mapping: '{}',
  seedance_task_get_method: 'GET',
  seedance_task_get_target: '',
  seedance_task_get_parameters: '{}',
  seedance_task_get_response_mapping: '{}',
  video_request_format_by_model: '{}',
  // Field passthrough controls
  allow_service_tier: false,
  disable_store: false,
  allow_safety_identifier: false,
  allow_include_obfuscation: false,
  allow_inference_geo: false,
  allow_speed: false,
  claude_beta_query: false,
  disable_task_polling_sleep: false,
  upstream_model_update_check_enabled: false,
  upstream_model_update_auto_sync_enabled: false,
  upstream_model_update_ignored_models: '',
  advanced_custom: '',
}

// ============================================================================
// Transform Functions
// ============================================================================

/**
 * Transform Channel from API to Form default values
 */
export function transformChannelToFormDefaults(
  channel: Channel
): ChannelFormValues {
  // Parse channel extra settings from setting field
  let extraSettings = {
    force_format: false,
    thinking_to_content: false,
    proxy: '',
    http_protocol: HTTP_PROTOCOL_AUTO as 'auto' | 'http1',
    http2_connection_shards: 1,
    pass_through_body_enabled: false,
    pure_claude: false,
    pure_claude_kiro_compat: false,
    claude_id_sanitization: false,
    identity_override: false,
    signature_guard: 'off' as 'off' | 'observe' | 'enforce',
    use_db_claude_signature: false,
    save_claude_signature: false,
    [ENFORCE_MAX_TOKENS_SETTING_KEYS.enabled]:
      ENFORCE_MAX_TOKENS_DEFAULT_ENABLED,
    [ENFORCE_MAX_TOKENS_SETTING_KEYS.threshold]:
      ENFORCE_MAX_TOKENS_DEFAULT_LIMIT,
    test_route_enabled: false,
    test_route_channel_id: 0,
    test_route_fallback_on_error: false,
    test_route_strip_thinking_signature: false,
    test_route_rules: DEFAULT_TEST_ROUTE_RULES,
    test_route_judge_enabled: false,
    test_route_judge_all_turns: false,
    test_route_judge_prompt: DEFAULT_TEST_ROUTE_JUDGE_PROMPT,
    test_route_judge_questions: cloneDefaultTestRouteJudgeQuestions(),
    test_route_judge_threshold: DEFAULT_TEST_ROUTE_JUDGE_THRESHOLD,
    system_prompt: '',
    system_prompt_override: false,
  }

  if (channel.setting) {
    try {
      const parsed = JSON.parse(channel.setting)
      const protocol = normalizeHttpProtocol(parsed.http_protocol)
      const shards = normalizeHttp2ConnectionShards(
        parsed.http2_connection_shards
      )
      extraSettings = {
        force_format: parsed.force_format || false,
        thinking_to_content: parsed.thinking_to_content || false,
        proxy: parsed.proxy || '',
        http_protocol: protocol,
        http2_connection_shards: protocol === HTTP_PROTOCOL_HTTP1 ? 1 : shards,
        pass_through_body_enabled: parsed.pass_through_body_enabled || false,
        pure_claude: parsed.pure_claude || false,
        pure_claude_kiro_compat: parsed.pure_claude_kiro_compat === true,
        claude_id_sanitization: parsed.claude_id_sanitization === true,
        identity_override: parsed.identity_override === true,
        signature_guard:
          parsed.signature_guard === 'observe' ||
          parsed.signature_guard === 'enforce'
            ? (parsed.signature_guard as 'observe' | 'enforce')
            : 'off',
        use_db_claude_signature: parsed.use_db_claude_signature === true,
        save_claude_signature: parsed.save_claude_signature === true,
        [ENFORCE_MAX_TOKENS_SETTING_KEYS.enabled]:
          parsed[ENFORCE_MAX_TOKENS_SETTING_KEYS.enabled] === true,
        [ENFORCE_MAX_TOKENS_SETTING_KEYS.threshold]:
          normalizeEnforceMaxTokensThreshold(
            parsed[ENFORCE_MAX_TOKENS_SETTING_KEYS.threshold]
          ),
        test_route_enabled: parsed.test_route_enabled || false,
        test_route_channel_id: parsed.test_route_channel_id || 0,
        test_route_fallback_on_error: parsed.test_route_fallback_on_error === true,
        test_route_strip_thinking_signature:
          parsed.test_route_strip_thinking_signature === true,
        test_route_rules:
          typeof parsed.test_route_rules === 'string' &&
          parsed.test_route_rules.length > 0
            ? parsed.test_route_rules
            : DEFAULT_TEST_ROUTE_RULES,
        test_route_judge_enabled: parsed.test_route_judge_enabled === true,
        test_route_judge_all_turns: parsed.test_route_judge_all_turns === true,
        test_route_judge_prompt:
          typeof parsed.test_route_judge_prompt === 'string' &&
          parsed.test_route_judge_prompt.trim().length > 0
            ? parsed.test_route_judge_prompt
            : DEFAULT_TEST_ROUTE_JUDGE_PROMPT,
        test_route_judge_questions: resolveTestRouteJudgeQuestionsForForm(
          parsed.test_route_judge_questions,
          parsed.test_route_judge_prompt
        ),
        test_route_judge_threshold: normalizeTestRouteJudgeThreshold(
          parsed.test_route_judge_threshold
        ),
        system_prompt: parsed.system_prompt || '',
        system_prompt_override: parsed.system_prompt_override || false,
      }
    } catch (error) {
      // eslint-disable-next-line no-console
      console.error('Failed to parse channel setting:', error)
    }
  }

  // Parse type-specific settings from settings field
  let vertexKeyType: 'json' | 'api_key' = 'json'
  let azureResponsesVersion = ''
  let isEnterpriseAccount = false
  let awsKeyType: 'ak_sk' | 'api_key' = 'ak_sk'
  let allowServiceTier = false
  let disableStore = false
  let allowSafetyIdentifier = false
  let allowIncludeObfuscation = false
  let allowInferenceGeo = false
  let allowSpeed = false
  let claudeBetaQuery = false
  let disableTaskPollingSleep = false
  let upstreamModelUpdateCheckEnabled = false
  let upstreamModelUpdateAutoSyncEnabled = false
  let upstreamModelUpdateIgnoredModels = ''
  let advancedCustom = ''
  let assetBaseUrl = ''
  let seedanceAssetCreateMethod: 'GET' | 'POST' | 'PUT' | 'PATCH' = 'POST'
  let seedanceAssetCreateTarget = ''
  let seedanceAssetCreateParameters = '{}'
  let seedanceAssetCreateResponseMapping = '{}'
  let seedanceAssetGetMethod: 'GET' | 'POST' | 'PUT' | 'PATCH' = 'POST'
  let seedanceAssetGetTarget = ''
  let seedanceAssetGetParameters = '{}'
  let seedanceAssetGetResponseMapping = '{}'
  let seedanceTaskCreateMethod: 'GET' | 'POST' | 'PUT' | 'PATCH' = 'POST'
  let seedanceTaskCreateTarget = ''
  let seedanceTaskCreateParameters = '{}'
  let seedanceTaskCreateResponseMapping = '{}'
  let seedanceTaskGetMethod: 'GET' | 'POST' | 'PUT' | 'PATCH' = 'GET'
  let seedanceTaskGetTarget = ''
  let seedanceTaskGetParameters = '{}'
  let seedanceTaskGetResponseMapping = '{}'
  let videoRequestFormatByModel = '{}'

  if (channel.settings) {
    try {
      const parsed = JSON.parse(channel.settings)
      vertexKeyType = parsed.vertex_key_type || 'json'
      azureResponsesVersion = parsed.azure_responses_version || ''
      isEnterpriseAccount = parsed.openrouter_enterprise === true
      awsKeyType = parsed.aws_key_type || 'ak_sk'
      allowServiceTier = parsed.allow_service_tier === true
      disableStore = parsed.disable_store === true
      allowSafetyIdentifier = parsed.allow_safety_identifier === true
      allowIncludeObfuscation = parsed.allow_include_obfuscation === true
      allowInferenceGeo = parsed.allow_inference_geo === true
      allowSpeed = parsed.allow_speed === true
      claudeBetaQuery = parsed.claude_beta_query === true
      disableTaskPollingSleep = parsed.disable_task_polling_sleep === true
      upstreamModelUpdateCheckEnabled =
        parsed.upstream_model_update_check_enabled === true
      upstreamModelUpdateAutoSyncEnabled =
        parsed.upstream_model_update_auto_sync_enabled === true
      upstreamModelUpdateIgnoredModels = Array.isArray(
        parsed.upstream_model_update_ignored_models
      )
        ? parsed.upstream_model_update_ignored_models.join(',')
        : ''
      if (parsed.advanced_custom) {
        advancedCustom = stringifyAdvancedCustomConfig(parsed.advanced_custom)
      }
      assetBaseUrl = parsed.asset_base_url || ''
      const seedanceRoutes = parsed.seedance_v3_routes
      if (
        parsed.video_request_format_by_model &&
        typeof parsed.video_request_format_by_model === 'object' &&
        !Array.isArray(parsed.video_request_format_by_model)
      ) {
        videoRequestFormatByModel = JSON.stringify(
          parsed.video_request_format_by_model,
          null,
          2
        )
      }
      if (seedanceRoutes?.asset_create) {
        seedanceAssetCreateMethod = seedanceRoutes.asset_create.method || 'POST'
        seedanceAssetCreateTarget = seedanceRoutes.asset_create.target || ''
        seedanceAssetCreateParameters = JSON.stringify(
          seedanceRoutes.asset_create.parameters || {},
          null,
          2
        )
        seedanceAssetCreateResponseMapping = JSON.stringify(
          seedanceRoutes.asset_create.response_mapping || {},
          null,
          2
        )
      }
      if (seedanceRoutes?.asset_get) {
        seedanceAssetGetMethod = seedanceRoutes.asset_get.method || 'POST'
        seedanceAssetGetTarget = seedanceRoutes.asset_get.target || ''
        seedanceAssetGetParameters = JSON.stringify(
          seedanceRoutes.asset_get.parameters || {},
          null,
          2
        )
        seedanceAssetGetResponseMapping = JSON.stringify(
          seedanceRoutes.asset_get.response_mapping || {},
          null,
          2
        )
      }
      if (seedanceRoutes?.task_create) {
        seedanceTaskCreateMethod = seedanceRoutes.task_create.method || 'POST'
        seedanceTaskCreateTarget = seedanceRoutes.task_create.target || ''
        seedanceTaskCreateParameters = JSON.stringify(
          seedanceRoutes.task_create.parameters || {},
          null,
          2
        )
        seedanceTaskCreateResponseMapping = JSON.stringify(
          seedanceRoutes.task_create.response_mapping || {},
          null,
          2
        )
      }
      if (seedanceRoutes?.task_get) {
        seedanceTaskGetMethod = seedanceRoutes.task_get.method || 'GET'
        seedanceTaskGetTarget = seedanceRoutes.task_get.target || ''
        seedanceTaskGetParameters = JSON.stringify(
          seedanceRoutes.task_get.parameters || {},
          null,
          2
        )
        seedanceTaskGetResponseMapping = JSON.stringify(
          seedanceRoutes.task_get.response_mapping || {},
          null,
          2
        )
      }
    } catch (error) {
      // eslint-disable-next-line no-console
      console.error('Failed to parse channel settings:', error)
    }
  }

  return {
    name: channel.name || '',
    type: channel.type,
    base_url: channel.base_url || '',
    key: '', // Never populate key from backend for security
    openai_organization: channel.openai_organization || '',
    models: channel.models || '',
    group: parseGroups(channel.group || 'default'),
    fallback_channel_id: channel.fallback_channel_id ?? 0,
    model_mapping: channel.model_mapping || '',
    priority: channel.priority || 0,
    weight: channel.weight || 0,
    test_model: channel.test_model || '',
    auto_ban: channel.auto_ban ?? 1,
    status: channel.status,
    status_code_mapping: channel.status_code_mapping || '',
    tag: channel.tag || '',
    remark: channel.remark || '',
    setting: channel.setting || '',
    param_override: channel.param_override || '',
    header_override: channel.header_override || '',
    settings: channel.settings || '{}',
    other: channel.other || '',
    multi_key_mode: 'single',
    multi_key_type: channel.channel_info.multi_key_mode || 'random',
    batch_add_set_key_prefix_2_name: false,
    key_mode: 'append', // Default to append mode for editing multi-key channels
    // Channel extra settings
    ...extraSettings,
    // Type-specific settings
    is_enterprise_account: isEnterpriseAccount,
    vertex_key_type: vertexKeyType,
    azure_responses_version: azureResponsesVersion,
    aws_key_type: awsKeyType,
    allow_service_tier: allowServiceTier,
    disable_store: disableStore,
    allow_include_obfuscation: allowIncludeObfuscation,
    allow_inference_geo: allowInferenceGeo,
    allow_speed: allowSpeed,
    claude_beta_query: claudeBetaQuery,
    disable_task_polling_sleep: disableTaskPollingSleep,
    allow_safety_identifier: allowSafetyIdentifier,
    upstream_model_update_check_enabled: upstreamModelUpdateCheckEnabled,
    upstream_model_update_auto_sync_enabled: upstreamModelUpdateAutoSyncEnabled,
    upstream_model_update_ignored_models: upstreamModelUpdateIgnoredModels,
    advanced_custom: advancedCustom,
    asset_base_url: assetBaseUrl,
    seedance_asset_create_method: seedanceAssetCreateMethod,
    seedance_asset_create_target: seedanceAssetCreateTarget,
    seedance_asset_create_parameters: seedanceAssetCreateParameters,
    seedance_asset_create_response_mapping: seedanceAssetCreateResponseMapping,
    seedance_asset_get_method: seedanceAssetGetMethod,
    seedance_asset_get_target: seedanceAssetGetTarget,
    seedance_asset_get_parameters: seedanceAssetGetParameters,
    seedance_asset_get_response_mapping: seedanceAssetGetResponseMapping,
    seedance_task_create_method: seedanceTaskCreateMethod,
    seedance_task_create_target: seedanceTaskCreateTarget,
    seedance_task_create_parameters: seedanceTaskCreateParameters,
    seedance_task_create_response_mapping: seedanceTaskCreateResponseMapping,
    seedance_task_get_method: seedanceTaskGetMethod,
    seedance_task_get_target: seedanceTaskGetTarget,
    seedance_task_get_parameters: seedanceTaskGetParameters,
    seedance_task_get_response_mapping: seedanceTaskGetResponseMapping,
    video_request_format_by_model: videoRequestFormatByModel,
  }
}

/**
 * Build the setting JSON string from form extra settings
 */
export function buildSettingJSON(formData: ChannelFormValues): string {
  const settingObj: Record<string, unknown> = {
    force_format: formData.force_format || false,
    thinking_to_content: formData.thinking_to_content || false,
    proxy: formData.proxy?.trim() || '',
    pass_through_body_enabled: formData.pass_through_body_enabled || false,
    pure_claude: formData.pure_claude || false,
    pure_claude_kiro_compat: formData.pure_claude_kiro_compat === true,
    claude_id_sanitization: formData.claude_id_sanitization === true,
    identity_override: formData.identity_override === true,
    signature_guard: formData.signature_guard || 'off',
    use_db_claude_signature: formData.use_db_claude_signature === true,
    save_claude_signature: formData.save_claude_signature === true,
    // 表单里显示的值原样写入，不因取默认值而省略，
    // 保证界面所见与后端读到的阈值一致。
    [ENFORCE_MAX_TOKENS_SETTING_KEYS.enabled]:
      formData.enforce_max_tokens === true,
    [ENFORCE_MAX_TOKENS_SETTING_KEYS.threshold]:
      formData.enforce_max_tokens_threshold,
    test_route_enabled: formData.test_route_enabled || false,
    test_route_channel_id: formData.test_route_channel_id || 0,
    test_route_fallback_on_error:
      formData.test_route_fallback_on_error === true,
    test_route_strip_thinking_signature:
      formData.test_route_strip_thinking_signature === true,
    test_route_rules: normalizeTestRouteRulesForStorage(
      formData.test_route_rules ?? ''
    ),
    test_route_judge_enabled: formData.test_route_judge_enabled === true,
    ...(formData.test_route_judge_all_turns === true
      ? { test_route_judge_all_turns: true }
      : {}),
    test_route_judge_prompt: '',
    ...(() => {
      const normalized = normalizeTestRouteJudgeQuestionsForStorage(
        formData.test_route_judge_questions
      )
      return normalized.length > 0
        ? { test_route_judge_questions: normalized }
        : {}
    })(),
    ...(formData.test_route_judge_threshold != null &&
    !Number.isNaN(formData.test_route_judge_threshold) &&
    formData.test_route_judge_threshold > 0 &&
    formData.test_route_judge_threshold <= 1 &&
    formData.test_route_judge_threshold !== DEFAULT_TEST_ROUTE_JUDGE_THRESHOLD
      ? { test_route_judge_threshold: formData.test_route_judge_threshold }
      : {}),
    system_prompt: formData.system_prompt || '',
    system_prompt_override: formData.system_prompt_override || false,
  }

  const protocol = normalizeHttpProtocol(formData.http_protocol)
  const shards =
    protocol === HTTP_PROTOCOL_HTTP1
      ? 1
      : normalizeHttp2ConnectionShards(formData.http2_connection_shards)

  // Omit defaults so unchanged channels keep equivalent JSON.
  if (protocol === HTTP_PROTOCOL_HTTP1) {
    settingObj.http_protocol = HTTP_PROTOCOL_HTTP1
  } else if (shards > 1) {
    settingObj.http2_connection_shards = shards
  }

  return JSON.stringify(settingObj)
}

/**
 * Build the settings JSON string (for type-specific config like vertex_key_type)
 */
function buildSettingsJSON(formData: ChannelFormValues): string {
  let settingsObj: Record<string, unknown> = {}

  // Try to parse existing settings first
  if (formData.settings && formData.settings !== '{}') {
    try {
      settingsObj = JSON.parse(formData.settings)
    } catch (error) {
      // eslint-disable-next-line no-console
      console.error('Failed to parse existing settings:', error)
    }
  }

  // Add vertex_key_type for Vertex AI channels (type 41)
  if (formData.type === 41) {
    settingsObj.vertex_key_type = formData.vertex_key_type || 'json'
  } else if ('vertex_key_type' in settingsObj) {
    delete settingsObj.vertex_key_type
  }

  // Add azure_responses_version for Azure channels (type 3)
  if (formData.type === 3 && formData.azure_responses_version) {
    settingsObj.azure_responses_version = formData.azure_responses_version
  } else if ('azure_responses_version' in settingsObj) {
    delete settingsObj.azure_responses_version
  }

  // Add asset_base_url for Byteplus channels (type 81). Only saved when non-empty;
  // absent means "use the channel main base URL" (used by the
  // /v3/open/CreateAsset & /v3/open/GetAsset controllers to reach the wetoken
  // asset host — see controller/seedance_v3_asset.go).
  if (formData.type === 81 && formData.asset_base_url?.trim()) {
    settingsObj.asset_base_url = formData.asset_base_url.trim()
  } else if ('asset_base_url' in settingsObj) {
    delete settingsObj.asset_base_url
  }

  if (formData.type === 54 || formData.type === 81) {
    const routes: Record<
      string,
      {
        method: string
        target: string
        parameters?: Record<string, unknown>
        response_mapping?: Record<string, unknown>
      }
    > = {}
    const assetCreateTarget = formData.seedance_asset_create_target?.trim()
    if (assetCreateTarget) {
      const parameters = JSON.parse(
        formData.seedance_asset_create_parameters?.trim() || '{}'
      ) as Record<string, unknown>
      const responseMapping = JSON.parse(
        formData.seedance_asset_create_response_mapping?.trim() || '{}'
      ) as Record<string, unknown>
      routes.asset_create = {
        method: formData.seedance_asset_create_method || 'POST',
        target: assetCreateTarget,
        ...(Object.keys(parameters).length > 0 ? { parameters } : {}),
        ...(Object.keys(responseMapping).length > 0
          ? { response_mapping: responseMapping }
          : {}),
      }
    }
    const assetGetTarget = formData.seedance_asset_get_target?.trim()
    if (assetGetTarget) {
      const parameters = JSON.parse(
        formData.seedance_asset_get_parameters?.trim() || '{}'
      ) as Record<string, unknown>
      const responseMapping = JSON.parse(
        formData.seedance_asset_get_response_mapping?.trim() || '{}'
      ) as Record<string, unknown>
      routes.asset_get = {
        method: formData.seedance_asset_get_method || 'POST',
        target: assetGetTarget,
        ...(Object.keys(parameters).length > 0 ? { parameters } : {}),
        ...(Object.keys(responseMapping).length > 0
          ? { response_mapping: responseMapping }
          : {}),
      }
    }
    const taskCreateTarget = formData.seedance_task_create_target?.trim()
    if (taskCreateTarget) {
      const parameters = JSON.parse(
        formData.seedance_task_create_parameters?.trim() || '{}'
      ) as Record<string, unknown>
      const responseMapping = JSON.parse(
        formData.seedance_task_create_response_mapping?.trim() || '{}'
      ) as Record<string, unknown>
      routes.task_create = {
        method: formData.seedance_task_create_method || 'POST',
        target: taskCreateTarget,
        ...(Object.keys(parameters).length > 0 ? { parameters } : {}),
        ...(Object.keys(responseMapping).length > 0
          ? { response_mapping: responseMapping }
          : {}),
      }
    }
    const taskGetTarget = formData.seedance_task_get_target?.trim()
    if (taskGetTarget) {
      const parameters = JSON.parse(
        formData.seedance_task_get_parameters?.trim() || '{}'
      ) as Record<string, unknown>
      const responseMapping = JSON.parse(
        formData.seedance_task_get_response_mapping?.trim() || '{}'
      ) as Record<string, unknown>
      routes.task_get = {
        method: formData.seedance_task_get_method || 'GET',
        target: taskGetTarget,
        ...(Object.keys(parameters).length > 0 ? { parameters } : {}),
        ...(Object.keys(responseMapping).length > 0
          ? { response_mapping: responseMapping }
          : {}),
      }
    }
    if (Object.keys(routes).length > 0) {
      settingsObj.seedance_v3_routes = routes
    } else {
      delete settingsObj.seedance_v3_routes
    }
  } else {
    delete settingsObj.seedance_v3_routes
  }

  if ([45, 54, 81].includes(formData.type)) {
    const requestFormats = JSON.parse(
      formData.video_request_format_by_model?.trim() || '{}'
    ) as Record<string, 'openai' | 'seedance_v3'>
    if (Object.keys(requestFormats).length > 0) {
      settingsObj.video_request_format_by_model = requestFormats
    } else {
      delete settingsObj.video_request_format_by_model
    }
  } else {
    delete settingsObj.video_request_format_by_model
  }

  // Add enterprise account setting for OpenRouter (type 20)
  if (formData.type === 20) {
    settingsObj.openrouter_enterprise = formData.is_enterprise_account === true
  } else if ('openrouter_enterprise' in settingsObj) {
    delete settingsObj.openrouter_enterprise
  }

  // Add aws_key_type for AWS channels (type 33)
  if (formData.type === 33) {
    settingsObj.aws_key_type = formData.aws_key_type || 'ak_sk'
  } else if ('aws_key_type' in settingsObj) {
    delete settingsObj.aws_key_type
  }

  // Field passthrough controls:
  // - OpenAI (type 1) and Anthropic (type 14): allow_service_tier
  // - OpenAI only: disable_store, allow_safety_identifier
  if (formData.type === 1 || formData.type === 14 || formData.type === 57) {
    settingsObj.allow_service_tier = formData.allow_service_tier === true
  } else if ('allow_service_tier' in settingsObj) {
    delete settingsObj.allow_service_tier
  }

  if (formData.type === 1 || formData.type === 57) {
    settingsObj.disable_store = formData.disable_store === true
    settingsObj.allow_safety_identifier =
      formData.allow_safety_identifier === true
    settingsObj.allow_include_obfuscation =
      formData.allow_include_obfuscation === true
    settingsObj.allow_inference_geo = formData.allow_inference_geo === true
  } else {
    if ('disable_store' in settingsObj) delete settingsObj.disable_store
    if ('allow_safety_identifier' in settingsObj) {
      delete settingsObj.allow_safety_identifier
    }
    if ('allow_include_obfuscation' in settingsObj) {
      delete settingsObj.allow_include_obfuscation
    }
    if (formData.type !== 14 && 'allow_inference_geo' in settingsObj) {
      delete settingsObj.allow_inference_geo
    }
  }

  // Anthropic (type 14): claude_beta_query, allow_inference_geo, allow_speed
  if (formData.type === 14) {
    settingsObj.allow_inference_geo = formData.allow_inference_geo === true
    settingsObj.allow_speed = formData.allow_speed === true
    settingsObj.claude_beta_query = formData.claude_beta_query === true
  } else {
    if ('allow_speed' in settingsObj) {
      delete settingsObj.allow_speed
    }
    if ('claude_beta_query' in settingsObj) {
      delete settingsObj.claude_beta_query
    }
  }

  settingsObj.disable_task_polling_sleep =
    formData.disable_task_polling_sleep === true

  // Upstream model update settings (for model-fetchable channel types)
  if (MODEL_FETCHABLE_TYPES.has(formData.type)) {
    settingsObj.upstream_model_update_check_enabled =
      formData.upstream_model_update_check_enabled === true
    settingsObj.upstream_model_update_auto_sync_enabled =
      settingsObj.upstream_model_update_check_enabled === true &&
      formData.upstream_model_update_auto_sync_enabled === true
    settingsObj.upstream_model_update_ignored_models = [
      ...new Set(
        String(formData.upstream_model_update_ignored_models || '')
          .split(',')
          .map((model) => model.trim())
          .filter(Boolean)
      ),
    ]
    if (
      !Array.isArray(settingsObj.upstream_model_update_last_detected_models) ||
      settingsObj.upstream_model_update_check_enabled !== true
    ) {
      settingsObj.upstream_model_update_last_detected_models = []
    }
    if (typeof settingsObj.upstream_model_update_last_check_time !== 'number') {
      settingsObj.upstream_model_update_last_check_time = 0
    }
  }

  if (formData.type === CHANNEL_TYPE_ADVANCED_CUSTOM) {
    const advancedCustomConfig = parseAdvancedCustomConfig(
      formData.advanced_custom
    )
    if (advancedCustomConfig) {
      settingsObj.advanced_custom = advancedCustomConfig
    }
  } else if ('advanced_custom' in settingsObj) {
    delete settingsObj.advanced_custom
  }

  return JSON.stringify(settingsObj)
}

function normalizeBaseUrl(value: string | undefined): string {
  return String(value || '')
    .trim()
    .replace(/\/+$/, '')
}

/**
 * Transform form data to API payload for creating channel
 */
export function transformFormDataToCreatePayload(formData: ChannelFormValues): {
  mode: 'single' | 'batch' | 'multi_to_single'
  multi_key_mode?: 'random' | 'polling'
  batch_add_set_key_prefix_2_name?: boolean
  channel: Partial<Channel>
} {
  const mode = formData.multi_key_mode || 'single'

  const channel: Partial<Channel> = {
    name: formData.name,
    type: formData.type,
    base_url: normalizeBaseUrl(formData.base_url) || null,
    key: formData.key,
    openai_organization: formData.openai_organization || null,
    models: formData.models,
    group: formatGroups(formData.group),
    fallback_channel_id: formData.fallback_channel_id ?? 0,
    model_mapping: formData.model_mapping || null,
    priority: formData.priority || null,
    weight: formData.weight || null,
    test_model: formData.test_model || null,
    auto_ban: formData.auto_ban ?? 1,
    status: formData.status,
    status_code_mapping: formData.status_code_mapping || null,
    tag: formData.tag || null,
    remark: formData.remark || '',
    setting: buildSettingJSON(formData),
    param_override: formData.param_override || null,
    header_override: formData.header_override || null,
    settings: buildSettingsJSON(formData),
    other: formData.other || '',
  }

  // Clean up empty strings to null for optional fields
  Object.keys(channel).forEach((key) => {
    if (channel[key as keyof typeof channel] === '') {
      ;(channel as Record<string, unknown>)[key] = null
    }
  })

  return {
    mode,
    multi_key_mode:
      mode === 'multi_to_single' ? formData.multi_key_type : undefined,
    batch_add_set_key_prefix_2_name:
      mode === 'batch' ? formData.batch_add_set_key_prefix_2_name : undefined,
    channel,
  }
}

/**
 * Transform form data to API payload for updating channel
 */
export function transformFormDataToUpdatePayload(
  formData: ChannelFormValues,
  channelId: number,
  groupBaseline?: string
): Partial<Channel> & { group_baseline?: string } {
  const payload: Partial<Channel> & { group_baseline?: string } = {
    id: channelId,
    name: formData.name,
    type: formData.type,
    base_url: normalizeBaseUrl(formData.base_url) || null,
    openai_organization: formData.openai_organization || null,
    models: formData.models,
    group: formatGroups(formData.group),
    fallback_channel_id: formData.fallback_channel_id ?? 0,
    model_mapping: formData.model_mapping || null,
    priority: formData.priority ?? 0,
    weight: formData.weight ?? 0,
    test_model: formData.test_model || null,
    auto_ban: formData.auto_ban ?? 1,
    status_code_mapping: formData.status_code_mapping || null,
    tag: formData.tag || null,
    remark: formData.remark || '',
    setting: buildSettingJSON(formData),
    param_override: formData.param_override || null,
    header_override: formData.header_override || null,
    settings: buildSettingsJSON(formData),
    other: formData.other || '',
  }
  if (groupBaseline !== undefined) {
    payload.group_baseline = groupBaseline
  }

  // Only include key if it was changed (not empty)
  if (formData.key && formData.key.trim()) {
    payload.key = formData.key
  }

  // Clean up empty strings to null for optional fields
  Object.keys(payload).forEach((key) => {
    if (payload[key as keyof typeof payload] === '') {
      ;(payload as Record<string, unknown>)[key] = null
    }
  })

  // Send explicit empty strings for nullable fields so GORM updates can clear them.
  payload.base_url = normalizeBaseUrl(formData.base_url) || ''
  payload.openai_organization = formData.openai_organization || ''
  payload.test_model = formData.test_model || ''
  payload.tag = formData.tag || ''
  payload.remark = formData.remark || ''
  payload.model_mapping = formData.model_mapping || ''
  payload.status_code_mapping = formData.status_code_mapping || ''
  payload.param_override = formData.param_override || ''
  payload.header_override = formData.header_override || ''

  return payload
}

// ============================================================================
// Validation Helpers
// ============================================================================

/**
 * Validate JSON string
 */
export function validateJSON(value: string): boolean {
  if (!value || value.trim() === '') return true
  try {
    JSON.parse(value)
    return true
  } catch {
    return false
  }
}

/**
 * Validate model mapping format
 */
export function validateModelMapping(value: string): boolean {
  if (!value || value.trim() === '') return true
  return validateJSON(value)
}

/**
 * Parse models string to array
 */
export function parseModels(models: string): string[] {
  if (!models) return []
  return models
    .split(',')
    .map((m) => m.trim())
    .filter((m) => m.length > 0)
}

/**
 * Parse groups string to array
 */
export function parseGroups(groups: string): string[] {
  if (!groups) return []
  return groups
    .split(',')
    .map((g) => g.trim())
    .filter((g) => g.length > 0)
}

/**
 * Format models array to string
 */
export function formatModels(models: string[]): string {
  return models.join(',')
}

/**
 * Format groups array to string
 */
export function formatGroups(groups: string[]): string {
  return groups.join(',')
}
