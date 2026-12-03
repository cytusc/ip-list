"use client";
import { useCallback, useEffect, useRef, useState } from "react";
import type { PageResult } from "@/lib/pagination";

// A list request that never returns must not pin the table: the server answers
// well inside this window once its own pool is free, and the retry below backs
// off instead of hammering a busy database.
const REQUEST_TIMEOUT_MS = 15000;
const RETRY_BASE_MS = 5000;
const RETRY_MAX_MS = 30000;

// Abort old filters/pages and allow only one poll at a time. Retain the last
// successful page when the server is unavailable.
export function usePagedList<T>(
  kind: string,
  initial: PageResult<T>,
  filters: Record<string, string> = {},
  interval: number | ((data: PageResult<T>) => number) = 0,
) {
  const [data, setData] = useState(initial);
  const pollInterval = typeof interval === "function" ? interval(data) : interval;
  const [page, setPage] = useState(initial.page);
  const [size, setSizeState] = useState(initial.pageSize || 50);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const [version, setVersion] = useState(0);

  const query = new URLSearchParams({
    ...filters,
    page: String(page),
    size: String(size),
  }).toString();
  const latest = useRef(query);
  const isFirstMount = useRef(true);
  const prevSearch = useRef(filters.search ?? "");

  const refresh = useCallback(() => {
    setLoading(true);
    setVersion((v) => v + 1);
  }, []);

  const handleSetPage = useCallback((nextPage: number) => {
    setLoading(true);
    setPage(nextPage);
  }, []);

  // Changing the page size renumbers the pages, so the first page is the only
  // position that stays meaningful.
  const handleSetSize = useCallback((nextSize: number) => {
    setLoading(true);
    setSizeState(nextSize);
    setPage(1);
  }, []);

  useEffect(() => {
    const lifecycle = new AbortController();
    latest.current = query;
    let inFlight = false;
    let retry: ReturnType<typeof setTimeout> | undefined;
    let poll: ReturnType<typeof setTimeout> | undefined;
    let retryDelay = RETRY_BASE_MS;

    async function load() {
      if (inFlight || lifecycle.signal.aborted) return;
      inFlight = true;
      setLoading(true);
      // Bound the wait: a list the server cannot answer must not leave the
      // table spinning forever, and the poll below must not stack on top of it.
      const request = new AbortController();
      const abort = () => request.abort();
      lifecycle.signal.addEventListener("abort", abort);
      const timeout = window.setTimeout(abort, REQUEST_TIMEOUT_MS);
      try {
        const response = await fetch(`/api/lists/${kind}?${query}`, {
          cache: "no-store",
          signal: request.signal,
        });
        const payload = await response.json();
        if (!response.ok) throw new Error(payload.error || "列表加载失败");
        if (!lifecycle.signal.aborted && latest.current === query) {
          retryDelay = RETRY_BASE_MS;
          clearTimeout(retry);
          setData(payload);
          // The server clamps the size to its own range; follow its answer so
          // the selector never disagrees with the rows on screen.
          if (payload.pageSize && payload.pageSize !== size) {
            setSizeState(payload.pageSize);
          }
          setError("");
        }
      } catch (caught) {
        if (!lifecycle.signal.aborted) {
          const timedOut =
            caught instanceof DOMException && caught.name === "AbortError";
          setError(
            timedOut
              ? "请求超时，正在重试"
              : caught instanceof Error
                ? caught.message
                : "列表加载失败，请重试",
          );
          // Back off instead of retrying a busy server every five seconds.
          clearTimeout(retry);
          retry = setTimeout(load, retryDelay);
          retryDelay = Math.min(retryDelay * 2, RETRY_MAX_MS);
        }
      } finally {
        window.clearTimeout(timeout);
        lifecycle.signal.removeEventListener("abort", abort);
        inFlight = false;
        if (!lifecycle.signal.aborted) setLoading(false);
      }
    }

    // Chain the poll after the previous response so a slow server is never
    // queried by overlapping intervals.
    function schedule() {
      if (!pollInterval || lifecycle.signal.aborted) return;
      poll = setTimeout(() => {
        if (document.hidden) {
          schedule();
          return;
        }
        void load().finally(schedule);
      }, pollInterval);
    }

    const currentSearch = filters.search ?? "";
    const searchChanged = prevSearch.current !== currentSearch;
    prevSearch.current = currentSearch;

    let timer: number | undefined;

    if (isFirstMount.current) {
      isFirstMount.current = false;
      if (version > 0 || !initial.items || initial.items.length === 0) {
        void load();
      }
    } else {
      if (searchChanged) {
        timer = window.setTimeout(load, 250);
      } else {
        setLoading(true);
        void load();
      }
    }

    schedule();

    return () => {
      lifecycle.abort();
      if (timer) clearTimeout(timer);
      clearTimeout(poll);
      clearTimeout(retry);
    };
  }, [kind, query, size, pollInterval, version, filters.search, initial.items]);

  return {
    data,
    setData,
    page,
    setPage: handleSetPage,
    size,
    setSize: handleSetSize,
    loading,
    error,
    refresh,
  };
}
