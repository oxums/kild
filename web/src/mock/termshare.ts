// Mock shared terminals (?mock=1; D402). Production's Web app has two guests
// and two links nobody used yet. They live in memory. Mirrors core/termshare.
//
// To see a state:
//   ?mockTerm=empty|many|error|slow|off|members   the dialog and its list
//   /join?mock=1#kild_tsh_demo_<what>_1           the guest's page, with <what> one of
//     everyone, workspace, member (of another workspace), revoked, used, expired, blocked, unknown, full, slow, offline,
//     short (a session about to end), claimed, ended, revoking, idle, redeployed (ends a few seconds after it opened),
//     busy (the server can't look the session up a few seconds after it opened)
// A guest joins a few seconds after a link is made, so the list can be seen moving.
import { ApiError } from "@/api/api";
import { getSetting } from "@/settings/store";
import { mockShellApi } from "@/shell-tab/mock";
import type { SocketFactory, SocketLike } from "@/shell-tab/protocol";
import type { TerminalGuestView, TerminalShareLimits, TerminalShareView, TermShareApi } from "@/termshare/api";
import { mockServer } from "./index";

const lag = (ms = getSetting("ui.mock.latency_min")) => new Promise((r) => setTimeout(r, ms));
const MIN = 60_000;
const HOUR = 60 * MIN;
const at = (ms: number) => new Date(Date.now() + ms).toISOString();
const id = (p: string) => `${p}_${Math.random().toString(36).slice(2, 12)}`;
const mode = () => (typeof location === "undefined" ? null : new URLSearchParams(location.search).get("mockTerm"));

const LIMITS: TerminalShareLimits = {
  enabled: true, everyone: true, defaultAudience: "workspace", defaultUses: 1, maxUses: 50,
  defaultLifetimeSeconds: 3600, maxLifetimeSeconds: 7 * 86_400, defaultSessionSeconds: 3600, maxSessionSeconds: 12 * 3600,
};

const share = (over: Partial<TerminalShareView>): TerminalShareView => ({
  id: id("tsh"), workspaceId: "ws_example", projectId: "prj_example", environmentId: "env_prod", resourceId: "res_web", resourceName: "Web app",
  audience: "workspace", maxUses: 1, uses: 0, sessionSeconds: 3600, expiresAt: at(HOUR), createdBy: "usr_ada", createdByName: "Ada Lovelace", createdAt: at(-5 * MIN), state: "pending", ...over,
});
const guest = (over: Partial<TerminalGuestView>): TerminalGuestView => ({
  id: id("tgs"), shareId: "", environmentId: "env_prod", projectId: "prj_example", resourceId: "res_web", resourceName: "Web app", replica: 0, audience: "everyone", name: "Guest",
  address: "203.0.113.24", client: "web", userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_5) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Safari/605.1.15",
  startedAt: at(-18 * MIN), endsAt: at(42 * MIN), live: true, connected: true, ...over,
});

function seed(m: string | null): { shares: TerminalShareView[]; sessions: TerminalGuestView[] } {
  if (m === "empty" || m === "off") return { shares: [], sessions: [] };
  const spent = share({ audience: "everyone", maxUses: 1, uses: 1, state: "used_up", label: "Contractor" });
  const shares = [
    share({ audience: "everyone", maxUses: 3, uses: 1, label: "Vendor support, ticket 4182", expiresAt: at(23 * HOUR), sessionSeconds: 4 * 3600 }),
    share({ expiresAt: at(38 * MIN), createdByName: "Grace Hopper", createdBy: "usr_grace" }),
  ];
  const sessions = [
    guest({ shareId: shares[0]!.id, label: shares[0]!.label }),
    guest({ shareId: spent.id, label: spent.label, address: "2001:db8:85a3::8a2e:370:7334", client: "cli", userAgent: "kild-cli/0.9.2", connected: false, endsAt: at(4 * MIN + 12_000) }),
  ];
  if (m === "many")
    for (let i = 0; i < 12; i++) {
      shares.push(share({ audience: i % 2 ? "everyone" : "workspace", maxUses: 10, uses: i, label: i % 3 ? undefined : `A label long enough that it cannot possibly fit into one line of the dialog, number ${i}`, expiresAt: at((i + 1) * 5 * HOUR), blocked: ({ 4: "maker_lost_access", 7: "token_ended" } as Record<number, string>)[i] }));
      sessions.push(guest({ shareId: shares.at(-1)!.id, name: i % 2 ? "Guest" : "Bartholomew Featherstonehaugh-Cholmondeley", endsAt: at((i + 1) * 31 * MIN), idleSince: i % 4 === 3 ? at(-9 * MIN) : undefined, audience: i % 2 ? "everyone" : "workspace" }));
    }
  return { shares, sessions };
}

