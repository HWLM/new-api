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
import { useQueryClient } from '@tanstack/react-query'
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
import {
  ADMIN_PERMISSION_ACTIONS,
  ADMIN_PERMISSION_RESOURCES,
  hasPermission,
} from '@/lib/admin-permissions'
import { ROLE } from '@/lib/roles'
import { useAuthStore } from '@/stores/auth-store'

import { useSystemOptions } from '../hooks/use-system-options'
import { useUpdateOption } from '../hooks/use-update-option'
import { migratePricingGroups, requestPricingGroupsRefresh } from './pricing-groups-api'

/**
 * 读路径状态条（定价分组页顶部）。
 *
 * 「迁移用户分组」与「使用 v4 读路径」都是切读期的全局动作，不是某个分组的编辑，
 * 因此不放进定价分组表里：表折叠起来时这两个入口就不该消失。
 * 切换会改变整站的计费口径，必须先确认。
 */
export function PricingReadPathBand() {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  const currentUser = useAuthStore((s) => s.auth.user)
  const { data: optionsData } = useSystemOptions()
  const updateOption = useUpdateOption()
  const [migrationBusy, setMigrationBusy] = useState(false)
  const [confirmOpen, setConfirmOpen] = useState(false)

  const isSuperAdmin = currentUser?.role === ROLE.SUPER_ADMIN
  const canMigrate = hasPermission(
    currentUser,
    ADMIN_PERMISSION_RESOURCES.PRICING_GROUP,
    ADMIN_PERMISSION_ACTIONS.PRICING_GROUP_MIGRATE
  )
  const v4Enabled =
    optionsData?.data?.find((item) => item.key === 'PricingGroupV2Read')
      ?.value === 'true'
  // 超管负责切换；迁移权限可以单独授予管理员，两者都为假时整条不渲染。
  const visible = isSuperAdmin || canMigrate
  const busy = migrationBusy || updateOption.isPending

  const runMigration = async () => {
    setMigrationBusy(true)
    try {
      const result = await migratePricingGroups()
      if (!result.success) {
        throw new Error(result.message || t('Migration failed'))
      }
      toast.success(
        t('Migration done: {{users}} users, {{rows}} rows', {
          users: result.data?.users ?? 0,
          rows: result.data?.inserted_rows ?? 0,
        })
      )
      // 迁移只新增授权行，不覆盖已有授权：重新取一遍受影响的数据即可。
      await queryClient.invalidateQueries({ queryKey: ['user-group-settings'] })
      await queryClient.invalidateQueries({
        queryKey: ['pricing-groups-for-template'],
      })
      // 下方定价分组表用组件本地 state，React Query 的失效打不到它。
      requestPricingGroupsRefresh()
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : t('Migration failed')
      )
    } finally {
      setMigrationBusy(false)
    }
  }

  const switchReadPath = async () => {
    const next = !v4Enabled
    try {
      const result = await updateOption.mutateAsync({
        key: 'PricingGroupV2Read',
        value: String(next),
      })
      if (result.success) {
        // 成功提示由 useUpdateOption 统一弹，这里不再重复。
        await queryClient.invalidateQueries({ queryKey: ['user-group-settings'] })
        await queryClient.invalidateQueries({
          queryKey: ['pricing-groups-for-template'],
        })
      }
    } catch {
      // useUpdateOption 已经弹过错误提示。
    } finally {
      setConfirmOpen(false)
    }
  }

  if (!visible) return null

  let confirmLabel = t('Enable')
  if (v4Enabled) confirmLabel = t('Turn off')
  if (updateOption.isPending) confirmLabel = t('Saving...')

  return (
    <div className='rounded-md border px-3 py-2'>
      <div className='flex flex-wrap items-center justify-between gap-2'>
        <div className='flex min-w-0 flex-wrap items-center gap-2'>
          <span className='text-sm font-medium'>{t('Read path')}</span>
          <Badge variant={v4Enabled ? 'default' : 'outline'}>
            {v4Enabled ? t('v4 read path') : t('legacy read path')}
          </Badge>
        </div>
        <div className='flex flex-wrap items-center gap-2'>
          {canMigrate && (
            <Button
              variant='outline'
              size='sm'
              disabled={busy}
              onClick={() => void runMigration()}
            >
              {t('Migrate user groups')}
            </Button>
          )}
          {isSuperAdmin && (
            <Button
              variant={v4Enabled ? 'outline' : 'default'}
              size='sm'
              disabled={busy}
              onClick={() => setConfirmOpen(true)}
            >
              {v4Enabled ? t('Turn off v4 read path') : t('Use v4 read path')}
            </Button>
          )}
        </div>
      </div>
      <p className='text-muted-foreground mt-1 text-xs'>
        {v4Enabled
          ? t(
              'Routing and billing use the pricing group table. The legacy group config is read-only.'
            )
          : t(
              'Routing and billing still use the legacy group config. Migrate, then enable the v4 read path to switch.'
            )}
      </p>

      <AlertDialog open={confirmOpen} onOpenChange={setConfirmOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>
              {v4Enabled
                ? t('Turn off the v4 read path?')
                : t('Enable the v4 read path?')}
            </AlertDialogTitle>
            <AlertDialogDescription>
              {v4Enabled
                ? t(
                    'Routing and billing go back to the legacy group config. The pricing group table no longer affects them, and every request is re-priced by the legacy rules immediately.'
                  )
                : t(
                    'Routing and billing switch to the pricing group table and each user\'s authorizations. The legacy group config becomes read-only. Make sure the migration has been run first.'
                  )}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={updateOption.isPending}>
              {t('Cancel')}
            </AlertDialogCancel>
            <AlertDialogAction
              disabled={updateOption.isPending}
              onClick={() => void switchReadPath()}
            >
              {confirmLabel}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}
