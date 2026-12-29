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
import {
  advanceCursorPage,
  canAdvanceCursorPage,
  createInitialLogCursorPages,
  isLegacyCursorPagingRequired,
  retreatCursorPage,
  type LogCursorPage,
} from '../lib/cursor-pagination'
import { parseLogOther } from '../lib/format'
import { fetchLogsByCategory } from '../lib/utils'
import type { LogCategory, UsageLogAccessScope } from '../types'
import { CommonLogsFilterBar } from './common-logs-filter-bar'
import { LogListError } from './log-list-error'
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

export function UsageLogsTable(props: UsageLogsTableProps) {
  const access = useUsageLogAccess()
  // Reset both the displayed snapshot and cursor history at access boundaries.
  return (
    <ScopedUsageLogsTable
      key={`${props.logCategory}:${access.scope}:${access.userId}`}
      logCategory={props.logCategory}
      access={access}
    />
  )
}

function ScopedUsageLogsTable(props: UsageLogsTableProps & {
  access: ReturnType<typeof useUsageLogAccess>
}) {
  const { t } = useTranslation()
  const { logCategory } = props
  const { scope: accessScope, userId, isAdmin, canViewUsername } = props.access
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

  // 用量日志（common）走游标分页：「下一页/加载更多」优先复用已访问的下一页配置，
  // 首次向后翻页才用 next_cursor + next 追加；「上一页」用 prev_cursor + prev。
  // 其他日志类别（绘图/任务）仍沿用旧 page 分页。
  const [cursorPages, setCursorPages] = useState<LogCursorPage[]>(
    createInitialLogCursorPages
  )
  const [cursorPageIndex, setCursorPageIndex] = useState(0)
  // 默认乐观使用游标分页；首个响应明确返回 cursor_paging_supported=false
  // （ClickHouse）时永久回退旧的 page/page_size 分页，直到页面刷新。
  const [cursorPagingSupported, setCursorPagingSupported] = useState(true)
  const [showAccumulated, setShowAccumulated] = useState(false)
  const pageCacheRef = useRef<Record<number, unknown[]>>({})
  const currentPage = cursorPages[cursorPageIndex] ?? {
    cursor: null,
    direction: 'next' as const,
  }
  const currentAnchor = currentPage.cursor
  const useCursorPaging = isCommon && cursorPagingSupported
  const filterResetKey = useMemo(
    () => JSON.stringify([searchParams, columnFilters, pagination.pageSize]),
    [searchParams, columnFilters, pagination.pageSize]
  )

  useEffect(() => {
    if (!isCommon) return
    setCursorPages(createInitialLogCursorPages())
    setCursorPageIndex(0)
    setShowAccumulated(false)
    pageCacheRef.current = {}
  }, [filterResetKey, isCommon])

  const { data, error, isLoading, isFetching, refetch } = useQuery({
    retry: false,
    queryKey: [
      'logs',
      logCategory,
      tableAccessScope,
      userId,
      useCursorPaging ? (currentAnchor?.created_at ?? null) : pagination.pageIndex + 1,
      useCursorPaging ? (currentAnchor?.id ?? null) : null,
      useCursorPaging ? currentPage.direction : null,
      pagination.pageSize,
      columnFilters,
      searchParams,
      t,
    ],
    queryFn: async () => {
      const result = await fetchLogsByCategory({
        logCategory,
        accessScope: tableAccessScope,
        page: useCursorPaging ? 1 : pagination.pageIndex + 1,
        pageSize: pagination.pageSize,
        searchParams,
        columnFilters,
        cursor: useCursorPaging ? currentAnchor : undefined,
        direction: useCursorPaging ? currentPage.direction : undefined,
      })

      if (!result?.success) {
        // The HTTP interceptor already reports business errors via toast.
        throw new Error(result?.message || t('Failed to load logs'))
      }

      return result.data || DEFAULT_LOGS_DATA
    },
  })

  useEffect(() => {
    if (!useCursorPaging || !data?.items) return
    pageCacheRef.current[cursorPageIndex] = data.items
  }, [data, cursorPageIndex, useCursorPaging])

  useEffect(() => {
    if (!isCommon || !isLegacyCursorPagingRequired(data)) return
    setCursorPagingSupported(false)
  }, [data, isCommon])

  const logs = useMemo(() => {
    if (!useCursorPaging || !showAccumulated) return data?.items || []
    const items: unknown[] = []
    for (let i = 0; i <= cursorPageIndex; i++) {
      const pageItems =
        i === cursorPageIndex
          ? data?.items
          : pageCacheRef.current[i]
      if (pageItems) items.push(...pageItems)
    }
    return items
  }, [useCursorPaging, showAccumulated, data, cursorPageIndex])
  const canGoNext = canAdvanceCursorPage(
    cursorPages,
    cursorPageIndex,
    data
  )

  const goToNextPage = () => {
    const next = advanceCursorPage(cursorPages, cursorPageIndex, data)
    if (!next) return
    setCursorPages(next.pages)
    setCursorPageIndex(next.pageIndex)
    setShowAccumulated(false)
  }

  const goToPreviousPage = () => {
    const previous = retreatCursorPage(cursorPages, cursorPageIndex, data)
    if (!previous) return
    setCursorPages(previous.pages)
    setCursorPageIndex(previous.pageIndex)
    setShowAccumulated(false)
  }

  const loadMore = () => {
    const next = advanceCursorPage(cursorPages, cursorPageIndex, data)
    if (!next) return
    setCursorPages(next.pages)
    setCursorPageIndex(next.pageIndex)
    setShowAccumulated(true)
  }

  const columns = useColumnsByCategory(logCategory, tableAccessScope)
  // Display only: never publish old rows as a successful query or cursor page.
  const [lastRows, setLastRows] = useState<unknown[]>([])
  useEffect(() => {
    if (data && !error) setLastRows(logs)
  }, [data, error, logs])
  const current = Boolean(data && !error)
  const visibleRows = current ? logs : lastRows
  const isLoadingData = !visibleRows.length && (isLoading || (isFetching && !data))

  const { table } = useDataTable({
    data: visibleRows as Record<string, unknown>[],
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
    ensurePageInRange: current ? ensurePageInRange : undefined,
  })

  const toolbar = isCommon ? (
    <CommonLogsFilterBar table={table} />
  ) : (
    <TaskLogsFilterBar table={table} logCategory={logCategory} />
  )

  if (error && !visibleRows.length) {
    return (
      <div className='flex min-h-0 flex-1 flex-col gap-4 overflow-y-auto'>
        {toolbar}
        <LogListError error={error} onRetry={() => void refetch()} />
      </div>
    )
  }

  return (
    <DataTablePage
      table={table}
      columns={columns as ColumnDef<Record<string, unknown>>[]}
      showPagination={current && !useCursorPaging}
      afterTable={
        current && useCursorPaging ? (
          <UsageLogsCursorPagination
            total={data?.total || 0}
            pageSize={pagination.pageSize}
            canGoNext={canGoNext}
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
        <>
          {toolbar}
          {error && (
            <LogListError error={error} showingPrevious onRetry={() => void refetch()} />
          )}
        </>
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
