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
import { zodResolver } from '@hookform/resolvers/zod'
import { useQuery } from '@tanstack/react-query'
import { Pencil } from 'lucide-react'
import { useEffect, useState } from 'react'
import { useForm } from 'react-hook-form'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { ConfirmDialog } from '@/components/confirm-dialog'
import {
  SideDrawerSection,
  sideDrawerContentClassName,
  sideDrawerFooterClassName,
  sideDrawerFormClassName,
  sideDrawerHeaderClassName,
  sideDrawerSwitchItemClassName,
} from '@/components/drawer-layout'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Combobox } from '@/components/ui/combobox'
import {
  Form,
  FormControl,
  FormDescription,
  FormField,
  FormItem,
  FormLabel,
  FormMessage,
} from '@/components/ui/form'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import {
  Sheet,
  SheetClose,
  SheetContent,
  SheetDescription,
  SheetFooter,
  SheetHeader,
  SheetTitle,
} from '@/components/ui/sheet'
import { Switch } from '@/components/ui/switch'
import { Textarea } from '@/components/ui/textarea'
import { useSystemOptions } from '@/features/system-settings/hooks/use-system-options'
import {
  ADMIN_PERMISSION_ACTIONS,
  ADMIN_PERMISSION_RESOURCES,
  EMPTY_PERMISSION_CATALOG,
  hasPermission,
  normalizeAdminPermissions,
} from '@/lib/admin-permissions'
import { getCurrencyDisplay, getCurrencyLabel } from '@/lib/currency'
import { formatQuota, parseQuotaFromDollars } from '@/lib/format'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import {
  createUser,
  updateUser,
  getUser,
  getGroups,
  getUserGroups,
  getPermissionCatalog,
} from '../api'
import { BINDING_FIELDS, ERROR_MESSAGES, SUCCESS_MESSAGES } from '../constants'
import {
  userFormSchema,
  type UserFormValues,
  USER_FORM_DEFAULT_VALUES,
  transformFormDataToPayload,
  transformUserToFormDefaults,
} from '../lib'
import type { User } from '../types'
import { GroupRateLimitsEditor } from './group-rate-limits-editor'
import { UserPricingGroupsEditor } from './user-pricing-groups-editor'
import { UserQuotaDialog } from './user-quota-dialog'
import { useUsers } from './users-provider'

type UsersMutateDrawerProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
  currentRow?: User
}

