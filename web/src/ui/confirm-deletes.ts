// A lower "how much to keep" deletes what is over it. The server refuses such a
// change (428) and says what goes; this asks, and sends it again confirmed.
import { ApiError } from "@/api/api";
import { confirm } from "./confirm";

/** The title of that answer (core/api/keep_less.go). Other questions have the same code. */
export const DELETES = "This deletes what is kept today";

export const asksToDelete = (e: unknown): e is ApiError => e instanceof ApiError && e.status === 428 && e.message === DELETES;

/** What send(true) answered, or null when the person said no. */
export async function confirmDeletes<T>(send: (confirmed: boolean) => Promise<T>): Promise<T | null> {
  try {
    return await send(false);
  } catch (e) {
    if (!asksToDelete(e)) throw e;
    const body = (e.detail ?? "").replace(/ Repeat the request with .*$/s, "");
    if (!(await confirm({ title: "Keep less, and delete the rest?", body, confirmLabel: "Save and delete", danger: true }))) return null;
    return send(true);
  }
}
