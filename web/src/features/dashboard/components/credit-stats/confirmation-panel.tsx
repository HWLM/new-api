/*
Copyright (C) 2023-2026 QuantumNous

For commercial licensing, please contact support@quantumnous.com
*/
import { useEffect, useMemo, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import {
  confirmCreditConfirmation,
  enableCreditConfirmation,
  fetchCreditConfirmation,
  freezeCreditConfirmation,
} from './api'
import {
  CreditMutationError,
  getCreditMutationErrorMessage,
} from './lib/credit-mutation-error'
import type { CreditConfirmationRow } from './types'

type ConfirmationPanelProps = {
  canEdit: boolean
  onClose: () => void
}

export function ConfirmationPanel(props: ConfirmationPanelProps) {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const [selectedIds, setSelectedIds] = useState<number[]>([])
  const [frozen, setFrozen] = useState(false)
  const query = useQuery({
    queryKey: ['credit-confirmation'],
    queryFn: fetchCreditConfirmation,
  })

  useEffect(() => {
    if (query.data?.frozen !== undefined) {
      setFrozen(query.data.frozen)
    } else if (query.data?.enabled !== undefined) {
      setFrozen(!query.data.enabled)
    }
  }, [query.data?.enabled, query.data?.frozen])

  const refresh = () => {
    setSelectedIds([])
    queryClient.invalidateQueries({ queryKey: ['credit-confirmation'] })
    queryClient.invalidateQueries({ queryKey: ['credit-summary'] })
    queryClient.invalidateQueries({ queryKey: ['credit-details-summary'] })
  }

  const showError = (error: unknown) => {
    if (
      error instanceof CreditMutationError &&
      (error.code === 'CREDIT_CONFIRMATION_VERSION_CONFLICT' ||
        error.code === 'CREDIT_CONFIRMATION_ENABLED')
    ) {
      // R-010 #5：状态已变化（版本冲突或另一会话已启用）→ 刷新并重置冻结态/勾选。
      setFrozen(false)
      refresh()
    }
    toast.error(
      getCreditMutationErrorMessage(error, 'Confirmation operation failed', t)
    )
  }

  const freezeMutation = useMutation({
    mutationFn: freezeCreditConfirmation,
    meta: { skipGlobalError: true },
    onSuccess: () => {
      setFrozen(true)
      toast.success(t('Credit history frozen'))
      refresh()
    },
    onError: showError,
  })
  const confirmMutation = useMutation({
    mutationFn: confirmCreditConfirmation,
    meta: { skipGlobalError: true },
    onSuccess: () => {
      toast.success(t('Selected credit history confirmed'))
      refresh()
    },
    onError: showError,
  })
  const enableMutation = useMutation({
    mutationFn: enableCreditConfirmation,
    meta: { skipGlobalError: true },
    onSuccess: () => {
      setFrozen(false)
      toast.success(t('Credit confirmation enabled'))
      refresh()
    },
    onError: showError,
  })

  const selectableRows = useMemo(
    () =>
      (query.data?.rows ?? []).filter((row) => !row.disputed && !row.confirmed),
    [query.data?.rows]
  )
  const selectedUserIds = selectableRows
    .filter((row) => selectedIds.includes(row.user_id))
    .map((row) => row.user_id)
  const allSelected =
    selectableRows.length > 0 &&
    selectableRows.every((row) => selectedIds.includes(row.user_id))
  const hasPendingNonDisputedRows = (query.data?.rows ?? []).some(
    (row) => !row.confirmed && !row.disputed
  )
  const busy =
    freezeMutation.isPending || confirmMutation.isPending || enableMutation.isPending

  const toggleRow = (row: CreditConfirmationRow) => {
    if (!props.canEdit || row.disputed || row.confirmed) return
    setSelectedIds((current) =>
      current.includes(row.user_id)
        ? current.filter((id) => id !== row.user_id)
        : [...current, row.user_id]
    )
  }

  const toggleAll = () => {
    if (!props.canEdit) return
    setSelectedIds(allSelected ? [] : selectableRows.map((row) => row.user_id))
  }

  const handleConfirm = () => {
    if (!props.canEdit || !frozen || busy || !query.data || selectedUserIds.length === 0) return
    confirmMutation.mutate({ version: query.data.version, user_ids: selectedUserIds })
  }

  return (
    <Card>
      <CardHeader className='flex flex-row items-center justify-between space-y-0'>
        <div>
          <CardTitle className='text-base'>{t('Credit Confirmation')}</CardTitle>
          <p className='text-muted-foreground text-xs'>
            {t('Version')}: {query.data?.version.count ?? 0} / {query.data?.version.max_id ?? 0}
          </p>
        </div>
        <Button variant='ghost' size='sm' onClick={props.onClose}>
          {t('Close')}
        </Button>
      </CardHeader>
      <CardContent className='space-y-4'>
        {!props.canEdit && (
          <p className='text-muted-foreground text-sm'>
            {t('You do not have permission to edit credit confirmation')}
          </p>
        )}
        {query.isLoading && (
          <p className='text-muted-foreground text-sm'>{t('Loading')}</p>
        )}
        {query.isError && (
          <p className='text-destructive text-sm'>{t('Failed to load credit confirmation')}</p>
        )}
        {query.data && !query.isLoading && !query.isError && query.data.rows.length === 0 && (
          <p className='text-muted-foreground text-sm'>{t('No data available')}</p>
        )}
        {query.data && !query.isLoading && !query.isError && query.data.rows.length > 0 && (
          <div className='overflow-x-auto'>
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>
                    <input
                      type='checkbox'
                      aria-label={t('Select all customers')}
                      checked={allSelected}
                      disabled={!props.canEdit || selectableRows.length === 0}
                      onChange={toggleAll}
                    />
                  </TableHead>
                  <TableHead>{t('User ID')}</TableHead>
                  <TableHead className='text-right'>{t('Total Credit')}</TableHead>
                  <TableHead className='text-right'>{t('Total Repayment')}</TableHead>
                  <TableHead className='text-right'>{t('Outstanding')}</TableHead>
                  <TableHead className='text-right'>{t('Excess')}</TableHead>
                  <TableHead>{t('Status')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {(query.data?.rows ?? []).map((row) => (
                  <TableRow key={row.user_id}>
                    <TableCell>
                      <input
                        type='checkbox'
                        aria-label={`${t('Select customer')} ${row.user_id}`}
                        checked={selectedUserIds.includes(row.user_id)}
                        disabled={!props.canEdit || row.disputed || row.confirmed}
                        onChange={() => toggleRow(row)}
                      />
                    </TableCell>
                    <TableCell>{row.user_id}</TableCell>
                    <TableCell className='text-right'>{row.total_credit.toFixed(2)}</TableCell>
                    <TableCell className='text-right'>{row.total_repayment.toFixed(2)}</TableCell>
                    <TableCell className='text-right'>{row.outstanding.toFixed(2)}</TableCell>
                    <TableCell className='text-right'>{row.excess.toFixed(2)}</TableCell>
                    <TableCell>
                      {row.disputed && (
                        <div className='flex flex-col items-start gap-1'>
                          <Badge variant='destructive'>{t('Disputed')}</Badge>
                          <span className='text-muted-foreground text-xs'>
                            {t('Disputed customers cannot be batch-confirmed')}
                          </span>
                        </div>
                      )}
                      {row.confirmed && <Badge>{t('Confirmed')}</Badge>}
                      {!row.confirmed && !row.disputed && (
                        <Badge variant='outline'>{t('Pending')}</Badge>
                      )}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
        <div className='flex flex-wrap gap-2'>
          <Button disabled={!props.canEdit || busy} onClick={() => freezeMutation.mutate()}>
            {t('Freeze credit writes')}
          </Button>
          <Button
            disabled={!props.canEdit || !frozen || busy || query.isFetching || selectedUserIds.length === 0}
            title={!frozen ? t('Freeze credit writes') : undefined}
            onClick={handleConfirm}
          >
            {t('Confirm selected customers')}
          </Button>
          <Button
            variant='outline'
            disabled={
              !props.canEdit ||
              busy ||
              !frozen ||
              hasPendingNonDisputedRows
            }
            onClick={() => enableMutation.mutate()}
          >
            {t('Enable credit rounds')}
          </Button>
        </div>
      </CardContent>
    </Card>
  )
}
