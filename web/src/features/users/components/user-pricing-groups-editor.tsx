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
import { useQuery } from '@tanstack/react-query'
import { Info, TriangleAlert } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ConfirmDialog } from '@/components/confirm-dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'

import { isBelowCost } from '../lib/pricing-cost'

import {
  batchCopyUserPricingGroups,
  copyUserPricingGroups,
  getUserGroups,
  getUserPricingGroups,
  updateUserPricingGroups,
  type UserPricingGroupAdminRow,
} from '../api'

type PricingMode = 'fixed' | 'spread'

type DraftRow = {
  groupName: string
  description: string
  defaultRatio: number
  /** 该分组的成本倍率基线；0 表示未配置，不做低于成本标记。 */
  costRatio: number
  visible: boolean
  mode: PricingMode
  ratio: string
  spread: string
  hasAbility: boolean
  status: number
  userSelectable: boolean
  isDefault: boolean
  channelCount: number
  modelCount: number
  /** 后端算好的生效倍率，未编辑时直接展示它，避免前后端公式漂移。 */
  effectiveFromServer: number
  /** 读取时的 mode|ratio|spread，用来判断这一行有没有被改过。 */
  savedKey: string
}

function draftKey(row: Pick<DraftRow, 'mode' | 'ratio' | 'spread'>): string {
  return `${row.mode}|${row.ratio}|${row.spread}`
}

/**
 * 是否「只勾了 auto、没有任何具体分组」。
 *
 * auto 的语义是「在已授权分组里自动选」，本身不是可计费分组：只勾 auto 保存下去，
 * 这个用户就一个可用分组都没有，空令牌请求会直接 403。所以保存前必须拦住。
 */
function hasAutoWithoutConcreteGroup(
  rows: Pick<DraftRow, 'groupName' | 'visible' | 'status'>[]
): boolean {
  // 只看启用行：已停用的分组即使勾着也不会产生授权，拿它当「有具体分组」会漏判。
  const enabled = rows.filter((row) => row.status === 1)
  const autoSelected = enabled.some(
    (row) => row.groupName === 'auto' && row.visible
  )
  if (!autoSelected) return false
  return !enabled.some((row) => row.groupName !== 'auto' && row.visible)
}

/** 整表签名：用来判断是否有未保存的草稿（含可见、默认与倍率）。 */
function rowsSignature(rows: DraftRow[]): string {
  return rows
    .map(
      (row) =>
        `${row.groupName}|${row.visible}|${row.isDefault}|${draftKey(row)}`
    )
    .join(';')
}

const GRID =
  'grid min-w-[520px] grid-cols-[22px_minmax(0,1fr)_52px_104px_92px_56px_22px] items-center gap-2'

/**
 * 分组与授信 v4：按用户配置可见定价分组、倍率模式与默认定价分组。
 *
 * - 固定倍率：设置多少就是多少，不跟随分组基础倍率；
 * - 倍率点差：实际倍率 = 分组基础倍率 + 点差，跟随基础倍率变化；
 * - 展示的“生效”与后端 EffectiveGroupRatio 同源。
 */
