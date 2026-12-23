/*
Copyright (C) 2023-2026 QuantumNous

For commercial licensing, please contact support@quantumnous.com
*/
import { useQuery } from '@tanstack/react-query'
import { ChevronLeft, ChevronRight, Download } from 'lucide-react'
import { useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Skeleton } from '@/components/ui/skeleton'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs'
import dayjs from '@/lib/dayjs'

import {
  exportUserStatsDetailsSingleDay,
  fetchUserStatsDetails,
  fetchUserStatsDetailsDaily,
  fetchUserStatsDetailsSingleDay,
} from './api'
import { DetailsFilterBar } from './details-filter-bar'
import type {
  DetailsDailyRow,
  DetailsFilter,
  DetailsRow,
  DetailsSortKey,
  FilterOptions,
} from './types'

type StatsMode = 'summary' | 'daily' | 'singleday'

type SortDir = 'asc' | 'desc'

const PAGE_SIZE = 20

// Unix 秒 → "YYYY-MM-DD HH:MM:SS"；0 → "-"
function fmtTime(ts: number): string {
  if (!ts) return '-'
  const d = new Date(ts * 1000)
  const y = d.getFullYear()
  const m = String(d.getMonth() + 1).padStart(2, '0')
  const day = String(d.getDate()).padStart(2, '0')
  const hh = String(d.getHours()).padStart(2, '0')
  const mm = String(d.getMinutes()).padStart(2, '0')
  const ss = String(d.getSeconds()).padStart(2, '0')
  return `${y}-${m}-${day} ${hh}:${mm}:${ss}`
}

function fmtTimeDate(ts: number): string {
  if (!ts) return '-'
  const d = new Date(ts * 1000)
  const y = d.getFullYear()
  const m = String(d.getMonth() + 1).padStart(2, '0')
  const day = String(d.getDate()).padStart(2, '0')
  return `${y}-${m}-${day}`
}

// 默认 daily 日期：近 7 天（含今天）
function defaultDailyRange(): { start: string; end: string } {
  const today = dayjs()
  return {
    start: today.subtract(6, 'day').format('YYYY-MM-DD'),
    end: today.format('YYYY-MM-DD'),
  }
}

