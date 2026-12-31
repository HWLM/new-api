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
import { ChevronLeft, ChevronRight } from 'lucide-react'
import { useTranslation } from 'react-i18next'

import { Button } from '@/components/ui/button'
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'

const PAGE_SIZE_OPTIONS = [10, 20, 30, 40, 50, 100] as const

export type UsageLogsCursorPaginationProps = {
  total: number
  pageSize: number
  canGoNext: boolean
  canGoPrevious: boolean
  isLoading: boolean
  onPrevious: () => void
  onNext: () => void
  onLoadMore: () => void
  onPageSizeChange: (size: number) => void
}

// 用量日志的游标分页控件：上一页 / 下一页 / 加载更多。
// 游标分页不能跳到任意页码，所以不展示页码按钮，只展示总条数与前后翻页。
export function UsageLogsCursorPagination(
  props: UsageLogsCursorPaginationProps
) {
  const { t } = useTranslation()
  const pageSizeItems = PAGE_SIZE_OPTIONS.map((size) => ({
    value: `${size}`,
    label: size,
  }))

  return (
    <div className='flex min-w-0 flex-wrap items-center justify-end gap-2 pt-2 sm:gap-3'>
      <div className='flex shrink-0 items-baseline gap-1.5 text-xs font-medium whitespace-nowrap sm:text-sm'>
        <span className='text-muted-foreground/80'>{t('Total:')}</span>
        <span className='text-foreground tabular-nums'>
          {props.total.toLocaleString()}
        </span>
      </div>
      <div className='flex shrink-0 items-center gap-1.5'>
        <span className='text-muted-foreground/80 hidden text-sm font-medium whitespace-nowrap sm:inline'>
          {t('Rows per page')}
        </span>
        <Select
          items={pageSizeItems}
          value={`${props.pageSize}`}
          onValueChange={(value) => {
            if (value !== null) props.onPageSizeChange(Number(value))
          }}
        >
          <SelectTrigger
            className='text-foreground h-8 w-[64px] font-medium tabular-nums sm:w-[70px]'
            aria-label={t('Rows per page')}
          >
            <SelectValue placeholder={props.pageSize} />
          </SelectTrigger>
          <SelectContent side='top' alignItemWithTrigger={false}>
            <SelectGroup>
              {PAGE_SIZE_OPTIONS.map((size) => (
                <SelectItem key={size} value={`${size}`}>
                  {size}
                </SelectItem>
              ))}
            </SelectGroup>
          </SelectContent>
        </Select>
      </div>
      <div className='flex shrink-0 items-center gap-1.5'>
        <Button
          variant='outline'
          size='sm'
          onClick={props.onPrevious}
          disabled={!props.canGoPrevious || props.isLoading}
        >
          <ChevronLeft className='h-4 w-4' />
          {t('Previous page')}
        </Button>
        <Button
          variant='outline'
          size='sm'
          onClick={props.onNext}
          disabled={!props.canGoNext || props.isLoading}
        >
          {t('Next page')}
          <ChevronRight className='h-4 w-4' />
        </Button>
        <Button
          variant='ghost'
          size='sm'
          onClick={props.onLoadMore}
          disabled={!props.canGoNext || props.isLoading}
        >
          {t('Load more')}
        </Button>
      </div>
    </div>
  )
}
