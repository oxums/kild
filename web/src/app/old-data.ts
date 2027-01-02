// A refresh that fails keeps what is on the page, for every query at once: the library calls that an error, and a screen
// shows its error page then, over data it still has. What is kept is old: ReconnectPill says since when.
// An answer that is no trouble of the server or the network is about the thing itself, and stays an error. Without the
// right to see it, or when it is gone, the data goes too. `meta: { asks: true }` is for a query whose failure decides
// something (may this still be undone?): its screen gets the error and the data, as the library has it.
// RFC 5861 (stale-if-error), https://tkdodo.eu/blog/status-checks-in-react-query
import { QueryCache, type Query } from "@tanstack/react-query";
import { ApiError, retryable } from "@/api/api";

type AnyQuery = Query<unknown, unknown, unknown, readonly unknown[]>;

export interface Old {
  /** When the oldest of it was loaded. */
  since: number;
  /** Why the last try failed. */
  error: unknown;
}
interface Kept extends Old {
  /** On the screen now? What nobody looks at does not count. */
  seen(): boolean;
  again(): Promise<unknown>;
}

const LOST = [401, 403, 404, 410];
const loaded = new WeakMap<AnyQuery, number>(); // dataUpdatedAt also moves with every live event
const old = new Map<object, Kept>();
const listeners = new Set<() => void>();
let shown: (Old & { /** When that was found. */ at: number }) | null = null;

/** Is this failure only about now, so that what was loaded before still holds? 501: this server cannot do it at all. */
export const passing = (e: unknown) => retryable(e) && !(e instanceof ApiError && e.status === 501);

function look() {
  const seen = [...old.values()].filter((o) => o.seen());
  const since = Math.min(...seen.map((o) => o.since));
  const error = seen.at(-1)?.error;
  if (seen.length ? shown?.since === since && shown.error === error : !shown) return;
  shown = seen.length ? { since, error, at: Date.now() } : null;
  listeners.forEach((f) => f());
}

export const queryCache = new QueryCache({
  onSuccess(_, q) {
    if (q.state.fetchMeta?.fetchMore) return; // one more page of a list makes what is above it no newer
    loaded.set(q, Date.now());
    if (old.delete(q)) look();
  },
  onError(error, q) {
    // One more page of a list: its end says so, and what is above it is not old.
    if (q.state.fetchMeta?.fetchMore) return;
    const { status } = error instanceof ApiError ? error : { status: 0 };
    const was = old.delete(q); // in again as the last one: that is the reason the note gives
    if (q.state.data === undefined) {
      if (!was) return; // else it was reset (Reload): its error page is there now, and nothing old
    } else if (LOST.includes(status)) q.setState({ data: undefined, dataUpdatedAt: 0 });
    else if (passing(error) && !q.meta?.asks) {
      q.setState({ status: "success", error: null });
      old.set(q, { since: loaded.get(q) ?? q.state.dataUpdatedAt, error, seen: () => q.isActive(), again: () => q.fetch() });
    } else if (!was) return;
    look();
  },
});
queryCache.subscribe((e) => {
  if (!old.size) return;
  if (e.type === "removed") old.delete(e.query);
  if (e.type === "removed" || e.type.startsWith("observer")) look();
});

export const oldData = {
  subscribe(f: () => void) {
    listeners.add(f);
    return () => void listeners.delete(f);
  },
  get: () => shown,
  /** For what loads without a query (the file trees): it keeps what it shows, and the note says so until `fresh`. */
  keep(owner: object, o: Old, again: () => Promise<unknown>) {
    old.delete(owner);
    old.set(owner, { ...o, seen: () => true, again });
    look();
  },
  fresh(owner: object) {
    if (old.delete(owner)) look();
  },
  /** Loads all of it again; one that is on its way is not started twice. */
  retry: () => Promise.all([...old.values()].filter((o) => o.seen()).map((o) => o.again().catch(() => {}))),
};
