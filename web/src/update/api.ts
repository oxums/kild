// The self-update REST seam (core/api/ops_update.go). Live: fetch with the
// session cookie and an Idempotency-Key on POSTs; problems become ApiError so
// the card shows the server's what/why/fix. Mock (?mock=1): an in-browser
// simulation that walks a run through every step, for demos and UI tests.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import type { Release, Run, Step, UpdateStatus } from "./types";

export interface UpdateApi {
  status(): Promise<UpdateStatus>;
  check(): Promise<UpdateStatus>;
  apply(version?: string): Promise<UpdateStatus>;
  rollback(restoreDatabase: boolean): Promise<UpdateStatus>;
  /** Release notes of version; the running one when empty. */
  changelog(version?: string): Promise<Release>;
}

async function call<T>(method: string, path: string, json?: unknown): Promise<T> {
  const headers: Record<string, string> = { Accept: "application/json, application/problem+json" };
  if (json !== undefined) headers["Content-Type"] = "application/json";
  if (method === "POST") headers["Idempotency-Key"] = crypto.randomUUID();
  let res: Response;
  try {
    res = await fetch(path, { method, credentials: "include", headers, body: json !== undefined ? JSON.stringify(json) : undefined });
  } catch {
    throw new ApiError(0, "Can't reach the Kild server", "It may be restarting for an update; this screen retries on its own.", "unreachable");
  }
  const text = await res.text();
  let body: unknown = text;
  try {
    body = JSON.parse(text);
  } catch {
    // not JSON
  }
  if (!res.ok) throw toApiError(body, res);
  return body as T;
}

const live: UpdateApi = {
  status: () => call("GET", "/v1/admin/update"),
  check: () => call("POST", "/v1/admin/update/check", {}),
  apply: (version) => call("POST", "/v1/admin/update/apply", { version, confirm: true }),
  rollback: (restoreDatabase) => call("POST", "/v1/admin/update/rollback", { restoreDatabase, confirm: true }),
  changelog: (version) => call("GET", "/v1/admin/update/changelog" + (version ? `?version=${encodeURIComponent(version)}` : "")),
};

// ---- mock ----

function mockApi(): UpdateApi {
  const now = () => new Date().toISOString();
  const s: UpdateStatus = {
    current: "0.2.0",
    channel: "stable",
    checkEnabled: true,
    checkedAt: now(),
    available: true,
    latest: {
      version: "0.3.0",
      channel: "stable",
      notes: "## 0.3.0\n\n- One-click updates with automatic rollback\n- Release channels: stable, beta, nightly\n- Docs site with llms.txt\n- Faster canvas on large projects\n- Fixes for the setup wizard on arm64",
    },
    history: [{ id: "upd_0", action: "update", from: "0.1.0", to: "0.2.0", phase: "done", startedAt: "2026-12-01T10:00:00Z", finishedAt: "2026-12-01T10:01:02Z" }],
    dashboard: { enabled: true, unit: "kild-update.service" },
    source: "https://cdn.lu2000luk.com/kild",
    signature: "auto",
  };
  const order: [Step, string][] = [
    ["download", "Downloading kild_0.3.0_linux_amd64.tar.gz"],
    ["verify", "sha256 3f1c9a0e7b2d4c51… matches SHA256SUMS · signature verified (cosign)"],
    ["stage", "Staging kild 0.3.0 next to /usr/local/bin/kild"],
    ["backup", "Database copy: /var/lib/kild/backups/kild-0.2.0-20261213T120000Z.db"],
    ["swap", "Replacing /usr/local/bin/kild (kild 0.2.0 kept as kild.previous)"],
    ["server", "Healthy: kild 0.3.0 answers on :7680"],
    ["agent", "kild-agent is running on kild 0.3.0"],
  ];
  let timer: ReturnType<typeof setInterval> | undefined;
  const run = (action: "update" | "rollback", to: string) => {
    const r: Run = { id: `upd_${Date.now()}`, action, from: s.current, to, step: "preflight", phase: "running", startedAt: now(), updatedAt: now(), log: [] };
    s.run = r;
    let i = 0;
    let dl = 0;
    clearInterval(timer);
    timer = setInterval(() => {
      if (r.step === "download" && dl < 1) {
        dl = Math.min(1, dl + 0.2);
        r.progress = { done: Math.round(dl * 42e6), total: 42e6 };
        return;
      }
      r.progress = undefined;
      if (i < order.length) {
        const [step, msg] = order[i++]!;
        r.step = step;
        r.log = [...r.log, { at: now(), step, msg }];
        r.updatedAt = now();
        return;
      }
      clearInterval(timer);
      r.step = "done";
      r.phase = "done";
      r.finishedAt = now();
      s.history = [{ id: r.id, action, from: r.from, to, phase: "done", startedAt: r.startedAt, finishedAt: r.finishedAt }, ...s.history];
      s.current = to;
      s.available = action === "rollback";
    }, 700);
  };
  const snap = () => structuredClone(s);
  return {
    status: async () => snap(),
    check: async () => {
      await new Promise((r) => setTimeout(r, 600));
      s.checkedAt = now();
      return snap();
    },
    apply: async (v) => {
      run("update", v ?? s.latest!.version);
      return snap();
    },
    rollback: async () => {
      run("rollback", s.history[0]?.from ?? "0.1.0");
      return snap();
    },
    changelog: async (v) => {
      await new Promise((r) => setTimeout(r, 400));
      const version = v || s.current;
      return { version, channel: "stable", notes: `# Kild ${version}\n\n- Canvas groups\n- Request charts on the Metrics page\n- Sandboxes show image pull progress`, url: "https://github.com/oxums/kild/releases" };
    },
  };
}

let mock: UpdateApi | null = null;
let override: UpdateApi | null = null;

/** Tests: replace the backend. */
export function setUpdateApi(a: UpdateApi | null) {
  override = a;
}

const backend = (): UpdateApi => override ?? (bootMode() === "mock" ? (mock ??= mockApi()) : live);

export const updates: UpdateApi = {
  status: () => backend().status(),
  check: () => backend().check(),
  apply: (v) => backend().apply(v),
  rollback: (r) => backend().rollback(r),
  changelog: (v) => backend().changelog(v),
};
