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
import { toast } from 'sonner'
import { useStatus } from '@/hooks/use-status'
import { getCurrencyDisplay, getCurrencyLabel } from '@/lib/currency'
import { formatQuota, parseQuotaFromDollars } from '@/lib/format'
import { cn } from '@/lib/utils'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import { adjustUserQuota } from '../api'
import { getCreditMutationErrorMessage } from '@/features/dashboard/components/credit-stats/lib/credit-mutation-error'
import type {
  ManageUserQuotaPayload,
  QuotaAdjustMode,
  QuotaType,
} from '../types'

const RATIO_MIN = 0.1
const RATIO_MAX = 100
const QUOTA_PER_USD = 500_000 // 与后端 common.QuotaPerUnit 对齐，仅用于预览展示
const REMARK_MAX_LEN = 500

// eslint-disable-next-line react-refresh/only-export-components
export function creditReverseQuota(
  amount: number,
  ratio: number,
  price: number
): number {
  if (
    !Number.isFinite(amount) ||
    !Number.isFinite(ratio) ||
    !Number.isFinite(price) ||
    ratio <= 0 ||
    price <= 0
  ) {
    return 0
  }
  return Math.round((amount / ratio / price) * QUOTA_PER_USD)
}

// TOKENS 模式按 token 原值反算人民币金额：round(T × 分组比例 × price ÷ 500000)。
// 取整为 0 元时不能提交，由调用处做字段级拦截（不自动放大金额）。
function tokenReverseAmount(tokens: number, ratio: number, price: number): number {
  if (
    !Number.isFinite(tokens) ||
    tokens <= 0 ||
    !Number.isFinite(price) ||
    price <= 0
  ) {
    return 0
  }
  const safeRatio = Number.isFinite(ratio) && ratio > 0 ? ratio : 1
  return Math.round((tokens * safeRatio * price) / QUOTA_PER_USD)
}

interface UserQuotaDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  userId: number
  currentQuota: number
  /** 用户所在分组的充值比例，来自 GET /api/user/:id 的 topup_group_ratio */
  topupGroupRatio?: number
  onSuccess: () => void
}

