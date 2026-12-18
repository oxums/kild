// The requirements REST seam (core/api/ops_requirements.go, D114): check what a
// component needs on its host again, and run one declared install recipe with
// its output streamed (NDJSON). ?mock=1 uses ./requirements-mock.ts.
import { toApiError } from "@/api/http";
import * as sdk from "@/gen/api/sdk.gen";
import { backendOf, o } from "@/traces/http";
import { isEnd, splitNdjson, type InstallEnd, type InstallLine, type RequirementReport } from "./requirements";

export interface InstallRequest {
  component: string;
  requirement: string;
  recipe: string;
}

export interface RequirementsApi {
  /** fresh skips the server's short cache (Check again). null: the component needs nothing. */
  check(component: string, fresh?: boolean): Promise<RequirementReport | null>;
  /** Runs a runnable recipe; output goes to onLine as it comes; resolves with the end line. Aborting stops the command. */
  install(req: InstallRequest, onLine: (l: InstallLine) => void, signal?: AbortSignal): Promise<InstallEnd>;
}

const live: RequirementsApi = {
  async check(component, fresh) {
    const { data } = await sdk.componentRequirements({ ...o, query: { component, fresh } });
    return (data as RequirementReport | undefined) ?? null;
  },
  async install(req, onLine, signal) {
    let res: Response;
    try {
      res = await fetch("/v1/components/catalog/requirements/install", {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json", Accept: "application/x-ndjson, application/problem+json" },
        body: JSON.stringify(req),
        signal,
      });
    } catch (e) {
      throw toApiError(e, undefined);
    }
    if (!res.ok || !res.body) {
      const text = await res.text();
      let data: unknown = text;
      try {
        data = JSON.parse(text);
      } catch {
        // the text is the problem
      }
      throw toApiError(data, res);
    }
    const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
    let buf = "";
    let end: InstallEnd | undefined;
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      const r = splitNdjson(buf + value);
      buf = r.rest;
      for (const l of r.lines) {
        if ("error" in l) throw toApiError(l.error, new Response(null, { status: 502 }));
        if (isEnd(l)) end = l;
        else onLine(l);
      }
    }
    if (!end) throw toApiError({ title: "The install stopped early", detail: "The connection closed before the command finished. Check again to see whether it got installed." }, new Response(null, { status: 502 }));
    return end;
  },
};

const b = backendOf<RequirementsApi>(live, () => import("./requirements-mock").then((m) => m.mockRequirementsApi()));
/** Use this, never `live` or the mock directly. */
export const requirementsApi = b.api;
/** Tests: replace the backend. */
export const setRequirementsApi = b.setOverride;
