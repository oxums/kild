// The generated client (src/gen/api) shared by traces, dashboards and monitors,
// set up like src/api/http.ts: session cookie, an Idempotency-Key on every POST,
// problems mapped to the app's ApiError so the screens show the server's
// what/why/fix. The mock backend (?mock=1) is loaded on first use so the live
// bundle never carries it.
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import { createClient, createConfig } from "@/gen/api/client";

const client = createClient(createConfig({ credentials: "include", throwOnError: true }));
client.interceptors.request.use((req) => {
  req.headers.set("Accept", "application/json, application/problem+json");
  if (req.method === "POST" && !req.headers.has("Idempotency-Key")) req.headers.set("Idempotency-Key", crypto.randomUUID());
  return req;
});
client.interceptors.error.use((err, res) => toApiError(err, res));

/** Options every generated call takes: the shared client, throwing on problems. */
export const o = { client, throwOnError: true } as const;

/** Huma lists come as arrays that may be null. */
export const arr = <T>(v: readonly T[] | null | undefined): T[] => (Array.isArray(v) ? [...v] : []);

/**
 * A proxy that picks the live or mock backend per call. `setOverride` lets tests
 * swap in their own implementation.
 */
export function backendOf<T extends object>(live: T, loadMock: () => Promise<T>) {
  let mock: Promise<T> | null = null;
  let override: T | null = null;
  const pick = (): Promise<T> => (override ? Promise.resolve(override) : bootMode() === "mock" ? (mock ??= loadMock()) : Promise.resolve(live));
  const proxy = new Proxy({} as T, {
    get: (_, k) =>
      (...args: unknown[]) =>
        pick().then((b) => (b[k as keyof T] as (...a: unknown[]) => unknown)(...args)),
  });
  return { api: proxy, setOverride: (a: T | null) => void (override = a) };
}

/** "What happened. Why and how to fix it." from an ApiError or anything else. */
export const errText = (e: unknown) => {
  const x = e as { message?: string; detail?: string };
  return [x?.message, x?.detail].filter(Boolean).join(". ") || String(e);
};