export function UserQuotaDialog(props: UserQuotaDialogProps) {
  const { t } = useTranslation()
  const { status } = useStatus()
  const [mode, setMode] = useState<QuotaAdjustMode>('add')
  const [amount, setAmount] = useState('') // subtract / override 用
  const [quotaType, setQuotaType] = useState<QuotaType>('充值')
  const [rechargeAmount, setRechargeAmount] = useState('') // add 模式：USD
  const [ratio, setRatio] = useState('1')
  const [remark, setRemark] = useState('')
  const [loading, setLoading] = useState(false)

  const { meta: currencyMeta } = getCurrencyDisplay()
  const currencyLabel = getCurrencyLabel()
  const tokensOnly = currencyMeta.kind === 'tokens'
  // R-009 #2：授信冲回（非 TOKENS）固定按人民币输入，与后端元口径一致，不随展示币种变化。
  const isCreditCnyReversal =
    mode === 'subtract' && quotaType === '授信' && !tokensOnly
  // 分组充值比例（来自 GET /api/user/:id 的 topup_group_ratio）；冲回不再接受页面编辑比例，
  // 服务端按原授予额度分摊，这里仅用于 value 预览与 TOKENS 金额反算。
  const groupRatio =
    props.topupGroupRatio && props.topupGroupRatio > 0
      ? props.topupGroupRatio
      : 1
  // 支付网关「价格（本地货币/美元）」，与后端 operation_setting.Price 对齐。
  // 充值类型需要再除以这个价格；赠送类型不受影响。
  const localPrice = Number(status?.price) || 0

  // 弹窗打开 / 切换用户 时，将比例回显为分组充值比例
  useEffect(() => {
    if (props.open) {
      setRatio(String(props.topupGroupRatio ?? 1))
    }
  }, [props.open, props.topupGroupRatio])

  const isGift = quotaType === '赠送'
  const rechargeNum = Number.parseFloat(rechargeAmount) || 0
  const ratioNum = Number.parseFloat(ratio) || 0
  // 赠送：1:1 直接按 USD 计入，不应用比例与价格；
  // 充值：金额 ÷ 比例 ÷ 价格
  let actualUsd = 0
  if (isGift) {
    actualUsd = rechargeNum
  } else if (ratioNum > 0 && localPrice > 0) {
    actualUsd = rechargeNum / ratioNum / localPrice
  }
  // 预览用：把 USD → quota 单位 → 配置的展示单位
  const actualQuotaUnits = Math.round(actualUsd * QUOTA_PER_USD)

  const amountValue = Number.parseFloat(amount) || 0
  // TOKENS 模式下输入单位就是 token（即 quota 原值），不能再当人民币金额换算。
  const tokenQuotaValue = Math.round(Math.abs(amountValue))
  let subtractQuotaValue: number
  if (quotaType === '授信' && tokensOnly) {
    subtractQuotaValue = tokenQuotaValue
  } else if (quotaType === '授信') {
    subtractQuotaValue = creditReverseQuota(
      Math.abs(amountValue),
      groupRatio,
      localPrice
    )
  } else {
    subtractQuotaValue = parseQuotaFromDollars(Math.abs(amountValue))
  }
  const overrideQuotaValue = parseQuotaFromDollars(amountValue)
  // TOKENS 模式减少+授信：金额元仅作兼容字段按 round(T×分组比例×price÷500000) 计算；
  // R-007 A1：实际扣减以 quota_delta_target（token 数）为准，由后端按原授予基线分摊，不再按元取整拦截。
  const tokenReverseYuan =
    quotaType === '授信' && tokensOnly
      ? tokenReverseAmount(tokenQuotaValue, groupRatio, localPrice)
      : 0

  const getPreviewText = () => {
    const current = props.currentQuota
    switch (mode) {
      case 'add':
        return `${t('Current quota')}: ${formatQuota(current)}  +${formatQuota(actualQuotaUnits)} = ${formatQuota(current + actualQuotaUnits)}`
      case 'subtract':
        return `${t('Current quota')}: ${formatQuota(current)}  -${formatQuota(subtractQuotaValue)} = ${formatQuota(current - subtractQuotaValue)} `
      case 'override':
        return `${t('Current quota')}: ${formatQuota(current)} → ${formatQuota(overrideQuotaValue)}`
      default:
        return ''
    }
  }

  const resetForm = () => {
    setAmount('')
    setRechargeAmount('')
    setQuotaType('充值')
    setRatio(String(props.topupGroupRatio ?? 1))
    setRemark('')
    setMode('add')
  }

  const handleConfirm = async () => {
    setLoading(true)
    try {
      const trimmedRemark = remark.trim().slice(0, REMARK_MAX_LEN)
      let payload: ManageUserQuotaPayload
      if (mode === 'add') {
        if (rechargeNum <= 0) {
          toast.error(t('Please enter recharge amount'))
          return
        }
        if (!isGift && (ratioNum < RATIO_MIN || ratioNum > RATIO_MAX)) {
          toast.error(
            t('Ratio must be between {{min}} and {{max}}', {
              min: RATIO_MIN,
              max: RATIO_MAX,
            })
          )
          return
        }
        if (!isGift && localPrice <= 0) {
          toast.error(
            t(
              'Payment gateway price (local currency / USD) is not configured. Please set it in System Settings → Billing & Payment → Payment Gateway.'
            )
          )
          return
        }
        payload = {
          id: props.userId,
          action: 'add_quota',
          mode: 'add',
          quota_type: quotaType,
          recharge_amount: rechargeNum,
          ratio: isGift ? 1 : ratioNum,
          remark: trimmedRemark || undefined,
        }
      } else {
        if (!amount) return
        const value =
          mode === 'override' ? overrideQuotaValue : subtractQuotaValue
        // R-006 #5：授信冲回以回款金额（元 / token）为门槛，预览 value 舍入为 0 不拦截
        // （服务端按原授予额度分摊兜底）；非授信与 override 保持原 value 门槛。
        if (mode === 'subtract' && quotaType === '授信') {
          const refundAmount = tokensOnly
            ? tokenQuotaValue
            : Math.abs(amountValue)
          if (!Number.isFinite(refundAmount) || refundAmount <= 0) return
        } else if (mode !== 'override' && value <= 0) {
          return
        }
        payload = {
          id: props.userId,
          action: 'add_quota',
          mode,
          value,
          remark: trimmedRemark || undefined,
        }
        // 减少模式登记来源类型：后端据此在 logs 写一条金额为负的记录，
        // 让「充值 / 赠送 / 授信」各口径的合计自动变成净额（加的 - 减的）。
        // 授信冲回由服务端按原授予额度分摊：金额（元）是权威，value 仅作预览，
        // 不再发送 ratio。
        if (mode === 'subtract') {
          payload.quota_type = quotaType
          if (quotaType === '授信' && tokensOnly) {
            // R-007 A1：TOKENS 以 token 数（授予额度）为权威，由后端按原授予基线计算实际扣减；
            // recharge_amount 仅作向下兼容的预览近似，服务端在 target 路径不再依赖它。
            payload.quota_delta_target = tokenQuotaValue
            payload.recharge_amount = tokenReverseYuan
          } else {
            payload.recharge_amount = Math.abs(amountValue)
          }
        }
      }

      const result = await adjustUserQuota(payload)
      if (result.success) {
        // R-008 F：授信冲回成功展示服务端实际扣减；响应缺字段时回退通用成功文案。
        const appliedQuota = result.data?.applied_quota
        const appliedAmount = result.data?.applied_amount
        if (
          mode === 'subtract' &&
          quotaType === '授信' &&
          typeof appliedQuota === 'number' &&
          typeof appliedAmount === 'number'
        ) {
          toast.success(
            t('Credit reversal succeeded: {{quota}} quota ({{amount}})', {
              quota: appliedQuota.toLocaleString('en-US'),
              // R-010 #2：applied_amount 恒为人民币元，固定按 CNY 展示，不随展示币种改符号。
              amount: `¥${appliedAmount.toFixed(2)}`,
            })
          )
        } else {
          toast.success(t('Quota adjusted successfully'))
        }
        resetForm()
        props.onOpenChange(false)
        props.onSuccess()
      } else {
        toast.error(result.message || t('Failed to adjust quota'))
      }
    } catch (e: unknown) {
      // R-007 B6：全局拦截器已对 adjustUserQuota 静默，这里按错误码映射（9 码）统一提示一次，
      // 未知码回退服务端 message，再回退通用文案。
      toast.error(getCreditMutationErrorMessage(e, 'Failed to adjust quota', t))
    } finally {
      setLoading(false)
    }
  }

  const handleCancel = () => {
    resetForm()
    props.onOpenChange(false)
  }

  let amountPlaceholder = t('Enter amount in {{currency}}', {
    currency: currencyLabel,
  })
  if (tokensOnly) {
    amountPlaceholder = t('Enter amount in tokens')
  } else if (isCreditCnyReversal) {
    amountPlaceholder = t('Enter amount in {{currency}}', { currency: 'CNY' })
  }

  const getModeLabel = (modeOption: QuotaAdjustMode) => {
    if (modeOption === 'add') return t('Add')
    if (modeOption === 'subtract') return t('Subtract')
    return t('Override')
  }

  // 「授信」的换算规则与「充值」一致，仅在日志与报表中作为独立来源区分。
  const quotaTypeLabels: Record<QuotaType, string> = {
    充值: t('Recharge'),
    赠送: t('Gift'),
    授信: t('Credit'),
  }

  return (
    <Dialog open={props.open} onOpenChange={props.onOpenChange}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{t('Adjust Quota')}</DialogTitle>
          <DialogDescription>
            {t('Select an operation mode and enter the amount')}
          </DialogDescription>
        </DialogHeader>
        <div className='space-y-4'>
          <div className='text-muted-foreground text-sm'>
            {getPreviewText()}
          </div>
          {mode === 'subtract' && quotaType === '授信' && !tokensOnly && (
            <div className='text-muted-foreground text-xs'>
              {t(
                'Estimated: based on the original credit grant; the actual deduction is shown after submission'
              )}
            </div>
          )}

          <div className='space-y-2'>
            <Label>{t('Mode')}</Label>
            <div className='flex gap-1'>
              {(['add', 'subtract', 'override'] as const).map((m) => (
                <Button
                  key={m}
                  type='button'
                  variant='outline'
                  size='sm'
                  className={cn(
                    mode === m &&
                      'bg-primary text-primary-foreground hover:bg-primary/90 hover:text-primary-foreground'
                  )}
                  onClick={() => {
                    setMode(m)
                    setAmount('')
                    setRechargeAmount('')
                  }}
                >
                  {getModeLabel(m)}
                </Button>
              ))}
            </div>
          </div>

          {mode !== 'override' && (
            <div className='space-y-2'>
              <Label>{t('Type')}</Label>
              <div className='flex gap-1'>
                {(['充值', '赠送', '授信'] as const).map((q) => (
                  <Button
                    key={q}
                    type='button'
                    variant='outline'
                    size='sm'
                    className={cn(
                      quotaType === q &&
                        'bg-primary text-primary-foreground hover:bg-primary/90 hover:text-primary-foreground'
                    )}
                    onClick={() => setQuotaType(q)}
                  >
                    {quotaTypeLabels[q]}
                  </Button>
                ))}
              </div>
            </div>
          )}

          {mode === 'add' ? (
            <>
              <div className='space-y-2'>
                <Label>{t('Recharge Amount (USD)')}</Label>
                <Input
                  type='number'
                  step={0.01}
                  min={0}
                  placeholder={t('Enter recharge amount in USD')}
                  value={rechargeAmount}
                  onChange={(e) => setRechargeAmount(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') handleConfirm()
                  }}
                />
              </div>

              {!isGift && (
                <div className='space-y-2'>
                  <Label>{t('Recharge ratio')}</Label>
                  <Input
                    type='number'
                    step={0.01}
                    min={RATIO_MIN}
                    max={RATIO_MAX}
                    placeholder={t('Default from user group ratio')}
                    value={ratio}
                    onChange={(e) => setRatio(e.target.value)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') handleConfirm()
                    }}
                  />
                </div>
              )}

              <div className='text-muted-foreground text-sm'>
                {isGift ? (
                  <>
                    {t('Actual credit')} = {t('Recharge Amount')} ={' '}
                    <span className='text-foreground font-medium'>
                      {actualUsd.toFixed(4)} USD
                    </span>
                  </>
                ) : (
                  <>
                    {t('Actual credit')} = {t('Recharge Amount')} ÷{' '}
                    {t('Recharge ratio')} ÷ {t('Price (local currency / USD)')}{' '}
                    ({localPrice || '-'}) ={' '}
                    <span className='text-foreground font-medium'>
                      {actualUsd.toFixed(4)} USD
                    </span>
                  </>
                )}
              </div>
            </>
          ) : (
            <div className='space-y-2'>
              <Label>
                {isCreditCnyReversal ? (
                  t('Amount (CNY)')
                ) : (
                  <>
                    {t('Amount')} ({currencyLabel})
                  </>
                )}
              </Label>
              <Input
                type='number'
                step={tokensOnly ? 1 : 0.000001}
                min={mode === 'override' ? undefined : 0}
                placeholder={amountPlaceholder}
                value={amount}
                onChange={(e) => setAmount(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') handleConfirm()
                }}
              />
            </div>
          )}

          <div className='space-y-2'>
            <Label>{t('Remark')}</Label>
            <Textarea
              rows={2}
              maxLength={REMARK_MAX_LEN}
              placeholder={t(
                'Optional note for this adjustment (visible to admins in record details)'
              )}
              value={remark}
              onChange={(e) => setRemark(e.target.value)}
            />
          </div>
        </div>
        <DialogFooter>
          <Button variant='outline' onClick={handleCancel}>
            {t('Cancel')}
          </Button>
          <Button onClick={handleConfirm} disabled={loading}>
            {loading ? t('Processing...') : t('Confirm')}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
