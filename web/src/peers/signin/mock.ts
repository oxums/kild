// The in-browser backend of one sign-in (?mock=1). Without more, nothing is set
// up and everything can be tried. Setup codes: any text works, one with "old" in
// it ran out, "other" is for another instance, and "again" is another main one.
//
// ?mock=1&signin=issue shows this one as the main instance; on, silent, problem,
// ended, off and cut show it using one. you: your own session came through it,
// so the password is asked before anything that outlives it. For the page after
// coming back from the main instance (/signin/connect): connect, confirm,
// create, ready and gone. Sign out first with &mockState=signedout.
import { api as kild, ApiError } from "@/api/api";
import type { IssuerClient, IssuerView, MainPerson, MainView, SignInApi } from "./api";
import type { PeerList } from "../api";
import { mockPeers } from "../mock";
import { confirmHere } from "./again";

const MIN = 60_000;
const H = 60 * MIN;
const D = 24 * H;
const iso = (t: number) => new Date(t).toISOString();
const clone = <T>(v: T): T => JSON.parse(JSON.stringify(v)) as T;

let instance: ReturnType<typeof createMockSignIn> | null = null;
export const mockSignIn = () => (instance ??= createMockSignIn({ show: new URLSearchParams(location.search).get("signin") ?? "", list: mockPeers().list, cutAll: mockPeers().cutAll }));

