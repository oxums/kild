// The REST seam of compiling (core/api/ops_function_compile.go, D363), part of
// functionsApi. Through the shared client by path until the generated one has them.
import { toApiError } from "@/api/http";
import { o } from "@/traces/http";
import type { FnFile } from "./api";
import type { Toolchain } from "./compile-logic";
import { CUT_OFF, failedResult, readCompile, tidy, type CompileEvent, type CompileResult, type Component } from "./compile-stream";

const enc = encodeURIComponent;
const lang = (l: string) => `/v1/function-toolchains/${enc(l)}`;

export interface CompileInput {
  language?: string;
  entry?: string;
  files?: readonly FnFile[];
}

export const compileApi = {
  toolchains: async () => ((await o.client.get({ ...o, url: "/v1/function-toolchains" })).data as Toolchain[] | null) ?? [],
  toolchainGet: async (language: string) => (await o.client.post({ ...o, url: `${lang(language)}/get` })).data as Toolchain,
  toolchainCancel: async (language: string) => (await o.client.post({ ...o, url: `${lang(language)}/cancel` })).data as Toolchain,
  toolchainRemove: async (language: string) => (await o.client.delete({ ...o, url: lang(language) })).data as Toolchain,
  /** A language's first files, for a function called name. */
  starter: async (language: string, name: string) => (await o.client.get({ ...o, url: `${lang(language)}/starter`, query: { name } })).data as { entry: string; files: FnFile[] },
  /** What the component it runs asks for and answers. */
  component: async (id: string): Promise<{ component: Component }> => {
    const d = (await o.client.get({ ...o, url: `/v1/functions/${enc(id)}/component` })).data as { component: Component };
    return { component: tidy({ ...failedResult(""), component: d.component }).component! };
  },
  /** Compiles files as they are in the editor; what happens comes to `on`. Aborting stops it. No Idempotency-Key: its answer is a stream, not kept for a retry. */
  compile: async (id: string, body: CompileInput, on: (e: CompileEvent) => void, signal?: AbortSignal): Promise<CompileResult> => {
    let res: Response;
    try {
      res = await fetch(`/v1/functions/${enc(id)}/compile`, {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json", Accept: "application/x-ndjson, application/problem+json" },
        body: JSON.stringify(body),
        signal,
      });
    } catch (e) {
      throw toApiError(e, undefined);
    }
    if (!res.ok) {
      const text = await res.text();
      let problem: unknown = text;
      try {
        problem = JSON.parse(text);
      } catch {
        // the text is the problem
      }
      throw toApiError(problem, res);
    }
    return res.body ? readCompile(res.body, on) : failedResult(CUT_OFF);
  },
};