export function mockTermShare(): TermShareApi {
  const m = mode();
  let { shares, sessions } = seed(m);
  const limits = { ...LIMITS, ...(m === "members" ? { everyone: false } : {}), ...(m === "off" ? { enabled: false, reason: "terminal.share.enabled is off for this environment. An admin can turn it on: kild config set terminal.share.enabled true" } : {}) };
  const changed = (envId: string, what: string) => mockServer()?.publish(`env.${envId}`, "terminal_share.updated", what, { case: undefined });
  const oneGuest = (gid: string) => {
    const g = sessions.find((x) => x.id === gid);
    if (!g) throw new ApiError(409, "That session is over", "The guest left, or somebody ended it a moment ago.", "session_over");
    return g;
  };
  return {
    async list(envId) {
      await lag(m === "slow" ? 60_000 : undefined);
      if (m === "error") throw new ApiError(503, "Can't read the shared terminals", "The database did not answer. Check that it runs (kild doctor), then try again.", "unavailable");
      shares = shares.filter((s) => Date.parse(s.expiresAt) > Date.now());
      sessions = sessions.filter((g) => Date.parse(g.endsAt) > Date.now());
      const here = <T extends { environmentId: string }>(l: T[]) => l.filter((x) => x.environmentId === envId);
      return { shares: here(shares), sessions: here(sessions), limits };
    },
    async create(resourceId, body) {
      await lag(420);
      const r = mockServer()?.headResource(resourceId);
      const s = share({
        audience: body.audience ?? limits.defaultAudience, maxUses: body.maxUses ?? 1, sessionSeconds: body.sessionSeconds ?? 3600, expiresAt: at((body.lifetimeSeconds ?? 3600) * 1000), label: body.label || undefined,
        resourceId, resourceName: r?.name ?? "Sandbox", environmentId: r?.environmentId ?? "env_prod", createdAt: at(0),
      });
      shares = [s, ...shares];
      const token = `kild_tsh_demo_${s.audience}_${Math.random().toString(36).slice(2, 14)}`;
      setTimeout(() => {
        if (!shares.some((x) => x.id === s.id)) return;
        shares = shares.map((x) => (x.id === s.id ? { ...x, uses: 1, state: x.maxUses > 1 ? ("pending" as const) : ("used_up" as const) } : x)).filter((x) => x.state === "pending");
        sessions = [guest({ shareId: s.id, resourceId, resourceName: s.resourceName, environmentId: s.environmentId, audience: s.audience, label: s.label, name: s.audience === "workspace" ? "Grace Hopper" : "Guest", startedAt: at(0), endsAt: at(s.sessionSeconds * 1000) }), ...sessions];
        changed(s.environmentId, s.id);
      }, 7000);
      changed(s.environmentId, s.id);
      return { share: s, token, path: `/join${mockQuery()}#${token}` };
    },
    async revoke(sid, keep) {
      await lag();
      const s = shares.find((x) => x.id === sid);
      if (!s) throw new ApiError(409, "Already revoked", "This terminal link was revoked before; it lets nobody in.", "already_revoked");
      const n = sessions.filter((g) => g.shareId === sid).length;
      shares = shares.filter((x) => x.id !== sid);
      if (!keep) sessions = sessions.filter((g) => g.shareId !== sid);
      changed(s.environmentId, sid);
      return { ended: keep ? 0 : n };
    },
    async end(gid) {
      await lag();
      const g = oneGuest(gid);
      sessions = sessions.filter((x) => x.id !== gid);
      changed(g.environmentId, gid);
    },
    async claim(gid) {
      await lag();
      const g = oneGuest(gid);
      sessions = sessions.filter((x) => x.id !== gid);
      changed(g.environmentId, gid);
      return { sessionId: `tsn_${gid}`, resourceId: g.resourceId, replica: g.replica };
    },
    look,
    async join({ token }) {
      await lag(700);
      const i = await look(token);
      if (i.state !== "ready") throw new ApiError(401, "Sign in to open this terminal", "This link is for members of a workspace. Sign in with your Kild account, then open it again.", "sign_in");
      if (what(token) === "full") throw new ApiError(429, "Too many guests right now", "20 guests are in the terminals there, the most allowed (terminal.share.max_sessions). The link was not used up: try again later, or ask Ada Lovelace.", "too_many_guests");
      const secs = what(token) === "short" ? 45 : 3600;
      return { sessionToken: `kild_tgs_${what(token)}_${Date.now() + secs * 1000}`, service: "Web app", maker: "Ada Lovelace", replica: 0, endsAt: at(secs * 1000) };
    },
  };
}

const mockQuery = () => (typeof location !== "undefined" && new URLSearchParams(location.search).has("mock") ? "?mock=1" : "");
const what = (token: string) => token.split("_")[3] ?? "unknown";
const OVER: Record<string, [number, string, string, string]> = {
  revoked: [410, "terminal_link_revoked", "This link was withdrawn", "It no longer opens a terminal. Ask Ada Lovelace for a new link if you still need one."],
  used: [410, "terminal_link_used", "This link has been used", "It opens a terminal once. If that was you, go back to the tab or window where the terminal is open. Otherwise: ask Ada Lovelace for a new link if you still need one."],
  expired: [410, "terminal_link_expired", "This link has expired", "The time to open it is over. Ask Ada Lovelace for a new link if you still need one."],
  blocked: [403, "terminal_link_blocked", "Terminals are switched off there", "Somebody turned shared terminals off after this link was made. Ask Ada Lovelace about it."],
  offline: [0, "", "Can't reach the Kild server", "The request didn't get an answer. Check your connection, then try again."],
};

