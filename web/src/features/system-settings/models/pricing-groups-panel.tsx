/*
Copyright (C) 2023-2026 QuantumNous

For commercial licensing, please contact support@quantumnous.com
*/
import { Alert02Icon } from '@hugeicons/core-free-icons'
import { HugeiconsIcon } from '@hugeicons/react'
import { useQueryClient } from '@tanstack/react-query'
import { ChevronDown, Plus } from 'lucide-react'
import {
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
} from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from '@/components/ui/collapsible'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetFooter,
  SheetHeader,
  SheetTitle,
} from '@/components/ui/sheet'
import { Switch } from '@/components/ui/switch'
import {
  ADMIN_PERMISSION_ACTIONS,
  ADMIN_PERMISSION_RESOURCES,
  hasPermission,
} from '@/lib/admin-permissions'
import { cn } from '@/lib/utils'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { useSystemOptions } from '../hooks/use-system-options'
import { useUpdateOption } from '../hooks/use-update-option'
import { PricingGroupBoundUsers } from './pricing-group-bound-users'
import {
  createPricingGroup,
  getLegacyUnmigratedGroups,
  getPricingGroupDetail,
  getPricingGroups,
  onPricingGroupsRefresh,
  updatePricingGroup,
  type PricingGroupAdminRow,
  type PricingGroupDetail,
  type PricingGroupPayload,
} from './pricing-groups-api'

const GRID =
  'grid grid-cols-[minmax(0,1fr)_96px_64px_64px_72px_72px_64px] items-center gap-2'

type GroupDraft = {
  ratio?: string
  userSelectable?: boolean
  error?: string
}

type PricingGroupsPanelProps = {
  isSubmitting: boolean
}

type GroupForm = {
  name: string
  ratio: string
  description: string
  enabled: boolean
  userSelectable: boolean
  // 成本倍率基线：0 表示不校验；低于它时保存只提示不阻断。
  costRatio: string
}

const emptyForm: GroupForm = {
  name: '',
  ratio: '1',
  description: '',
  enabled: true,
  userSelectable: true,

  costRatio: '0',
}

type CostWarningGroup = Pick<
  PricingGroupAdminRow,
  'name' | 'default_ratio' | 'cost_ratio'
>

function isBelowCost(ratio: number, cost: number): boolean {
  return Number.isFinite(cost) && ratio > 0 && ratio < cost
}

/**
 * 分组定价：定价分组管理表 + 配置抽屉。
 * 管理分组基础倍率与启停，展示绑定用户和已配置渠道。
 */
