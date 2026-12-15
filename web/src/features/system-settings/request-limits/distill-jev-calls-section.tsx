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
import {
  keepPreviousData,
  useQuery,
  useQueryClient,
} from '@tanstack/react-query'
import {
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  Clipboard,
  RefreshCw,
} from 'lucide-react'
import { useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { toast } from 'sonner'

import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import {
  getDistillSetting,
  listDistillJevCalls,
} from '@/features/distill-detect/api'
import { formatJevCost } from '@/features/distill-detect/jev-cost'
import {
  formatServerWallTime,
  formatServerWallTimeInZone,
  isServerWholeDay,
  isServerWholeDayInZone,
  isSupportedTimeZone,
  serverDayStartMs,
  serverDayStartMsInZone,
} from '@/features/distill-detect/server-day'
import {
  DISTILL_JEV_OUTCOMES,
  type DistillJevCall,
  type DistillJevCallSource,
  type DistillJevCallsQuery,
  type DistillJevCallsSummary,
} from '@/features/distill-detect/types'
import { copyToClipboard } from '@/lib/copy-to-clipboard'

import { SettingsSection } from '../components/settings-section'
import { DistillJevUserCostTable } from './distill-jev-user-cost-table'

const PAGE_SIZE = 20
const ALL = '__all__'
const COLUMN_COUNT = 11

type Filters = {
  userId: string
  outcome: string
  /** 来源：'' = 全部，auto = 自动检测，manual = 手工试判 */
  source: DistillJevCallSource
  /** datetime-local（浏览器本地时区），提交时转 RFC3339 */
  from: string
  to: string
}

type ViewMode = 'detail' | 'by-user'

/** 来源筛选项 → 文案键 */
const SOURCE_OPTIONS: Array<{ value: DistillJevCallSource; label: string }> = [
  { value: 'auto', label: 'Auto detection only' },
  { value: 'manual', label: 'Manual trials only' },
]

/** Date → datetime-local 输入框的值（本地时区，精确到分钟）。 */
function toDateTimeLocal(date: Date): string {
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}`
}

/** 浏览器当前相对 UTC 的偏移（分钟，东八区为 480）。服务器时区未知时用它兜底。 */
function browserOffsetMinutes(): number {
  return -new Date().getTimezoneOffset()
}

/**
 * 服务器时区下包含 instant 的那一天 00:00 ~ 23:59，转成浏览器本地的 datetime-local 值。
 * 「当天」按服务器时区划分，与每日花费告警口径一致；时间框仍按本机时间显示。
 */
function serverDayRange(
  instant: Date,
  serverOffsetMinutes: number,
  serverZoneName = ''
): { from: string; to: string } {
  const startMs = serverZoneName
    ? serverDayStartMsInZone(instant.getTime(), serverZoneName)
    : serverDayStartMs(instant.getTime(), serverOffsetMinutes)
  return {
    from: toDateTimeLocal(new Date(startMs)),
    to: toDateTimeLocal(new Date(startMs + (23 * 60 + 59) * 60_000)),
  }
}

/** 默认筛选：服务器时区的当天 00:00 ~ 23:59。每次调用重新取当天。 */
function todayFilters(
  serverOffsetMinutes: number,
  serverZoneName = ''
): Filters {
  return {
    userId: '',
    outcome: '',
    source: '',
    ...serverDayRange(new Date(), serverOffsetMinutes, serverZoneName),
  }
}

/** 筛选里的时间范围是否正好是服务器时区某一天的 00:00 ~ 23:59（默认「当天」的形状）。 */
function isWholeServerDay(
  f: Filters,
  serverOffsetMinutes: number,
  serverZoneName = ''
): boolean {
  const fromMs = f.from ? new Date(f.from).getTime() : Number.NaN
  const toMs = f.to ? new Date(f.to).getTime() : Number.NaN
  if (Number.isNaN(fromMs) || Number.isNaN(toMs)) return false
  return serverZoneName
    ? isServerWholeDayInZone(fromMs, toMs, serverZoneName)
    : isServerWholeDay(fromMs, toMs, serverOffsetMinutes)
}

/**
 * datetime-local → 带本地时区偏移的 RFC3339（如 2026-11-27T00:00:00+08:00）。
 *
 * 不用 toISOString()：它会转成 UTC（…Z），而 SQLite 按字符串比较 created_at，
 * 库里存的是本地偏移格式，两边格式不一致会导致「当天」筛选查不到数据。
 * datetime-local 只精确到分钟：结束时间补到该分钟的 59 秒，避免漏掉最后一分钟。
 */
function localToRFC3339(
  value: string,
  endOfMinute = false
): string | undefined {
  if (!value) return undefined
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return undefined
  const pad = (n: number) => String(n).padStart(2, '0')
  const offsetMinutes = -date.getTimezoneOffset()
  const sign = offsetMinutes >= 0 ? '+' : '-'
  const abs = Math.abs(offsetMinutes)
  const offset = `${sign}${pad(Math.floor(abs / 60))}:${pad(abs % 60)}`
  const seconds = endOfMinute ? '59' : pad(date.getSeconds())
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}:${seconds}${offset}`
}

