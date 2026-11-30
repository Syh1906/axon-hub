import { useLayoutEffect } from 'react';
import type { Virtualizer } from '@tanstack/react-virtual';

// 只忘记已离开数据窗口的行，滚出视口但仍可翻回的行继续复用实测高度。
export function useRetainRowHeights<T extends Element, R extends Element>(virtualizer: Virtualizer<T, R>) {
  const { count, getItemKey } = virtualizer.options;
  useLayoutEffect(() => {
    const heights = virtualizer.itemSizeCache;
    if (!heights.size) return;
    const current = new Set<ReturnType<typeof getItemKey>>();
    for (let index = 0; index < count; index++) current.add(getItemKey(index));
    for (const key of heights.keys()) {
      if (!current.has(key)) heights.delete(key);
    }
  }, [virtualizer, count, getItemKey]);
}
