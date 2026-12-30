/*
Copyright (C) 2023-2026 QuantumNous

For commercial licensing, please contact support@quantumnous.com
*/
import { useEffect } from 'react'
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
import { createCreditDisposal } from './api'
import { getCreditMutationErrorMessage } from './lib/credit-mutation-error'
import {
  disposalFormSchema,
  type DisposalFormValues,
} from './lib/repayment-schema'

export type DisposalTarget = {
  user_id: number
  username: string
  business_no: string
  pending_amount: number
}

export function DisposalDialog({
  target,
  onOpenChange,
  onSuccess,
}: {
  target: DisposalTarget | null
  onOpenChange: (open: boolean) => void
  onSuccess: () => void
}) {
  const { t } = useTranslation()
  const form = useForm<DisposalFormValues>({
    resolver: zodResolver(disposalFormSchema),
    defaultValues: {
      business_no: '',
      disposal_no: '',
      amount: '',
      method: '',
      remark: '',
    },
  })

  const resetForm = form.reset

  useEffect(() => {
    if (target) {
      resetForm({
        business_no: target.business_no,
        disposal_no: '',
        amount: '',
        method: '',
        remark: '',
      })
    }
  }, [resetForm, target])

  const submit = async (values: DisposalFormValues) => {
    if (!target) return
    try {
      await createCreditDisposal({
        user_id: target.user_id,
        business_no: target.business_no,
        disposal_no: values.disposal_no.trim(),
        amount: Number(values.amount),
        method: values.method.trim() || undefined,
        remark: values.remark.trim() || undefined,
      })
      toast.success(t('Disposal recorded successfully'))
      onSuccess()
      onOpenChange(false)
    } catch (error) {
      toast.error(
        getCreditMutationErrorMessage(error, 'Failed to record disposal', t)
      )
    }
  }

  return (
    <Dialog open={target !== null} onOpenChange={onOpenChange}>
      <DialogContent className='sm:max-w-md'>
        <DialogHeader>
          <DialogTitle>{t('Disposal')}</DialogTitle>
        </DialogHeader>

        <form onSubmit={form.handleSubmit(submit)} className='space-y-4'>
          <div className='space-y-2 text-sm'>
            <div>
              <span className='text-muted-foreground'>{t('User')}: </span>
              {target?.username ?? ''}
            </div>
            <div>
              <span className='text-muted-foreground'>{t('Pending Amount')}: </span>
              <span className='tabular-nums'>
                {(target?.pending_amount ?? 0).toFixed(2)}
              </span>
            </div>
          </div>

          <FieldGroup className='gap-3'>
            <Field data-invalid={Boolean(form.formState.errors.disposal_no)}>
              <FieldLabel htmlFor='disposal-no'>
                <span className='text-destructive'>*</span>
                {t('Disposal Voucher No')}
              </FieldLabel>
              <Input
                id='disposal-no'
                autoComplete='off'
                aria-invalid={Boolean(form.formState.errors.disposal_no)}
                {...form.register('disposal_no')}
              />
              <FieldError>
                {form.formState.errors.disposal_no?.message
                  ? t(form.formState.errors.disposal_no.message)
                  : undefined}
              </FieldError>
            </Field>

            <Field data-invalid={Boolean(form.formState.errors.amount)}>
              <FieldLabel htmlFor='disposal-amount'>
                <span className='text-destructive'>*</span>
                {t('Disposal Amount')}
              </FieldLabel>
              <Input
                id='disposal-amount'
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
              <FieldLabel htmlFor='disposal-method'>{t('Disposal Method')}</FieldLabel>
              <Input id='disposal-method' {...form.register('method')} />
            </Field>

            <Field>
              <FieldLabel htmlFor='disposal-remark'>{t('Remark')}</FieldLabel>
              <Textarea id='disposal-remark' rows={3} {...form.register('remark')} />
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
