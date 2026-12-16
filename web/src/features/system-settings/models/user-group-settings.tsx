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
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { ChevronDown, Plus } from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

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
  Popover,
  PopoverContent,
  PopoverTrigger,
} from '@/components/ui/popover'
import {
  ADMIN_PERMISSION_ACTIONS,
  ADMIN_PERMISSION_RESOURCES,
  hasPermission,
} from '@/lib/admin-permissions'
import { cn, formatRatio } from '@/lib/utils'
import { useAuthStore } from '@/stores/auth-store'

import {
  clearTopupOrphan,
  deleteUserGroup,
  getPricingGroups,
  getUserGroupDefaults,
  updateUserGroupDefaults,
  type TopupOrphanRow,
  type UserGroupDefaultsRow,
} from './pricing-groups-api'

// 充值倍率与定价倍率同口径：(0, 100]。
const MAX_TOPUP_RATIO = 100

type EditTarget = { kind: 'existing'; userGroup: string } | { kind: 'new' }

/**
 * 用户分组设置（分组定价页，位于定价分组表与旧配置快照之间）。
 *
 * 每个用户分组一行，维护：
 *  - 默认可见定价分组：新建用户 / 首次分配分组时套用（只在 v4 读路径下生效，回滚态隐藏）。
 *    列内直接编辑，不再需要打开弹窗；打开「新增用户分组」时仍可一并设置。
 *  - 充值倍率：按用户所在分组计算充值金额，两种读路径都生效；只有 root 能改。
 *
 * 另列两类只读清单，由管理员人工判断：只剩模板的残留用户分组、以及充值倍率里
 * 已经不对应任何用户分组的旧键。
 */
