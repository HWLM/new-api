/*
Copyright (C) 2023-2026 QuantumNous

For commercial licensing, please contact support@quantumnous.com
*/
import { useEffect, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import dayjs from '@/lib/dayjs'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { fetchCreditRecords } from './api'
import { TablePlaceholderRows } from './table-states'
import type { CreditRecordRow, CreditRecordType } from './types'

const PAGE_SIZE = 10

function recentMonthRange(): { start: string; end: string } {
  const now = dayjs()
  return {
    start: now.subtract(1, 'month').format('YYYY-MM'),
    end: now.format('YYYY-MM'),
  }
}

export type RecordsTarget = {
  user_id: number
  username: string
}

type RecordsDialogProps = {
  target: RecordsTarget | null
  onOpenChange: (open: boolean) => void
  canDisposal: boolean
  onDisposal: (row: CreditRecordRow, target: RecordsTarget) => void
}

const recordTypes: CreditRecordType[] = [
  'credit',
  'repayment',
  'settle',
  'disposal',
]

function recordTypeLabel(type: CreditRecordType, t: (key: string) => string): string {
  switch (type) {
    case 'credit':
      return t('Credit Records')
    case 'repayment':
      return t('Repayment Records')
    case 'settle':
      return t('Settlement')
    case 'disposal':
      return t('Disposal')
  }
}

export function RecordsDialog(props: RecordsDialogProps) {
  const { t } = useTranslation()
  const [recordType, setRecordType] = useState<CreditRecordType>('credit')
  const [startMonth, setStartMonth] = useState('')
  const [endMonth, setEndMonth] = useState('')
  const [appliedRange, setAppliedRange] = useState({ start: '', end: '' })
  const [page, setPage] = useState(1)

  useEffect(() => {
    if (props.target) {
      const { start, end } = recentMonthRange()
      setRecordType('credit')
      setStartMonth(start)
      setEndMonth(end)
      setAppliedRange({ start, end })
      setPage(1)
    }
  }, [props.target])

  const targetUserId = props.target?.user_id
  const { data, isLoading } = useQuery({
    queryKey: [
      'credit-records',
      targetUserId,
      recordType,
      appliedRange.start,
      appliedRange.end,
      page,
    ],
    queryFn: () =>
      fetchCreditRecords({
        user_id: targetUserId as number,
        type: recordType,
        start_month: appliedRange.start || undefined,
        end_month: appliedRange.end || undefined,
        page,
        page_size: PAGE_SIZE,
      }),
    enabled: targetUserId !== undefined,
  })

  const rows = data?.rows ?? []
  const total = data?.total ?? 0
  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE))

  const switchType = (next: CreditRecordType) => {
    setRecordType(next)
    setPage(1)
  }

  return (
    <Dialog open={props.target !== null} onOpenChange={props.onOpenChange}>
      <DialogContent className='sm:max-w-5xl'>
        <DialogHeader>
          <DialogTitle>{t('Operation Records')}</DialogTitle>
        </DialogHeader>

        <div className='space-y-4'>
          <div className='flex flex-wrap items-center gap-2'>
            <Input
              type='month'
              className='w-36'
              value={startMonth}
              onChange={(e) => setStartMonth(e.target.value)}
              aria-label={t('Start month')}
            />
            <span className='text-muted-foreground'>-</span>
            <Input
              type='month'
              className='w-36'
              value={endMonth}
              onChange={(e) => setEndMonth(e.target.value)}
              aria-label={t('End month')}
            />
            <Button
              onClick={() => {
                setAppliedRange({ start: startMonth, end: endMonth })
                setPage(1)
              }}
            >
              {t('Query')}
            </Button>
          </div>

          <div className='flex flex-wrap gap-2' role='group' aria-label={t('Record Type')}>
            {recordTypes.map((type) => (
              <Button
                key={type}
                variant={recordType === type ? 'default' : 'outline'}
                size='sm'
                aria-pressed={recordType === type}
                onClick={() => switchType(type)}
              >
                {recordTypeLabel(type, t)}
              </Button>
            ))}
          </div>

          <div className='overflow-x-auto'>
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t('Time')}</TableHead>
                  <TableHead>{t('Type')}</TableHead>
                  {recordType !== 'repayment' && (
                    <TableHead>{t('Business No')}</TableHead>
                  )}
                  <TableHead>{t('Parent Record')}</TableHead>
                  <TableHead className='text-right'>{t('Operation Amount')}</TableHead>
                  <TableHead className='text-right'>{t('Pending Amount')}</TableHead>
                  <TableHead>{t('Remark')}</TableHead>
                  <TableHead>{t('Actions')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {isLoading || rows.length === 0 ? (
                  <TablePlaceholderRows
                    isLoading={isLoading}
                    colSpan={recordType === 'repayment' ? 7 : 8}
                    rowCount={3}
                  />
                ) : (
                  rows.map((row) => (
                    <RecordRow
                      key={row.id}
                      row={row}
                      recordType={recordType}
                      target={props.target}
                      canDisposal={props.canDisposal}
                      onDisposal={props.onDisposal}
                      t={t}
                    />
                  ))
                )}
              </TableBody>
            </Table>
          </div>

          <div className='text-muted-foreground flex items-center justify-end gap-2 text-sm'>
            <span>
              {t('Total')} {total}
            </span>
            <Button
              variant='outline'
              size='sm'
              disabled={page <= 1}
              onClick={() => setPage((value) => Math.max(1, value - 1))}
            >
              {t('Previous')}
            </Button>
            <span className='tabular-nums'>
              {page} / {totalPages}
            </span>
            <Button
              variant='outline'
              size='sm'
              disabled={page >= totalPages}
              onClick={() => setPage((value) => Math.min(totalPages, value + 1))}
            >
              {t('Next')}
            </Button>
          </div>
        </div>

        <DialogFooter>
          <Button variant='outline' onClick={() => props.onOpenChange(false)}>
            {t('Close')}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

function RecordRow({
  row,
  recordType,
  target,
  canDisposal,
  onDisposal,
  t,
}: {
  row: CreditRecordRow
  recordType: CreditRecordType
  target: RecordsTarget | null
  canDisposal: boolean
  onDisposal: (row: CreditRecordRow, target: RecordsTarget) => void
  t: (key: string) => string
}) {
  const isRepayment = recordType === 'repayment' && row.type === 2
  const pendingTolerance = 1e-6
  const hasPending = row.pending_amount > pendingTolerance
  const hasResidual = isRepayment && row.pending_amount > 0 && !hasPending
  const appliedAmount = row.applied_amount ?? row.amount
  const fullyRepaid = isRepayment && !hasResidual && !hasPending && appliedAmount > 0
  const hasBusinessNo = row.business_no !== null
  const canStartDisposal =
    isRepayment && canDisposal && target !== null && hasPending && hasBusinessNo
  let pendingLabel = '-'
  if (isRepayment) {
    if (hasPending) {
      pendingLabel = row.pending_amount.toFixed(2)
    } else if (hasResidual) {
      pendingLabel = '0.00'
    } else if (fullyRepaid) {
      pendingLabel = t('Fully repaid')
    }
  }
  return (
    <TableRow>
      <TableCell>{dayjs.unix(row.created_at).format('YYYY-MM-DD HH:mm:ss')}</TableCell>
      <TableCell>
        {row.type === 1 && t('Credit')}
        {row.type === 2 && t('Repayment')}
        {row.type === 3 && t('Settlement')}
        {row.type === 4 && t('Disposal')}
      </TableCell>
      {recordType !== 'repayment' && (
        <TableCell className='max-w-48 truncate'>
          {row.business_no ?? '-'}
          {row.type === 3 && row.settle_key !== null
            ? ` (${t('Settlement')})`
            : ''}
        </TableCell>
      )}
      <TableCell>
        {row.type === 4 && row.parent_id > 0 ? row.parent_id : '-'}
      </TableCell>
      <TableCell className='text-right tabular-nums'>
        {row.amount.toFixed(2)}
      </TableCell>
      <TableCell className='text-right tabular-nums'>
        {pendingLabel}
      </TableCell>
      <TableCell className='max-w-56 truncate'>
        {row.type === 4 && row.method ? `${row.method}: ` : ''}
        {row.remark || '-'}
      </TableCell>
      <TableCell>
        {canStartDisposal && target && (
          <Button
            variant='link'
            size='sm'
            className='h-auto p-0'
            onClick={() => onDisposal(row, target)}
          >
            {t('Disposal')}
          </Button>
        )}
        {isRepayment && fullyRepaid && (
          <span className='text-muted-foreground text-xs'>
            {t('Fully repaid')}
          </span>
        )}
      </TableCell>
    </TableRow>
  )
}