export function UserPricingGroupsEditor({
  userId,
  userGroup,
  onDirtyChange,
}: {
  userId: number
  /** 用户已保存的用户分组：后端在多个可见分组且未指定默认时优先用它作默认。 */
  userGroup?: string
  /** 有未保存草稿时为 true：外层抽屉据此在保存 / 关闭前提醒。 */
  onDirtyChange?: (dirty: boolean) => void
}) {
  const { t } = useTranslation()
  const [rows, setRows] = useState<DraftRow[]>([])
  // 最近一次从服务端加载的整表签名，与当前 rows 比较得出是否有草稿。
  const [savedSignature, setSavedSignature] = useState('')
  const [loading, setLoading] = useState(false)
  const [loadError, setLoadError] = useState(false)
  const [reloadToken, setReloadToken] = useState(0)
  const [saving, setSaving] = useState(false)
  // 授权集合版本号（乐观锁）：保存时带回，别人先改过就会被拒绝，不会静默覆盖。
  const [version, setVersion] = useState(0)
  // 全局「允许 0 倍率」开关：未开启时生效倍率为 0 的行会被后端逐行拒绝，
  // 整张表（含其它行的正常修改）一起失败，所以前端先拦。
  const [allowZeroRatio, setAllowZeroRatio] = useState(false)
  // 后端过滤掉的分组数（既未授权给该用户、也不再开放新授权）：只做提示，
  // 否则管理员会以为分组被删了。
  const [hiddenGroupCount, setHiddenGroupCount] = useState(0)
  // 成功加载过授权的用户 id：加载失败时 rows 是空的，
  // 这时的「保存」会整表替换成空，等于清空该用户的全部授权，必须拦住。
  const [loadedUserId, setLoadedUserId] = useState<number | null>(null)
  // 按用户批量套用：从已有用户复制整套授权。
  const [sourceUserId, setSourceUserId] = useState('')
  const [copying, setCopying] = useState(false)
  // 按用户分组批量套用：把本用户的授权套给某个用户分组下的全部用户。
  const [batchGroup, setBatchGroup] = useState('')
  const [batching, setBatching] = useState(false)
  // 复制授权 / 批量套用都会立即覆盖已保存的授权：先在确认框里说明影响再执行。
  // pendingAction 在关闭后保留，确认框退出动画期间文案不会跳成另一种操作。
  const [pendingAction, setPendingAction] = useState<
    { kind: 'copy'; sourceId: number } | { kind: 'batch'; group: string } | null
  >(null)
  const [confirmOpen, setConfirmOpen] = useState(false)
  // 批量套用的目标分组改成下拉选择：自由文本打错一个字就会写到别的分组。
  const { data: userGroupNames = [] } = useQuery({
    queryKey: ['user-group-names'],
    queryFn: getUserGroups,
    staleTime: 5 * 60 * 1000,
  })
  /**
   * 记录最近一次是“键盘输入”的是哪一行：固定倍率输入框为空时，浏览器点步进
   * 按钮会从 0 起算，需要把它修正成从基础倍率（或已保存的固定值）起算。
   */
  const typedRowRef = useRef<string | null>(null)

  const applyRows = (data: UserPricingGroupAdminRow[]) => {
    const next = data.map((row) => {
      const draft = {
        groupName: row.group_name,
        description: row.description,
        defaultRatio: row.default_ratio,
        costRatio: row.cost_ratio,
        visible: row.visible,
        mode: (row.pricing_mode === 'spread'
          ? 'spread'
          : 'fixed') as PricingMode,
        ratio: row.ratio_override === null ? '' : String(row.ratio_override),
        spread: row.ratio_spread === null ? '' : String(row.ratio_spread),
        hasAbility: row.has_ability,
        status: row.status,
        userSelectable: row.user_selectable,
        isDefault: row.is_default,
        channelCount: row.channel_count,
        modelCount: row.model_count,
        effectiveFromServer: row.effective_ratio,
      }
      return { ...draft, savedKey: draftKey(draft) }
    })
    setRows(next)
    setSavedSignature(rowsSignature(next))
  }

  const dirty = rowsSignature(rows) !== savedSignature
  useEffect(() => {
    onDirtyChange?.(dirty)
  }, [dirty, onDirtyChange])
  useEffect(() => () => onDirtyChange?.(false), [onDirtyChange])

  useEffect(() => {
    if (!userId) return
    let cancelled = false
    // 加载态必须在发请求前同步置位，否则会先渲染一次「无数据」的空表。
    // eslint-disable-next-line react/set-state-in-effect
    setLoading(true)
    setLoadError(false)
    void getUserPricingGroups(userId)
      .then((res) => {
        if (!cancelled && res.success) {
          applyRows(res.data ?? [])
          // 初次加载必须把版本号写回状态：否则第一次保存会带着 0 去比较，
          // 只要有并发版本行就必冲突，第二次（冲突后重载）才成功。
          setVersion(res.version ?? 0)
          setAllowZeroRatio(res.allow_zero_ratio === true)
          setHiddenGroupCount(res.hidden_group_count ?? 0)
          setLoadedUserId(userId)
        } else if (!cancelled) {
          setLoadError(true)
        }
      })
      .catch(() => {
        if (!cancelled) {
          setLoadError(true)
          toast.error(t('Failed to load pricing groups'))
        }
      })
      .finally(() => {
        if (!cancelled) setLoading(false)
      })
    return () => {
      cancelled = true
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [userId, reloadToken])

  const update = (index: number, patch: Partial<DraftRow>) => {
    setRows((current) =>
      current.map((row, i) => (i === index ? { ...row, ...patch } : row))
    )
  }

  const toggleVisible = (index: number, checked: boolean) => {
    const patch: Partial<DraftRow> = { visible: checked }
    if (!checked) patch.isDefault = false
    update(index, patch)
  }

  const setDefault = (index: number) => {
    setRows((current) =>
      current.map((row, i) => ({
        ...row,
        isDefault: i === index ? !row.isDefault : false,
      }))
    )
  }

  const effectiveRatio = (row: DraftRow) => {
    if (!row.visible) return null
    // 没改过的行直接用后端算好的生效倍率，避免前后端公式各写一遍。
    if (draftKey(row) === row.savedKey) {
      return row.effectiveFromServer
    }
    if (row.mode === 'spread') {
      const value = row.spread.trim()
      if (value === '') return row.defaultRatio
      const spread = Number(value)
      if (!Number.isFinite(spread)) return null
      return Math.max(0, row.defaultRatio + spread)
    }
    const value = row.ratio.trim()
    if (value === '') return row.defaultRatio
    const ratio = Number(value)
    return Number.isFinite(ratio) ? ratio : null
  }

  const selectAllAvailable = () => {
    // 只勾「可用」的行：没有可用渠道的分组、「自动分组」未启用时勾上，
    // 都会让整表保存被后端拒绝，其它行的修改也一起丢掉。
    setRows((current) =>
      current.map((row) =>
        row.status === 1 && row.userSelectable && row.hasAbility
          ? { ...row, visible: true }
          : row
      )
    )
  }

  const clearAll = () => {
    setRows((current) =>
      current.map((row) =>
        row.status === 1 && row.userSelectable
          ? { ...row, visible: false, isDefault: false }
          : row
      )
    )
  }

  const save = async () => {
    // 没加载成功就保存 = 用空表覆盖已有授权，直接拦住。
    if (loadedUserId !== userId) {
      toast.error(
        t('Pricing groups are not loaded yet; refresh before saving.')
      )
      return
    }
    // auto 只在已授权分组内选，只勾 auto 等于没有可计费分组，保存后这个人什么都用不了。
    if (hasAutoWithoutConcreteGroup(rows)) {
      toast.error(
        t(
          'Select at least one concrete pricing group when auto is selected.'
        )
      )
      return
    }
    for (const row of rows) {
      // 「历史零倍率」豁免只对**没有改过**的行生效：后端也是「与库内已有值完全相同」
      // 才豁免。用 effectiveFromServer 判断会让 0.001 改成 0.00001 这种同样舍入到 0
      // 的编辑蒙混过关，前端放行、后端整表失败。
      const rowUnchanged = draftKey(row) === row.savedKey
      if (row.mode === 'spread') {
        const raw = row.spread.trim()
        if (raw === '') continue
        const spread = Number(raw)
        if (!Number.isFinite(spread)) {
          toast.error(
            t('Spread must be a number: {{group}}', { group: row.groupName })
          )
          return
        }
        if (row.defaultRatio + spread < 0) {
          toast.error(
            t('Spread makes the effective ratio negative: {{group}}', {
              group: row.groupName,
            })
          )
          return
        }
        // 生效倍率为 0 需要管理端先开「允许 0 倍率」，否则后端逐行拒绝、整表失败。
        // 只拦本次新产生的 0：服务端本来就是 0 的历史行必须允许原样保存，
        // 否则关闭开关后连撤销授权、改别的分组都会被这一行卡死。
        const spreadEffective =
          Math.round((row.defaultRatio + spread) * 10000) / 10000
        if (
          !allowZeroRatio &&
          !rowUnchanged &&
          spreadEffective === 0
        ) {
          toast.error(
            t(
              'Enable zero base ratios before saving a base ratio of 0: {{group}}',
              {
                group: row.groupName,
              }
            )
          )
          return
        }
        // 后端按 4 位小数取整后要求落在 [0.01, 100]，这里先拦，避免整表事务被一行带崩。
        if (
          spreadEffective !== 0 &&
          (spreadEffective < 0.01 || spreadEffective > 100)
        ) {
          toast.error(
            t('Effective ratio must be between 0.01 and 100: {{group}}', {
              group: row.groupName,
            })
          )
          return
        }
        continue
      }
      const raw = row.ratio.trim()
      if (raw === '') continue
      const ratio = Number(raw)
      if (!Number.isFinite(ratio) || ratio < 0) {
        toast.error(
          t('Fixed ratio must be 0 or greater: {{group}}', {
            group: row.groupName,
          })
        )
        return
      }
      // 同上：历史零倍率不是本次改出来的，放行，避免整表保存被一行卡住。
      const roundedRatio = Math.round(ratio * 10000) / 10000
      if (!allowZeroRatio && !rowUnchanged && roundedRatio === 0) {
        toast.error(
          t(
            'Enable zero base ratios before saving a base ratio of 0: {{group}}',
            {
              group: row.groupName,
            }
          )
        )
        return
      }
      // 后端按 4 位小数取整后要求落在 [0.01, 100]，这里先拦，避免整表事务被一行带崩。
      if (
        roundedRatio !== 0 &&
        (roundedRatio < 0.01 || roundedRatio > 100)
      ) {
        toast.error(
          t('Effective ratio must be between 0.01 and 100: {{group}}', {
            group: row.groupName,
          })
        )
        return
      }
    }

    // 与后端单默认规则一致：多个可见分组时必须有默认分组；未指定时后端只会
    // 自动选用户自身分组，用户分组不在可见集里就会被拒绝——提前提示。
    const visibleRows = rows.filter((row) => row.visible)
    if (
      visibleRows.length > 1 &&
      !visibleRows.some((row) => row.isDefault) &&
      !visibleRows.some((row) => row.groupName === userGroup)
    ) {
      toast.error(
        t('Select a default pricing group when more than one group is visible')
      )
      return
    }

    setSaving(true)
    try {
      const res = await updateUserPricingGroups(
        userId,
        rows.map((row) => ({
          group_name: row.groupName,
          visible: row.visible,
          pricing_mode: row.mode,
          ratio_override:
            row.mode === 'fixed' && row.ratio.trim() !== ''
              ? Number(row.ratio.trim())
              : null,
          ratio_spread:
            row.mode === 'spread' && row.spread.trim() !== ''
              ? Number(row.spread.trim())
              : null,
          is_default: row.isDefault,
        })),
        version
      )
      if (!res.success) {
        toast.error(res.message || t('Failed to save pricing groups'))
        // 版本冲突说明别人刚改过，拉一次最新数据让用户重新确认。
        if (res.code === 'pricing_group_version_conflict') {
          const latest = await getUserPricingGroups(userId)
          if (latest.success) {
            applyRows(latest.data ?? [])
            setVersion(latest.version ?? 0)
          }
        }
        return
      }
      // 停用分组可以保存（保留历史授权），但不会路由——单独提示。
      const disabledGroups =
        res.data?.disabled_warnings ?? res.disabled_warnings ?? []
      if (disabledGroups.length > 0) {
        toast.warning(
          t('Saved. These groups are disabled and will not route: {{groups}}', {
            groups: disabledGroups.join(', '),
          })
        )
      }
      const warnings = res.data?.warnings ?? res.warnings ?? []
      if (warnings.length > 0) {
        toast.warning(
          t('Saved, but these groups have no available channel: {{groups}}', {
            groups: warnings.join(', '),
          })
        )
      } else if (disabledGroups.length === 0) {
        toast.success(t('Pricing groups saved'))
      }
      // 低于成本线只提示不阻断：运营可能主动做折扣价。
      const costWarnings = res.data?.cost_warnings ?? res.cost_warnings ?? []
      if (costWarnings.length > 0) {
        toast.warning(costWarnings.join('；'))
      }
      const latest = await getUserPricingGroups(userId)
      if (latest.success) {
        applyRows(latest.data ?? [])
        setVersion(latest.version ?? 0)
      }
    } catch {
      toast.error(t('Failed to save pricing groups'))
    } finally {
      setSaving(false)
    }
  }

  // 按用户批量套用：把已有用户的整套授权复制过来。
  const requestCopyFrom = () => {
    const sourceId = Number(sourceUserId.trim())
    if (!Number.isInteger(sourceId) || sourceId <= 0) {
      toast.error(t('Source user ID must be a positive number'))
      return
    }
    setPendingAction({ kind: 'copy', sourceId })
    setConfirmOpen(true)
  }

  const copyFrom = async (sourceId: number) => {
    setCopying(true)
    try {
      const res = await copyUserPricingGroups(userId, sourceId)
      if (!res.success) {
        toast.error(res.message || t('Failed to copy pricing groups'))
        return
      }
      toast.success(t('Pricing groups copied'))
      const latest = await getUserPricingGroups(userId)
      if (latest.success) {
        applyRows(latest.data ?? [])
        setVersion(latest.version ?? res.version ?? 0)
      }
    } catch {
      toast.error(t('Failed to copy pricing groups'))
    } finally {
      setCopying(false)
    }
  }

  // 按用户分组批量套用：把本用户的整套授权套给目标用户分组下的其他用户。
  const requestApplyToGroup = () => {
    const group = batchGroup.trim()
    if (!group) {
      toast.error(t('User group is required'))
      return
    }
    setPendingAction({ kind: 'batch', group })
    setConfirmOpen(true)
  }

  const applyToGroup = async (group: string) => {
    setBatching(true)
    try {
      const res = await batchCopyUserPricingGroups(userId, group)
      if (!res.success) {
        if ((res.applied ?? 0) > 0) {
          toast.success(
            t('Applied to {{count}} user(s)', { count: res.applied })
          )
        }
        toast.error(res.message || t('Failed to apply to group'))
        return
      }
      toast.success(
        t('Applied to {{count}} user(s)', { count: res.applied ?? 0 })
      )
    } catch {
      toast.error(t('Failed to apply to group'))
    } finally {
      setBatching(false)
    }
  }

  if (loading) {
    return <p className='text-muted-foreground text-xs'>{t('Loading...')}</p>
  }

  if (loadError) {
    return (
      <div className='flex items-center justify-between gap-2 rounded-md border border-dashed px-3 py-2'>
        <span className='text-destructive text-xs'>
          {t('Failed to load pricing groups')}
        </span>
        <Button
          size='sm'
          variant='outline'
          onClick={() => setReloadToken((current) => current + 1)}
        >
          {t('Retry')}
        </Button>
      </div>
    )
  }

  const enabledRows = rows.filter((row) => row.status === 1)
  const selectedCount = enabledRows.filter((row) => row.visible).length
  const defaultRow = rows.find((row) => row.isDefault)
  const autoWithoutConcrete = hasAutoWithoutConcreteGroup(rows)

  return (
    <div className='flex flex-col gap-3'>
      <div className='flex items-center gap-2'>
        <span className='text-sm font-medium'>{t('Group configuration')}</span>
        <Badge variant='secondary'>
          {t('Selected {{selected}}/{{total}}', {
            selected: selectedCount,
            total: enabledRows.length,
          })}
        </Badge>
      </div>

      {hiddenGroupCount > 0 ? (
        <p className='text-muted-foreground text-xs'>
          {t(
            '{{count}} hidden groups are neither authorized for this user nor open for new authorization.',
            { count: hiddenGroupCount }
          )}
        </p>
      ) : null}

      <div className='text-muted-foreground bg-muted/40 flex items-start gap-2 rounded-md border px-3 py-2 text-xs'>
        <Info className='mt-0.5 size-3.5 shrink-0' />
        <span>
          {t(
            'Checked groups are visible and usable for this user; the radio on the right sets the default pricing group for requests without a group. The ratio mode applies to this row only.'
          )}
        </span>
      </div>

      <div className='flex flex-wrap items-center gap-2'>
        <Input
          className='h-8 w-32'
          placeholder={t('Source user ID')}
          value={sourceUserId}
          onChange={(e) => setSourceUserId(e.target.value)}
          aria-label={t('Source user ID')}
        />
        <Button
          variant='outline'
          size='sm'
          disabled={copying || batching || saving || dirty}
          title={
            dirty ? t('Save or discard pricing group changes first') : undefined
          }
          onClick={requestCopyFrom}
        >
          {copying ? t('Processing...') : t('Copy from user')}
        </Button>
        <span className='text-muted-foreground text-xs'>
          {t(
            "Copies the visible groups and ratios of another user, replacing this user's set."
          )}
        </span>
      </div>

      <div className='flex flex-wrap items-center gap-2'>
        <select
          className='border-input bg-background h-8 w-40 rounded-md border px-2 text-sm'
          value={batchGroup}
          onChange={(e) => setBatchGroup(e.target.value)}
          aria-label={t('User group')}
        >
          <option value=''>{t('User group')}</option>
          {userGroupNames.map((name) => (
            <option key={name} value={name}>
              {name}
            </option>
          ))}
        </select>
        <Button
          variant='outline'
          size='sm'
          disabled={copying || batching || saving || dirty}
          title={
            dirty ? t('Save or discard pricing group changes first') : undefined
          }
          onClick={requestApplyToGroup}
        >
          {batching ? t('Processing...') : t('Apply to group')}
        </Button>
        <span className='text-muted-foreground text-xs'>
          {t(
            "Applies this user's groups and ratios to every other user in the given user group."
          )}
        </span>
      </div>

      <div className='overflow-x-auto rounded-md border'>
        <div
          className={`${GRID} text-muted-foreground bg-muted/30 border-b px-3 py-2 text-xs`}
        >
          <span />
          <span>{t('Pricing group')}</span>
          <span className='text-right'>{t('Base')}</span>
          <span>{t('Mode')}</span>
          <span>{t('Fixed / Spread')}</span>
          <span className='text-right'>{t('Effective')}</span>
          <span />
        </div>

        {rows.map((row, index) => {
          const effective = effectiveRatio(row)
          // 保存进行中也禁用行内控件：请求返回后会写回/丢弃草稿，
          // 期间的新编辑会被静默覆盖。
          const disabled = row.status !== 1 || saving
          // auto 是特殊分组，没有基础倍率/定价模式，填了后端也会忽略。
          const isAuto = row.groupName === 'auto'
          const effectiveText = isAuto ? '—' : (effective?.toFixed(3) ?? '-')
          // 行内标记与保存后的告警同口径：只标可见、已配置成本线且新产生的低于成本。
          const belowCost = !isAuto && isBelowCost(effective, row.costRatio, row.visible)
          const belowCostHint = t(
            'Effective ratio {{ratio}} is below cost ratio {{cost}}',
            { ratio: effective?.toFixed(3) ?? '', cost: row.costRatio }
          )
          return (
            <div
              key={row.groupName}
              className={`${GRID} border-b px-3 py-2 text-sm last:border-b-0 ${
                disabled ? 'opacity-60' : ''
              }`}
            >
              <Checkbox
                checked={row.visible}
                disabled={disabled || (!row.userSelectable && !row.visible)}
                onCheckedChange={(checked) =>
                  toggleVisible(index, checked === true)
                }
                aria-label={t('Visible')}
              />
              <div className='min-w-0'>
                <div className='flex min-w-0 items-center gap-1.5'>
                  <span className='truncate font-medium'>{row.groupName}</span>
                  {disabled ? (
                    <Badge
                      variant='outline'
                      className='h-4 shrink-0 px-1 text-[10px]'
                    >
                      {t('Disabled')}
                    </Badge>
                  ) : null}
                  {!disabled && !isAuto && !row.hasAbility ? (
                    <Badge
                      variant='outline'
                      className='h-4 shrink-0 px-1 text-[10px] text-amber-700 dark:text-amber-400'
                    >
                      {t('Not available')}
                    </Badge>
                  ) : null}
                  {!row.userSelectable ? (
                    <Badge
                      variant='outline'
                      className='text-muted-foreground h-4 shrink-0 px-1 text-[10px]'
                      title={t(
                        'No longer selectable: existing authorization is kept, new ones cannot be added.'
                      )}
                    >
                      {t('Not selectable')}
                    </Badge>
                  ) : null}
                </div>
                <div className='text-muted-foreground truncate text-xs whitespace-nowrap'>
                  {t('{{channels}} channels · {{models}} models', {
                    channels: row.channelCount,
                    models: row.modelCount,
                  })}
                  {row.description ? ` · ${row.description}` : ''}
                </div>
              </div>
              <span className='text-right tabular-nums'>
                {isAuto ? '—' : row.defaultRatio.toFixed(3)}
              </span>
              {isAuto ? (
                <span className='text-muted-foreground text-xs'>—</span>
              ) : (
                <div
                  role='group'
                  aria-label={t('Mode')}
                  className='bg-muted inline-flex w-fit items-center rounded-full p-0.5'
                >
                  <button
                    type='button'
                    disabled={disabled || !row.visible}
                    aria-pressed={row.mode === 'spread'}
                    onClick={() => update(index, { mode: 'spread' })}
                    className={`rounded-full px-2.5 py-1 text-xs transition-colors disabled:cursor-not-allowed ${
                      row.mode === 'spread'
                        ? 'bg-background font-medium text-sky-600 shadow-sm dark:text-sky-400'
                        : 'text-muted-foreground hover:text-foreground'
                    }`}
                  >
                    {t('Spread')}
                  </button>
                  <button
                    type='button'
                    disabled={disabled || !row.visible}
                    aria-pressed={row.mode === 'fixed'}
                    onClick={() => update(index, { mode: 'fixed' })}
                    className={`rounded-full px-2.5 py-1 text-xs transition-colors disabled:cursor-not-allowed ${
                      row.mode === 'fixed'
                        ? 'bg-background font-medium text-amber-600 shadow-sm dark:text-amber-400'
                        : 'text-muted-foreground hover:text-foreground'
                    }`}
                  >
                    {t('Fixed')}
                  </button>
                </div>
              )}
              {isAuto && (
                <span className='text-muted-foreground text-xs'>—</span>
              )}
              {!isAuto && (
                <div className='flex min-w-0 items-center gap-1'>
                  {row.mode === 'spread' ? (
                    <Input
                      type='number'
                      step='0.01'
                      className={`h-8 w-full min-w-0 ${belowCost ? 'border-amber-500 dark:border-amber-400' : ''}`}
                      value={row.spread}
                      placeholder='0.00'
                      disabled={disabled || !row.visible}
                      onChange={(e) => update(index, { spread: e.target.value })}
                      aria-label={t('Ratio spread')}
                      aria-invalid={belowCost || undefined}
                    />
                  ) : (
                    <Input
                      type='number'
                      step='0.01'
                      className={`h-8 w-full min-w-0 ${belowCost ? 'border-amber-500 dark:border-amber-400' : ''}`}
                      value={row.ratio}
                      placeholder={row.defaultRatio.toFixed(2)}
                      disabled={disabled || !row.visible}
                      onKeyDown={(e) => {
                        // 方向键同样是步进，需要走基准修正；只有真正键入时才按输入值处理
                        if (e.key !== 'ArrowUp' && e.key !== 'ArrowDown') {
                          typedRowRef.current = row.groupName
                        }
                      }}
                      onChange={(e) => {
                        const next = e.target.value
                        const typed = typedRowRef.current === row.groupName
                        typedRowRef.current = null
                        // 输入框为空时浏览器步进以 0 为基准，这里改成以当前生效倍率
                        // （基础倍率，或之前保存的固定倍率）为基准。
                        const delta = Number(next)
                        if (
                          !typed &&
                          row.ratio.trim() === '' &&
                          next !== '' &&
                          Number.isFinite(delta) &&
                          Math.abs(delta) <= 0.0100001
                        ) {
                          const seeded = Math.max(
                            0,
                            Math.round((row.defaultRatio + delta) * 100) / 100
                          )
                          update(index, { ratio: seeded.toFixed(2) })
                          return
                        }
                        update(index, { ratio: next })
                      }}
                      aria-label={t('Fixed ratio')}
                      aria-invalid={belowCost || undefined}
                    />
                  )}
                  {belowCost && (
                    <span
                      className='shrink-0'
                      title={belowCostHint}
                      aria-label={belowCostHint}
                      role='img'
                    >
                      <TriangleAlert className='size-3.5 text-amber-600 dark:text-amber-400' />
                    </span>
                  )}
                </div>
              )}
              <span className='text-right text-sm tabular-nums'>
                {effectiveText}
              </span>
              <button
                type='button'
                disabled={disabled || !row.visible || isAuto}
                onClick={() => setDefault(index)}
                role='radio'
                aria-checked={row.isDefault}
                aria-label={t('Default pricing group')}
                title={t('Default pricing group')}
                className={`focus-visible:ring-primary/40 grid size-5 place-items-center rounded-full border transition-colors outline-none focus-visible:ring-2 focus-visible:ring-offset-1 disabled:cursor-not-allowed disabled:opacity-40 ${
                  row.isDefault
                    ? 'border-primary bg-primary/10'
                    : 'border-border hover:border-primary/60 hover:bg-primary/5'
                }`}
              >
                <span
                  className={`bg-primary size-2 rounded-full transition-transform duration-150 ${
                    row.isDefault ? 'scale-100' : 'scale-0'
                  }`}
                />
              </button>
            </div>
          )
        })}

        {rows.length === 0 ? (
          <div className='text-muted-foreground px-3 py-6 text-center text-xs'>
            {/* 后端只返回「已授权」或「可选且启用」的分组，空表不代表没配过分组。 */}
            {t('No selectable or authorized pricing groups for this user.')}
          </div>
        ) : null}
      </div>

      <div className='flex flex-wrap items-center justify-between gap-2'>
        <div className='flex items-center gap-2'>
          <Button
            type='button'
            size='sm'
            variant='outline'
            onClick={selectAllAvailable}
            disabled={enabledRows.length === 0}
          >
            {t('Select all available')}
          </Button>
          <Button type='button' size='sm' variant='outline' onClick={clearAll}>
            {t('Clear')}
          </Button>
        </div>
        <div className='flex items-center gap-3'>
          <span className='text-muted-foreground text-xs'>
            {t('Default pricing group: {{group}}', {
              group: defaultRow?.groupName ?? t('Not set'),
            })}
          </span>
          <Button
            type='button'
            size='sm'
            onClick={save}
            disabled={saving || loadedUserId !== userId || autoWithoutConcrete}
            title={
              autoWithoutConcrete
                ? t(
                    'Select at least one concrete pricing group when auto is selected.'
                  )
                : undefined
            }
          >
            {saving ? t('Saving...') : t('Save pricing groups')}
          </Button>
        </div>
      </div>

      {autoWithoutConcrete ? (
        <p className='text-destructive text-xs'>
          {t(
            'Select at least one concrete pricing group when auto is selected.'
          )}
        </p>
      ) : null}

      <ConfirmDialog
        open={confirmOpen}
        onOpenChange={setConfirmOpen}
        title={
          pendingAction?.kind === 'batch'
            ? t('Apply to group')
            : t('Copy from user')
        }
        desc={
          pendingAction?.kind === 'batch'
            ? t(
                'Apply this user\'s saved pricing groups to every other user in user group "{{group}}"? Their current settings will be replaced.',
                { group: pendingAction.group }
              )
            : t(
                "Replace this user's pricing groups with those of user #{{source}}? This takes effect immediately.",
                { source: pendingAction?.sourceId ?? '' }
              )
        }
        destructive
        isLoading={copying || batching}
        handleConfirm={() => {
          setConfirmOpen(false)
          if (pendingAction?.kind === 'copy') {
            void copyFrom(pendingAction.sourceId)
          }
          if (pendingAction?.kind === 'batch') {
            void applyToGroup(pendingAction.group)
          }
        }}
      />
    </div>
  )
}