export function UserGroupSettings() {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const currentUser = useAuthStore((s) => s.auth.user)
  // 模板接口需要 pricing_group_write：没有的管理员整块不渲染，避免必然 403。
  const canWrite = hasPermission(
    currentUser,
    ADMIN_PERMISSION_RESOURCES.PRICING_GROUP,
    ADMIN_PERMISSION_ACTIONS.PRICING_GROUP_WRITE
  )
  // 候选分组列表走 GET /api/pricing_groups/，后端要的是 pricing_group_authorize，
  // 不是 write。只有写权限的管理员能进模板界面却拿不到候选，会看到一张报错空表。
  const canRead = hasPermission(
    currentUser,
    ADMIN_PERMISSION_RESOURCES.PRICING_GROUP,
    ADMIN_PERMISSION_ACTIONS.PRICING_GROUP_AUTHORIZE
  )
  const [open, setOpen] = useState(false)
  const [editTarget, setEditTarget] = useState<EditTarget | null>(null)
  const [newUserGroupName, setNewUserGroupName] = useState('')
  const [newTemplateDraft, setNewTemplateDraft] = useState<string[]>([])
  const [topupDraft, setTopupDraft] = useState('')
  const [saving, setSaving] = useState(false)
  // 默认可见分组的内联编辑器：同一时间只展开一行。
  const [templateEditGroup, setTemplateEditGroup] = useState<string | null>(
    null
  )
  const [templateDraft, setTemplateDraft] = useState<string[]>([])
  const [templateSaving, setTemplateSaving] = useState(false)
  const [cleanupTarget, setCleanupTarget] = useState<string | null>(null)
  const [topupClearTarget, setTopupClearTarget] =
    useState<TopupOrphanRow | null>(null)

  const settingsQuery = useQuery({
    queryKey: ['user-group-settings'],
    queryFn: getUserGroupDefaults,
    enabled: canWrite,
    staleTime: 60_000,
  })
  // 只在需要候选时拉定价分组：折叠态整块不可见，展开后才有编辑入口。
  const v4Enabled = settingsQuery.data?.data?.v4_enabled === true
  const pricingGroupsQuery = useQuery({
    queryKey: ['pricing-groups-for-template'],
    queryFn: getPricingGroups,
    enabled:
      canWrite &&
      canRead &&
      v4Enabled &&
      (open || editTarget !== null || templateEditGroup !== null),
    staleTime: 60_000,
  })

  if (!canWrite) return null

  const data = settingsQuery.data?.data
  const rows = data?.rows ?? []
  const orphanGroups = data?.orphan_groups ?? []
  const topupOrphans = data?.topup_orphans ?? []
  const canEditTopup = data?.can_edit_topup === true
  // 能新加进模板的定价分组：启用且用户可选。已被停用/取消可选的分组不能新加，
  // 但模板里已有的必须继续展示，否则管理员看不到、也无法移除它。
  const selectableGroupNames = (pricingGroupsQuery.data?.data ?? [])
    .filter((group) => group.status === 1 && group.user_selectable)
    .map((group) => group.name)
  // 非 root 拿不到充值倍率（接口对非 root 一律置空）：不能按 null 统计，
  // 否则徽标会把所有分组都算成「未设置」，与事实相反。
  const unsetTopupCount = canEditTopup
    ? rows.filter(
        (row) =>
          row.topup_ratio == null && !orphanGroups.includes(row.user_group)
      ).length
    : 0
  const settingsFailed =
    settingsQuery.isError || settingsQuery.data?.success === false

  const refresh = async () => {
    await queryClient.invalidateQueries({ queryKey: ['user-group-settings'] })
    // 用户抽屉与用户列表筛选共用的分组名缓存。
    await queryClient.invalidateQueries({ queryKey: ['user-group-names'] })
    // 模板里的分组名可能变了，定价分组表的候选与改名结论要重新取。
    await queryClient.invalidateQueries({
      queryKey: ['pricing-groups-for-template'],
    })
  }

  const openEdit = (row: UserGroupDefaultsRow) => {
    setEditTarget({ kind: 'existing', userGroup: row.user_group })
    setTopupDraft(row.topup_ratio == null ? '' : String(row.topup_ratio))
  }

  const openCreate = () => {
    setEditTarget({ kind: 'new' })
    setNewUserGroupName('')
    setNewTemplateDraft([])
    setTopupDraft('')
  }

  const editingRow =
    editTarget?.kind === 'existing'
      ? rows.find((row) => row.user_group === editTarget.userGroup)
      : undefined

  // 内联编辑默认可见分组：只写模板，不碰充值倍率（topupRatio 传 undefined）。
  const openTemplateEditor = (row: UserGroupDefaultsRow) => {
    setTemplateEditGroup(row.user_group)
    setTemplateDraft(row.group_names ?? [])
  }

  const saveTemplate = async () => {
    if (!templateEditGroup) return
    setTemplateSaving(true)
    try {
      const res = await updateUserGroupDefaults(
        templateEditGroup,
        templateDraft
      )
      if (!res.success) {
        toast.error(res.message || t('Failed to save user group settings'))
        return
      }
      toast.success(t('User group settings saved'))
      setTemplateEditGroup(null)
      await refresh()
    } catch {
      toast.error(t('Failed to save user group settings'))
    } finally {
      setTemplateSaving(false)
    }
  }

  const save = async () => {
    if (!editTarget) return
    const userGroup =
      editTarget.kind === 'new' ? newUserGroupName.trim() : editTarget.userGroup
    if (!userGroup) {
      toast.error(t('User group is required'))
      return
    }
    if (
      editTarget.kind === 'new' &&
      rows.some((row) => row.user_group === userGroup)
    ) {
      toast.error(t('A user group with this name already exists'))
      return
    }

    // 充值倍率三态：未改动 → 不发送；清空 → null（回到默认 1）；数字 → 写入。
    let topupRatio: number | null | undefined
    if (canEditTopup) {
      const previous =
        editingRow?.topup_ratio == null ? '' : String(editingRow.topup_ratio)
      const raw = topupDraft.trim()
      if (raw !== previous) {
        if (raw === '') {
          topupRatio = null
        } else {
          const value = Number(raw)
          if (
            !Number.isFinite(value) ||
            value <= 0 ||
            value > MAX_TOPUP_RATIO
          ) {
            toast.error(
              t('Top-up ratio must be greater than 0 and at most 100')
            )
            return
          }
          topupRatio = value
        }
      }
    }

    // 模板有独立的内联编辑入口：改充值倍率时不回传模板，
    // 否则会用本地 60s 内的旧快照覆盖别人刚保存的模板。
    // 新建用户分组时没有模板可覆盖，才把勾选结果一并提交。
    if (editTarget.kind === 'existing' && !editingRow) {
      toast.error(t('Failed to save user group settings'))
      return
    }

    setSaving(true)
    try {
      const res = await updateUserGroupDefaults(
        userGroup,
        editTarget.kind === 'new' ? newTemplateDraft : undefined,
        topupRatio
      )
      if (!res.success) {
        toast.error(res.message || t('Failed to save user group settings'))
        return
      }
      toast.success(t('User group settings saved'))
      setEditTarget(null)
      await refresh()
    } catch {
      toast.error(t('Failed to save user group settings'))
    } finally {
      setSaving(false)
    }
  }

  const cleanupTemplate = async (group: string) => {
    try {
      const res = await deleteUserGroup(group)
      if (!res.success) {
        toast.error(res.message || t('Failed to save user group settings'))
        return
      }
      toast.success(t('Template cleaned up'))
      await refresh()
    } catch {
      toast.error(t('Failed to save user group settings'))
    }
  }

  const clearTopup = async (group: string) => {
    try {
      const res = await clearTopupOrphan(group)
      if (!res.success) {
        toast.error(res.message || t('Failed to save user group settings'))
        return
      }
      toast.success(t('Top-up ratio cleared'))
      await refresh()
    } catch {
      toast.error(t('Failed to save user group settings'))
    }
  }

  // 内联编辑器的候选：可新增的分组 + 模板里已存在但已不可用的分组（可移除）。
  const templateOptions = [
    ...new Set([...selectableGroupNames, ...templateDraft]),
  ]
  // 弹层里的勾选是独立草稿，不参与页面级保存：折叠或切页前必须让它在表头上可见，
  // 否则未保存的模板改动会静默丢失。
  const templateDirtyRow =
    templateEditGroup === null
      ? undefined
      : rows.find((row) => row.user_group === templateEditGroup)
  const templateDirty =
    templateDirtyRow !== undefined &&
    (templateDraft.length !== templateDirtyRow.group_names.length ||
      templateDraft.some((name) => !templateDirtyRow.group_names.includes(name)))

  return (
    <Collapsible
      open={open}
      onOpenChange={setOpen}
      className='rounded-md border'
    >
      <CollapsibleTrigger className='hover:bg-muted/40 flex w-full items-center justify-between gap-3 px-3 py-2 text-left'>
        <div className='flex min-w-0 flex-wrap items-center gap-2'>
          <span className='text-sm font-medium'>
            {t('User group settings')}
          </span>
          <span className='text-muted-foreground text-xs'>
            {t('{{count}} user groups', { count: rows.length })}
          </span>
          {unsetTopupCount > 0 && (
            <Badge variant='outline' className='text-[11px]'>
              {t('{{count}} without top-up ratio', { count: unsetTopupCount })}
            </Badge>
          )}
          {topupOrphans.length > 0 && (
            <Badge
              variant='outline'
              className='border-amber-500/40 text-[11px] text-amber-700 dark:text-amber-400'
            >
              {t('{{count}} leftover top-up ratios', {
                count: topupOrphans.length,
              })}
            </Badge>
          )}
          {templateDirty && (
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

      <CollapsibleContent className='border-t'>
        <div className='flex flex-wrap items-start justify-between gap-2 px-3 py-2'>
          <p className='text-muted-foreground max-w-2xl text-xs'>
            {v4Enabled
              ? t(
                  'Default visible groups are applied once when a user is created or first assigned to the group. Top-up ratio multiplies the price users in this group pay for top-ups.'
                )
              : t(
                  'Top-up ratio multiplies the price users in this group pay for top-ups. Default visible groups take effect after the v4 read path is enabled.'
                )}
          </p>
          <Button size='sm' variant='outline' onClick={openCreate}>
            <Plus className='mr-1 size-4' />
            {t('Add user group')}
          </Button>
        </div>

        {settingsQuery.isLoading && (
          <p className='text-muted-foreground px-3 py-4 text-xs'>
            {t('Loading...')}
          </p>
        )}
        {!settingsQuery.isLoading && settingsFailed && (
          <div className='flex items-center justify-between gap-2 px-3 py-4 text-xs'>
            <span className='text-destructive'>
              {settingsQuery.data?.message ||
                t('Failed to load user group settings')}
            </span>
            <Button
              size='sm'
              variant='outline'
              onClick={() => void settingsQuery.refetch()}
            >
              {t('Retry')}
            </Button>
          </div>
        )}
        {!settingsQuery.isLoading && !settingsFailed && (
          <div className='overflow-x-auto'>
            <table className='w-full min-w-[560px] text-sm'>
              <thead className='text-muted-foreground bg-muted/30 text-xs'>
                <tr className='border-y'>
                  <th className='px-3 py-2 text-left font-normal'>
                    {t('User group')}
                  </th>
                  <th className='px-3 py-2 text-right font-normal'>
                    {t('Users')}
                  </th>
                  {v4Enabled && (
                    <th className='px-3 py-2 text-left font-normal'>
                      {t('Default visible groups')}
                    </th>
                  )}
                  <th className='px-3 py-2 text-right font-normal'>
                    {t('Top-up ratio')}
                  </th>
                  <th className='px-3 py-2 text-right font-normal'>
                    {t('Actions')}
                  </th>
                </tr>
              </thead>
              <tbody>
                {rows.map((row) => {
                  const isOrphan = orphanGroups.includes(row.user_group)
                  return (
                    <tr
                      key={row.user_group}
                      className='border-b last:border-b-0'
                    >
                      <td className='px-3 py-2'>
                        <div className='flex items-center gap-2'>
                          <span className='truncate'>{row.user_group}</span>
                          {isOrphan && (
                            <Badge
                              variant='outline'
                              className='shrink-0 text-[10px]'
                            >
                              {t('No users in this group')}
                            </Badge>
                          )}
                        </div>
                      </td>
                      <td className='px-3 py-2 text-right tabular-nums'>
                        {row.user_count ?? 0}
                      </td>
                      {v4Enabled && (
                        <td className='px-3 py-2'>
                          <Popover
                            open={templateEditGroup === row.user_group}
                            onOpenChange={(isOpen) => {
                              if (isOpen) {
                                openTemplateEditor(row)
                                return
                              }
                              if (!templateSaving) setTemplateEditGroup(null)
                            }}
                          >
                            <PopoverTrigger
                              render={
                                <Button
                                  type='button'
                                  variant='ghost'
                                  size='sm'
                                  className='h-auto w-full justify-start gap-1 px-1 py-1'
                                  disabled={templateSaving}
                                  aria-label={t('Edit default visible groups')}
                                />
                              }
                            >
                              <span className='flex flex-wrap items-center gap-1'>
                                {row.group_names.length > 0 ? (
                                  <>
                                    {row.group_names.slice(0, 3).map((name) => (
                                      <Badge key={name} variant='outline'>
                                        {name}
                                      </Badge>
                                    ))}
                                    {row.group_names.length > 3 && (
                                      <Badge variant='secondary'>
                                        +{row.group_names.length - 3}
                                      </Badge>
                                    )}
                                  </>
                                ) : (
                                  <span className='text-muted-foreground text-xs'>
                                    {t('Empty visible set')}
                                  </span>
                                )}
                              </span>
                            </PopoverTrigger>
                            <PopoverContent
                              className='w-64'
                              align='start'
                              aria-label={t(
                                'Default visible groups for {{group}}',
                                { group: row.user_group }
                              )}
                            >
                              {canRead && pricingGroupsQuery.isLoading && (
                                <p className='text-muted-foreground text-xs'>
                                  {t('Loading...')}
                                </p>
                              )}
                              {/* 取不到候选时不能当成「没有分组」：那样已选中的分组会被
                                  全部标成不可用，管理员会误解为模板失效。 */}
                              {!canRead && (
                                <p className='text-muted-foreground text-xs'>
                                  {t('No permission to perform this action')}
                                </p>
                              )}
                              {canRead &&
                                !pricingGroupsQuery.isLoading &&
                                pricingGroupsQuery.isError && (
                                  <div className='flex items-center justify-between gap-2 text-xs'>
                                    <span className='text-destructive'>
                                      {t('Failed to load pricing groups')}
                                    </span>
                                    <Button
                                      size='sm'
                                      variant='outline'
                                      onClick={() => void pricingGroupsQuery.refetch()}
                                    >
                                      {t('Retry')}
                                    </Button>
                                  </div>
                                )}
                              {!pricingGroupsQuery.isLoading &&
                                !pricingGroupsQuery.isError &&
                                canRead &&
                                templateOptions.length === 0 && (
                                  <p className='text-muted-foreground text-xs'>
                                    {t('No pricing groups available')}
                                  </p>
                                )}
                              {!pricingGroupsQuery.isLoading &&
                                !pricingGroupsQuery.isError &&
                                canRead &&
                                templateOptions.length > 0 && (
                                  <div className='flex max-h-60 flex-col gap-1 overflow-y-auto'>
                                    {templateOptions.map((name) => {
                                      const available =
                                        selectableGroupNames.includes(name)
                                      const checked =
                                        templateDraft.includes(name)
                                      return (
                                        <label
                                          key={name}
                                          className='flex items-center gap-2 text-xs'
                                        >
                                          <Checkbox
                                            checked={checked}
                                            // 已不可用的分组只能移除，不能再加回来。
                                            disabled={
                                              templateSaving ||
                                              (!available && !checked)
                                            }
                                            onCheckedChange={(next) =>
                                              setTemplateDraft((current) => {
                                                if (next !== true) {
                                                  return current.filter(
                                                    (item) => item !== name
                                                  )
                                                }
                                                return current.includes(name)
                                                  ? current
                                                  : [...current, name]
                                              })
                                            }
                                          />
                                          <span className='truncate'>
                                            {name}
                                          </span>
                                          {!available && (
                                            <Badge
                                              variant='outline'
                                              className='shrink-0 text-[10px]'
                                            >
                                              {t('Unavailable')}
                                            </Badge>
                                          )}
                                        </label>
                                      )
                                    })}
                                  </div>
                                )}
                              <div className='flex justify-end gap-2'>
                                <Button
                                  size='sm'
                                  variant='outline'
                                  disabled={templateSaving}
                                  onClick={() => setTemplateEditGroup(null)}
                                >
                                  {t('Cancel')}
                                </Button>
                                <Button
                                  size='sm'
                                  disabled={
                                    templateSaving ||
                                    pricingGroupsQuery.isLoading
                                  }
                                  onClick={() => void saveTemplate()}
                                >
                                  {templateSaving ? t('Saving...') : t('Save')}
                                </Button>
                              </div>
                            </PopoverContent>
                          </Popover>
                        </td>
                      )}
                      <td className='px-3 py-2 text-right tabular-nums'>
                        {!canEditTopup && (
                          // 非 root 读不到充值倍率：显示占位，不要误报成「未设置」。
                          <span className='text-muted-foreground text-xs'>
                            —
                          </span>
                        )}
                        {canEditTopup && row.topup_ratio == null && (
                          <span className='text-muted-foreground text-xs'>
                            {t('Not set')}
                          </span>
                        )}
                        {canEditTopup &&
                          row.topup_ratio != null &&
                          formatRatio(row.topup_ratio)}
                      </td>
                      <td className='px-3 py-2'>
                        <div className='flex justify-end gap-2'>
                          {isOrphan && (
                            <Button
                              size='sm'
                              variant='outline'
                              onClick={() => setCleanupTarget(row.user_group)}
                            >
                              {t('Clean up template')}
                            </Button>
                          )}
                          <Button
                            size='sm'
                            variant='outline'
                            onClick={() => openEdit(row)}
                          >
                            {t('Edit')}
                          </Button>
                        </div>
                      </td>
                    </tr>
                  )
                })}
              </tbody>
            </table>
          </div>
        )}

        {topupOrphans.length > 0 && (
          <div className='border-t px-3 py-3'>
            <p className='text-sm font-medium'>
              {t('Top-up ratios without a user group')}
            </p>
            <p className='text-muted-foreground mt-1 text-xs'>
              {t(
                'These keys exist in the top-up ratio config but no user belongs to a group with that name, so they have no effect. They usually come from old pricing group names. Review each one; if it should apply to a user group, set it on that group above, then clear the old key.'
              )}
            </p>
            <ul className='mt-2 divide-y rounded-md border'>
              {topupOrphans.map((item) => (
                <li
                  key={item.user_group}
                  className='flex items-center justify-between gap-2 px-3 py-1.5 text-xs'
                >
                  <span className='min-w-0 truncate'>{item.user_group}</span>
                  <div className='flex shrink-0 items-center gap-3'>
                    <span className='tabular-nums'>
                      {formatRatio(item.topup_ratio)}
                    </span>
                    {canEditTopup && (
                      <Button
                        size='sm'
                        variant='outline'
                        onClick={() => setTopupClearTarget(item)}
                      >
                        {t('Clear')}
                      </Button>
                    )}
                  </div>
                </li>
              ))}
            </ul>
          </div>
        )}
      </CollapsibleContent>

      <Dialog
        open={editTarget !== null}
        onOpenChange={(isOpen) => {
          if (!isOpen && !saving) setEditTarget(null)
        }}
      >
        <DialogContent className='sm:max-w-md'>
          <DialogHeader>
            <DialogTitle>
              {editTarget?.kind === 'new'
                ? t('Add user group')
                : t('Edit user group')}
            </DialogTitle>
            {editTarget?.kind === 'existing' && (
              <DialogDescription>
                {t('User group: {{group}}', { group: editTarget.userGroup })}
                {' · '}
                {t('{{count}} users', { count: editingRow?.user_count ?? 0 })}
              </DialogDescription>
            )}
          </DialogHeader>

          {editTarget?.kind === 'new' && (
            <label className='flex flex-col gap-1 text-sm'>
              <span>{t('User group name')}</span>
              <Input
                autoFocus
                value={newUserGroupName}
                onChange={(event) => setNewUserGroupName(event.target.value)}
                disabled={saving}
              />
            </label>
          )}

          <label className='flex flex-col gap-1 text-sm'>
            <span>{t('Top-up ratio')}</span>
            <Input
              type='number'
              min={0}
              max={MAX_TOPUP_RATIO}
              step='0.01'
              placeholder={t('Not set (counts as 1)')}
              value={topupDraft}
              onChange={(event) => setTopupDraft(event.target.value)}
              disabled={saving || !canEditTopup}
              aria-describedby='topup-ratio-hint'
            />
            <span
              id='topup-ratio-hint'
              className='text-muted-foreground text-xs'
            >
              {canEditTopup
                ? t('Leave empty to remove it and fall back to 1.')
                : t('Only the root user can change the top-up ratio.')}
            </span>
          </label>

          {v4Enabled && editTarget?.kind === 'new' && (
            <div className='flex flex-col gap-1 text-sm'>
              <span>{t('Default visible groups')}</span>
              {canRead && pricingGroupsQuery.isLoading && (
                <p className='text-muted-foreground text-xs'>
                  {t('Loading...')}
                </p>
              )}
              {!canRead && (
                <p className='text-muted-foreground text-xs'>
                  {t('No permission to perform this action')}
                </p>
              )}
              {canRead &&
                !pricingGroupsQuery.isLoading &&
                pricingGroupsQuery.isError && (
                <div className='flex items-center gap-2'>
                  <p className='text-destructive text-xs'>
                    {t('Failed to load pricing groups')}
                  </p>
                  <Button
                    type='button'
                    variant='outline'
                    size='sm'
                    onClick={() => void pricingGroupsQuery.refetch()}
                  >
                    {t('Retry')}
                  </Button>
                </div>
              )}
              {canRead &&
                !pricingGroupsQuery.isLoading &&
                !pricingGroupsQuery.isError && (
                  <div className='grid max-h-60 grid-cols-1 gap-1 overflow-y-auto rounded-md border p-2 sm:grid-cols-2'>
                    {selectableGroupNames.map((name) => (
                      <label
                        key={name}
                        className='flex items-center gap-2 text-xs'
                      >
                        <Checkbox
                          checked={newTemplateDraft.includes(name)}
                          disabled={saving}
                          onCheckedChange={(checked) =>
                            setNewTemplateDraft((current) => {
                              if (checked !== true) {
                                return current.filter(
                                  (item) => item !== name
                                )
                              }
                              return current.includes(name)
                                ? current
                                : [...current, name]
                            })
                          }
                        />
                        <span className='truncate'>{name}</span>
                      </label>
                    ))}
                  </div>
                )}
            </div>
          )}

          <DialogFooter>
            <Button
              variant='outline'
              disabled={saving}
              onClick={() => setEditTarget(null)}
            >
              {t('Cancel')}
            </Button>
            <Button onClick={() => void save()} disabled={saving}>
              {saving ? t('Saving...') : t('Save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <AlertDialog
        open={cleanupTarget !== null}
        onOpenChange={(isOpen) => {
          if (!isOpen) setCleanupTarget(null)
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t('Clean up template?')}</AlertDialogTitle>
            <AlertDialogDescription>
              {t(
                '"{{group}}" has no users. Its default visible groups template will be removed. This cannot be undone.',
                { group: cleanupTarget ?? '' }
              )}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{t('Cancel')}</AlertDialogCancel>
            <AlertDialogAction
              className='bg-destructive hover:bg-destructive/90 text-white'
              onClick={() => {
                const target = cleanupTarget
                setCleanupTarget(null)
                if (target) void cleanupTemplate(target)
              }}
            >
              {t('Confirm')}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog
        open={topupClearTarget !== null}
        onOpenChange={(isOpen) => {
          if (!isOpen) setTopupClearTarget(null)
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t('Clear top-up ratio?')}</AlertDialogTitle>
            <AlertDialogDescription>
              {t(
                'Remove the top-up ratio {{ratio}} for "{{group}}". No user group uses this key now. If a user group with this name is created later, its top-up ratio will start at 1.',
                {
                  group: topupClearTarget?.user_group ?? '',
                  ratio: formatRatio(topupClearTarget?.topup_ratio),
                }
              )}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{t('Cancel')}</AlertDialogCancel>
            <AlertDialogAction
              className='bg-destructive hover:bg-destructive/90 text-white'
              onClick={() => {
                const target = topupClearTarget
                setTopupClearTarget(null)
                if (target) void clearTopup(target.user_group)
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
