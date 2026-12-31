import { useTranslation } from 'react-i18next'

import { ErrorState } from '@/components/error-state'
import { getServerErrorMessageKey } from '@/lib/server-error-message'

interface LogListErrorProps {
  showingPrevious?: boolean
  error: Error
  onRetry: () => void
}

export function LogListError(props: LogListErrorProps) {
  const { t } = useTranslation()
  const key = getServerErrorMessageKey(props.error)
  if (props.showingPrevious) {
    return (
      <div role='alert' className='flex items-center justify-between gap-3 rounded-md border p-3 text-sm'>
        <div>
          <strong className='text-destructive'>{t('Failed to load logs')}</strong>{' '}
          {key && key !== 'Failed to load logs' && t(key)}{' '}
          {t('Showing results from the last successful query.')}
        </div>
        <button type='button' className='shrink-0 underline' onClick={props.onRetry}>
          {t('Retry')}
        </button>
      </div>
    )
  }
  return (
    <div role='alert'>
      <ErrorState
        title={t('Failed to load logs')}
        description={key && key !== 'Failed to load logs' ? t(key) : undefined}
        onRetry={props.onRetry}
      />
    </div>
  )
}
