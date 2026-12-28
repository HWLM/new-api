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
import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'
import { ConfirmDialog } from '@/components/confirm-dialog'
import { Button } from '@/components/ui/button'

import {
  fetchCreditV5MutationFreeze,
  setCreditV5MutationFreeze,
} from './api'

const MUTATION_FREEZE_QUERY_KEY = ['credit-v5-mutation-freeze']

// 授信 v5 迁移期间的“授信写开关”：打开后管理员不能新增/冲回授信、
// 回款、处置、补录；关闭后恢复。普通客户请求不受影响。
export function CreditV5MutationFreezeControl() {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const [confirmOpen, setConfirmOpen] = useState(false)

  const freezeQuery = useQuery({
    queryKey: MUTATION_FREEZE_QUERY_KEY,
    queryFn: fetchCreditV5MutationFreeze,
  })
  const frozen = freezeQuery.data?.frozen ?? false

  const freezeMutation = useMutation({
    mutationFn: setCreditV5MutationFreeze,
    onSuccess: (data) => {
      queryClient.setQueryData(MUTATION_FREEZE_QUERY_KEY, data)
      toast.success(t('Credit write freeze status updated'))
    },
    onError: () => {
      toast.error(t('Failed to update credit write freeze status'))
    },
  })

  if (!freezeQuery.data) {
    return null
  }

  const handleConfirm = () => {
    freezeMutation.mutate(!frozen, {
      onSuccess: () => setConfirmOpen(false),
    })
  }

  return (
    <>
      <Button
        variant={frozen ? 'destructive' : 'outline'}
        size='sm'
        onClick={() => setConfirmOpen(true)}
      >
        {frozen
          ? t('Unfreeze Credit Writes')
          : t('Freeze Credit Writes')}
      </Button>
      <ConfirmDialog
        open={confirmOpen}
        onOpenChange={setConfirmOpen}
        title={
          frozen
            ? t('Unfreeze credit writes?')
            : t('Freeze credit writes?')
        }
        desc={
          frozen
            ? t(
                'After unfreezing, admins can add or reverse credit, record repayments, dispose of overpayments, and add historical records again.'
              )
            : t(
                'While frozen, admins cannot add or reverse credit, record repayments, dispose of overpayments, or add historical records. Customer requests are unaffected. This freeze is not lifted automatically.'
              )
        }
        confirmText={
          frozen ? t('Unfreeze Credit Writes') : t('Freeze Credit Writes')
        }
        destructive={!frozen}
        isLoading={freezeMutation.isPending}
        handleConfirm={handleConfirm}
      />
    </>
  )
}