export function PricingGroupsPanel(props: PricingGroupsPanelProps) {
  const { t } = useTranslation()
  const currentUser = useAuthStore((s) => s.auth.user)
  // 后端已按权限收口，前端同步门控，避免无权限管理员看到可编辑 UI 再吃 403。
  const canWrite = hasPermission(
    currentUser,
    ADMIN_PERMISSION_RESOURCES.PRICING_GROUP,
    ADMIN_PERMISSION_ACTIONS.PRICING_GROUP_WRITE
  )
  // 「允许 0 倍率」写的是 /api/option/（RootAuth），与定价分组写权限不是一回事。
  // 非超管即使有定价分组写权限也会被后端拒绝，这里同步按超管门控，
  // 否则自定义权限管理员会看到一个「点了没用」的开关。
  const canToggleAllowZero = currentUser?.role === ROLE.SUPER_ADMIN
  // 列表读取接口要的是 pricing_group_authorize，不是 write：只有写权限的管理员
  // 取列表会 403。读、写分开门控，否则自定义权限管理员会看到一张报错的空表。
  const canRead = hasPermission(
    currentUser,
    ADMIN_PERMISSION_RESOURCES.PRICING_GROUP,
    ADMIN_PERMISSION_ACTIONS.PRICING_GROUP_AUTHORIZE
  )
  const [rows, setRows] = useState<PricingGroupAdminRow[]>([])
  const [loading, setLoading] = useState(false)
  // 定价分组表默认收起：分组多时首屏会被整张表淹没，管理员的入口是「用户分组设置」
  // 与旧配置快照，需要改倍率时再展开。
  const [open, setOpen] = useState(false)
  const [drafts, setDrafts] = useState<Partial<Record<number, GroupDraft>>>({})
  const [editingId, setEditingId] = useState<number | 'new' | null>(null)
  const detailRequest = useRef(0)
  const [detail, setDetail] = useState<PricingGroupDetail | null>(null)
  const [detailLoading, setDetailLoading] = useState(false)
  const [pendingClose, setPendingClose] = useState(false)
  const [form, setForm] = useState<GroupForm>(emptyForm)
  // 打开抽屉时的表单快照。脏检查必须和它比，不能和服务端 detail 比：
  // 从带草稿的行打开时表单本来就与 detail 不同，一比就判脏，每次取消都弹确认。
  const [formBaseline, setFormBaseline] = useState<GroupForm>(emptyForm)
  const formCostWarningId = useId()
  const formRatio = Number(form.ratio)
  const formCostRatio = Number(form.costRatio)
  const formBelowCost = isBelowCost(formRatio, formCostRatio)
  const [saving, setSaving] = useState(false)
  // 底部操作条的保存态：由面板自己驱动，不再依赖父组件的 isSubmitting。
  const [panelSaving, setPanelSaving] = useState(false)
  const { data: optionsData } = useSystemOptions()
  const v4ReadValue = optionsData?.data?.find(
    (item) => item.key === 'PricingGroupV2Read'
  )?.value
  // 旧读路径下这张表只作展示：建组、改倍率、改可选状态都属于切读前要在 v4 下
  // 完成的动作，这里保留数据可见但不接受编辑，避免「改了看起来生效、实际不参与计费」。
  // 选项还没加载时（undefined）按可编辑处理，否则首屏会先渲染成只读再跳回可编辑。
  const readOnlyView = v4ReadValue === 'false'
  const editable = canWrite && canRead && !readOnlyView
  const formDisabled =
    !editable ||
    saving ||
    props.isSubmitting ||
    (editingId !== 'new' && detail === null)
  const [pendingDisable, setPendingDisable] =
    useState<PricingGroupAdminRow | null>(null)
  // 旧 GroupRatio 里有、定价分组表里没有的分组名：v4 下它们不生效，只读列出。
  const [legacyUnmigrated, setLegacyUnmigrated] = useState<
    { name: string; ratio: number }[]
  >([])
  const [legacyUnmigratedOpen, setLegacyUnmigratedOpen] = useState(false)
  // 「允许 0 倍率」开关写在 option 里，与定价分组表一起保存。
  const updateOption = useUpdateOption()
  const queryClient = useQueryClient()
  const [allowZeroDraft, setAllowZeroDraft] = useState<boolean | null>(null)
  const [allowZeroError, setAllowZeroError] = useState(false)
  const allowZeroRatio = useMemo(
    () =>
      optionsData?.data?.find(
        (item) => item.key === 'PricingGroupAllowZeroRatio'
      )?.value === 'true',
    [optionsData]
  )
  // 运行健康快照已移除（本版本不含巡检），保留 `allowZeroDraft` 的脏状态。
  const hasChanges = allowZeroDraft !== null || Object.keys(drafts).length > 0
  // 折叠后只剩表头：把停用、低于成本、有草稿这三类需要留意的状态顶到徽标上，
  // 否则收起时既看不到行内的草稿提示，也看不到成本告警。
  const disabledCount = rows.filter((row) => row.status !== 1).length
  const belowCostCount = rows.filter((row) =>
    isBelowCost(
      Number(drafts[row.id]?.ratio ?? row.default_ratio),
      row.cost_ratio
    )
  ).length

  const load = async () => {
    setLoading(true)
    try {
      const res = await getPricingGroups()
      if (res.success) {
        setRows(res.data ?? [])
      } else {
        toast.error(res.message || t('Failed to load pricing groups'))
      }
    } catch {
      toast.error(t('Failed to load pricing groups'))
    } finally {
      setLoading(false)
    }
  }

  const loadLegacyUnmigrated = async () => {
    try {
      const res = await getLegacyUnmigratedGroups()
      if (res.success) {
        setLegacyUnmigrated(res.data ?? [])
      }
    } catch {
      // 只读提示：取不到不影响主流程，不弹错误。
    }
  }

  useEffect(() => {
    // 没有读取权限就别发请求：列表接口要的是 pricing_group_authorize，
    // 发出去只会换回一个 403 和一条误导性的「加载失败」。
    if (!canRead) return
    // 首屏同步进入加载态：否则会先渲染一次空表再闪成数据。
    // eslint-disable-next-line react/set-state-in-effect
    void load()
    // eslint-disable-next-line react/set-state-in-effect
    void loadLegacyUnmigrated()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [canRead])

  // 迁移/切读路径由页面顶部的状态条触发，面板拿不到那次调用的结果，
  // 只能靠信号重新取数：否则迁移出来的分组要手动刷页才看得到。
  useEffect(() => {
    return onPricingGroupsRefresh(() => {
      if (!canRead) return
      void load()
      void loadLegacyUnmigrated()
    })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  const editRow = (row: PricingGroupAdminRow, changes: GroupDraft) => {
    setDrafts((current) => {
      const draft = { ...current[row.id], ...changes, error: undefined }
      if (draft.ratio?.trim() && Number(draft.ratio) === row.default_ratio) {
        delete draft.ratio
      }
      if (draft.userSelectable === row.user_selectable) {
        delete draft.userSelectable
      }
      const next = { ...current }
      if (draft.ratio === undefined && draft.userSelectable === undefined) {
        delete next[row.id]
      } else {
        next[row.id] = draft
      }
      return next
    })
  }

  const describeCostWarning = (ratio: number, cost: number) =>
    t('Base ratio {{ratio}} is below cost ratio {{cost}}.', { ratio, cost })

  const showCostWarning = (
    groups: CostWarningGroup[],
    errors: string[] = []
  ) => {
    const [first] = groups
    const title =
      groups.length === 1
        ? t('{{group}} saved with a base ratio below cost', {
            group: first.name,
          })
        : t('{{total}} pricing groups saved below cost', {
            total: groups.length,
          })
    const description =
      groups.length === 1
        ? [
            describeCostWarning(first.default_ratio, first.cost_ratio),
            ...errors,
          ]
        : errors
    toast.warning(title, {
      description: description.join(' · ') || undefined,
      duration: 8000,
      position: 'bottom-center',
    })
  }

  // 保存面板里的草稿。由底部操作条触发，父组件不再通过 ref 调用。
  const savePanelChanges = async (): Promise<{
    saved: number
    failed: string[]
  }> => {
    setPanelSaving(true)
    try {
      // 非写权限用户不应触碰任何选项写入：这个接口组是 Root 专用的，
      // 先拦截再走后面的定价分组保存。
      if (!editable) return { saved: 0, failed: [] }
      let allowZeroFailure = ''
      let savedAllowZeroRatio = allowZeroRatio
      if (allowZeroDraft !== null && canToggleAllowZero) {
        try {
          const result = await updateOption.mutateAsync({
            key: 'PricingGroupAllowZeroRatio',
            value: String(allowZeroDraft),
          })
          setAllowZeroError(!result.success)
          if (result.success) {
            savedAllowZeroRatio = allowZeroDraft
            queryClient.setQueryData<typeof optionsData>(
              ['system-options'],
              (current) => {
                if (!current?.success) return current
                const option = {
                  key: 'PricingGroupAllowZeroRatio',
                  value: String(allowZeroDraft),
                }
                return {
                  ...current,
                  data: [
                    ...current.data.filter((item) => item.key !== option.key),
                    option,
                  ],
                }
              }
            )
            setAllowZeroDraft(null)
          } else {
            allowZeroFailure = result.message || t('Failed to update setting')
          }
        } catch {
          setAllowZeroError(true)
          allowZeroFailure = t('Failed to update setting')
        }
      }
      if (!editable) {
        return {
          saved: 0,
          failed: allowZeroFailure ? [allowZeroFailure] : [],
        }
      }

      const failures: typeof drafts = {}
      const errors: string[] = []
      const costWarnings: CostWarningGroup[] = []
      const saved = new Map<number, PricingGroupAdminRow>()
      for (const row of rows) {
        const draft = drafts[row.id]
        if (!draft) continue
        const ratio =
          draft.ratio === undefined ? row.default_ratio : Number(draft.ratio)
        let error = ''
        if (draft.ratio !== undefined && !draft.ratio.trim()) {
          error = t('Please enter a valid number')
        } else if (
          !Number.isFinite(ratio) ||
          ratio < 0 ||
          ratio > 100 ||
          (ratio > 0 && ratio < 0.01)
        ) {
          error = t('Base ratio must be 0 or between 0.01 and 100')
        } else if (ratio === 0 && !savedAllowZeroRatio) {
          error = t('Enable zero base ratios before saving a base ratio of 0')
        } else {
          const next = {
            ...row,
            default_ratio: ratio,
            user_selectable: draft.userSelectable ?? row.user_selectable,
          }
          try {
            const result = await updatePricingGroup(row.id, {
              name: next.name,
              default_ratio: next.default_ratio,
              user_selectable: draft.userSelectable,
              status: next.status,
              description: next.description,
            })
            if (result.success) {
              const savedGroup = { ...next, ...result.data }
              saved.set(row.id, savedGroup)
              if (result.cost_warnings?.length) {
                costWarnings.push(savedGroup)
              }
            } else {
              error = result.message || t('Failed to save pricing group')
            }
          } catch {
            error = t('Failed to save pricing group')
          }
        }
        if (error) {
          failures[row.id] = { ...draft, error }
          errors.push(`${row.name} · ${error}`)
        }
      }

      setRows((current) => current.map((row) => saved.get(row.id) ?? row))
      setDrafts((current) => {
        const next = { ...current, ...failures }
        for (const id of saved.keys()) delete next[id]
        return next
      })
      if (costWarnings.length > 0) {
        showCostWarning(costWarnings, errors)
      } else if (errors.length > 0) {
        for (const error of errors) toast.error(error)
      } else if (saved.size > 0) {
        toast.success(t('Pricing group saved'))
      }
      if (allowZeroFailure) errors.unshift(allowZeroFailure)
      if (saved.size > 0) {
        // 模板编辑器的候选来自同一份 pricing_groups 数据，但用的是独立缓存键：
        // 改了倍率/启停不影响候选，改名或新建会影响，统一失效一次即可。
        await queryClient.invalidateQueries({
          queryKey: ['pricing-groups-for-template'],
        })
        // 用户分组设置表与内联模板编辑器同页展示：候选和展示的分组名要跟着刷新。
        await queryClient.invalidateQueries({
          queryKey: ['user-group-settings'],
        })
      }
      return { saved: saved.size, failed: errors }
    } finally {
      setPanelSaving(false)
    }
  }

  const openCreate = () => {
    detailRequest.current++
    setDetailLoading(false)
    setDetail(null)
    setForm(emptyForm)
    // 脏检查与「打开时的基线」比较：新建也必须重置基线，
    // 否则会带着上一个分组的基线把空表单判成已修改。
    setFormBaseline(emptyForm)
    setEditingId('new')
  }

  const openEdit = async (row: PricingGroupAdminRow) => {
    const request = ++detailRequest.current
    const draft = drafts[row.id]
    setEditingId(row.id)
    setDetail(null)
    setDetailLoading(true)
    // 草稿是用户已经填过、还没保存的值：打开时把它当成基线，
    // 「打开抽屉」本身不算修改。
    const seeded: GroupForm = {
      name: row.name,
      ratio: draft?.ratio ?? String(row.default_ratio),
      description: row.description,
      enabled: row.status === 1,
      userSelectable: draft?.userSelectable ?? row.user_selectable,
      costRatio: String(row.cost_ratio ?? 0),
    }
    setForm(seeded)
    setFormBaseline(seeded)
    try {
      const res = await getPricingGroupDetail(row.id)
      if (request !== detailRequest.current) return
      if (res.success) {
        setDetail(res.data)
        const loaded: GroupForm = {
          name: res.data.group.name,
          ratio: draft?.ratio ?? String(res.data.group.default_ratio),
          description: res.data.group.description,
          enabled: res.data.group.status === 1,
          userSelectable:
            draft?.userSelectable ?? res.data.group.user_selectable,
          costRatio: String(res.data.group.cost_ratio ?? 0),
        }
        setForm(loaded)
        // detail 回来后再落一次基线：此时表单才是最终可编辑的初始状态。
        setFormBaseline(loaded)
      } else {
        toast.error(res.message || t('Failed to load pricing group detail'))
      }
    } catch {
      if (request === detailRequest.current) {
        toast.error(t('Failed to load pricing group detail'))
      }
    } finally {
      if (request === detailRequest.current) setDetailLoading(false)
    }
  }

  const closeSheet = () => {
    detailRequest.current++
    setDetailLoading(false)
    setEditingId(null)
    setDetail(null)
    setForm(emptyForm)
    setFormBaseline(emptyForm)
    setPendingClose(false)
  }

  // 配置抽屉里的编辑只存在本地：关闭前必须确认，否则会静默丢弃管理员刚改的值。
  // 与打开时的基线比较，而不是与服务端 detail 比较。
  const formDirty =
    editingId !== null &&
    (form.name !== formBaseline.name ||
      form.ratio !== formBaseline.ratio ||
      form.description !== formBaseline.description ||
      form.enabled !== formBaseline.enabled ||
      form.userSelectable !== formBaseline.userSelectable ||
      form.costRatio !== formBaseline.costRatio)

  const requestClose = () => {
    if (saving) return
    if (formDirty) {
      setPendingClose(true)
      return
    }
    closeSheet()
  }

  const saveForm = async () => {
    if (
      !editable ||
      props.isSubmitting ||
      editingId === null ||
      (editingId !== 'new' && detail === null)
    ) {
      return
    }
    const ratio = Number(form.ratio)
    if (!form.name.trim()) {
      toast.error(t('Group name is required'))
      return
    }
    if (
      !form.ratio.trim() ||
      !Number.isFinite(ratio) ||
      ratio < 0 ||
      ratio > 100 ||
      (ratio > 0 && ratio < 0.01)
    ) {
      toast.error(t('Base ratio must be 0 or between 0.01 and 100'))
      return
    }
    // 抽屉只保存分组，不会持久化开关草稿：0 倍率必须以已保存的开关为准。
    if (ratio === 0 && !allowZeroRatio) {
      toast.error(t('Enable zero base ratios before saving a base ratio of 0'))
      return
    }
    const costRatio = Number(form.costRatio || 0)
    if (!Number.isFinite(costRatio) || costRatio < 0) {
      toast.error(t('Cost ratio must be a non-negative number'))
      return
    }
    setSaving(true)
    try {
      const payload: PricingGroupPayload = {
        name: form.name.trim(),
        default_ratio: ratio,
        user_selectable: form.userSelectable,
        status: form.enabled ? 1 : 0,
        description: form.description.trim(),
        cost_ratio: costRatio,
      }
      const res =
        editingId === 'new'
          ? await createPricingGroup(payload)
          : await updatePricingGroup(editingId as number, payload)
      if (!res.success) {
        toast.error(res.message || t('Failed to save pricing group'))
        return
      }
      if (res.cost_warnings?.length) {
        showCostWarning([
          res.data ?? {
            name: payload.name,
            default_ratio: ratio,
            cost_ratio: costRatio,
          },
        ])
      } else {
        toast.success(t('Pricing group saved'))
      }
      if (editingId !== 'new') {
        setDrafts((current) => {
          const next = { ...current }
          delete next[editingId]
          return next
        })
      }
      await load()
      // 新建同名分组或改名会改变「未迁移旧分组」的匹配结果，提示要一起刷新。
      void loadLegacyUnmigrated()
      // 新建 / 改名会让「用户分组设置」里的模板候选过期，必须一起失效，
      // 否则管理员去配模板时选不到刚建的分组（要等 staleTime 过期或刷新）。
      await queryClient.invalidateQueries({
        queryKey: ['pricing-groups-for-template'],
      })
      // 同页的用户分组设置也要重新取候选（新建 / 改名 / 取消可选都会影响它）。
      await queryClient.invalidateQueries({
        queryKey: ['user-group-settings'],
      })
      closeSheet()
    } catch {
      toast.error(t('Failed to save pricing group'))
    } finally {
      setSaving(false)
    }
  }

  const accounts = useMemo(() => {
    const list: {
      key: string
      channel: string
      index: number
      enabled: boolean
    }[] = []
    for (const channel of detail?.channels ?? []) {
      if (!channel.is_multi_key) continue
      for (let index = 0; index < channel.multi_key_size; index++) {
        const status = channel.multi_key_status?.[String(index)]
        list.push({
          key: `${channel.id}-${index}`,
          channel: channel.name,
          index: index + 1,
          enabled: status === undefined || status === 1,
        })
      }
    }
    return list
  }, [detail])

  return (
    <Collapsible
      open={open}
      onOpenChange={setOpen}
      className='rounded-md border'
    >
      <CollapsibleTrigger className='hover:bg-muted/40 flex w-full items-center justify-between gap-3 px-3 py-2 text-left'>
        <div className='flex min-w-0 flex-wrap items-center gap-2'>
          <span className='text-sm font-medium'>{t('Pricing groups')}</span>
          <span className='text-muted-foreground text-xs'>
            {t('{{count}} groups', { count: rows.length })}
          </span>
          {disabledCount > 0 && (
            <Badge variant='outline' className='text-[11px]'>
              {t('{{count}} disabled', { count: disabledCount })}
            </Badge>
          )}
          {belowCostCount > 0 && (
            <Badge
              variant='outline'
              className='border-amber-500/40 text-[11px] text-amber-700 dark:text-amber-400'
            >
              {t('{{count}} below cost', { count: belowCostCount })}
            </Badge>
          )}
          {hasChanges && (
            <Badge variant='secondary' className='text-[11px]'>
              {t('Unsaved changes')}
            </Badge>
          )}
        </div>
        <ChevronDown
          className={cn(
            'size-4 shrink-0 transition-transform',
            open && 'rotate-180'
          )}
          aria-hidden='true'
        />
      </CollapsibleTrigger>

      {/* keepMounted：折叠时保留已在编辑的行与草稿状态，展开不会闪一次空白；
          内容带 hidden 属性，不可见也不抢焦点。 */}
      <CollapsibleContent
        keepMounted
        className='flex flex-col gap-3 border-t p-3'
      >
        <div className='flex flex-wrap items-start justify-between gap-2'>
          <p className='text-muted-foreground max-w-2xl text-xs'>
            {t(
              'A pricing group binds accounts, channels and models; only users authorized by an admin can use it.'
            )}
          </p>
          {editable && (
            <Button
              size='sm'
              disabled={props.isSubmitting}
              onClick={openCreate}
            >
              <Plus className='mr-1 size-4' />
              {t('Add group')}
            </Button>
          )}
        </div>

        {/* v4 读路径关闭时，这里的改动不影响计费：必须明确告知，否则管理员会以为已生效。 */}
        {readOnlyView && (
          <div
            role='status'
            className='text-muted-foreground rounded-md border border-dashed px-3 py-2 text-sm'
          >
            {t(
              'v4 read path is off: this table is read-only. Enable the v4 read path to edit pricing groups.'
            )}
          </div>
        )}

        <div className='flex items-center justify-between gap-3 rounded-md border px-3 py-2'>
          <div className='flex min-w-0 flex-col'>
            <span className='text-sm'>{t('Allow zero base ratio')}</span>
            <span className='text-muted-foreground text-xs'>
              {t(
                'When enabled, a base ratio of 0 makes the group free. Keep it off to prevent an accidental 0 from zeroing the whole group.'
              )}
            </span>
            {allowZeroDraft !== null && (
              <span
                className={cn(
                  'text-xs',
                  allowZeroError ? 'text-destructive' : 'text-muted-foreground'
                )}
              >
                {allowZeroError ? t('Save failed') : t('Unsaved changes')}
              </span>
            )}
          </div>
          <Switch
            checked={allowZeroDraft ?? allowZeroRatio}
            disabled={props.isSubmitting || !editable || !canToggleAllowZero}
            onCheckedChange={(checked) => {
              setAllowZeroDraft(checked === allowZeroRatio ? null : checked)
              setAllowZeroError(false)
            }}
            aria-label={t('Allow zero base ratio')}
          />
        </div>

        <div
          className='overflow-hidden rounded-md border'
          aria-busy={loading || props.isSubmitting}
        >
          <div
            className={`${GRID} text-muted-foreground bg-muted/30 border-b px-3 py-2 text-xs`}
          >
            <span>{t('Group name')}</span>
            <span className='text-right'>{t('Base ratio')}</span>
            <span className='text-right'>{t('Spread users')}</span>
            <span className='text-right'>{t('Bound users')}</span>
            <span className='text-center'>{t('User selectable')}</span>
            <span className='text-center'>{t('Status')}</span>
            <span className='text-right'>{t('Actions')}</span>
          </div>

          {loading && rows.length === 0 && (
            <div className='text-muted-foreground px-3 py-6 text-center text-xs'>
              {t('Loading...')}
            </div>
          )}
          {!loading && rows.length === 0 && (
            <div className='text-muted-foreground px-3 py-6 text-center text-xs'>
              {t('No groups yet. Add a group to get started.')}
            </div>
          )}
          {rows.map((row) => {
            const draft = drafts[row.id]
            const ratio = Number(draft?.ratio ?? row.default_ratio)
            const belowCost = isBelowCost(ratio, row.cost_ratio)
            const costWarning = belowCost
              ? describeCostWarning(ratio, row.cost_ratio)
              : undefined
            const draftId = `pricing-group-draft-${row.id}`
            const warningId = `pricing-group-cost-${row.id}`
            const ratioDescription = [draft && draftId, belowCost && warningId]
              .filter(Boolean)
              .join(' ')
            return (
              <div
                key={row.id}
                className={`${GRID} border-b px-3 py-2 text-sm last:border-b-0`}
              >
                <div className='min-w-0'>
                  <div className='flex items-center gap-2'>
                    <span className='truncate font-medium'>{row.name}</span>
                    {row.description ? (
                      <span className='text-muted-foreground truncate text-xs'>
                        {row.description}
                      </span>
                    ) : null}
                  </div>
                  <div className='text-muted-foreground flex gap-2 text-xs'>
                    <span className='shrink-0'>
                      {t('Channels')} {row.channel_count}
                    </span>
                    {draft && (
                      <span
                        id={draftId}
                        className={cn(
                          'truncate',
                          draft.error && 'text-destructive'
                        )}
                        title={draft.error}
                      >
                        {draft.error
                          ? `${t('Save failed')} · ${draft.error}`
                          : t('Unsaved changes')}
                      </span>
                    )}
                  </div>
                </div>
                <div className='flex min-w-0 flex-col items-end gap-1'>
                  <Input
                    type='number'
                    min={0}
                    step='0.01'
                    className={cn(
                      'h-8 text-right',
                      belowCost && 'border-amber-500 dark:border-amber-400'
                    )}
                    disabled={!editable || props.isSubmitting || panelSaving}
                    value={draft?.ratio ?? String(row.default_ratio)}
                    onChange={(e) => editRow(row, { ratio: e.target.value })}
                    aria-label={t('Base ratio')}
                    aria-invalid={draft?.error ? true : undefined}
                    aria-describedby={ratioDescription || undefined}
                  />
                  {belowCost && (
                    <div className='flex max-w-full flex-col items-end gap-0.5'>
                      <Badge
                        variant='warning'
                        className='h-auto max-w-full justify-start border-amber-500/40 bg-amber-100 text-[11px] wrap-anywhere whitespace-normal text-amber-900 dark:bg-amber-950 dark:text-amber-200'
                        title={costWarning}
                      >
                        <HugeiconsIcon
                          icon={Alert02Icon}
                          data-icon='inline-start'
                          aria-hidden='true'
                        />
                        {t('Below cost')}
                      </Badge>
                      <span className='text-right text-[11px] wrap-anywhere text-amber-900 dark:text-amber-200'>
                        {t('Cost ratio')} {row.cost_ratio}
                      </span>
                      <span id={warningId} className='sr-only'>
                        {costWarning}
                      </span>
                    </div>
                  )}
                </div>
                <span className='text-right tabular-nums'>
                  {row.spread_user_count}
                </span>
                <span className='text-right tabular-nums'>
                  {row.bound_user_count}
                </span>
                <div className='flex justify-center'>
                  <Checkbox
                    checked={draft?.userSelectable ?? row.user_selectable}
                    disabled={!editable || props.isSubmitting || panelSaving}
                    onCheckedChange={(checked) => {
                      if (checked === true) {
                        editRow(row, { userSelectable: true })
                        return
                      }
                      // 关闭前确认影响面：已授权用户保留，不能再新增。
                      setPendingDisable(row)
                    }}
                    aria-label={t('User selectable')}
                  />
                </div>
                <div className='flex justify-center'>
                  <Badge variant={row.status === 1 ? 'secondary' : 'outline'}>
                    {row.status === 1 ? t('Enabled') : t('Disabled')}
                  </Badge>
                </div>
                <div className='text-right'>
                  <Button
                    size='sm'
                    variant='outline'
                    disabled={props.isSubmitting}
                    onClick={() => void openEdit(row)}
                  >
                    {editable ? t('Configure') : t('View')}
                  </Button>
                </div>
              </div>
            )
          })}
        </div>

        {/* 旧配置里有、定价分组表里没有的名字：v4 下它们不参与路由与计价，只读提示。 */}
        {legacyUnmigrated.length > 0 && (
          <div
            role='status'
            className='rounded-md border border-amber-500/40 bg-amber-50 px-3 py-2 text-xs text-amber-900 dark:bg-amber-950/40 dark:text-amber-200'
          >
            <div className='flex flex-wrap items-center justify-between gap-2'>
              <span>
                {t(
                  '{{count}} groups in the legacy config are not pricing groups yet: {{names}}',
                  {
                    count: legacyUnmigrated.length,
                    names: legacyUnmigrated
                      .slice(0, 3)
                      .map((item) => item.name)
                      .join(', '),
                  }
                )}
                {legacyUnmigrated.length > 3 ? ' …' : ''}
              </span>
              <Button
                size='sm'
                variant='outline'
                onClick={() => setLegacyUnmigratedOpen(true)}
              >
                {t('View')}
              </Button>
            </div>
          </div>
        )}
      </CollapsibleContent>

      {/* 保存条吸附在面板底部：分组表很长，改动发生在哪一行都能就地提交。 */}
      {hasChanges && (
        <div className='bg-background/95 sticky bottom-0 z-10 flex flex-wrap items-center justify-between gap-2 border-t px-3 py-2 backdrop-blur'>
          <span className='text-muted-foreground text-xs'>
            {Object.keys(drafts).length > 0
              ? t('{{count}} groups with unsaved changes', {
                  count: Object.keys(drafts).length,
                })
              : t('Unsaved changes')}
          </span>
          <div className='flex items-center gap-2'>
            <Button
              size='sm'
              variant='outline'
              disabled={panelSaving || props.isSubmitting}
              onClick={() => {
                setDrafts({})
                setAllowZeroDraft(null)
                setAllowZeroError(false)
              }}
            >
              {t('Reset')}
            </Button>
            <Button
              size='sm'
              disabled={panelSaving || props.isSubmitting || !editable}
              onClick={() => void savePanelChanges()}
            >
              {panelSaving ? t('Saving...') : t('Save pricing groups')}
            </Button>
          </div>
        </div>
      )}

      <Sheet
        open={editingId !== null}
        onOpenChange={(open) => {
          if (!open) requestClose()
        }}
      >
        <SheetContent className='flex w-full flex-col gap-0 overflow-y-auto sm:max-w-xl'>
          <SheetHeader>
            <SheetTitle>
              {editingId === 'new'
                ? t('Add group')
                : form.name || t('Pricing group')}
            </SheetTitle>
            <SheetDescription>
              {t('Base ratio applies when calls are billed as this group.')}
            </SheetDescription>
          </SheetHeader>

          <div className='flex flex-col gap-4 px-4 pb-4'>
            {editingId !== 'new' && detail === null && (
              <div
                role='status'
                className='flex items-center justify-between gap-2 text-sm'
              >
                {detailLoading
                  ? t('Loading...')
                  : t('Failed to load pricing group detail')}
                {!detailLoading && (
                  <Button
                    variant='outline'
                    onClick={() => {
                      const row = rows.find((item) => item.id === editingId)
                      if (row) void openEdit(row)
                    }}
                  >
                    {t('Retry')}
                  </Button>
                )}
              </div>
            )}
            <section className='flex flex-col gap-3'>
              <h4 className='text-sm font-medium'>{t('Basic information')}</h4>
              <div className='grid grid-cols-1 gap-3 sm:grid-cols-2'>
                <label className='flex flex-col gap-1 text-xs'>
                  <span className='text-muted-foreground'>
                    {t('Group name')}
                  </span>
                  <Input
                    value={form.name}
                    disabled={formDisabled}
                    onChange={(e) =>
                      setForm((f) => ({ ...f, name: e.target.value }))
                    }
                  />
                </label>
                <label className='flex flex-col gap-1 text-xs'>
                  <span className='text-muted-foreground'>
                    {t('Base ratio')}
                  </span>
                  <Input
                    type='number'
                    min={0}
                    step='0.01'
                    value={form.ratio}
                    disabled={formDisabled}
                    className={cn(
                      formBelowCost && 'border-amber-500 dark:border-amber-400'
                    )}
                    aria-describedby={
                      formBelowCost ? formCostWarningId : undefined
                    }
                    onChange={(e) =>
                      setForm((f) => ({ ...f, ratio: e.target.value }))
                    }
                  />
                </label>
                <label className='flex flex-col gap-1 text-xs'>
                  <span className='text-muted-foreground'>
                    {t('Cost ratio')}
                  </span>
                  <Input
                    type='number'
                    min={0}
                    step='0.01'
                    value={form.costRatio}
                    disabled={formDisabled}
                    onChange={(e) =>
                      setForm((f) => ({ ...f, costRatio: e.target.value }))
                    }
                  />
                  <span className='text-muted-foreground text-[11px]'>
                    {t(
                      'Warn when a configured ratio is below this cost line. 0 disables the check.'
                    )}
                  </span>
                </label>
              </div>
              {formBelowCost && (
                <Alert
                  id={formCostWarningId}
                  className='border-amber-500/40 bg-amber-100 text-amber-900 dark:bg-amber-950 dark:text-amber-200'
                >
                  <HugeiconsIcon icon={Alert02Icon} aria-hidden='true' />
                  <AlertTitle className='font-semibold'>
                    {t('Below cost')}
                  </AlertTitle>
                  <AlertDescription className='text-current'>
                    {describeCostWarning(formRatio, formCostRatio)}
                  </AlertDescription>
                </Alert>
              )}
              <label className='flex flex-col gap-1 text-xs'>
                <span className='text-muted-foreground'>
                  {t('Description')}
                </span>
                <Input
                  value={form.description}
                  disabled={formDisabled}
                  onChange={(e) =>
                    setForm((f) => ({ ...f, description: e.target.value }))
                  }
                />
              </label>
              <div className='flex items-center justify-between gap-2'>
                <span className='text-sm'>{t('Status')}</span>
                <div className='flex items-center gap-2'>
                  <Switch
                    checked={form.enabled}
                    disabled={formDisabled}
                    onCheckedChange={(checked) =>
                      setForm((f) => ({ ...f, enabled: checked }))
                    }
                  />
                  <span className='text-muted-foreground text-xs'>
                    {form.enabled ? t('Enabled') : t('Disabled')}
                  </span>
                </div>
              </div>
              <div className='flex items-center justify-between gap-2'>
                <div className='flex min-w-0 flex-col'>
                  <span className='text-sm'>{t('User selectable')}</span>
                  <span className='text-muted-foreground text-xs'>
                    {t(
                      'Off means no new authorization; users already authorized keep their access.'
                    )}
                  </span>
                </div>
                <div className='flex shrink-0 items-center gap-2'>
                  <Switch
                    checked={form.userSelectable}
                    disabled={formDisabled}
                    onCheckedChange={(checked) =>
                      setForm((f) => ({ ...f, userSelectable: checked }))
                    }
                  />
                  <span className='text-muted-foreground text-xs'>
                    {form.userSelectable ? t('Yes') : t('No')}
                  </span>
                </div>
              </div>
              {detail ? (
                <p className='text-muted-foreground text-xs'>
                  {t(
                    'Affected: {{spread}} spread users · {{bound}} bound users',
                    {
                      spread: detail.spread_user_count,
                      bound: detail.bound_user_count,
                    }
                  )}
                </p>
              ) : null}
            </section>

            {detail && <PricingGroupBoundUsers users={detail.bound_users} />}

            {accounts.length > 0 && (
              <section className='flex flex-col gap-2'>
                <h4 className='text-sm font-medium'>{t('Accounts')}</h4>
                <div className='overflow-hidden rounded-md border'>
                  <div className='text-muted-foreground bg-muted/30 grid grid-cols-[minmax(0,1fr)_80px_72px] gap-2 border-b px-3 py-1.5 text-xs'>
                    <span>{t('Account')}</span>
                    <span>{t('Channel')}</span>
                    <span>{t('Status')}</span>
                  </div>
                  {accounts.slice(0, 50).map((account) => (
                    <div
                      key={account.key}
                      className='grid grid-cols-[minmax(0,1fr)_80px_72px] gap-2 border-b px-3 py-1.5 text-xs last:border-b-0'
                    >
                      <span className='truncate'>
                        {t('Account #{{index}}', { index: account.index })}
                      </span>
                      <span className='text-muted-foreground truncate'>
                        {account.channel}
                      </span>
                      <span
                        className={account.enabled ? '' : 'text-destructive'}
                      >
                        {account.enabled ? t('Normal') : t('Rate limited')}
                      </span>
                    </div>
                  ))}
                </div>
              </section>
            )}

            {(editingId === 'new' || detail) && (
              <section className='flex flex-col gap-2'>
                <h4 className='text-sm font-medium'>{t('Channels')}</h4>
                {detail?.channels.length ? (
                  <ul className='max-h-56 divide-y overflow-y-auto rounded-md border'>
                    {detail.channels.map((channel) => (
                      <li
                        key={channel.id}
                        className='flex items-center justify-between gap-2 px-3 py-1.5 text-xs'
                      >
                        <span className='min-w-0 truncate' title={channel.name}>
                          {channel.name}
                        </span>
                        <span className='text-muted-foreground shrink-0'>
                          {channel.status === 1 ? t('Enabled') : t('Disabled')}
                        </span>
                      </li>
                    ))}
                  </ul>
                ) : (
                  <p className='text-muted-foreground text-xs'>
                    {t('No channels found')}
                  </p>
                )}
              </section>
            )}
          </div>

          <SheetFooter className='mt-auto'>
            <Button variant='outline' onClick={requestClose}>
              {t('Cancel')}
            </Button>
            <Button
              onClick={() => void saveForm()}
              disabled={
                saving ||
                props.isSubmitting ||
                !editable ||
                (editingId !== 'new' && detail === null)
              }
            >
              {saving ? t('Saving...') : t('Save group')}
            </Button>
          </SheetFooter>
        </SheetContent>
      </Sheet>

      <AlertDialog
        open={pendingClose}
        onOpenChange={(open) => {
          if (!open) setPendingClose(false)
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t('Discard unsaved changes?')}</AlertDialogTitle>
            <AlertDialogDescription>
              {t(
                'The pricing group edits in this panel have not been saved and will be discarded.'
              )}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{t('Cancel')}</AlertDialogCancel>
            <AlertDialogAction
              className='bg-destructive hover:bg-destructive/90 text-white'
              onClick={closeSheet}
            >
              {t('Discard')}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <Dialog
        open={legacyUnmigratedOpen}
        onOpenChange={setLegacyUnmigratedOpen}
      >
        <DialogContent className='sm:max-w-md'>
          <DialogHeader>
            <DialogTitle>{t('Legacy groups not migrated')}</DialogTitle>
            <DialogDescription>
              {t(
                'These groups exist in the legacy GroupRatio config but have no pricing group. Under the v4 read path they are not routed or billed. Create a pricing group with the same name if they should still be used.'
              )}
            </DialogDescription>
          </DialogHeader>
          <ul className='max-h-72 divide-y overflow-y-auto rounded-md border'>
            {legacyUnmigrated.map((item) => (
              <li
                key={item.name}
                className='flex items-center justify-between gap-2 px-3 py-1.5 text-xs'
              >
                <span className='min-w-0 truncate'>{item.name}</span>
                <span className='text-muted-foreground shrink-0 tabular-nums'>
                  {t('Legacy ratio')} {item.ratio}
                </span>
              </li>
            ))}
          </ul>
          <DialogFooter>
            <Button
              variant='outline'
              onClick={() => setLegacyUnmigratedOpen(false)}
            >
              {t('Close')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <AlertDialog
        open={pendingDisable !== null}
        onOpenChange={(open) => {
          if (!open) setPendingDisable(null)
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>
              {t('Turn off user selectable?')}
            </AlertDialogTitle>
            <AlertDialogDescription>
              {t(
                '"{{group}}" will no longer be available for new authorizations. {{count}} user(s) already authorized keep their access.',
                {
                  group: pendingDisable?.name ?? '',
                  count: pendingDisable?.bound_user_count ?? 0,
                }
              )}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{t('Cancel')}</AlertDialogCancel>
            <AlertDialogAction
              onClick={() => {
                const target = pendingDisable
                setPendingDisable(null)
                if (target) editRow(target, { userSelectable: false })
              }}
            >
              {t('Confirm')}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </Collapsible>
  )
}