async function look(token: string) {
  const w = what(token);
  await lag(w === "slow" ? 600_000 : undefined);
  const over = OVER[w];
  if (over) throw new ApiError(over[0], over[2], over[3], over[1]);
  if (w === "unknown") throw new ApiError(404, "This link does not work", "It is incomplete, was mistyped, or ended long ago. Copy it again in full, or ask the person who sent it for a new one.", "terminal_link_unknown");
  const audience = w === "workspace" || w === "member" ? ("workspace" as const) : ("everyone" as const);
  if (w === "member") return { state: "not_member" as const, audience, signedInAs: "Grace Hopper" };
  if (w === "workspace" && !mockServer()?.state.signedIn) return { state: "sign_in" as const, audience };
  return { state: "ready" as const, audience, service: "Web app", maker: "Ada Lovelace", sessionSeconds: 3600, signedInAs: mockServer()?.state.signedIn ? "Ada Lovelace" : undefined };
}

/** What ends a mock session a few seconds after it opened. */
const ENDS: Record<string, [string, string, string]> = {
  short: ["time_up", "Time is up", "The session reached the time it was made for, and the shell was stopped. To go on, open the link again if it has uses left, or ask Ada Lovelace for a new one."],
  claimed: ["claimed", "Grace Hopper took over this terminal", "It goes on in their window, with everything that is in it. Yours is disconnected for good. To go on, open the link again if it has uses left, or ask Ada Lovelace for a new one."],
  ended: ["ended", "Ada Lovelace ended this session", "The shell was stopped. To go on, open the link again if it has uses left, or ask Ada Lovelace for a new one."],
  revoking: ["revoked", "Ada Lovelace withdrew the invitation", "The shell was stopped. To go on, open the link again if it has uses left, or ask Ada Lovelace for a new one."],
  idle: ["idle", "Closed for inactivity", "Nothing was typed for a long time, so the shell was stopped. To go on, open the link again if it has uses left, or ask Ada Lovelace for a new one."],
  busy: ["unavailable", "Kild can't look your terminal up", "The server has a problem of its own right now; your shell may still be there. Try again in a minute, or tell the person who invited you."],
  redeployed: ["redeployed", "Web app was deployed again", "The container this terminal was in was replaced by a new one, and the shell ended with it. To go on, open the link again if it has uses left, or ask Ada Lovelace for a new one."],
};

/** The guest's socket: the Shell tab's fake shell behind the auth message. */
export const guestSocket: SocketFactory = (url) => {
  let inner: SocketLike | null = null;
  const outer: SocketLike = {
    binaryType: "arraybuffer",
    readyState: 1,
    onopen: null, onmessage: null, onclose: null, onerror: null,
    send(data) {
      if (inner) return inner.send(data);
      const { token } = JSON.parse(data as string) as { token: string };
      const [, , kind = "", ends = "0"] = token.split("_");
      inner = mockShellApi().socket(new URL("/v1/resources/res_web/shell", url).href);
      inner.onclose = (e) => outer.onclose?.(e);
      inner.onmessage = (ev) => {
        const m = typeof ev.data === "string" ? (JSON.parse(ev.data) as { type: string; reason?: string }) : null;
        if (!m) return outer.onmessage?.(ev);
        const more = m.type === "session" ? { id: undefined, endsMs: Number(ends), warnMs: 5 * MIN } : m.type === "exit" ? (m.reason === "closed" ? { title: "You left the terminal", detail: "The shell was stopped. To go on, open the link again if it has uses left, or ask Ada Lovelace for a new one." } : { title: "The shell has ended", detail: "It exited, and the session ended with it. To go on, open the link again if it has uses left, or ask Ada Lovelace for a new one." }) : {};
        outer.onmessage?.(new MessageEvent("message", { data: JSON.stringify({ ...m, ...more }) }));
      };
      const end = ENDS[kind];
      if (end)
        setTimeout(
          () => {
            outer.onmessage?.(new MessageEvent("message", { data: JSON.stringify({ type: end[0] === "claimed" ? "detached" : end[0] === "unavailable" ? "error" : "exit", reason: end[0], errorCode: end[0], title: end[1], detail: end[2] }) }));
            inner!.onmessage = null;
          },
          kind === "short" ? Math.max(0, Number(ends) - Date.now()) : 3500,
        );
    },
    close: (c, r) => inner?.close(c, r),
  };
  setTimeout(() => outer.onopen?.(new Event("open")), 60);
  return outer;
};
