/*
Copyright (C) 2023-2026 QuantumNous

For commercial licensing, please contact support@quantumnous.com
*/
import { useEffect, useState } from 'react'
import { zodResolver } from '@hookform/resolvers/zod'
import { useForm } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Field, FieldError, FieldGroup, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import { createCreditRepayment } from './api'
import { getCreditMutationErrorMessage } from './lib/credit-mutation-error'
import { newRepaymentKey } from './lib/repayment-key'
import {
  repaymentFormSchema,
  type RepaymentFormValues,
} from './lib/repayment-schema'

export type RepaymentTarget = {
  user_id: number
  username: string
  display_name: string
  outstanding: number
}

export function RepaymentDialog({
  target,
  onOpenChange,
  onSuccess,
}: {
  target: RepaymentTarget | null
  onOpenChange: (open: boolean) => void
  onSuccess: () => void
}) {
  const { t } = useTranslation()
  const [repaymentKey, setRepaymentKey] = useState(() => newRepaymentKey())
  const form = useForm<RepaymentFormValues>({
    resolver: zodResolver(repaymentFormSchema),
    defaultValues: { amount: '', remark: '' },
  })

  const resetForm = form.reset

  useEffect(() => {
    if (target) {
      resetForm({ amount: '', remark: '' })
      setRepaymentKey(newRepaymentKey())
    }
  }, [resetForm, target])

  const submit = async (values: RepaymentFormValues) => {
    if (!target) return
    try {
      await createCreditRepayment({
        user_id: target.user_id,
        business_no: repaymentKey,
        amount: Number(values.amount),
        remark: values.remark.trim(),
      })
      toast.success(t('Repayment recorded successfully'))
      onSuccess()
      onOpenChange(false)
    } catch (error) {
      toast.error(
        getCreditMutationErrorMessage(error, 'Failed to record repayment', t)
      )
    }
  }

  let userLabel = ''
  if (target) {
    userLabel = target.display_name
      ? `${target.username}（${target.display_name}）`
      : target.username
  }

  return (
    <Dialog open={target !== null} onOpenChange={onOpenChange}>
      <DialogContent className='sm:max-w-md'>
        <DialogHeader>
          <DialogTitle>{t('Repayment')}</DialogTitle>
        </DialogHeader>

        <form onSubmit={form.handleSubmit(submit)} className='space-y-4'>
          <div className='space-y-2 text-sm'>
            <div>
              <span className='text-muted-foreground'>{t('User')}: </span>
              {userLabel}
            </div>
            <div>
              <span className='text-muted-foreground'>
                {t('Outstanding Credit')}:{' '}
              </span>
              <span className='tabular-nums'>
                {(target?.outstanding ?? 0).toFixed(2)}
              </span>
            </div>
          </div>

          <FieldGroup className='gap-3'>
            <Field data-invalid={Boolean(form.formState.errors.amount)}>
              <FieldLabel htmlFor='repayment-amount'>
                <span className='text-destructive'>*</span>
                {t('Repayment Amount')}
              </FieldLabel>
              <Input
                id='repayment-amount'
                type='number'
                min='0'
                step='0.01'
                aria-invalid={Boolean(form.formState.errors.amount)}
                {...form.register('amount')}
              />
              <FieldError>
                {form.formState.errors.amount?.message
                  ? t(form.formState.errors.amount.message)
                  : undefined}
              </FieldError>
            </Field>

            <Field>
              <FieldLabel htmlFor='repayment-remark'>{t('Remark')}</FieldLabel>
              <Textarea
                id='repayment-remark'
                rows={3}
                {...form.register('remark')}
              />
            </Field>
          </FieldGroup>

          <DialogFooter>
            <Button
              type='button'
              variant='outline'
              onClick={() => onOpenChange(false)}
              disabled={form.formState.isSubmitting}
            >
              {t('Cancel')}
            </Button>
            <Button type='submit' disabled={form.formState.isSubmitting}>
              {t('Confirm')}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