function formatTime(value: string): string {
  if (!value) return '-'
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? value : date.toLocaleString()
}

/** outcome → 文案键；未知值原样显示。 */
const OUTCOME_LABEL: Record<string, string> = {
  success: 'Success',
  http_error: 'HTTP error',
  timeout: 'Timeout',
  network_error: 'Network error',
  // Jev 返回了结果、已经计费，但响应里没有可用分数
  // 结果筛选里的「解析错误」覆盖有无花费两种情况，所以这里用中性的叫法；
  // 列表里有花费的才显示「已计费·无分数」（见 OutcomeBadge）。
  parse_error: 'Parse error',
}

/** 手工试判不经过分发，渠道恒为 0；真实检测一定落在某个检测渠道上。 */
function isManualTrial(call: DistillJevCall): boolean {
  return call.channel_id === 0
}

/**
 * 筛选栏下的「对应服务器时间」：把**已提交查询**的区间（与列表、汇总同一批数据）
 * 换算成服务器时间显示；区间不是服务器的一整天时提示与告警的「当天」不一致，
 * 并给一个「对齐到服务器今天」的按钮。时间框里有改动但还没点查询时，补一句提示。
 */
function ServerRangeHint(props: {
  from: string
  to: string
  serverOffset: number
  serverZoneName: string
  pendingEdit: boolean
  onAlignToday: () => void
}) {
  const { t } = useTranslation()
  const fromMs = props.from ? new Date(props.from).getTime() : Number.NaN
  const toMs = props.to ? new Date(props.to).getTime() : Number.NaN
  if (Number.isNaN(fromMs) || Number.isNaN(toMs)) return null
  const range = t('Server time: {{from}} – {{to}}', {
    from: props.serverZoneName
      ? formatServerWallTimeInZone(fromMs, props.serverZoneName)
      : formatServerWallTime(fromMs, props.serverOffset),
    to: props.serverZoneName
      ? formatServerWallTimeInZone(toMs, props.serverZoneName)
      : formatServerWallTime(toMs, props.serverOffset),
  })
  const pending = props.pendingEdit ? (
    <span className='text-muted-foreground'>
      {' '}
      {t('(edits not searched yet)')}
    </span>
  ) : null
  const wholeDay = props.serverZoneName
    ? isServerWholeDayInZone(fromMs, toMs, props.serverZoneName)
    : isServerWholeDay(fromMs, toMs, props.serverOffset)
  if (wholeDay) {
    return (
      <p className='text-muted-foreground'>
        {range}
        {pending}
      </p>
    )
  }
  return (
    <p className='text-amber-600 dark:text-amber-400'>
      {range}
      {' · '}
      {t(
        'This range is not a full server day, so it will not match the daily alert.'
      )}
      {pending}{' '}
      <Button
        type='button'
        variant='link'
        size='sm'
        className='h-auto p-0 text-xs'
        onClick={props.onAlignToday}
      >
        {t('Align to server today')}
      </Button>
    </p>
  )
}

