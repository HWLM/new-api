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
import { keepPreviousData, useQuery } from '@tanstack/react-query'
import {
  ArrowDown,
  ArrowUp,
  ArrowUpDown,
  ChevronLeft,
  ChevronRight,
} from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { Button } from '@/components/ui/button'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { listDistillJevCallsByUser } from '@/features/distill-detect/api'
import { formatJevCost } from '@/features/distill-detect/jev-cost'
import type {
  DistillJevCallsQuery,
  DistillJevUserCostSort,
} from '@/features/distill-detect/types'

const PAGE_SIZE = 20

type SortField = 'cost' | 'calls' | 'tokens'

/** 表头排序按钮：当前列显示升/降序箭头，其它列显示可排序图标。 */
function SortHeader(props: {
  field: SortField
  label: string
  sort: DistillJevUserCostSort
  onToggle: (field: SortField) => void
}) {
  const { t } = useTranslation()
  const active = props.sort.startsWith(`${props.field}_`)
  let Icon = ArrowUpDown
  if (active) Icon = props.sort.endsWith('_asc') ? ArrowUp : ArrowDown
  return (
    <Button
      variant='ghost'
      size='sm'
      className='-mr-2 ml-auto h-7 gap-1 px-2'
      onClick={() => props.onToggle(props.field)}
      aria-label={t('Sort by {{field}}', { field: props.label })}
    >
      {props.label}
      <Icon
        className={active ? 'size-3.5' : 'text-muted-foreground size-3.5'}
      />
    </Button>
  )
}

/**
 * 「按用户汇总」视图：每个用户一行，回答「Jev 的钱主要花在谁身上」。
 * 沿用明细页的筛选条件（时间 / 用户 / 结果 / 来源），默认按花费从高到低。
 */
export function DistillJevUserCostTable(props: {
  filters: Omit<DistillJevCallsQuery, 'p' | 'page_size'>
}) {
  const { t } = useTranslation()
  const [page, setPage] = useState(1)
  const [sort, setSort] = useState<DistillJevUserCostSort>('cost_desc')

  // 筛选条件变了就回到第 1 页：否则停在第 3 页时换个更窄的条件，会显示「没有数据」。
  // 在渲染期间比较上一次的条件（React 推荐的「随 props 重置 state」写法，不用 effect）。
  const filtersKey = JSON.stringify(props.filters)
  const [lastFiltersKey, setLastFiltersKey] = useState(filtersKey)
  if (filtersKey !== lastFiltersKey) {
    setLastFiltersKey(filtersKey)
    setPage(1)
  }

  const query = { ...props.filters, p: page, page_size: PAGE_SIZE, sort }
  const byUserQuery = useQuery({
    queryKey: ['distill-detect', 'jev-calls-by-user', query],
    queryFn: () => listDistillJevCallsByUser(query),
    placeholderData: keepPreviousData,
  })
  const data = byUserQuery.data?.success ? byUserQuery.data.data : undefined
  const items = data?.items ?? []
  const total = data?.total ?? 0
  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE))

  // 用户数变少时页码可能超出总页数，自动退回最后一页。
  if (data && !byUserQuery.isPlaceholderData && page > totalPages) {
    setPage(totalPages)
  }

  // 点同一列切换升/降序；点另一列默认降序。
  const toggleSort = (field: SortField) => {
    const next: DistillJevUserCostSort =
      sort === `${field}_desc` ? `${field}_asc` : `${field}_desc`
    setSort(next)
    setPage(1)
  }

  return (
    <div className='flex flex-col gap-4'>
      <div className='overflow-auto rounded-md border'>
        {byUserQuery.isError ||
        (byUserQuery.data && !byUserQuery.data.success) ? (
          <div className='flex items-center gap-3 p-4 text-sm'>
            <span className='text-destructive'>
              {byUserQuery.data?.message ||
                t('Failed to load Jev call records')}
            </span>
            <Button
              size='sm'
              variant='outline'
              onClick={() => byUserQuery.refetch()}
            >
              {t('Retry')}
            </Button>
          </div>
        ) : null}
        {!byUserQuery.isLoading && data && items.length === 0 ? (
          <p className='text-muted-foreground p-6 text-center text-sm'>
            {t('No Jev calls in this range')}
          </p>
        ) : null}
        {items.length > 0 ? (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead className='w-12 text-right'>#</TableHead>
                <TableHead>{t('User')}</TableHead>
                <TableHead className='text-right'>
                  <div className='flex justify-end'>
                    <SortHeader
                      field='calls'
                      label={t('Calls')}
                      sort={sort}
                      onToggle={toggleSort}
                    />
                  </div>
                </TableHead>
                <TableHead className='text-right'>{t('Succeeded')}</TableHead>
                <TableHead className='text-right'>{t('Failed')}</TableHead>
                <TableHead className='text-right'>
                  <div className='flex justify-end'>
                    <SortHeader
                      field='tokens'
                      label={t('Input / output tokens')}
                      sort={sort}
                      onToggle={toggleSort}
                    />
                  </div>
                </TableHead>
                <TableHead className='text-right'>
                  <div className='flex justify-end'>
                    <SortHeader
                      field='cost'
                      label={t('Call cost')}
                      sort={sort}
                      onToggle={toggleSort}
                    />
                  </div>
                </TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {items.map((row, index) => (
                <TableRow key={row.user_id}>
                  <TableCell className='text-muted-foreground text-right font-mono tabular-nums'>
                    {(page - 1) * PAGE_SIZE + index + 1}
                  </TableCell>
                  <TableCell className='whitespace-nowrap'>
                    {row.username || '-'}
                    <span className='text-muted-foreground ml-1 text-xs'>
                      #{row.user_id}
                    </span>
                  </TableCell>
                  <TableCell className='text-right font-mono tabular-nums'>
                    {row.calls}
                  </TableCell>
                  <TableCell className='text-right font-mono tabular-nums'>
                    {row.success}
                  </TableCell>
                  <TableCell
                    className={`text-right font-mono tabular-nums ${row.failed > 0 ? 'text-destructive' : ''}`}
                  >
                    {row.failed}
                  </TableCell>
                  <TableCell className='text-right font-mono whitespace-nowrap tabular-nums'>
                    {row.input_tokens} / {row.output_tokens}
                  </TableCell>
                  <TableCell className='text-right font-mono whitespace-nowrap tabular-nums'>
                    {formatJevCost(row.cost_usd)}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        ) : null}
      </div>

      <div className='flex items-center justify-between text-sm'>
        <span className='text-muted-foreground'>
          {t('{{count}} users', { count: total })}
        </span>
        <div className='flex items-center gap-2'>
          <Button
            size='icon'
            variant='outline'
            disabled={page <= 1}
            onClick={() => setPage(page - 1)}
            aria-label={t('Previous page')}
          >
            <ChevronLeft />
          </Button>
          <span className='tabular-nums'>
            {page} / {totalPages}
          </span>
          <Button
            size='icon'
            variant='outline'
            disabled={page >= totalPages}
            onClick={() => setPage(page + 1)}
            aria-label={t('Next page')}
          >
            <ChevronRight />
          </Button>
        </div>
      </div>
    </div>
  )
}
