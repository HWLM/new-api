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
import { getRouteApi } from '@tanstack/react-router'
import type { ColumnDef } from '@tanstack/react-table'
import { useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import {
  DataTablePage,
  DataTableRow,
  useDataTable,
} from '@/components/data-table'
import { useMediaQuery } from '@/hooks'
import { useTableUrlState } from '@/hooks/use-table-url-state'
import { cn } from '@/lib/utils'

import {
  DEFAULT_LOGS_DATA,
  LOG_TYPE_ALL_VALUE,
  LOG_TYPE_ENUM,
} from '../constants'
import { useUsageLogAccess } from '../hooks/use-usage-log-access'
import { useColumnsByCategory } from '../lib/columns'
import { parseLogOther } from '../lib/format'
import { fetchLogsByCategory } from '../lib/utils'
import type {
  LogCategory,
  LogCursor,
  LogCursorDirection,
  UsageLogAccessScope,
} from '../types'
import { CommonLogsFilterBar } from './common-logs-filter-bar'
import { TaskLogsFilterBar } from './task-logs-filter-bar'
import { UsageLogsCursorPagination } from './usage-logs-cursor-pagination'
import { UsageLogsMobileList } from './usage-logs-mobile-card'

const route = getRouteApi('/_authenticated/usage-logs/$section')

const logTypeRowTint: Record<number, string> = {
  [LOG_TYPE_ENUM.ERROR]: 'bg-rose-50/40 dark:bg-rose-950/20',
  [LOG_TYPE_ENUM.REFUND]: 'bg-blue-50/30 dark:bg-blue-950/15',
}

// Warning tint for logs where a quota conversion saturated (admin-only marker).
// Takes precedence over the per-type tint since it flags a billing anomaly.
const quotaSaturationRowTint = 'bg-amber-50/60 dark:bg-amber-950/25'

function getColumnVisibilityStorageKey(
  logCategory: LogCategory,
  accessScope: UsageLogAccessScope
): string {
  return `usage-logs:${logCategory}:${accessScope}:column-visibility`
}

function deserializeLogTypeFilter(value: unknown): unknown[] {
  let values: unknown[] = []
  if (Array.isArray(value)) {
    values = value
  } else if (value) {
    values = [value]
  }
  return values.filter((item) => String(item) !== LOG_TYPE_ALL_VALUE)
}

interface UsageLogsTableProps {
  logCategory: LogCategory
}

export function UsageLogsTable({ logCategory }: UsageLogsTableProps) {
  const { t } = useTranslation()
  const {
    scope: accessScope,
    userId,
    isAdmin,
    canViewUsername,
  } = useUsageLogAccess()
  const isMobile = useMediaQuery('(max-width: 640px)')
  const searchParams = route.useSearch()
  let tableAccessScope = accessScope
  if (logCategory !== 'common' && !isAdmin) {
    tableAccessScope = 'user'
  }
  const canFilterUsername = logCategory === 'common' && canViewUsername

  const {
    columnFilters,
    onColumnFiltersChange,
    pagination,
    onPaginationChange,
    ensurePageInRange,
  } = useTableUrlState({
    search: route.useSearch(),
    navigate: route.useNavigate(),
    pagination: { defaultPage: 1, defaultPageSize: isMobile ? 20 : 100 },
    globalFilter: { enabled: false },
    columnFilters: [
      {
        columnId: 'created_at',
        searchKey: 'type',
        type: 'array' as const,
        deserialize: deserializeLogTypeFilter,
      },
      { columnId: 'model_name', searchKey: 'model', type: 'string' as const },
      { columnId: 'token_name', searchKey: 'token', type: 'string' as const },
      { columnId: 'group', searchKey: 'group', type: 'string' as const },
      ...(isAdmin
        ? [
            {
              columnId: 'channel',
              searchKey: 'channel',
              type: 'string' as const,
            },
          ]
        : []),
      ...(canFilterUsername
        ? [
            {
              columnId: 'username',
              searchKey: 'username',
              type: 'string' as const,
            },
          ]
        : []),
    ],
  })

  const isCommon = logCategory === 'common'

  // 用量日志（common）走游标分页：cursorPages[i] 是第 i 页的游标配置，
  // 第一页为 { cursor: null, direction: 'next' }；「下一页/加载更多」用 next_cursor + next，
  // 「上一页」用 prev_cursor + prev。其他日志类别（绘图/任务）仍沿用旧 page 分页。
  type LogCursorPage = {
    cursor: LogCursor | null
    direction: LogCursorDirection
  }
  const [cursorPages, setCursorPages] = useState<LogCursorPage[]>([
    { cursor: null, direction: 'next' },
  ])
  const [cursorPageIndex, setCursorPageIndex] = useState(0)
  const [showAccumulated, setShowAccumulated] = useState(false)
  const pageCacheRef = useRef<Record<number, unknown[]>>({})
  const currentPage = cursorPages[cursorPageIndex] ?? {
    cursor: null,
    direction: 'next' as const,
  }
  const currentAnchor = currentPage.cursor
  const filterResetKey = useMemo(
    () => JSON.stringify([searchParams, columnFilters, pagination.pageSize]),
    [searchParams, columnFilters, pagination.pageSize]
  )

  useEffect(() => {
    if (!isCommon) return
    setCursorPages([{ cursor: null, direction: 'next' }])
    setCursorPageIndex(0)
    setShowAccumulated(false)
    pageCacheRef.current = {}
  }, [filterResetKey, isCommon])

  const { data, isLoading, isFetching } = useQuery({
    queryKey: [
      'logs',
      logCategory,
      tableAccessScope,
      userId,
      isCommon ? (currentAnchor?.created_at ?? null) : pagination.pageIndex + 1,
      isCommon ? (currentAnchor?.id ?? null) : null,
      isCommon ? currentPage.direction : null,
      pagination.pageSize,
      columnFilters,
      searchParams,
      t,
    ],
    queryFn: async () => {
      const result = await fetchLogsByCategory({
        logCategory,
        accessScope: tableAccessScope,
        page: isCommon ? 1 : pagination.pageIndex + 1,
        pageSize: pagination.pageSize,
        searchParams,
        columnFilters,
        cursor: isCommon ? currentAnchor : undefined,
        direction: isCommon ? currentPage.direction : undefined,
      })

      if (!result?.success) {
        toast.error(result?.message || t('Failed to load logs'))
        return DEFAULT_LOGS_DATA
      }

      return result.data || DEFAULT_LOGS_DATA
    },
    placeholderData: (previousData, previousQuery) => {
      if (
        previousQuery?.queryKey[1] === logCategory &&
        previousQuery.queryKey[2] === tableAccessScope &&
        previousQuery.queryKey[3] === userId
      ) {
        return previousData
      }
      return undefined
    },
  })

  useEffect(() => {
    if (!isCommon || !data?.items) return
    pageCacheRef.current[cursorPageIndex] = data.items
  }, [data, cursorPageIndex, isCommon])

  const logs = useMemo(() => {
    if (!isCommon || !showAccumulated) return data?.items || []
    const items: unknown[] = []
    for (let i = 0; i <= cursorPageIndex; i++) {
      const pageItems =
        i === cursorPageIndex
          ? data?.items
          : pageCacheRef.current[i]
      if (pageItems) items.push(...pageItems)
    }
    return items
  }, [isCommon, showAccumulated, data, cursorPageIndex])
  const hasMore = Boolean(data?.has_more && data?.next_cursor)

  const goToNextPage = () => {
    if (!hasMore || !data?.next_cursor) return
    setCursorPages((prev) => [
      ...prev.slice(0, cursorPageIndex + 1),
      { cursor: data.next_cursor ?? null, direction: 'next' },
    ])
    setCursorPageIndex(cursorPageIndex + 1)
    setShowAccumulated(false)
  }

  const goToPreviousPage = () => {
    if (cursorPageIndex <= 0) return
    const prevCursor = data?.prev_cursor
    if (prevCursor) {
      // 上一页走 prev 游标契约：cursor=当前页首条 prev_cursor，direction=prev 取更新的那一页。
      setCursorPages((prev) => {
        const next = [...prev]
        next[cursorPageIndex - 1] = {
          cursor: prevCursor,
          direction: 'prev',
        }
        return next
      })
    }
    setCursorPageIndex(cursorPageIndex - 1)
    setShowAccumulated(false)
  }

  const loadMore = () => {
    if (!hasMore || !data?.next_cursor) return
    setCursorPages((prev) => [
      ...prev.slice(0, cursorPageIndex + 1),
      { cursor: data.next_cursor ?? null, direction: 'next' },
    ])
    setCursorPageIndex(cursorPageIndex + 1)
    setShowAccumulated(true)
  }

  const columns = useColumnsByCategory(logCategory, tableAccessScope)
  const isLoadingData = isLoading || (isFetching && !data)

  const { table } = useDataTable({
    data: logs as Record<string, unknown>[],
    columns: columns as ColumnDef<Record<string, unknown>>[],
    columnFilters,
    columnVisibilityStorageKey: getColumnVisibilityStorageKey(
      logCategory,
      tableAccessScope
    ),
    pagination,
    enableRowSelection: false,
    onPaginationChange,
    onColumnFiltersChange,
    manualPagination: true,
    manualFiltering: true,
    totalCount: data?.total || 0,
    ensurePageInRange,
  })

  return (
    <DataTablePage
      table={table}
      columns={columns as ColumnDef<Record<string, unknown>>[]}
      showPagination={!isCommon}
      afterTable={
        isCommon ? (
          <UsageLogsCursorPagination
            total={data?.total || 0}
            pageSize={pagination.pageSize}
            hasMore={hasMore}
            canGoPrevious={cursorPageIndex > 0}
            isLoading={isFetching}
            onPrevious={goToPreviousPage}
            onNext={goToNextPage}
            onLoadMore={loadMore}
            onPageSizeChange={(size) => {
              onPaginationChange({ pageIndex: 0, pageSize: size })
            }}
          />
        ) : undefined
      }
      isLoading={isLoadingData}
      isFetching={isFetching}
      emptyTitle={t('No Logs Found')}
      emptyDescription={t(
        'No usage logs available. Logs will appear here once API calls are made.'
      )}
      skeletonKeyPrefix='usage-log-skeleton'
      applyHeaderSize
      tableClassName={cn(
        '[&_[data-slot=table]]:text-[13px] [&_[data-slot=table]_td]:text-[13px] [&_[data-slot=table]_td_*]:text-[13px] [&_[data-slot=table]_th]:text-[13px] [&_[data-slot=table]_th_*]:text-[13px]'
      )}
      mobile={
        <UsageLogsMobileList
          table={table}
          isLoading={isLoadingData}
          logCategory={logCategory}
        />
      }
      toolbar={
        isCommon ? (
          <CommonLogsFilterBar table={table} />
        ) : (
          <TaskLogsFilterBar table={table} logCategory={logCategory} />
        )
      }
      renderRow={(row) => {
        const logType = (row.original as Record<string, unknown>).type as
          | number
          | undefined
        let tintClass =
          isCommon && logType != null ? (logTypeRowTint[logType] ?? '') : ''
        if (isCommon && isAdmin) {
          const other = parseLogOther(
            ((row.original as Record<string, unknown>).other as string) ?? ''
          )
          if (other?.admin_info?.quota_saturation) {
            tintClass = quotaSaturationRowTint
          }
        }

        return (
          <DataTableRow
            key={row.id}
            row={row}
            className={cn('transition-colors', tintClass)}
            getColumnClassName={() => (isCommon ? 'py-2' : 'py-3.5')}
          />
        )
      }}
    />
  )
}