export function DistillJevCallsSection() {
  const { t } = useTranslation()
  const queryClient = useQueryClient()
  // 服务器时区：与设置页读同一个配置接口。queryKey 与设置页的
  // DISTILL_SETTING_QUERY_KEY 保持一致（那是原有代码的私有常量，这里不改它），
  // 两处一致时共用一份缓存；改动设置页的 key 时需同步这里。
  const settingQuery = useQuery({
    queryKey: ['distill-detect', 'setting'],
    queryFn: getDistillSetting,
  })
  const setting = settingQuery.data?.success
    ? settingQuery.data.data
    : undefined
  // 拿不到服务器时区（接口失败 / 返回失败）时退回浏览器时区，并在筛选栏提示。
  const serverZoneUnknown =
    settingQuery.isError ||
    (settingQuery.data !== undefined && !settingQuery.data.success)
  const serverOffset =
    setting?.server_time_zone_offset_minutes ?? browserOffsetMinutes()
  const serverZone = setting?.server_time_zone
  // 有 IANA 区名时按区名逐日计算「当天」（跨 DST 也能算准）；拿不到才退回偏移。
  const serverZoneName = useMemo(() => {
    const name = setting?.server_time_zone_name
    return name && isSupportedTimeZone(name) ? name : ''
  }, [setting?.server_time_zone_name])

  const [view, setView] = useState<ViewMode>('detail')
  const [page, setPage] = useState(1)
  const [draft, setDraft] = useState<Filters>(() =>
    todayFilters(browserOffsetMinutes())
  )
  const [applied, setApplied] = useState<Filters>(() =>
    todayFilters(browserOffsetMinutes())
  )
  // 用户是否自己选过「来源」；没选过时，切到按用户汇总会默认只看自动检测。
  const [sourceTouched, setSourceTouched] = useState(false)
  // 系统最近一次「自动设置」的那一天（初始化、对齐服务器时区、重置、跨零点刷新时写入）。
  // 刷新时只有当前区间仍等于它，才视为「页面开着跨过了零点」而滚到今天；用户自己
  // 选的区间（哪怕正好是昨天整天）不会被刷新改掉。
  const [autoDayFrom, setAutoDayFrom] = useState<string | null>(
    () => todayFilters(browserOffsetMinutes()).from
  )

  // 服务器时区拿到之后，把默认的「当天」对齐到服务器时区（只调整一次，且只在
  // 用户还没改过时间范围时调整）。在渲染期间比较，不用 effect。
  // 对齐只需做一次：区名优先（区名变化时也要重新对齐），没有区名时看偏移。
  const serverAlignKey = serverZoneName || String(serverOffset)
  const [alignedKey, setAlignedKey] = useState<string | null>(null)
  if (setting && alignedKey !== serverAlignKey) {
    setAlignedKey(serverAlignKey)
    const browserDay = todayFilters(browserOffsetMinutes())
    if (
      applied.from === browserDay.from &&
      applied.to === browserDay.to &&
      draft.from === browserDay.from &&
      draft.to === browserDay.to
    ) {
      const day = serverDayRange(new Date(), serverOffset, serverZoneName)
      setDraft({ ...draft, ...day })
      setApplied({ ...applied, ...day })
      setAutoDayFrom(day.from)
    }
  }

  const filters = {
    user_id: applied.userId.trim() || undefined,
    outcome: applied.outcome || undefined,
    source: applied.source || undefined,
    from: localToRFC3339(applied.from),
    to: localToRFC3339(applied.to, true),
  }
  // 按用户汇总视图下，明细接口只用来取顶部汇总卡片：只取 1 行，不查 20 行明细。
  const query: DistillJevCallsQuery = {
    ...filters,
    p: view === 'detail' ? page : 1,
    page_size: view === 'detail' ? PAGE_SIZE : 1,
  }

  const callsQuery = useQuery({
    queryKey: ['distill-detect', 'jev-calls', query],
    queryFn: () => listDistillJevCalls(query),
    placeholderData: keepPreviousData,
  })
  const pageData = callsQuery.data?.success ? callsQuery.data.data : undefined
  const items = pageData?.items ?? []
  const total = pageData?.total ?? 0
  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE))

  // 数据变少（被清理、刷新后条数减少）时页码可能超出总页数，自动退回最后一页，
  // 避免停在「5 / 3」并显示没有数据。
  if (
    view === 'detail' &&
    pageData &&
    !callsQuery.isPlaceholderData &&
    page > totalPages
  ) {
    setPage(totalPages)
  }

  // 切到按用户汇总：用户没自己选过来源时，默认只看自动检测，避免设置页的手工试判
  // （记在管理员名下）把管理员顶到花费榜首。来源筛选框里看得到，可以手动改回全部。
  const switchView = (next: ViewMode) => {
    setView(next)
    if (next === 'by-user' && !sourceTouched && applied.source === '') {
      setDraft({ ...draft, source: 'auto' })
      setApplied({ ...applied, source: 'auto' })
    }
  }

  const applyFilters = (next: Filters = draft) => {
    if (next.userId.trim() && !/^\d+$/.test(next.userId.trim())) {
      toast.error(t('User ID must be a number'))
      return
    }
    // 用户自己改过时间后，刷新不再自动滚到今天。
    if (next.from !== applied.from || next.to !== applied.to) {
      setAutoDayFrom(null)
    }
    setPage(1)
    setApplied(next)
  }

  const resetFilters = () => {
    const today = todayFilters(serverOffset, serverZoneName)
    // 重置后按当前视图重新套默认来源：按用户汇总默认只看自动检测。
    if (view === 'by-user') today.source = 'auto'
    setSourceTouched(false)
    setDraft(today)
    setApplied(today)
    setAutoDayFrom(today.from)
    setPage(1)
  }

  // 一键把时间范围对齐到服务器时区的今天（其它筛选条件不变），并立即查询。
  const alignToServerToday = () => {
    const today = serverDayRange(new Date(), serverOffset, serverZoneName)
    setDraft({ ...draft, ...today })
    setApplied({ ...applied, ...today })
    setAutoDayFrom(today.from)
    setPage(1)
  }

  // 刷新：只有当前区间仍是系统自动设置的那一天、且那一天已经不是今天（页面开着
  // 跨过了零点）时，才把时间换成今天再查；用户自己选的区间原样保留。
  // 明细和按用户汇总两个视图的数据一起刷新。
  const refresh = () => {
    const today = serverDayRange(new Date(), serverOffset, serverZoneName)
    const stale =
      autoDayFrom !== null &&
      applied.from === autoDayFrom &&
      isWholeServerDay(applied, serverOffset, serverZoneName) &&
      applied.from !== today.from
    if (stale) {
      setDraft({ ...draft, ...today })
      setApplied({ ...applied, ...today })
      setAutoDayFrom(today.from)
      setPage(1)
      return
    }
    queryClient.invalidateQueries({ queryKey: ['distill-detect', 'jev-calls'] })
    queryClient.invalidateQueries({
      queryKey: ['distill-detect', 'jev-calls-by-user'],
    })
  }

  return (
    <SettingsSection title={t('Jev call records')}>
      <div className='flex flex-col gap-4'>
        <p className='text-muted-foreground text-xs'>
          {t(
            'Every real call to the judge service, including failures. Dedup-skipped requests are not called and not listed.'
          )}
        </p>

        <SummaryCards summary={pageData?.summary} />

        <div className='flex items-center gap-2'>
          <Button
            size='sm'
            variant={view === 'detail' ? 'default' : 'outline'}
            onClick={() => switchView('detail')}
            aria-pressed={view === 'detail'}
          >
            {t('Call details')}
          </Button>
          <Button
            size='sm'
            variant={view === 'by-user' ? 'default' : 'outline'}
            onClick={() => switchView('by-user')}
            aria-pressed={view === 'by-user'}
          >
            {t('Summary by user')}
          </Button>
          {view === 'by-user' && applied.source === 'auto' ? (
            <span className='text-muted-foreground text-xs'>
              {t(
                'Manual trials are excluded by default; change Source to All to include them.'
              )}
            </span>
          ) : null}
        </div>

        <div className='border-border/70 bg-muted/20 flex flex-wrap items-end gap-2 rounded-md border p-3'>
          <label className='flex flex-col gap-1 text-xs'>
            <span className='text-muted-foreground'>{t('User ID')}</span>
            <Input
              className='w-32'
              inputMode='numeric'
              value={draft.userId}
              onChange={(e) => setDraft({ ...draft, userId: e.target.value })}
              onKeyDown={(e) => {
                if (e.key === 'Enter') applyFilters()
              }}
            />
          </label>
          <label className='flex flex-col gap-1 text-xs'>
            <span className='text-muted-foreground'>{t('Result')}</span>
            <Select
              items={[
                { value: ALL, label: t('All') },
                ...DISTILL_JEV_OUTCOMES.map((o) => ({
                  value: o,
                  label: t(OUTCOME_LABEL[o] ?? o),
                })),
              ]}
              value={draft.outcome || ALL}
              onValueChange={(value) => {
                const next = {
                  ...draft,
                  outcome: !value || value === ALL ? '' : String(value),
                }
                setDraft(next)
                applyFilters(next)
              }}
            >
              <SelectTrigger className='w-40'>
                <SelectValue />
              </SelectTrigger>
              <SelectContent alignItemWithTrigger={false}>
                <SelectGroup>
                  <SelectItem value={ALL}>{t('All')}</SelectItem>
                  {DISTILL_JEV_OUTCOMES.map((o) => (
                    <SelectItem key={o} value={o}>
                      {t(OUTCOME_LABEL[o] ?? o)}
                    </SelectItem>
                  ))}
                </SelectGroup>
              </SelectContent>
            </Select>
          </label>
          <label className='flex flex-col gap-1 text-xs'>
            <span className='text-muted-foreground'>{t('Source')}</span>
            <Select
              items={[
                { value: ALL, label: t('All') },
                ...SOURCE_OPTIONS.map((o) => ({
                  value: o.value,
                  label: t(o.label),
                })),
              ]}
              value={draft.source || ALL}
              onValueChange={(value) => {
                setSourceTouched(true)
                const next = {
                  ...draft,
                  source: (!value || value === ALL
                    ? ''
                    : String(value)) as DistillJevCallSource,
                }
                setDraft(next)
                applyFilters(next)
              }}
            >
              <SelectTrigger className='w-40'>
                <SelectValue />
              </SelectTrigger>
              <SelectContent alignItemWithTrigger={false}>
                <SelectGroup>
                  <SelectItem value={ALL}>{t('All')}</SelectItem>
                  {SOURCE_OPTIONS.map((o) => (
                    <SelectItem key={o.value} value={o.value}>
                      {t(o.label)}
                    </SelectItem>
                  ))}
                </SelectGroup>
              </SelectContent>
            </Select>
          </label>
          <label className='flex flex-col gap-1 text-xs'>
            <span className='text-muted-foreground'>{t('From')}</span>
            <Input
              type='datetime-local'
              className='w-52'
              value={draft.from}
              onChange={(e) => setDraft({ ...draft, from: e.target.value })}
            />
          </label>
          <label className='flex flex-col gap-1 text-xs'>
            <span className='text-muted-foreground'>{t('To')}</span>
            <Input
              type='datetime-local'
              className='w-52'
              value={draft.to}
              onChange={(e) => setDraft({ ...draft, to: e.target.value })}
            />
          </label>
          <Button size='sm' onClick={() => applyFilters()}>
            {t('Search')}
          </Button>
          <Button size='sm' variant='outline' onClick={resetFilters}>
            {t('Reset')}
          </Button>
          <Button
            variant='outline'
            size='icon'
            className='ml-auto'
            onClick={refresh}
            title={t('Refresh')}
            aria-label={t('Refresh')}
          >
            <RefreshCw
              className={callsQuery.isFetching ? 'animate-spin' : ''}
            />
          </Button>
          {serverZone && alignedKey !== null ? (
            <div className='w-full space-y-0.5 text-xs'>
              <p className='text-muted-foreground'>
                {t(
                  'The default "today" follows the server time zone ({{zone}}), same as the daily cost alert; the time boxes show your local time.',
                  { zone: serverZone }
                )}
              </p>
              <ServerRangeHint
                from={applied.from}
                to={applied.to}
                serverOffset={serverOffset}
                serverZoneName={serverZoneName}
                pendingEdit={
                  draft.from !== applied.from || draft.to !== applied.to
                }
                onAlignToday={alignToServerToday}
              />
            </div>
          ) : null}
          {serverZoneUnknown ? (
            <p className='w-full text-xs text-amber-600 dark:text-amber-400'>
              {t(
                'Could not get the server time zone; filtering by your browser time zone for now.'
              )}
            </p>
          ) : null}
        </div>

        {view === 'by-user' ? (
          <DistillJevUserCostTable filters={filters} />
        ) : (
          <>
            <div className='overflow-auto rounded-md border'>
              {callsQuery.isError ||
              (callsQuery.data && !callsQuery.data.success) ? (
                <div className='flex items-center gap-3 p-4 text-sm'>
                  <span className='text-destructive'>
                    {callsQuery.data?.message ||
                      t('Failed to load Jev call records')}
                  </span>
                  <Button
                    size='sm'
                    variant='outline'
                    onClick={() => callsQuery.refetch()}
                  >
                    {t('Retry')}
                  </Button>
                </div>
              ) : null}
              {!callsQuery.isLoading && pageData && items.length === 0 ? (
                <p className='text-muted-foreground p-6 text-center text-sm'>
                  {t('No Jev calls in this range')}
                </p>
              ) : null}
              {items.length > 0 ? (
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead className='w-8' />
                      <TableHead>{t('Time')}</TableHead>
                      <TableHead>{t('User')}</TableHead>
                      <TableHead>{t('Token')}</TableHead>
                      <TableHead>{t('Request ID')}</TableHead>
                      <TableHead>{t('Model')}</TableHead>
                      <TableHead className='text-right'>RPM</TableHead>
                      <TableHead>{t('Result')}</TableHead>
                      <TableHead className='text-right whitespace-nowrap'>
                        {t('Input / output tokens')}
                      </TableHead>
                      <TableHead className='text-right whitespace-nowrap'>
                        {t('Call cost')}
                      </TableHead>
                      <TableHead className='text-right'>{t('Score')}</TableHead>
                      <TableHead className='text-right'>
                        {t('Duration')}
                      </TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {items.map((call) => (
                      <CallRow key={call.id} call={call} />
                    ))}
                  </TableBody>
                </Table>
              ) : null}
            </div>

            <div className='flex items-center justify-between text-sm'>
              <span className='text-muted-foreground'>
                {t('{{count}} records', { count: total })}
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
          </>
        )}
      </div>
    </SettingsSection>
  )
}

