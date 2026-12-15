// The in-browser superuser setup backend (?mock=1), mirroring
// core/api/ops_superuser.go: sources tried in order, the first found answers;
// command sources are "manual" until run; values only when revealing.
// env reads the mock variables, logs answers a PocketBase-style installer link
// moved onto the first public domain (or "not running"), command answers a
// fake login after a pause, value returns its fixed fields.
import { ApiError } from "@/api/api";
import { appliedDomainsOf } from "@/canvas/domains";
import type { SuperuserSourceView, SuperuserView } from "@/gen/api/types.gen";
import { getSetting } from "@/settings/store";
import type { SuperuserApi } from "@/superuser/api";
import { mockServer } from "./index";
import type { MockServer } from "./server";

type Fields = { url?: string; user?: string; password?: string };
type Source = { env?: Fields; logs?: { stream?: string; regex?: string; rewrite?: string }; command?: { title?: string; run?: string[] }; value?: Fields };
type Setup = { title?: string; kind?: "url" | "credentials"; hint?: string; from?: Source[] };

const typeOf = (s: Source): SuperuserSourceView["type"] => (s.env ? "env" : s.logs ? "logs" : s.command ? "command" : ("value" as SuperuserSourceView["type"]));
const labelOf = (s: Source) =>
  s.env ? `Variables ${Object.values(s.env).filter(Boolean).join(", ")}` : s.logs ? `${s.logs.stream === "build" ? "Build" : "Runtime"} logs` : s.command ? (s.command.title ?? s.command.run?.join(" ") ?? "Command") : "Fixed value";
const complete = (kind: Setup["kind"], f: Fields) => (kind === "url" ? !!f.url : !!f.user && !!f.password);
const has = (f: Fields) => (["url", "user", "password"] as const).filter((k) => f[k]);

let instance: SuperuserApi | null = null;

export function mockSuperuser(): SuperuserApi {
  if (instance) return instance;
  const server = mockServer();
  if (!server) throw new Error("The mock backend isn't running");
  return (instance = createMockSuperuser(server));
}

export function createMockSuperuser(server: MockServer, wait = (ms: number) => new Promise<void>((r) => setTimeout(r, ms))): SuperuserApi {
  async function resolve(rid: string, reveal: boolean, run: number): Promise<SuperuserView> {
    const lo = getSetting("ui.mock.latency_min");
    await wait(lo + Math.random() * Math.max(0, getSetting("ui.mock.latency_max") - lo));
    if (!server.state.signedIn) throw new ApiError(401, "Not signed in", "Your session has ended. Sign in again.");
    const { resource: r } = server.findResource(rid);
    const su = r.config?.superuserSetup as Setup | undefined;
    const v: SuperuserView = { configured: false, found: false, revealed: false, has: [], sources: [] };
    if (!su?.from?.length) {
      v.reason = `${r.name} has no superuser setup. Add one in Settings › Superuser setup (templates add it for apps that need a first admin).`;
      if (run !== -1) throw new ApiError(404, "No superuser setup", v.reason, "no_superuser_setup");
      return v;
    }
    Object.assign(v, { configured: true, title: su.title, kind: su.kind, hint: su.hint });
    if (run === -2) run = su.from.findIndex((s) => s.command);
    if (run !== -1 && !su.from[run]?.command)
      throw new ApiError(422, "No command to run", `${r.name}'s superuser setup has no command source at that index. Add one in Settings › Superuser setup.`, "not_a_command");
    if (run >= 0) await wait(1200); // a command takes a while: shows the Run button's spinner

    const head = server.headResource(rid);
    const running = !!head && server.state.deployments.some((d) => d.resourceId === rid && d.state === "active");
    const host = appliedDomainsOf(r.config?.domains)[0]?.host;
    const vars = server.state.variables[rid] ?? [];
    let found: Fields = {};
    let moved = false;
    for (const [i, s] of su.from.entries()) {
      const sv: SuperuserSourceView = { index: i, type: typeOf(s), label: labelOf(s), status: "empty" };
      if (s.command && i !== run) Object.assign(sv, { status: "manual", reason: "Run it to read the value: it runs in a replica only when you ask." });
      else if (v.found || (run !== -1 && i !== run)) sv.status = "skipped";
      else if (s.env) {
        const f: Fields = {};
        const missing: string[] = [];
        for (const k of ["url", "user", "password"] as const) {
          const name = s.env[k];
          if (!name) continue;
          const x = vars.find((y) => y.name === name);
          if (x?.sealed) {
            Object.assign(sv, { status: "error", reason: `${name} is sealed (write-only), and Kild never shows a sealed value. Set a new value in the Variables tab as a plain variable and redeploy, or use the value you sealed.` });
            break;
          }
          if (x?.value) f[k] = x.value;
          else missing.push(name);
        }
        if (sv.status !== "error") {
          if (complete(su.kind, f)) {
            sv.status = "found";
            found = f;
          } else sv.reason = missing.length ? `${missing.join(" and ")} ${missing.length > 1 ? "are" : "is"} empty or not set. Set ${missing.length > 1 ? "them" : "it"} in the Variables tab and redeploy.` : "The variables give no value.";
        }
      } else if (s.logs) {
        if (!running) sv.reason = `It isn't running yet, so there are no ${s.logs.stream === "build" ? "build" : "runtime"} logs to read. Deploy it; the app prints its setup line when it starts.`;
        else {
          const raw = "http://0.0.0.0:8080/_/#/pbinstall/eyJhbGciOiJIUzI1NiJ9.mock-install-token";
          found = { url: s.logs.rewrite === "public" && host ? raw.replace(/^https?:\/\/[^/]+/, `https://${host}`) : raw };
          moved = s.logs.rewrite === "public" && !!host;
          if (s.logs.rewrite === "public" && !host) v.note = "It has no public domain yet, so this is its private address, reachable only from other services. Add a domain in Settings › Networking (Generate), then refresh.";
          sv.status = "found";
        }
      } else if (s.command) {
        found = su.kind === "url" ? { url: `https://${host ?? "localhost"}/setup?token=mock-${Math.random().toString(36).slice(2, 10)}` } : { user: "superuser@example.com", password: Math.random().toString(36).slice(2, 14) };
        sv.status = "found";
      } else if (s.value) {
        found = { ...s.value };
        if (found.url?.startsWith("/") && host) found.url = `https://${host}${found.url}`;
        sv.status = "found";
      }
      if (sv.status === "found") Object.assign(v, { found: true, source: sv });
      else if (!v.reason && sv.reason && sv.status !== "manual" && sv.status !== "skipped") v.reason = sv.reason;
      v.sources!.push(sv);
    }
    if (moved) v.note = `The app printed the address it listens on; Kild moved the link onto ${host}.`;
    v.has = has(found);
    if (!v.found && !v.reason) v.reason = "Nothing found yet. Run its command, or check the sources below.";
    if (found.user) v.user = found.user; // as the server: the user name without reveal
    if (reveal || run !== -1) Object.assign(v, { revealed: true }, found);
    return v;
  }

  return {
    get: (rid, { reveal } = {}) => resolve(rid, !!reveal, -1),
    run: (rid, index) => resolve(rid, true, index ?? -2),
  };
}
