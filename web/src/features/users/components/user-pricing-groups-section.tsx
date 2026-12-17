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
import { useTranslation } from 'react-i18next'

import { SideDrawerSection } from '@/components/drawer-layout'

import { getUserPricingGroups } from '../api'
import { UserPricingGroupsEditor } from './user-pricing-groups-editor'

/**
 * 用户级可见定价分组区块。
 *
 * v4 读路径开关原本只随 /api/option/（仅超管可读）下发，导致普通管理员即使
 * 有 pricing_group_authorize 也看不到编辑器。这里改用授权接口里的只读状态：
 * 开关打开时展示编辑器，关闭时整块不渲染；开关本身仍只有超管能操作。
 */
export function UserPricingGroupsSection(props: {
  userId: number
  userGroup?: string
  onDirtyChange: (dirty: boolean) => void
}) {
  const { t } = useTranslation()
  const { data } = useQuery({
    queryKey: ['user-pricing-groups-read-path', props.userId],
    queryFn: () => getUserPricingGroups(props.userId),
  })

  if (data?.pricing_group_v2_read !== true) return null

  return (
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
        key={props.userId}
        userId={props.userId}
        userGroup={props.userGroup}
        onDirtyChange={props.onDirtyChange}
      />
    </SideDrawerSection>
  )
}