function SummaryCards(props: { summary?: DistillJevCallsSummary }) {
  const { t } = useTranslation()
  const s = props.summary
  const unbilledTimeout = s?.unbilled_timeout ?? 0
  const unbilledOther = s?.unbilled_other ?? 0
  const cards: Array<{
    label: string
    value: string
    tone?: string
    hint?: string
    hintTitle?: string
  }> = [
    { label: t('Total calls'), value: s ? String(s.total) : '-' },
    { label: t('Succeeded'), value: s ? String(s.success) : '-' },
    {
      label: t('Failed'),
      value: s ? String(s.failed) : '-',
      tone: s && s.failed > 0 ? 'text-destructive' : undefined,
      // Jev 返回了结果、已经计费，但没有可用分数：算失败，但花了钱。
      hint:
        (s?.failed_billed ?? 0) > 0
          ? t('{{count}} of them were billed', { count: s?.failed_billed ?? 0 })
          : undefined,
      hintTitle: t(
        'Jev returned a response and billed it, but the response had no usable score.'
      ),
    },
    {
      label: t('Average score'),
      value: s?.avg_score == null ? '-' : s.avg_score.toFixed(3),
    },
    {
      label: t('Average duration'),
      value:
        s?.avg_duration_ms == null
          ? '-'
          : `${Math.round(s.avg_duration_ms)} ms`,
    },
    {
      label: t('Total cost (USD)'),
      value: s ? formatJevCost(s.total_cost_usd ?? 0) : '-',
      // 没有用量数据的调用不计入花费，这里明确提示，避免把金额当成全部成本。
      hint:
        unbilledTimeout + unbilledOther > 0
          ? t('Not included: {{timeout}} timed out, {{other}} without usage', {
              timeout: unbilledTimeout,
              other: unbilledOther,
            })
          : undefined,
      hintTitle: t(
        'Calls without usage data are not counted. Timed-out calls may still be billed by Jev; others are network/HTTP errors or records from before cost tracking.'
      ),
    },
  ]
  return (
    <div className='grid grid-cols-2 gap-3 md:grid-cols-3 xl:grid-cols-6'>
      {cards.map((card) => (
        <div key={card.label} className='rounded-lg border p-3'>
          <div className='text-muted-foreground text-xs'>{card.label}</div>
          <div
            className={`mt-1 text-xl font-semibold tabular-nums ${card.tone ?? ''}`}
          >
            {card.value}
          </div>
          {card.hint ? (
            <div
              className='mt-1 text-xs text-amber-600 dark:text-amber-400'
              title={card.hintTitle}
            >
              {card.hint}
            </div>
          ) : null}
        </div>
      ))}
    </div>
  )
}

