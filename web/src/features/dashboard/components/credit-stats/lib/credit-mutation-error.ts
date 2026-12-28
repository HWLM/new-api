/*
Copyright (C) 2023-2026 QuantumNous

For commercial licensing, please contact support@quantumnous.com
*/
type Translator = (key: string) => string

type RecordValue = Record<string, unknown>

function asRecord(value: unknown): RecordValue | undefined {
  if (
    typeof value !== 'object' ||
    value === null ||
    Array.isArray(value)
  ) {
    return undefined
  }
  return value as RecordValue
}

export class CreditMutationError extends Error {
  constructor(
    public readonly code: string,
    message: string,
    public readonly status?: number
  ) {
    super(message)
    this.name = 'CreditMutationError'
  }
}

// 两种业务失败来源保留同一组信息；不将 axios 的英文 message 当用户文案。
export function normalizeCreditError(error: unknown): CreditMutationError {
  if (error instanceof CreditMutationError) return error
  const errorRecord = asRecord(error)
  const response = asRecord(errorRecord?.response)
  const body = asRecord(response?.data)
  return new CreditMutationError(
    typeof body?.code === 'string' ? body.code : '',
    typeof body?.message === 'string' ? body.message : '',
    typeof response?.status === 'number' ? response.status : undefined
  )
}

export function getCreditMutationErrorMessage(
  error: unknown,
  fallback: string,
  t: Translator
): string {
  const normalized = normalizeCreditError(error)
  switch (normalized.code) {
    case 'CREDIT_BIZNO_CONFLICT':
      return t('Repayment business number already exists with a different amount')
    case 'CREDIT_NO_ACTIVE_ROUND':
      return t('No active credit round')
    case 'CREDIT_DISPOSAL_EXCEED':
      return t('Disposal amount exceeds pending amount')
    case 'CREDIT_ROUND_SETTLED':
      return t('This credit round is already settled')
    case 'CREDIT_REVERSAL_EXCEED':
      return t('Credit reversal exceeds outstanding amount')
    case 'CREDIT_QUOTA_BASELINE_MISSING':
      return t(
        'Credit quota baseline is missing; cannot reverse. Please check the historical credit records'
      )
    default:
      return normalized.message.trim() || t(fallback)
  }
}
