// Filter state per log view (a deployment's build log, its runtime log…),
// kept outside React so it survives tab switches and the sheet closing.
import { useSyncExternalStore } from "react";
import { EMPTY_FILTER, type LogFilter } from "./filter";

const states = new Map<string, LogFilter>();
const listeners = new Set<() => void>();

export function getLogFilter(key: string): LogFilter {
  return states.get(key) ?? EMPTY_FILTER;
}

export function setLogFilter(key: string, next: LogFilter | ((f: LogFilter) => LogFilter)) {
  states.set(key, typeof next === "function" ? next(getLogFilter(key)) : next);
  listeners.forEach((f) => f());
}

export function useLogFilter(key: string): [LogFilter, (next: Partial<LogFilter> | ((f: LogFilter) => LogFilter)) => void] {
  const f = useSyncExternalStore(
    (l) => {
      listeners.add(l);
      return () => listeners.delete(l);
    },
    () => getLogFilter(key),
  );
  return [f, (next) => setLogFilter(key, typeof next === "function" ? next : (cur) => ({ ...cur, ...next }))];
}