function OutcomeBadge(props: {
  outcome: string
  httpStatus: number
  billed: boolean
  /** 判定成功但用量数据异常（错误信息里写了原因） */
  usageAnomaly: boolean
}) {
  const { t } = useTranslation()
  if (props.outcome === 'success') {
    return (
      <span className='inline-flex items-center gap-1'>
        <Badge variant='secondary'>{t(OUTCOME_LABEL.success)}</Badge>
        {props.usageAnomaly ? (
          <Badge
            variant='outline'
            className='border-amber-500/50 text-amber-600 dark:text-amber-400'
            title={t(
              'Judgement succeeded, but the usage data was invalid so no cost was recorded. Expand the row for details.'
            )}
          >
            {t('Usage anomaly')}
          </Badge>
        ) : null}
      </span>
    )
  }
  // 解析失败且确实有花费：判定没出结果（算失败），但钱已经花了，用警示色。
  // 没有花费的解析失败（响应里没有用量、或上线前的老记录）照常显示「解析错误」。
  if (props.outcome === 'parse_error' && props.billed) {
    return (
      <Badge
        variant='outline'
        className='border-amber-500/50 text-amber-600 dark:text-amber-400'
      >
        {t('Billed, no score')}
      </Badge>
    )
  }
  const label = t(OUTCOME_LABEL[props.outcome] ?? props.outcome)
  return (
    <Badge variant='destructive'>
      {label}
      {props.outcome === 'http_error' && props.httpStatus > 0
        ? ` ${props.httpStatus}`
        : ''}
    </Badge>
  )
}

