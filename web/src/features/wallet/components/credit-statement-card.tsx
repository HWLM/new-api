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
import { useEffect, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { api } from '@/lib/api'
import { Skeleton } from '@/components/ui/skeleton'

import type {
  CreditStatementCycle,
  CreditStatementData,
  CreditStatementHistoryItem,
  CreditStatementResponse,
} from '../types'

// 授信账期金额为人民币元，展示口径与管理员端「授信统计」一致（保留 2 位小数）。
function formatCreditAmount(value: number): string {
  return `¥${(Number.isFinite(value) ? value : 0).toFixed(2)}`
}

function CycleAmounts(props: { cycle: CreditStatementCycle }) {
  const { t } = useTranslation()
  const items = [
    { label: t('Total Credit'), value: props.cycle.credit },
    { label: t('Total Repayment'), value: props.cycle.repayment },
    { label: t('Outstanding'), value: props.cycle.outstanding },
  ]
  return (
    <div className='grid grid-cols-3 gap-3'>
      {items.map((item) => (
        <div key={item.label} className='min-w-0'>
          <div className='text-muted-foreground truncate text-xs'>
            {item.label}
          </div>
          <div className='text-foreground mt-1 font-mono text-sm font-semibold tabular-nums break-all'>
            {formatCreditAmount(item.value)}
          </div>
        </div>
      ))}
    </div>
  )
}

// R-005：客户在钱包页只读查看本人当前账期与历史账期（每轮汇总）。
export function CreditStatementCard() {
  const { t } = useTranslation()
  const [data, setData] = useState<CreditStatementData | null>(null)
  const [loading, setLoading] = useState(true)
  const [failed, setFailed] = useState(false)

  useEffect(() => {
    let active = true
    const load = async () => {
      try {
        const res = await api.get('/api/user/credit/statement')
        const body = res.data as CreditStatementResponse
        if (!active) return
        if (body?.success && body.data) {
          setData(body.data)
          setFailed(false)
        } else {
          setFailed(true)
        }
      } catch {
        if (active) setFailed(true)
      } finally {
        if (active) setLoading(false)
      }
    }
    load()
    return () => {
      active = false
    }
  }, [])

  if (loading) {
    return (
      <div className='rounded-lg border p-4'>
        <Skeleton className='h-4 w-40' />
        <Skeleton className='mt-3 h-6 w-full' />
        <Skeleton className='mt-3 h-16 w-full' />
      </div>
    )
  }

  if (failed || !data) {
    return (
      <div className='rounded-lg border p-4'>
        <div className='text-sm font-medium'>{t('Credit Statement')}</div>
        <p className='text-destructive mt-2 text-sm' role='alert'>
          {t('Failed to load credit statement')}
        </p>
      </div>
    )
  }

  if (!data.has_any) {
    return (
      <div className='rounded-lg border p-4'>
        <div className='text-sm font-medium'>{t('Credit Statement')}</div>
        <p className='text-muted-foreground mt-2 text-sm'>
          {t('You have no credit records yet')}
        </p>
      </div>
    )
  }

  // R-006 #6：只有当前账期轮（current.cycle_no）显示进行中；其余轮（已结清 / 超回未结清历史轮）一律显示结清。
  // cycle_no=0 为未归轮的历史数据，后端已过滤，前端再兜底过滤一次。
  const history: CreditStatementHistoryItem[] = (data.history ?? []).filter(
    (cycle) => cycle.cycle_no > 0
  )
  const currentCycleNo =
    data.current && data.current.cycle_no > 0 ? data.current.cycle_no : null

  return (
    <div className='rounded-lg border p-4 sm:p-5'>
      <div className='text-sm font-medium'>{t('Credit Statement')}</div>

      <div className='mt-3'>
        <div className='text-muted-foreground text-xs'>
          {t('Current credit period')}
        </div>
        {data.current ? (
          <div className='mt-2'>
            <div className='text-muted-foreground mb-1 text-xs'>
              {t('Round {{cycle}}', { cycle: data.current.cycle_no })}
            </div>
            <CycleAmounts cycle={data.current} />
          </div>
        ) : (
          <p className='text-muted-foreground mt-2 text-sm'>
            {t('No active credit round')}
          </p>
        )}
      </div>

      <div className='mt-4'>
        <div className='text-muted-foreground text-xs'>
          {t('Credit history')}
        </div>
        <div className='mt-2 flex flex-col gap-2'>
          {history.length === 0 && (
            <p className='text-muted-foreground text-sm'>
              {t('Credit history pending confirmation')}
            </p>
          )}
          {history.map((cycle) => (
            <div
              key={cycle.cycle_no}
              className='rounded-md border px-3 py-2'
            >
              <div className='mb-1 flex items-center justify-between gap-2'>
                <span className='text-sm font-medium'>
                  {t('Round {{cycle}}', { cycle: cycle.cycle_no })}
                </span>
                <span
                  className={
                    cycle.cycle_no === currentCycleNo
                      ? 'bg-primary/10 text-primary rounded px-2 py-0.5 text-xs'
                      : 'rounded bg-muted px-2 py-0.5 text-xs'
                  }
                >
                  {cycle.cycle_no === currentCycleNo
                    ? t('In progress')
                    : t('Settlement')}
                </span>
              </div>
              <CycleAmounts cycle={cycle} />
            </div>
          ))}
        </div>
      </div>
    </div>
  )
}
