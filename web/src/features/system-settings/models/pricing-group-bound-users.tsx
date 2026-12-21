/*
Copyright (C) 2023-2026 QuantumNous

For commercial licensing, please contact support@quantumnous.com
*/
import { useId } from 'react'
import { useTranslation } from 'react-i18next'

import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { USER_STATUS } from '@/features/users/constants'

import type { PricingGroupBoundUser } from './pricing-groups-api'

export function PricingGroupBoundUsers(props: {
  users: PricingGroupBoundUser[]
}) {
  const { t } = useTranslation()
  const headingId = useId()

  return (
    <section className='flex flex-col gap-2'>
      <h4 id={headingId} className='text-sm font-medium'>
        {t('Bound users')}
      </h4>
      {props.users.length === 0 ? (
        <p className='text-muted-foreground text-xs'>{t('No users')}</p>
      ) : (
        <div
          role='region'
          aria-labelledby={headingId}
          tabIndex={0}
          className='focus-visible:ring-ring max-h-56 overflow-auto rounded-md border focus-visible:ring-2'
        >
          <Table
            aria-labelledby={headingId}
            className='min-w-80 table-fixed'
            containerClassName='overflow-visible'
          >
            <TableHeader className='bg-muted/30'>
              <TableRow>
                <TableHead scope='col' className='h-8 w-24'>
                  {t('User ID')}
                </TableHead>
                <TableHead scope='col' className='h-8'>
                  {t('Username')}
                </TableHead>
                <TableHead scope='col' className='h-8'>
                  {t('Display Name')}
                </TableHead>
                <TableHead scope='col' className='h-8 w-24'>
                  {t('Status')}
                </TableHead>
              </TableRow>
            </TableHeader>
            <TableBody className='[&>tr]:h-8'>
              {props.users.map((user) => (
                <TableRow key={user.id}>
                  <TableCell className='py-1'>{user.id}</TableCell>
                  <TableCell className='truncate py-1' title={user.username}>
                    {user.username}
                  </TableCell>
                  <TableCell
                    className='truncate py-1'
                    title={user.display_name}
                  >
                    {user.display_name || '—'}
                  </TableCell>
                  <TableCell className='py-1'>
                    {user.status === USER_STATUS.ENABLED
                      ? t('Enabled')
                      : t('Disabled')}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}
    </section>
  )
}
