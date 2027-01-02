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
import type { LogCursor, LogCursorDirection } from '../types'

export type LogCursorPage = {
  cursor: LogCursor | null
  direction: LogCursorDirection
}

export type LogCursorPageMeta = {
  has_more?: boolean
  next_cursor?: LogCursor | null
  prev_cursor?: LogCursor | null
}

export type LogCursorPageTransition = {
  pages: LogCursorPage[]
  pageIndex: number
}

// 后端明确声明不支持游标分页（ClickHouse）时，前端应回退旧 page/page_size 控件。
// 字段缺失按支持处理，兼容尚未升级的后端/测试夹具；默认错误数据里的 true 不会触发回退。
export function isLegacyCursorPagingRequired(
  data?: LogCursorPageMeta & { cursor_paging_supported?: boolean }
): boolean {
  return data?.cursor_paging_supported === false
}

export function createInitialLogCursorPages(): LogCursorPage[] {
  return [{ cursor: null, direction: 'next' }]
}

// direction=prev 时后端返回的 has_more 表示“更新方向还有数据”，不能用来判断
// 是否还有下一页。已经访问过的下一页配置优先复用；只有首次向后翻页时，
// 才根据 direction=next 响应的 has_more / next_cursor 追加下一页配置。
export function canAdvanceCursorPage(
  pages: LogCursorPage[],
  pageIndex: number,
  data: LogCursorPageMeta | undefined
): boolean {
  if (pageIndex < pages.length - 1) return true
  return Boolean(data?.has_more && data?.next_cursor)
}

export function advanceCursorPage(
  pages: LogCursorPage[],
  pageIndex: number,
  data: LogCursorPageMeta | undefined
): LogCursorPageTransition | null {
  if (pageIndex < pages.length - 1) {
    return { pages, pageIndex: pageIndex + 1 }
  }
  if (!data?.has_more || !data.next_cursor) return null
  return {
    pages: [
      ...pages.slice(0, pageIndex + 1),
      { cursor: data.next_cursor, direction: 'next' },
    ],
    pageIndex: pageIndex + 1,
  }
}

export function retreatCursorPage(
  pages: LogCursorPage[],
  pageIndex: number,
  data: LogCursorPageMeta | undefined
): LogCursorPageTransition | null {
  if (pageIndex <= 0 || !data?.prev_cursor) return null
  const nextPages = [...pages]
  nextPages[pageIndex - 1] = {
    cursor: data.prev_cursor,
    direction: 'prev',
  }
  return { pages: nextPages, pageIndex: pageIndex - 1 }
}
