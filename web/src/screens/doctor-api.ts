// The doctor endpoints (core/api/ops_setup_doctor.go) and the instance-scope
// setting write the wizard needs. Plain fetch with the session cookie;
// problems become the app's ApiError (via http.ts's mapper) so screens show
// the server's what/why/fix. In mock mode there is no host to inspect: a clear
// error instead of a request that would hit nothing.
import { ApiError } from "@/api/api";
import { toApiError } from "@/api/http";
import { bootMode } from "@/app/boot";
import type { CheckGroup, Report } from "./doctor-logic";
import { fileNameOf } from "./doctor-logic";

const mockError = () =>
  new ApiError(
    0,
    "The doctor needs a running Kild server",
    "This tab uses in-browser mock data, which has no host to inspect. Start the server with `go run ./cmd/kild dev` (or `kild server`) and reload with ?mock=0.",
    "mock_mode",
  );

async function call(path: string, init?: RequestInit): Promise<Response> {
  if (bootMode() === "mock") throw mockError();
  let res: Response;
  try {
    res = await fetch(path, { credentials: "include", ...init, headers: { Accept: "application/json, application/problem+json", ...init?.headers } });
  } catch (err) {
    if (err instanceof Error && err.name === "AbortError") throw err;
    throw new ApiError(0, "Can't reach the Kild server", "The request didn't get an answer. Check that `kild server` is running (sudo systemctl status kild) and that this address is right.");
  }
  if (res.ok) return res;
  const body = await res.text();
  let problem: unknown = body;
  try {
    problem = JSON.parse(body);
  } catch {
    // not JSON: toApiError uses the text when it is short
  }
  throw toApiError(problem, res);
}

export async function runDoctor(groups: CheckGroup[], domain?: string, signal?: AbortSignal): Promise<Report> {
  const demo = bootMode() === "mock" ? (await import("@/mock/images")).boardReport(groups) : null;
  if (demo) return demo;
  const q = new URLSearchParams({ group: groups.join(",") });
  if (domain) q.set("domain", domain);
  const r = (await (await call(`/v1/admin/doctor?${q}`, { signal })).json()) as Report;
  return { ...r, checks: r.checks ?? [] };
}

/** The redacted diagnostic bundle as text, with the server's file name. */
export async function doctorBundle(domain?: string): Promise<{ text: string; fileName: string }> {
  const q = new URLSearchParams();
  if (domain) q.set("domain", domain);
  const res = await call(`/v1/admin/doctor/bundle${q.size ? `?${q}` : ""}`, { headers: { Accept: "text/plain, application/problem+json" } });
  return { text: await res.text(), fileName: fileNameOf(res.headers.get("Content-Disposition"), "kild-diagnostics.txt") };
}

/** PUT /v1/config/instance/{key}. A value locked by instance.yaml or KILD_* comes back as a problem that says so. */
export async function setInstanceSetting(key: string, value: unknown): Promise<void> {
  await call(`/v1/config/instance/${encodeURIComponent(key)}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ value }),
  });
}

/** Saves text as a file download. */
export function downloadText(text: string, fileName: string, type = "text/plain;charset=utf-8") {
  const url = URL.createObjectURL(new Blob([text], { type }));
  const a = document.createElement("a");
  a.href = url;
  a.download = fileName;
  document.body.append(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url));
}

/** The instance's server.public_url (admins get server settings from GET /v1/config; the client store only has ui.* ones). */
export async function publicUrl(): Promise<string> {
  const r = (await (await call("/v1/config")).json()) as { values?: { key: string; value: unknown }[] | null };
  const v = r.values?.find((x) => x.key === "server.public_url")?.value;
  return typeof v === "string" ? v : "";
}

export const publicUrlQuery = { queryKey: ["config", "server.public_url"] as const, queryFn: publicUrl, staleTime: 60_000, retry: false };

// ---- the setup wizard's proposed components (core/api/ops_setup_components.go) ----

export interface ComponentProposal {
  kind: string;
  kindTitle: string;
  component: string;
  name: string;
  why: string;
  available: boolean;
  reason?: string;
  /** The kind's current default instance (an extra: an instance of it): nothing to create. */
  existing?: string;
  /** The kind's default; the proposals after it, until the next default, are its extras (D76). */
  default?: boolean;
  /** Ticked by default (the default, and extras that work with their defaults while component.setup.install_all is on). */
  recommended?: boolean;
  /** Needs credentials or an endpoint first: never created here; reason says what. */
  needsSetup?: boolean;
}

export interface ComponentResult {
  component: string;
  id?: string;
  status: "created" | "existing" | "failed";
  error?: string;
}

export const proposalsQuery = {
  queryKey: ["setup", "components"] as const,
  queryFn: async (): Promise<ComponentProposal[]> => (bootMode() === "mock" ? (await import("@/mock/proposals")).mockProposals : (((await (await call("/v1/setup/components")).json()) as ComponentProposal[] | null) ?? [])),
  retry: false,
};

/** Creates the chosen components; one failure doesn't stop the others. */
export async function applyComponents(components: string[]): Promise<ComponentResult[]> {
  const res = await call("/v1/setup/components", {
    method: "POST",
    headers: { "Content-Type": "application/json", "Idempotency-Key": crypto.randomUUID() },
    body: JSON.stringify({ components }),
  });
  return ((await res.json()) as ComponentResult[] | null) ?? [];
}
