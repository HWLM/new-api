import { z } from 'zod'

const businessNoSchema = z
  .string()
  .trim()
  .min(1, 'Business No is required')
  .refine((value) => [...value].length <= 64, 'Business No must be 64 characters or fewer')

const amountSchema = z
  .string()
  .trim()
  .min(1, 'Please enter amount')
  .refine((value) => {
    const amount = Number(value)
    return Number.isFinite(amount) && amount > 0 && amount <= 1e9
  }, 'Please enter a valid amount')

export const repaymentFormSchema = z.object({
  amount: amountSchema,
  remark: z.string(),
})

export const disposalFormSchema = z.object({
  business_no: businessNoSchema,
  disposal_no: z
    .string()
    .trim()
    .min(1, 'Disposal Voucher No is required')
    .refine(
      (value) => [...value].length <= 64,
      'Disposal Voucher No must be 64 characters or fewer'
    ),
  amount: amountSchema,
  method: z.string(),
  remark: z.string(),
})

export type RepaymentFormValues = z.infer<typeof repaymentFormSchema>
export type DisposalFormValues = z.infer<typeof disposalFormSchema>