export function DetailsTable({
  options,
  userGroupOptions,
  onOpenTrend,
}: {
  options: FilterOptions | undefined
  userGroupOptions: string[]
  /** 点击「查看趋势」时回调，主组件负责打开 trend dialog */
  onOpenTrend: (row: DetailsRow) => void
}) {
  const { t } = useTranslation()
  const [mode, setMode] = useState<StatsMode>('summary')
  const [filter, setFilter] = useState<DetailsFilter>({
    page: 1,
    page_size: PAGE_SIZE,
    sort_by: '',
    sort_dir: 'desc',
  })
  // daily 模式的日期范围（独立于 summary 的 last_consume_date_from）
  const [dailyRange, setDailyRange] = useState<{ start: string; end: string }>(
    defaultDailyRange
  )
  // singleday 模式的单日日期（默认昨天）
  const [singleDayDate, setSingleDayDate] = useState<string>(() =>
    dayjs().subtract(1, 'day').format('YYYY-MM-DD')
  )

  // 汇总
  const summaryKey = useMemo(() => JSON.stringify(filter), [filter])
  const summaryQuery = useQuery({
    queryKey: ['user-stats', 'details', summaryKey],
    queryFn: () => fetchUserStatsDetails(filter),
    placeholderData: (prev) => prev,
    enabled: mode === 'summary',
  })

  // 按天
  const dailyKey = useMemo(
    () => JSON.stringify({ filter, dailyRange }),
    [filter, dailyRange]
  )
  const dailyQuery = useQuery({
    queryKey: ['user-stats', 'details_daily', dailyKey],
    queryFn: () =>
      fetchUserStatsDetailsDaily({
        start_date: dailyRange.start,
        end_date: dailyRange.end,
        username: filter.username,
        channel: filter.channel,
        sales: filter.sales,
        user_group: filter.user_group,
        is_vip: filter.is_vip,
        is_credited: filter.is_credited,
        page: filter.page,
        page_size: filter.page_size,
        sort_by: filter.sort_by,
        sort_dir: filter.sort_dir,
      }),
    placeholderData: (prev) => prev,
    enabled: mode === 'daily',
  })

  // 当日
  const singleDayKey = useMemo(
    () => JSON.stringify({ filter, singleDayDate }),
    [filter, singleDayDate]
  )
  const singleDayQuery = useQuery({
    queryKey: ['user-stats', 'details_singleday', singleDayKey],
    queryFn: () =>
      fetchUserStatsDetailsSingleDay({
        date: singleDayDate,
        username: filter.username,
        channel: filter.channel,
        sales: filter.sales,
        user_group: filter.user_group,
        is_vip: filter.is_vip,
        is_credited: filter.is_credited,
        page: filter.page,
        page_size: filter.page_size,
      }),
    placeholderData: (prev) => prev,
    enabled: mode === 'singleday',
  })

  const total =
    mode === 'summary'
      ? (summaryQuery.data?.total ?? 0)
      : mode === 'daily'
        ? (dailyQuery.data?.total ?? 0)
        : (singleDayQuery.data?.total ?? 0)
  const isLoading =
    mode === 'summary'
      ? summaryQuery.isLoading
      : mode === 'daily'
        ? dailyQuery.isLoading
        : singleDayQuery.isLoading
  const pageSize = filter.page_size ?? PAGE_SIZE
  const totalPages = Math.max(1, Math.ceil(total / pageSize))
  const page = filter.page ?? 1

  const goPage = (p: number) => {
    const np = Math.max(1, Math.min(totalPages, p))
    setFilter({ ...filter, page: np })
  }

  const handleSort = (key: DetailsSortKey) => {
    let nextDir: SortDir = 'desc'
    if (filter.sort_by === key) {
      nextDir = filter.sort_dir === 'desc' ? 'asc' : 'desc'
    }
    setFilter({ ...filter, sort_by: key, sort_dir: nextDir, page: 1 })
  }

  const sortIndicator = (key: DetailsSortKey) => {
    if (filter.sort_by !== key) return ''
    return filter.sort_dir === 'desc' ? ' ↓' : ' ↑'
  }

  let repaymentSort: 'none' | 'ascending' | 'descending' = 'none'
  if (filter.sort_by === 'repayment') {
    repaymentSort = filter.sort_dir === 'desc' ? 'descending' : 'ascending'
  }

  // 标签 chip 渲染（两种模式共用）
  const renderTags = (row: DetailsRow | DetailsDailyRow) => (
    <div className='flex flex-wrap gap-1'>
      {row.is_vip_customer && (
        <Badge
          variant='outline'
          className='border-rose-200 bg-rose-50 text-rose-700 dark:border-rose-900 dark:bg-rose-950 dark:text-rose-300'
        >
          {t('VIP Customer')}
        </Badge>
      )}
      {row.is_official && (
        <Badge
          variant='outline'
          className='border-emerald-200 bg-emerald-50 text-emerald-700 dark:border-emerald-900 dark:bg-emerald-950 dark:text-emerald-300'
        >
          {t('Official Customer')}
        </Badge>
      )}
      {row.is_credited && (
        <Badge
          variant='outline'
          className='border-amber-200 bg-amber-50 text-amber-700 dark:border-amber-900 dark:bg-amber-950 dark:text-amber-300'
        >
          {t('Credit Customer')}
        </Badge>
      )}
    </div>
  )

  const summaryRows = summaryQuery.data?.rows ?? []
  const dailyRows = dailyQuery.data?.rows ?? []
  const singleDayRows = singleDayQuery.data?.rows ?? []

  // 切 mode 时把页码重置
  const handleModeChange = (m: string) => {
    const next = m as StatsMode
    setMode(next)
    setFilter({ ...filter, page: 1, sort_by: '', sort_dir: 'desc' })
  }

  // 当日统计导出
  const [exporting, setExporting] = useState(false)
  const handleExport = async () => {
    if (exporting) return
    setExporting(true)
    try {
      const blob = await exportUserStatsDetailsSingleDay({
        date: singleDayDate,
        username: filter.username,
        channel: filter.channel,
        sales: filter.sales,
        user_group: filter.user_group,
        is_vip: filter.is_vip,
        is_credited: filter.is_credited,
      })
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      a.href = url
      a.download = `当日统计_${singleDayDate}.xlsx`
      document.body.appendChild(a)
      a.click()
      document.body.removeChild(a)
      URL.revokeObjectURL(url)
    } catch (e: unknown) {
      const msg = e instanceof Error ? e.message : String(e)
      toast.error(t('Export failed') + ': ' + msg)
    } finally {
      setExporting(false)
    }
  }

  return (
    <Card>
      <CardHeader className='flex flex-row items-center justify-between space-y-0 pb-2'>
        <CardTitle className='text-base'>{t('Details Data')}</CardTitle>
        <Tabs value={mode} onValueChange={handleModeChange}>
          <TabsList>
            <TabsTrigger value='summary' className='px-3 text-xs'>
              {t('Summary Statistics')}
            </TabsTrigger>
            <TabsTrigger value='daily' className='px-3 text-xs'>
              {t('Daily Statistics')}
            </TabsTrigger>
            <TabsTrigger value='singleday' className='px-3 text-xs'>
              {t('Single Day Statistics')}
            </TabsTrigger>
          </TabsList>
        </Tabs>
      </CardHeader>
      <CardContent className='space-y-3'>
        <DetailsFilterBar
          mode={mode}
          value={filter}
          onChange={(next) => setFilter({ ...filter, ...next })}
          options={options}
          userGroupOptions={userGroupOptions}
          dailyStartDate={dailyRange.start}
          dailyEndDate={dailyRange.end}
          onDailyDateChange={(s, e) => {
            setDailyRange({ start: s, end: e })
            setFilter({ ...filter, page: 1 })
          }}
          singleDayDate={singleDayDate}
          onSingleDayDateChange={(d) => {
            setSingleDayDate(d)
            setFilter({ ...filter, page: 1 })
          }}
        />

        {mode === 'daily' && (
          <div className='bg-muted/30 flex items-center gap-4 rounded-md border px-3 py-2 text-xs sm:text-sm'>
            <span className='text-muted-foreground'>{t('Range Totals')}:</span>
            <span className='flex items-baseline gap-1'>
              <span className='text-muted-foreground'>
                {t('Recharge Total')}
              </span>
              <span className='font-medium tabular-nums'>
                ¥{(dailyQuery.data?.total_recharge_cny ?? 0).toFixed(2)}
              </span>
            </span>
            <span className='flex items-baseline gap-1'>
              <span className='text-muted-foreground'>{t('Credit Total')}</span>
              <span className='font-medium tabular-nums'>
                ¥{(dailyQuery.data?.total_credit_cny ?? 0).toFixed(2)}
              </span>
            </span>
            <span className='flex items-baseline gap-1'>
              <span className='text-muted-foreground'>
                {t('Repayment Total')}
              </span>
              <span className='font-medium tabular-nums'>
                ¥{(dailyQuery.data?.total_repayment_cny ?? 0).toFixed(2)}
              </span>
            </span>
            <span className='flex items-baseline gap-1'>
              <span className='text-muted-foreground'>
                {t('Consumption Total')}
              </span>
              <span className='font-medium tabular-nums'>
                ${(dailyQuery.data?.total_consumed_usd ?? 0).toFixed(2)}
              </span>
            </span>
          </div>
        )}

        {mode === 'singleday' && (
          <div className='flex justify-end'>
            <Button
              size='sm'
              variant='outline'
              onClick={handleExport}
              disabled={exporting}
            >
              <Download className='mr-1 size-4' />
              {exporting ? t('Exporting...') : t('Export')}
            </Button>
          </div>
        )}

        <div className='overflow-x-auto'>
          {mode === 'summary' ? (
            // ====== 汇总统计表 ======
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead
                    className='cursor-pointer select-none'
                    onClick={() => handleSort('username')}
                  >
                    {t('Customer')}
                    {sortIndicator('username')}
                  </TableHead>
                  <TableHead
                    className='cursor-pointer select-none'
                    onClick={() => handleSort('display_name')}
                  >
                    {t('Display Name')}
                    {sortIndicator('display_name')}
                  </TableHead>
                  <TableHead>{t('Tags')}</TableHead>
                  <TableHead>{t('Owning Channel')}</TableHead>
                  <TableHead>{t('Owning Sales')}</TableHead>
                  <TableHead>{t('User Group')}</TableHead>
                  <TableHead
                    className='cursor-pointer select-none'
                    onClick={() => handleSort('last_consume')}
                  >
                    {t('Last Consume Date')}
                    {sortIndicator('last_consume')}
                  </TableHead>
                  <TableHead
                    className='cursor-pointer select-none'
                    onClick={() => handleSort('last_recharge')}
                  >
                    {t('Last Recharge Date')}
                    {sortIndicator('last_recharge')}
                  </TableHead>
                  <TableHead
                    className='cursor-pointer text-right select-none'
                    onClick={() => handleSort('requests')}
                  >
                    {t('Total Requests')}
                    {sortIndicator('requests')}
                  </TableHead>
                  <TableHead
                    className='cursor-pointer text-right select-none'
                    onClick={() => handleSort('tokens')}
                  >
                    {t('Total Tokens')}
                    {sortIndicator('tokens')}
                  </TableHead>
                  <TableHead
                    className='cursor-pointer text-right select-none'
                    onClick={() => handleSort('recharge')}
                  >
                    {t('Total Recharge (¥)')}
                    {sortIndicator('recharge')}
                  </TableHead>
                  <TableHead
                    className='cursor-pointer text-right select-none'
                    onClick={() => handleSort('credit')}
                  >
                    {t('Total Credit (¥)')}
                    {sortIndicator('credit')}
                  </TableHead>
                  <TableHead className='text-right' aria-sort={repaymentSort}>
                    <button
                      type='button'
                      className='inline-flex w-full items-center justify-end'
                      onClick={() => handleSort('repayment')}
                    >
                      {t('Total Repayment (¥)')}
                      {sortIndicator('repayment')}
                    </button>
                  </TableHead>
                  <TableHead
                    className='cursor-pointer text-right select-none'
                    onClick={() => handleSort('consumed')}
                  >
                    {t('Total Consumed ($)')}
                    {sortIndicator('consumed')}
                  </TableHead>
                  <TableHead
                    className='cursor-pointer text-right select-none'
                    onClick={() => handleSort('remaining')}
                  >
                    {t('Remaining ($)')}
                    {sortIndicator('remaining')}
                  </TableHead>
                  <TableHead>{t('Actions')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {isLoading ? (
                  Array.from({ length: 5 }).map((_, i) => (
                    <TableRow key={`sk-${i}`}>
                      <TableCell colSpan={16}>
                        <Skeleton className='h-5 w-full' />
                      </TableCell>
                    </TableRow>
                  ))
                ) : summaryRows.length === 0 ? (
                  <TableRow>
                    <TableCell
                      colSpan={16}
                      className='text-muted-foreground text-center'
                    >
                      {t('No data')}
                    </TableCell>
                  </TableRow>
                ) : (
                  summaryRows.map((row) => (
                    <TableRow key={row.user_id}>
                      <TableCell className='font-medium'>
                        {row.username}
                      </TableCell>
                      <TableCell>{row.display_name || '-'}</TableCell>
                      <TableCell>{renderTags(row)}</TableCell>
                      <TableCell>{row.business_channel || '-'}</TableCell>
                      <TableCell>{row.inviter_display_name || '-'}</TableCell>
                      <TableCell>{row.user_group || '-'}</TableCell>
                      <TableCell className='whitespace-nowrap'>
                        {fmtTimeDate(row.last_consume_at)}
                      </TableCell>
                      <TableCell className='whitespace-nowrap'>
                        {fmtTime(row.last_recharge_at)}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {row.total_requests.toLocaleString()}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {row.total_tokens.toLocaleString()}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {row.total_recharge_cny.toFixed(2)}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {row.total_credit_cny.toFixed(2)}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {row.total_repayment_cny.toFixed(2)}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {row.total_consumed_usd.toFixed(2)}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {row.remaining_usd.toFixed(2)}
                      </TableCell>
                      <TableCell>
                        <Button
                          variant='outline'
                          size='sm'
                          onClick={() => onOpenTrend(row)}
                        >
                          {t('View Trend')}
                        </Button>
                      </TableCell>
                    </TableRow>
                  ))
                )}
              </TableBody>
            </Table>
          ) : mode === 'daily' ? (
            // ====== 按天统计表 ======
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead
                    className='cursor-pointer select-none'
                    onClick={() => handleSort('date')}
                  >
                    {t('Date')}
                    {sortIndicator('date')}
                  </TableHead>
                  <TableHead
                    className='cursor-pointer select-none'
                    onClick={() => handleSort('username')}
                  >
                    {t('Customer')}
                    {sortIndicator('username')}
                  </TableHead>
                  <TableHead
                    className='cursor-pointer select-none'
                    onClick={() => handleSort('display_name')}
                  >
                    {t('Display Name')}
                    {sortIndicator('display_name')}
                  </TableHead>
                  <TableHead>{t('Tags')}</TableHead>
                  <TableHead>{t('Owning Channel')}</TableHead>
                  <TableHead>{t('Owning Sales')}</TableHead>
                  <TableHead>{t('User Group')}</TableHead>
                  <TableHead
                    className='cursor-pointer text-right select-none'
                    onClick={() => handleSort('requests')}
                  >
                    {t('Daily Requests')}
                    {sortIndicator('requests')}
                  </TableHead>
                  <TableHead
                    className='cursor-pointer text-right select-none'
                    onClick={() => handleSort('consumed')}
                  >
                    {t('Daily Consumed ($)')}
                    {sortIndicator('consumed')}
                  </TableHead>
                  <TableHead
                    className='cursor-pointer text-right select-none'
                    onClick={() => handleSort('recharge')}
                  >
                    {t('Daily Recharge (¥)')}
                    {sortIndicator('recharge')}
                  </TableHead>
                  <TableHead
                    className='cursor-pointer text-right select-none'
                    onClick={() => handleSort('credit')}
                  >
                    {t('Daily Credit (¥)')}
                    {sortIndicator('credit')}
                  </TableHead>
                  <TableHead className='text-right' aria-sort={repaymentSort}>
                    <button
                      type='button'
                      className='inline-flex w-full items-center justify-end'
                      onClick={() => handleSort('repayment')}
                    >
                      {t('Daily Repayment (¥)')}
                      {sortIndicator('repayment')}
                    </button>
                  </TableHead>
                  <TableHead
                    className='cursor-pointer text-right select-none'
                    onClick={() => handleSort('tokens')}
                  >
                    {t('Daily Tokens')}
                    {sortIndicator('tokens')}
                  </TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {isLoading ? (
                  Array.from({ length: 5 }).map((_, i) => (
                    <TableRow key={`sk-${i}`}>
                      <TableCell colSpan={13}>
                        <Skeleton className='h-5 w-full' />
                      </TableCell>
                    </TableRow>
                  ))
                ) : dailyRows.length === 0 ? (
                  <TableRow>
                    <TableCell
                      colSpan={13}
                      className='text-muted-foreground text-center'
                    >
                      {t('No data')}
                    </TableCell>
                  </TableRow>
                ) : (
                  dailyRows.map((row) => (
                    <TableRow key={`${row.user_id}-${row.date}`}>
                      <TableCell className='font-medium whitespace-nowrap'>
                        {row.date}
                      </TableCell>
                      <TableCell>{row.username}</TableCell>
                      <TableCell>{row.display_name || '-'}</TableCell>
                      <TableCell>{renderTags(row)}</TableCell>
                      <TableCell>{row.business_channel || '-'}</TableCell>
                      <TableCell>{row.inviter_display_name || '-'}</TableCell>
                      <TableCell>{row.user_group || '-'}</TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {row.daily_requests.toLocaleString()}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {row.daily_consumed_usd.toFixed(2)}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        ¥{(row.daily_recharge_cny ?? 0).toFixed(2)}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        ¥{(row.daily_credit_cny ?? 0).toFixed(2)}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        ¥{(row.daily_repayment_cny ?? 0).toFixed(2)}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {row.daily_tokens.toLocaleString()}
                      </TableCell>
                    </TableRow>
                  ))
                )}
              </TableBody>
            </Table>
          ) : (
            // ====== 当日统计表 ======
            // 后端固定排序 quota DESC, id ASC；表头不响应点击。
            // 用户全集，无消耗补 0。
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t('Date')}</TableHead>
                  <TableHead>{t('Customer')}</TableHead>
                  <TableHead>{t('Display Name')}</TableHead>
                  <TableHead>{t('Tags')}</TableHead>
                  <TableHead>{t('Owning Channel')}</TableHead>
                  <TableHead>{t('Owning Sales')}</TableHead>
                  <TableHead>{t('User Group')}</TableHead>
                  <TableHead className='text-right'>
                    {t('Daily Requests')}
                  </TableHead>
                  <TableHead className='text-right'>
                    {t('Daily Consumed ($)')}
                  </TableHead>
                  <TableHead className='text-right'>
                    {t('Daily Recharge (¥)')}
                  </TableHead>
                  <TableHead className='text-right'>
                    {t('Daily Credit (¥)')}
                  </TableHead>
                  <TableHead className='text-right'>
                    {t('Daily Repayment (¥)')}
                  </TableHead>
                  <TableHead className='text-right'>
                    {t('Daily Tokens')}
                  </TableHead>
                  <TableHead className='text-right'>
                    {t('Remaining ($)')}
                  </TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {isLoading ? (
                  Array.from({ length: 5 }).map((_, i) => (
                    <TableRow key={`sk-${i}`}>
                      <TableCell colSpan={14}>
                        <Skeleton className='h-5 w-full' />
                      </TableCell>
                    </TableRow>
                  ))
                ) : singleDayRows.length === 0 ? (
                  <TableRow>
                    <TableCell
                      colSpan={14}
                      className='text-muted-foreground text-center'
                    >
                      {t('No data')}
                    </TableCell>
                  </TableRow>
                ) : (
                  singleDayRows.map((row) => (
                    <TableRow key={`${row.user_id}-${row.date}`}>
                      <TableCell className='font-medium whitespace-nowrap'>
                        {row.date}
                      </TableCell>
                      <TableCell>{row.username}</TableCell>
                      <TableCell>{row.display_name || '-'}</TableCell>
                      <TableCell>{renderTags(row)}</TableCell>
                      <TableCell>{row.business_channel || '-'}</TableCell>
                      <TableCell>{row.inviter_display_name || '-'}</TableCell>
                      <TableCell>{row.user_group || '-'}</TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {row.daily_requests.toLocaleString()}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {row.daily_consumed_usd.toFixed(2)}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        ¥{(row.daily_recharge_cny ?? 0).toFixed(2)}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        ¥{(row.daily_credit_cny ?? 0).toFixed(2)}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        ¥{(row.daily_repayment_cny ?? 0).toFixed(2)}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {row.daily_tokens.toLocaleString()}
                      </TableCell>
                      <TableCell className='text-right tabular-nums'>
                        {(row.remaining_usd ?? 0).toFixed(2)}
                      </TableCell>
                    </TableRow>
                  ))
                )}
              </TableBody>
            </Table>
          )}
        </div>

        {/* 分页 */}
        <div className='flex items-center justify-between'>
          <div className='text-muted-foreground text-xs'>
            {t('Total {{count}} rows', { count: total })}
          </div>
          <div className='flex items-center gap-2'>
            <Button
              variant='outline'
              size='sm'
              disabled={page <= 1}
              onClick={() => goPage(page - 1)}
            >
              <ChevronLeft className='h-4 w-4' />
            </Button>
            <span className='text-xs tabular-nums'>
              {page} / {totalPages}
            </span>
            <Button
              variant='outline'
              size='sm'
              disabled={page >= totalPages}
              onClick={() => goPage(page + 1)}
            >
              <ChevronRight className='h-4 w-4' />
            </Button>
          </div>
        </div>
      </CardContent>
    </Card>
  )
}