export function UsersMutateDrawer({
  open,
  onOpenChange,
  currentRow,
}: UsersMutateDrawerProps) {
  const { t } = useTranslation()
  const isUpdate = !!currentRow
  const { triggerRefresh } = useUsers()
  const currentUser = useAuthStore((s) => s.auth.user)
  const { data: systemOptions } = useSystemOptions()
  // 可见定价分组是 v4 的概念：旧读路径下这些授权不参与路由与计费，
  // 编辑器整块不渲染，避免管理员在这里配了却看不出「暂时不生效」。
  const v4ReadEnabled =
    systemOptions?.data?.find((item) => item.key === 'PricingGroupV2Read')
      ?.value === 'true'
  const [isSubmitting, setIsSubmitting] = useState(false)
  const [quotaDialogOpen, setQuotaDialogOpen] = useState(false)
  // 定价分组编辑器有独立的保存按钮：抽屉保存 / 关闭不会带上它的草稿，需要提醒。
  const [pricingGroupsDirty, setPricingGroupsDirty] = useState(false)
  const [pendingDiscardAction, setPendingDiscardAction] = useState<
    (() => void) | null
  >(null)
  const runAfterDiscardConfirm = (action: () => void) => {
    if (!pricingGroupsDirty) {
      action()
      return
    }
    setPendingDiscardAction(() => action)
  }
  /** GET /api/user/:id 返回的分组充值比例，给调整额度弹窗回显 */
  const [topupGroupRatio, setTopupGroupRatio] = useState<number | undefined>(
    undefined
  )

  // Fetch groups
  const { data: groupsData } = useQuery({
    queryKey: ['groups'],
    queryFn: getGroups,
    staleTime: 5 * 60 * 1000,
  })

  const groups = groupsData?.data || []

  // 专用 key：users-table / 令牌页的 ['user-groups'] 返回的是 {success,data} 等
  // 不同形状，共用 key 会串缓存，导致这里 userGroups.map 崩溃。
  const { data: userGroups = [], isError: userGroupsError } = useQuery({
    queryKey: ['user-group-names'],
    queryFn: getUserGroups,
    staleTime: 5 * 60 * 1000,
  })

  // Permission catalog is owned by the backend; fetched once and reused.
  const { data: permissionCatalog = EMPTY_PERMISSION_CATALOG } = useQuery({
    queryKey: ['admin-permission-catalog'],
    queryFn: getPermissionCatalog,
    staleTime: 5 * 60 * 1000,
  })

  const form = useForm<UserFormValues>({
    resolver: zodResolver(userFormSchema),
    defaultValues: USER_FORM_DEFAULT_VALUES,
  })

  // Load existing data when updating
  useEffect(() => {
    if (open && isUpdate && currentRow) {
      // For update, fetch fresh data
      void getUser(currentRow.id)
        .then((result) => {
          if (result.success && result.data) {
            form.reset(transformUserToFormDefaults(result.data))
            setTopupGroupRatio(result.data.topup_group_ratio)
          }
        })
        .catch(() => undefined)
    } else if (open && !isUpdate) {
      // For create, reset to defaults
      form.reset(USER_FORM_DEFAULT_VALUES)
      setTopupGroupRatio(undefined)
    }
  }, [open, isUpdate, currentRow, form])

  const { meta: currencyMeta } = getCurrencyDisplay()
  const currencyLabel = getCurrencyLabel()
  const tokensOnly = currencyMeta.kind === 'tokens'

  const currentQuotaRaw = form.watch('quota_dollars') || 0
  const selectedRole = form.watch('role')
  const canEditAdminPermissions = currentUser?.role === ROLE.SUPER_ADMIN
  const targetIsAdmin = (selectedRole ?? currentRow?.role ?? 0) >= ROLE.ADMIN

  const onSubmit = async (data: UserFormValues) => {
    if (!isUpdate) {
      const passwordLength = data.password?.length || 0
      if (passwordLength < 8 || passwordLength > 20) {
        form.setError('password', {
          type: 'manual',
          message: t('Password must be between 8 and 20 characters'),
        })
        return
      }
    }

    setIsSubmitting(true)
    try {
      const payload = transformFormDataToPayload(
        data,
        currentRow?.id,
        permissionCatalog
      )
      const result = isUpdate
        ? await updateUser(payload as typeof payload & { id: number })
        : await createUser(payload)

      if (result.success) {
        toast.success(
          isUpdate
            ? t(SUCCESS_MESSAGES.USER_UPDATED)
            : t(SUCCESS_MESSAGES.USER_CREATED)
        )
        // 用户已保存，但定价分组有独立保存按钮：有未保存草稿时先确认，
        // 避免直接关闭把管理员刚改的授权静默丢掉。
        runAfterDiscardConfirm(() => {
          setPricingGroupsDirty(false)
          onOpenChange(false)
        })
        triggerRefresh()
      } else {
        toast.error(
          result.message ||
            (isUpdate
              ? t(ERROR_MESSAGES.UPDATE_FAILED)
              : t(ERROR_MESSAGES.CREATE_FAILED))
        )
      }
    } catch {
      toast.error(t(ERROR_MESSAGES.UNEXPECTED))
    } finally {
      setIsSubmitting(false)
    }
  }

  const refreshUserData = async () => {
    if (!currentRow) return
    const result = await getUser(currentRow.id)
    if (result.success && result.data) {
      form.reset(transformUserToFormDefaults(result.data))
      setTopupGroupRatio(result.data.topup_group_ratio)
    }
    triggerRefresh()
  }

  return (
    <>
      <Sheet
        open={open}
        onOpenChange={(v) => {
          runAfterDiscardConfirm(() => {
            onOpenChange(v)
            if (!v) {
              form.reset()
              setPricingGroupsDirty(false)
            }
          })
        }}
      >
        <SheetContent
          className={sideDrawerContentClassName('sm:max-w-[600px]')}
        >
          <SheetHeader className={sideDrawerHeaderClassName()}>
            <SheetTitle>
              {isUpdate ? t('Update') : t('Create')} {t('User')}
            </SheetTitle>
            <SheetDescription>
              {isUpdate
                ? t('Update the user by providing necessary info.')
                : t('Add a new user by providing necessary info.')}
            </SheetDescription>
          </SheetHeader>
          <Form {...form}>
            <form
              id='user-form'
              onSubmit={form.handleSubmit(onSubmit)}
              className={sideDrawerFormClassName()}
            >
              {/* Basic Information */}
              <SideDrawerSection>
                <h3 className='text-sm font-medium'>
                  {t('Basic Information')}
                </h3>

                <FormField
                  control={form.control}
                  name='username'
                  render={({ field }) => (
                    <FormItem>
                      <FormLabel>{t('Username')}</FormLabel>
                      <FormControl>
                        <Input
                          {...field}
                          placeholder={t('Enter username')}
                          disabled={isUpdate}
                        />
                      </FormControl>
                      <FormMessage />
                    </FormItem>
                  )}
                />

                {!isUpdate && (
                  <FormField
                    control={form.control}
                    name='role'
                    render={({ field }) => (
                      <FormItem>
                        <FormLabel>{t('Role')}</FormLabel>
                        <Select
                          items={[
                            { value: '1', label: t('Common User') },
                            { value: '10', label: t('Admin') },
                          ]}
                          onValueChange={(value) =>
                            value !== null &&
                            field.onChange(Number.parseInt(value))
                          }
                          value={String(field.value)}
                        >
                          <FormControl>
                            <SelectTrigger>
                              <SelectValue placeholder={t('Select a role')} />
                            </SelectTrigger>
                          </FormControl>
                          <SelectContent alignItemWithTrigger={false}>
                            <SelectGroup>
                              <SelectItem value='1'>
                                {t('Common User')}
                              </SelectItem>
                              <SelectItem value='10'>{t('Admin')}</SelectItem>
                            </SelectGroup>
                          </SelectContent>
                        </Select>
                        <FormDescription>
                          {t("Set the user's role (cannot be Root)")}
                        </FormDescription>
                        <FormMessage />
                      </FormItem>
                    )}
                  />
                )}

                {!isUpdate && (
                  <FormField
                    control={form.control}
                    name='allow_online_topup'
                    render={({ field }) => (
                      <FormItem className={sideDrawerSwitchItemClassName()}>
                        <div className='flex flex-col gap-0.5'>
                          <FormLabel className='text-sm'>
                            {t('Allow online top-up')}
                          </FormLabel>
                          <FormDescription className='text-xs'>
                            {t('Allow this user to use online payment top-up.')}
                          </FormDescription>
                        </div>
                        <FormControl>
                          <Switch
                            checked={field.value === true}
                            onCheckedChange={field.onChange}
                          />
                        </FormControl>
                      </FormItem>
                    )}
                  />
                )}

                <FormField
                  control={form.control}
                  name='display_name'
                  render={({ field }) => (
                    <FormItem>
                      <FormLabel>{t('Display Name')}</FormLabel>
                      <FormControl>
                        <Input
                          {...field}
                          placeholder={t('Enter display name')}
                        />
                      </FormControl>
                      <FormDescription>
                        {t('Leave empty to use username')}
                      </FormDescription>
                      <FormMessage />
                    </FormItem>
                  )}
                />

                <FormField
                  control={form.control}
                  name='password'
                  render={({ field }) => (
                    <FormItem>
                      <FormLabel>{t('Password')}</FormLabel>
                      <FormControl>
                        <Input
                          {...field}
                          type='password'
                          placeholder={
                            isUpdate
                              ? t('Leave empty to keep unchanged')
                              : t('Enter password (8-20 characters)')
                          }
                        />
                      </FormControl>
                      <FormMessage />
                    </FormItem>
                  )}
                />

                {/* 邀请人：创建和编辑都显示，填用户名（不是 id） */}
                <FormField
                  control={form.control}
                  name='inviter_username'
                  render={({ field }) => (
                    <FormItem>
                      <FormLabel>{t('Inviter')}</FormLabel>
                      <FormControl>
                        <Input
                          {...field}
                          placeholder={t(
                            'Enter username, leave empty for no inviter'
                          )}
                        />
                      </FormControl>
                      <FormMessage />
                    </FormItem>
                  )}
                />

                {!isUpdate && (
                  <FormField
                    control={form.control}
                    name='settlement_currency'
                    render={({ field }) => (
                      <FormItem>
                        <FormLabel>{t('Settlement Currency')}</FormLabel>
                        <Select
                          items={[
                            { value: 'CNY', label: t('Settle in CNY') },
                            { value: 'USD', label: t('Settle in USD') },
                          ]}
                          onValueChange={field.onChange}
                          value={field.value ?? 'CNY'}
                        >
                          <FormControl>
                            <SelectTrigger>
                              <SelectValue
                                placeholder={t('Select settlement currency')}
                              />
                            </SelectTrigger>
                          </FormControl>
                          <SelectContent alignItemWithTrigger={false}>
                            <SelectGroup>
                              <SelectItem value='CNY'>
                                {t('Settle in CNY')}
                              </SelectItem>
                              <SelectItem value='USD'>
                                {t('Settle in USD')}
                              </SelectItem>
                            </SelectGroup>
                          </SelectContent>
                        </Select>
                        <FormMessage />
                      </FormItem>
                    )}
                  />
                )}
              </SideDrawerSection>

              {/* Group & Quota Settings (Update only) */}
              {isUpdate && (
                <SideDrawerSection>
                  <h3 className='text-sm font-medium'>{t('Group & Quota')}</h3>

                  <FormField
                    control={form.control}
                    name='group'
                    render={({ field }) => (
                      <FormItem>
                        <FormLabel>{t('Group')}</FormLabel>
                        <FormControl>
                          <Combobox
                            options={[
                              ...new Set([...userGroups, field.value ?? '']),
                            ]
                              .filter(Boolean)
                              .map((group) => ({
                                value: group,
                                label: group,
                              }))}
                            value={field.value}
                            onValueChange={(value) =>
                              field.onChange(value ?? '')
                            }
                            placeholder={t('Select a group')}
                            searchPlaceholder={t('Search groups...')}
                            emptyText={t('No group found.')}
                          />
                        </FormControl>
                        {userGroupsError && (
                          <p className='text-destructive text-xs'>
                            {t(
                              'Failed to load groups; refresh before changing it.'
                            )}
                          </p>
                        )}
                        <FormMessage />
                      </FormItem>
                    )}
                  />

                  <FormField
                    control={form.control}
                    name='quota_dollars'
                    render={({ field }) => (
                      <FormItem>
                        <FormLabel>
                          {t('Remaining Quota ({{currency}})', {
                            currency: currencyLabel,
                          })}
                        </FormLabel>
                        <div className='flex gap-2'>
                          <FormControl>
                            <Input
                              value={
                                tokensOnly
                                  ? String(field.value || 0)
                                  : (field.value || 0).toFixed(6)
                              }
                              readOnly
                              className='flex-1'
                            />
                          </FormControl>
                          <Button
                            type='button'
                            variant='outline'
                            onClick={() => setQuotaDialogOpen(true)}
                          >
                            <Pencil className='mr-1 h-4 w-4' />
                            {t('Adjust Quota')}
                          </Button>
                        </div>
                        <FormDescription>
                          {formatQuota(parseQuotaFromDollars(field.value || 0))}
                        </FormDescription>
                        <FormMessage />
                      </FormItem>
                    )}
                  />

                  <FormField
                    control={form.control}
                    name='max_concurrency'
                    render={({ field }) => {
                      const value = field.value ?? 0
                      return (
                        <FormItem>
                          <FormLabel>{t('Max concurrent requests')}</FormLabel>
                          <FormControl>
                            <div className='flex items-center gap-2'>
                              <Button
                                type='button'
                                size='sm'
                                variant={value === 0 ? 'default' : 'outline'}
                                onClick={() => field.onChange(0)}
                              >
                                {t('System default')}
                              </Button>
                              <Button
                                type='button'
                                size='sm'
                                variant={value < 0 ? 'default' : 'outline'}
                                onClick={() => field.onChange(-1)}
                              >
                                {t('Unlimited')}
                              </Button>
                              <Input
                                type='number'
                                min={1}
                                value={value > 0 ? value : ''}
                                onChange={(e) => {
                                  const n = Number(e.target.value)
                                  field.onChange(
                                    Number.isFinite(n) && n > 0 ? n : 0
                                  )
                                }}
                                placeholder={t('Custom limit')}
                                className='w-32'
                              />
                            </div>
                          </FormControl>
                          <FormDescription>
                            {t(
                              '0 = system default, -1 = unlimited, >0 = custom limit'
                            )}
                          </FormDescription>
                          <FormMessage />
                        </FormItem>
                      )
                    }}
                  />

                  <FormField
                    control={form.control}
                    name='group_rate_limits'
                    render={({ field, fieldState }) => (
                      <FormItem>
                        <FormLabel>{t('Per-group concurrency')}</FormLabel>
                        <FormControl>
                          <GroupRateLimitsEditor
                            value={field.value ?? []}
                            onChange={field.onChange}
                            groups={groups}
                          />
                        </FormControl>
                        <FormDescription>
                          {t(
                            "Total and per-group concurrency both apply; the stricter wins. With fallback on, over-limit requests hop once to the fallback channel configured on the request's own channel (429 if it has no usable fallback); with fallback off they get 429 rate_limit_exceeded immediately."
                          )}
                        </FormDescription>
                        {fieldState.error ? (
                          <p className='text-destructive text-sm'>
                            {t('Each row needs a different group')}
                          </p>
                        ) : null}
                      </FormItem>
                    )}
                  />

                  <FormField
                    control={form.control}
                    name='refusal_demote_override'
                    render={({ field }) => {
                      const value = field.value ?? 0
                      return (
                        <FormItem>
                          <FormLabel>
                            {t('Refusal demotion override')}
                          </FormLabel>
                          <FormControl>
                            <div className='flex items-center gap-2'>
                              <Button
                                type='button'
                                size='sm'
                                variant={value === 0 ? 'default' : 'outline'}
                                onClick={() => field.onChange(0)}
                              >
                                {t('Follow global')}
                              </Button>
                              <Button
                                type='button'
                                size='sm'
                                variant={value === 1 ? 'default' : 'outline'}
                                onClick={() => field.onChange(1)}
                              >
                                {t('Force enabled')}
                              </Button>
                              <Button
                                type='button'
                                size='sm'
                                variant={value < 0 ? 'default' : 'outline'}
                                onClick={() => field.onChange(-1)}
                              >
                                {t('Never demote')}
                              </Button>
                            </div>
                          </FormControl>
                          <FormDescription>
                            {t(
                              'Override refusal-rate demotion for this user. Follow global = use system setting; Force enabled = always subject to demotion; Never demote = exempt this user even when the global switch is on.'
                            )}
                          </FormDescription>
                          <FormMessage />
                        </FormItem>
                      )
                    }}
                  />

                  <FormField
                    control={form.control}
                    name='distill_detect_override'
                    render={({ field }) => {
                      const value = field.value ?? 0
                      return (
                        <FormItem>
                          <FormLabel>{t('Distillation detection')}</FormLabel>
                          <FormControl>
                            <div className='flex items-center gap-2'>
                              <Button
                                type='button'
                                size='sm'
                                variant={value === 0 ? 'default' : 'outline'}
                                onClick={() => field.onChange(0)}
                              >
                                {t('Follow global')}
                              </Button>
                              <Button
                                type='button'
                                size='sm'
                                variant={value === 1 ? 'default' : 'outline'}
                                onClick={() => field.onChange(1)}
                              >
                                {t('Force enabled')}
                              </Button>
                              <Button
                                type='button'
                                size='sm'
                                variant={value < 0 ? 'default' : 'outline'}
                                onClick={() => field.onChange(-1)}
                              >
                                {t('Exempt (off)')}
                              </Button>
                            </div>
                          </FormControl>
                          <FormDescription>
                            {t(
                              'Override distillation detection for this user. Follow global = use system setting; Force enabled = judge this user even when the global switch is off; Off = exempt this user.'
                            )}
                          </FormDescription>
                          <FormMessage />
                        </FormItem>
                      )
                    }}
                  />

                  <FormField
                    control={form.control}
                    name='distill_notify_override'
                    render={({ field }) => {
                      const value = field.value ?? 0
                      return (
                        <FormItem>
                          <FormLabel>
                            {t('Distill alert notify override')}
                          </FormLabel>
                          <FormControl>
                            <div className='flex items-center gap-2'>
                              <Button
                                type='button'
                                size='sm'
                                variant={value === 0 ? 'default' : 'outline'}
                                onClick={() => field.onChange(0)}
                              >
                                {t('Follow global')}
                              </Button>
                              <Button
                                type='button'
                                size='sm'
                                variant={value === 1 ? 'default' : 'outline'}
                                onClick={() => field.onChange(1)}
                              >
                                {t('Force notify')}
                              </Button>
                              <Button
                                type='button'
                                size='sm'
                                variant={value < 0 ? 'default' : 'outline'}
                                onClick={() => field.onChange(-1)}
                              >
                                {t('Never notify')}
                              </Button>
                            </div>
                          </FormControl>
                          <FormDescription>
                            {t(
                              'Whether to send this user a neutral distill alert. Default off to avoid tipping off distillers.'
                            )}
                          </FormDescription>
                          <FormMessage />
                        </FormItem>
                      )
                    }}
                  />

                  <FormField
                    control={form.control}
                    name='remark'
                    render={({ field }) => (
                      <FormItem>
                        <FormLabel>{t('Remark')}</FormLabel>
                        <FormControl>
                          <Textarea
                            {...field}
                            placeholder={t(
                              'Admin notes (only visible to admins)'
                            )}
                            rows={3}
                          />
                        </FormControl>
                        <FormMessage />
                      </FormItem>
                    )}
                  />

                  <FormField
                    control={form.control}
                    name='settlement_currency'
                    render={({ field }) => (
                      <FormItem>
                        <FormLabel>{t('Settlement Currency')}</FormLabel>
                        <Select
                          items={[
                            { value: 'CNY', label: t('Settle in CNY') },
                            { value: 'USD', label: t('Settle in USD') },
                          ]}
                          onValueChange={field.onChange}
                          value={field.value ?? 'CNY'}
                        >
                          <FormControl>
                            <SelectTrigger>
                              <SelectValue
                                placeholder={t('Select settlement currency')}
                              />
                            </SelectTrigger>
                          </FormControl>
                          <SelectContent alignItemWithTrigger={false}>
                            <SelectGroup>
                              <SelectItem value='CNY'>
                                {t('Settle in CNY')}
                              </SelectItem>
                              <SelectItem value='USD'>
                                {t('Settle in USD')}
                              </SelectItem>
                            </SelectGroup>
                          </SelectContent>
                        </Select>
                        <FormMessage />
                      </FormItem>
                    )}
                  />
                </SideDrawerSection>
              )}

              {/* Visible pricing groups (v4) */}
              {isUpdate &&
                v4ReadEnabled &&
                hasPermission(
                  currentUser,
                  ADMIN_PERMISSION_RESOURCES.PRICING_GROUP,
                  ADMIN_PERMISSION_ACTIONS.PRICING_GROUP_AUTHORIZE
                ) && (
                  <SideDrawerSection>
                    <h3 className='text-sm font-medium'>
                      {t('Visible pricing groups')}
                    </h3>
                    <p className='text-muted-foreground text-xs'>
                      {t(
                        'Only the checked groups are visible and usable for this user. The ratio shown here is the same one used for billing.'
                      )}
                    </p>
                    <UserPricingGroupsEditor
                      key={currentRow.id}
                      userId={currentRow.id}
                      userGroup={currentRow.group}
                      onDirtyChange={setPricingGroupsDirty}
                    />
                  </SideDrawerSection>
                )}

              {canEditAdminPermissions &&
                targetIsAdmin &&
                permissionCatalog.resources.length > 0 && (
                  <SideDrawerSection>
                    <h3 className='text-sm font-medium'>
                      {t('Admin Permissions')}
                    </h3>
                    <p className='text-muted-foreground text-xs'>
                      {t(
                        'Default administrator permissions can be overridden for this user.'
                      )}
                    </p>
                    <FormField
                      control={form.control}
                      name='admin_permissions'
                      render={({ field }) => {
                        const selected = normalizeAdminPermissions(
                          field.value,
                          permissionCatalog
                        )
                        return (
                          <FormItem>
                            <div className='space-y-3'>
                              {permissionCatalog.resources.map((resource) => (
                                <div
                                  key={resource.resource}
                                  className='space-y-2 rounded-md border p-3'
                                >
                                  <div className='text-sm font-medium'>
                                    {t(resource.label_key)}
                                  </div>
                                  <div className='space-y-2'>
                                    {resource.actions.map((option) => (
                                      <label
                                        key={option.action}
                                        className='flex items-start gap-3'
                                      >
                                        <Checkbox
                                          checked={
                                            selected[resource.resource]?.[
                                              option.action
                                            ] === true
                                          }
                                          onCheckedChange={(checked) => {
                                            field.onChange({
                                              ...selected,
                                              [resource.resource]: {
                                                ...selected[resource.resource],
                                                [option.action]:
                                                  checked === true,
                                              },
                                            })
                                          }}
                                        />
                                        <span className='flex flex-col gap-1'>
                                          <span className='text-sm font-medium'>
                                            {t(option.label_key)}
                                          </span>
                                          <span className='text-muted-foreground text-xs'>
                                            {t(option.description_key)}
                                          </span>
                                        </span>
                                      </label>
                                    ))}
                                  </div>
                                </div>
                              ))}
                            </div>
                            <FormMessage />
                          </FormItem>
                        )
                      }}
                    />
                    {currentUser && (
                      <p className='text-muted-foreground text-xs'>
                        {hasPermission(
                          currentUser,
                          ADMIN_PERMISSION_RESOURCES.CHANNEL,
                          ADMIN_PERMISSION_ACTIONS.SENSITIVE_WRITE
                        )
                          ? t(
                              'Your account can edit sensitive channel settings.'
                            )
                          : t(
                              'Your account cannot edit sensitive channel settings.'
                            )}
                      </p>
                    )}
                  </SideDrawerSection>
                )}

              {/* Binding Information (Read-only) */}
              {isUpdate && (
                <SideDrawerSection>
                  <h3 className='text-sm font-medium'>
                    {t('Binding Information')}
                  </h3>
                  <p className='text-muted-foreground text-xs'>
                    {t(
                      'Third-party account bindings (read-only, managed by user in profile settings)'
                    )}
                  </p>

                  <div className='flex flex-col gap-3'>
                    {BINDING_FIELDS.map(({ key, label }) => (
                      <div key={key}>
                        <Label className='text-muted-foreground text-xs'>
                          {t(label)}
                        </Label>
                        <Input
                          value={
                            (currentRow?.[key as keyof User] as string) || '-'
                          }
                          disabled
                          className='mt-1'
                        />
                      </div>
                    ))}
                  </div>
                </SideDrawerSection>
              )}
            </form>
          </Form>
          <SheetFooter className={sideDrawerFooterClassName()}>
            <SheetClose render={<Button variant='outline' />}>
              {t('Close')}
            </SheetClose>
            <Button form='user-form' type='submit' disabled={isSubmitting}>
              {isSubmitting ? t('Saving...') : t('Save changes')}
            </Button>
          </SheetFooter>
        </SheetContent>
      </Sheet>

      {/* Adjust Quota Dialog */}
      {currentRow && (
        <UserQuotaDialog
          open={quotaDialogOpen}
          onOpenChange={setQuotaDialogOpen}
          userId={currentRow.id}
          currentQuota={parseQuotaFromDollars(currentQuotaRaw || 0)}
          topupGroupRatio={topupGroupRatio}
          onSuccess={refreshUserData}
        />
      )}

      <ConfirmDialog
        open={pendingDiscardAction !== null}
        onOpenChange={(value) => {
          if (!value) setPendingDiscardAction(null)
        }}
        title={t('Discard pricing group changes?')}
        desc={t(
          'Pricing group changes have not been saved and will be discarded. Continue?'
        )}
        destructive
        handleConfirm={() => {
          const action = pendingDiscardAction
          setPendingDiscardAction(null)
          setPricingGroupsDirty(false)
          action?.()
        }}
      />
    </>
  )
}
