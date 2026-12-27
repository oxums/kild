// Fetch for the P3 sources REST seams (imports, status page, forge sources):
// the session cookie, an Idempotency-Key on every POST, RFC 9457 problems → ApiError.
// shortcut: hand-written calls, live only (?mock=1 has the imports in mock.ts); swap for the generated sdk once `bun run gen:api` has these operations.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";

export async function call<T>(path: string, init: { method?: string; json?: unknown } = {}): Promise<T> {
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json" };
  if (init.json !== undefined) headers["Content-Type"] = "application/json";
  if (init.method === "POST") headers["Idempotency-Key"] = crypto.randomUUID();
  let res: Response;
  try {
    res = await fetch(path, { credentials: "include", method: init.method ?? "GET", headers, body: init.json !== undefined ? JSON.stringify(init.json) : undefined });
  } catch {
    throw new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");
  }
  if (res.status === 204) return undefined as T;
  const text = await res.text();
  let body: unknown = text;
  try {
    body = JSON.parse(text);
  } catch {
    // not JSON: toApiError uses short text as the detail
  }
  if (!res.ok) throw toApiError(body, res);
  return body as T;
}