function CallRow(props: { call: DistillJevCall }) {
  const { t } = useTranslation()
  const call = props.call
  const [open, setOpen] = useState(false)
  // 有错误信息、或有 Jev 计费信息的行都可以展开看详情（Jev 版本 / 单价 / 错误）。
  const hasBilling = Boolean(call.jev_model) || call.cost_usd != null
  const hasDetail = Boolean(call.error) || hasBilling
  const hit = call.score != null && call.score >= call.threshold

  const copyRequestId = async () => {
    if (await copyToClipboard(call.request_id)) {
      toast.success(t('Copied to clipboard'))
    }
  }

  return (
    <>
      <TableRow>
        <TableCell className='w-8 px-1'>
          {hasDetail ? (
            <Button
              size='icon'
              variant='ghost'
              className='size-7'
              onClick={() => setOpen(!open)}
              aria-expanded={open}
              title={open ? t('Collapse') : t('Show details')}
              aria-label={open ? t('Collapse') : t('Show details')}
            >
              {open ? (
                <ChevronDown className='size-4' />
              ) : (
                <ChevronRight className='size-4' />
              )}
            </Button>
          ) : null}
        </TableCell>
        <TableCell className='whitespace-nowrap'>
          {formatTime(call.created_at)}
        </TableCell>
        <TableCell className='whitespace-nowrap'>
          {call.username || '-'}
          <span className='text-muted-foreground ml-1 text-xs'>
            #{call.user_id}
          </span>
        </TableCell>
        <TableCell className='whitespace-nowrap'>
          {call.token_id > 0 ? (
            <>
              {call.token_name || `#${call.token_id}`}
              {call.token_name ? (
                <span className='text-muted-foreground ml-1 text-xs'>
                  #{call.token_id}
                </span>
              ) : null}
            </>
          ) : (
            '-'
          )}
        </TableCell>
        <TableCell>
          {call.request_id ? (
            <div className='flex items-center gap-1'>
              <code
                className='max-w-[16rem] truncate font-mono text-xs'
                title={call.request_id}
              >
                {call.request_id}
              </code>
              <Button
                size='icon'
                variant='ghost'
                className='size-7 shrink-0'
                onClick={copyRequestId}
                title={t('Copy request ID')}
                aria-label={t('Copy request ID')}
              >
                <Clipboard className='size-3.5' />
              </Button>
            </div>
          ) : (
            '-'
          )}
        </TableCell>
        <TableCell className='font-mono text-xs'>
          {isManualTrial(call) ? (
            <Badge
              variant='outline'
              className='text-muted-foreground font-sans'
              title={t(
                'Triggered by the "Test" button on the settings page; still a real Jev call and counted in cost.'
              )}
            >
              {t('Manual trial')}
            </Badge>
          ) : (
            call.model || '-'
          )}
        </TableCell>
        <TableCell className='text-right font-mono tabular-nums'>
          {call.rpm}
        </TableCell>
        <TableCell>
          <OutcomeBadge
            outcome={call.outcome}
            httpStatus={call.http_status}
            billed={call.cost_usd != null}
            usageAnomaly={call.outcome === 'success' && Boolean(call.error)}
          />
        </TableCell>
        <TableCell className='text-right font-mono whitespace-nowrap tabular-nums'>
          {call.input_tokens == null && call.output_tokens == null
            ? '—'
            : `${call.input_tokens ?? 0} / ${call.output_tokens ?? 0}`}
        </TableCell>
        <TableCell
          className='text-right font-mono whitespace-nowrap tabular-nums'
          title={
            call.cost_usd == null
              ? undefined
              : t(
                  'Judge model: {{model}}; price: ${{input}} / ${{output}} per 1M tokens (input / output)',
                  {
                    model: call.jev_model || '-',
                    input: call.input_price ?? 0,
                    output: call.output_price ?? 0,
                  }
                )
          }
        >
          {formatJevCost(call.cost_usd)}
        </TableCell>
        <TableCell
          className='text-right font-mono tabular-nums'
          title={t('Threshold at the time: {{value}}', {
            value: call.threshold.toFixed(2),
          })}
        >
          {call.score == null ? (
            '-'
          ) : (
            <span className={hit ? 'text-destructive font-semibold' : ''}>
              {call.score.toFixed(3)}
            </span>
          )}
          <span className='text-muted-foreground ml-1 text-xs'>
            / {call.threshold.toFixed(2)}
          </span>
        </TableCell>
        <TableCell className='text-right font-mono whitespace-nowrap tabular-nums'>
          {call.duration_ms} ms
        </TableCell>
      </TableRow>
      {open && hasDetail ? (
        <TableRow className='bg-muted/30 hover:bg-muted/30'>
          <TableCell />
          <TableCell colSpan={COLUMN_COUNT - 1}>
            <div className='flex flex-col gap-2 text-xs'>
              {hasBilling ? (
                <div className='text-muted-foreground flex flex-wrap gap-x-6 gap-y-1'>
                  <span>
                    {t('Judge model')}:{' '}
                    <code className='text-foreground font-mono'>
                      {call.jev_model || '-'}
                    </code>
                  </span>
                  <span>
                    {t('Price (input / output)')}:{' '}
                    <span className='text-foreground font-mono'>
                      {call.input_price == null
                        ? '—'
                        : `$${call.input_price} / $${call.output_price ?? 0}`}
                    </span>{' '}
                    {t('USD / 1M tokens')}
                  </span>
                </div>
              ) : null}
              {call.error ? (
                // 判定成功时这里只可能是用量异常说明：用警示色，不用错误红。
                <pre
                  className={`font-mono break-all whitespace-pre-wrap ${call.outcome === 'success' ? 'text-amber-600 dark:text-amber-400' : 'text-destructive'}`}
                >
                  {call.error}
                </pre>
              ) : null}
            </div>
          </TableCell>
        </TableRow>
      ) : null}
    </>
  )
}