export function createMockSignIn(opts: { show?: string; latency?: number; list: PeerList; cutAll?: () => void }) {
  const { show = "", latency = 180, list } = opts;
  const now = Date.now();
  const main = { name: "Shop EU", url: "https://kild.shop.example", instanceId: "inst_1" };
  const none = { connected: 0, sessions: 0, made: 0, accesses: 1, accounts: 0, admins: "confirm" as const, you: false };
  const used = { ...none, ...main, since: iso(now - 24 * D), by: "Ada Lovelace", connected: 12, sessions: 3, made: 2, accesses: 4, accounts: 1 };
  const views: Record<string, MainView> = {
    on: { ...used, state: "on" },
    you: { ...used, state: "on", you: true },
    silent: { ...used, state: "silent", silentSince: iso(now - 40 * MIN), title: "Shop EU does not answer", detail: "Nothing answers at https://kild.shop.example. See whether its server is on, then on it: sudo systemctl status kild" },
    problem: { ...used, state: "problem", title: "The keys do not fit", detail: "One of the two servers was restored from a backup, or the setup code was used already or ran out. Make a new setup code on the main instance and enter it here. Everybody stays connected." },
    ended: { ...used, state: "ended", sessions: 0, end: { why: "ended", at: iso(now - 3 * H), sessions: 0, made: 0, accesses: 0, accounts: 1, signIns: 0 } },
    off: { ...used, state: "off", sessions: 0, end: { why: "off", at: iso(now - 2 * H), by: "Grace Hopper", sessions: 3, made: 0, accesses: 0, accounts: 1, signIns: 0 } },
    cut: { ...used, state: "cut_off", connected: 0, sessions: 0, made: 0, accesses: 0, end: { why: "cut_off", at: iso(now - 2 * D), by: "Ada Lovelace", sessions: 3, made: 2, accesses: 4, accounts: 1, signIns: 1 } },
  };
  let mine: MainView = views[show] ?? { ...none, state: "none" };
  const client = (c: Partial<IssuerClient> & { peerId: string }): IssuerClient => ({ state: "on", everyone: true, people: [], signedIn: 0, since: iso(now - 24 * D), by: "Ada Lovelace", ...c });
  const issuer: IssuerView = {
    enabled: show === "issue",
    issuer: "https://home.kild.example/v1/peers/issuer",
    key: { id: "k1", since: iso(now - 12 * D), nextAt: iso(now + 78 * D) },
    clients: show === "issue" ? [client({ peerId: "peer_1", signedIn: 4, until: iso(now + 5 * D) }), client({ peerId: "peer_3", state: "offered", since: undefined, offerUntil: iso(now + 12.5 * MIN) }), client({ peerId: "peer_5", everyone: false, people: ["usr_owner", "usr_grace"], signedIn: 1 }), client({ peerId: "peer_8", state: "left" })] : [],
    untold: show === "issue" ? [{ peerId: "peer_5", instance: "Backup site", url: "https://backup.example.org", name: "Ken Thompson", since: iso(now - 26 * MIN), until: iso(now + 2 * D), error: "Nothing answers there", trying: true }] : [],
  };
  let mustConfirm = show === "you";
  let taken = 0; // when somebody over there entered the last setup code

  /** The chips on the cards come with the list of instances. */
  const mark = () => {
    for (const v of list.items) {
      v.main = ["on", "silent", "problem"].includes(mine.state) && v.peer.instanceId === mine.instanceId;
      v.signIn = issuer.clients.find((c) => c.peerId === v.peer.id)?.state;
    }
  };
  mark();

  const call = async <T>(fn: () => T): Promise<T> => {
    await new Promise((r) => setTimeout(r, latency));
    const v = fn();
    mark();
    return clone(v ?? null) as T;
  };
  /** What ./again.ts does around fetch, which the mock never calls. */
  const lasting = async <T>(fn: () => T): Promise<T> => {
    if (mustConfirm && !(await confirmHere())) throw new ApiError(403, "Enter your password for this instance first", "You came in through Shop EU, and this would outlive your session.", "confirm_password");
    return call(fn);
  };
  const refuse = (status: number, code: string, what: string, detail: string): never => {
    throw new ApiError(status, what, detail, code);
  };
  const of = (id: string) => issuer.clients.find((c) => c.peerId === id);
  const planned = (code: string) => {
    if (code.trim().length < 8) refuse(422, "bad_setup_code", "This is not a whole setup code", "Copy it once more from the main instance: in the menu of this instance's card, choose Let people sign in there.");
    if (code.includes("old")) refuse(409, "setup_code_over", "This setup code does not work any more", "It works once and not for long, and a newer one replaces it. Make a new one on the main instance: Instances, the menu of the card of this one, Let people sign in there.");
    if (code.includes("other")) refuse(403, "wrong_instance", "This setup code is for Oslo (https://oslo.example.org)", "A code made for one instance opens no other. Make one on the card of the instance it is for.");
    const same = mine.state !== "none" && mine.state !== "cut_off";
    return { ...main, admins: "confirm" as const, moved: false, stay: same && !code.includes("again") ? mine.connected : 0, again: code.includes("again") ? 12 : 0 };
  };

  const api: SignInApi = {
    issuer: () =>
      call(() => {
        // Nobody is over there to enter the code: it is taken by itself after a while.
        const c = taken && Date.now() > taken ? issuer.clients.find((x) => x.offerUntil) : undefined;
        if (c) {
          taken = 0;
          Object.assign(c, { state: "on", offerUntil: undefined, since: iso(Date.now()) });
        }
        return issuer;
      }),
    issue: (on) =>
      lasting(() => {
        if (on && ["on", "silent", "problem"].includes(mine.state)) refuse(409, "follows", "This instance uses a main one itself", "People sign in here with accounts of Shop EU. An instance is either the main one or uses one. Stop using it here first.");
        issuer.enabled = on;
        return issuer;
      }),
    rotate: () => lasting(() => ((issuer.key = { id: "k2", since: iso(Date.now()), nextAt: iso(Date.now() + 90 * D) }), issuer)),
    offer: (id) =>
      lasting(() => {
        const until = iso(Date.now() + 15 * MIN);
        const c = of(id) ?? (issuer.clients.push(client({ peerId: id, state: "offered", since: undefined })), of(id)!);
        c.offerUntil = until;
        taken = Date.now() + 9000;
        const v = list.items.find((x) => x.peer.id === id)!;
        const code = `kild_main_${btoa(`{"u":"https://home.kild.example","i":"${v.peer.instanceId}","s":"q3Jv0dWmS1Zk7uXe9nRb2TfLhYcA5gPo"}`).replaceAll("=", "")}`;
        return { code, expiresAt: until, command: `kild peers main use ${code}`, name: v.peer.name, page: `${v.peer.url}/settings/instances?main=true` };
      }),
    people: (id, everyone, people) => lasting(() => (Object.assign(of(id)!, { everyone, people: everyone ? [] : people }), issuer)),
    stop: (id) => lasting(() => ((issuer.clients = issuer.clients.filter((c) => c.peerId !== id)), issuer)),

    main: () => call(() => mine),
    look: (code) => lasting(() => planned(code)),
    use: (code) =>
      lasting(() => {
        const p = planned(code);
        return (mine = { ...views.on!, since: iso(Date.now()), connected: p.stay, sessions: 0, made: 0, accounts: mine.accounts });
      }),
    on: () => lasting(() => (mine = { ...views.on!, sessions: 0, accounts: mine.accounts })),
    off: () => lasting(() => (mine = { ...views.off!, connected: mine.connected, accounts: mine.accounts, you: false, end: { ...views.off!.end!, at: iso(Date.now()), by: "Ada Lovelace", sessions: mine.sessions } })),
    cutOff: () => lasting(() => (opts.cutAll?.(), mine = { ...views.cut!, accounts: mine.accounts, end: { ...views.cut!.end!, at: iso(Date.now()), sessions: mine.sessions, made: mine.made, accesses: mine.accesses, accounts: mine.accounts } })),
    connected: () =>
      call((): MainPerson[] =>
        mine.connected
          ? [
              { userId: "usr_grace", email: "grace.hopper@shop.example", since: iso(now - 20 * D), lastAt: iso(now - 26 * H) },
              { userId: "usr_owner", email: "ada@shop.example", since: iso(now - 24 * D), lastAt: iso(now - 9 * D) },
              { userId: "usr_dennis", email: "dennis@shop.example", since: iso(now - 2 * D), lastAt: iso(now - 2 * D) },
            ]
          : [],
      ),

    door: () => call(() => (mine.state === "on" ? { name: main.name, open: true } : { name: main.name, open: false, detail: `${main.name} ${mine.state === "silent" ? "does not answer" : "does not let people in here right now"}. Sign in with your password for this instance.` })),
    welcome: (again) =>
      call(() => {
        if (!again && show === "gone") refuse(410, "arrival_gone", "Start again from the sign-in page", "You were away too long, or this page was opened in another browser.");
        return {
          kind: again ? "again" : show === "confirm" ? "confirm" : "connect", main: main.name, name: "Ada Lovelace", email: "ada@shop.example", ready: show === "ready", ...(show === "ready" && { you: "ada@example.com" }),
          password: true, providers: show === "confirm" ? [] : [{ id: "sso_okta", kind: "oidc", name: "Okta" }], create: show === "create", ask: ["Ada Lovelace", "Grace Hopper"], everyMs: 7 * D,
        } as const;
      }),
    confirm: async (body) => {
      const wrong = body.password?.includes("wrong") || (!body.password && show !== "ready");
      if (wrong) await call(() => refuse(body.again ? 403 : 401, "wrong_password", "That password is not right", "Enter the one you sign in here with, not the one for Shop EU."));
      if (body.again) mustConfirm = false;
      else await kild.signIn(body.email || "ada@example.com", body.password || "ready");
      return call(() => ({ session: {} as never, redirect: "/", until: iso(Date.now() + 7 * D) }));
    },
    elsewhere: () => call(() => 2),
  };
  return { api, name: () => (["on", "silent", "problem"].includes(mine.state) ? main.name : undefined), accounts: () => mine.accounts, checked: () => void (mine = { ...mine, accounts: 0 }) };
}
