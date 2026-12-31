// A lower "how much to keep" deletes what is over it, and a node port on the tailnet
// alone cuts nodes off. The server refuses such a change (428) and says what goes; this
// asks, and sends it again confirmed.
import { ApiError } from "@/api/api";
import { confirm } from "./confirm";

/** The titles of those answers (core/api/keep_less.go). Other questions have the same code. */
export const DELETES = "This deletes what is kept today";
export const CUTS = "This cuts nodes off";

const ASKS: Record<string, { title: string; confirmLabel: string }> = {
  [DELETES]: { title: "Keep less, and delete the rest?", confirmLabel: "Save and delete" },
  [CUTS]: { title: "Cut nodes off?", confirmLabel: "Save and cut off" },
};

/** What send(true) answered, or null when the person said no. about: what it is of, said before what goes. */
export async function confirmDeletes<T>(send: (confirmed: boolean) => Promise<T>, { about = "", ...words }: { about?: string; title?: string; confirmLabel?: string } = {}): Promise<T | null> {
  try {
    return await send(false);
  } catch (e) {
    const ask = e instanceof ApiError && e.status === 428 ? ASKS[e.message] : undefined;
    if (!ask) throw e;
    const body = `${about} ${((e as ApiError).detail ?? "").replace(/ Repeat the request with .*$/s, "")}`.trim();
    if (!(await confirm({ ...ask, ...words, body, danger: true }))) return null;
    return send(true);
  }
}
