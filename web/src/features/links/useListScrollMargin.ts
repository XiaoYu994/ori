import { type RefObject, useEffect, useRef, useState } from 'react';

/*
  useListScrollMargin 测算虚拟列表容器相对文档顶部的滚动偏移量（scrollMargin）：
  基于 getBoundingClientRect().top + window.scrollY，兼容中间非定位祖先节点场景，
  并用 requestAnimationFrame + ResizeObserver + resize 监听收敛筛选区高度变化。
*/
export function useListScrollMargin(
  listRef: RefObject<HTMLDivElement | null>,
  deps: readonly unknown[],
): number {
  const [scrollMargin, setScrollMargin] = useState(0);
  const marginRef = useRef(0);

  useEffect(() => {
    const el = listRef.current;
    if (!el) return;

    let rafId: number | null = null;
    const measureMargin = () => {
      const next = Math.round(el.getBoundingClientRect().top + window.scrollY);
      if (next !== marginRef.current) {
        marginRef.current = next;
        setScrollMargin(next);
      }
    };
    const scheduleMeasure = () => {
      if (rafId !== null) window.cancelAnimationFrame(rafId);
      rafId = window.requestAnimationFrame(() => {
        rafId = null;
        measureMargin();
      });
    };

    scheduleMeasure();
    window.addEventListener('resize', scheduleMeasure);
    const observer =
      typeof ResizeObserver !== 'undefined' ? new ResizeObserver(scheduleMeasure) : null;
    observer?.observe(el);
    if (typeof document !== 'undefined' && document.body) {
      observer?.observe(document.body);
    }

    return () => {
      if (rafId !== null) window.cancelAnimationFrame(rafId);
      window.removeEventListener('resize', scheduleMeasure);
      observer?.disconnect();
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps -- 显式透传列表外部布局变化依赖
  }, [listRef, ...deps]);

  return scrollMargin;
}
