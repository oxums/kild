// The guest's side of a shared terminal (D402): what a link holds, that its
// token leaves the address at once and is never in a request's, and what the
// guest's socket says first.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ShellSession, type ShellSnapshot, type SocketLike } from "@/shell-tab/protocol";
import { GUEST_SOCKET } from "./api";
import { hold, readHeld, takeLink, type Held } from "./held";
import { commandOf, linkOf, tokenOf } from "./logic";

const TOKEN = "kild_tsh_abcdefghijklmnopqrstuvwxyz012345";
const OTHER = "kild_tsh_zyxwvutsrqponmlkjihgfedcba543210";

describe("the link", () => {
  beforeEach(() => void hold(null));
  afterEach(() => history.replaceState(null, "", "/"));
  const open = (url: string) => history.replaceState(null, "", url);

  it("has its token after the # only", () => {
    const u = new URL(linkOf(`/join#${TOKEN}`, "https://kild.example"));
    expect([u.pathname, u.search, u.hash]).toEqual(["/join", "", `#${TOKEN}`]);
    expect(commandOf(u.href)).toBe(`kild join https://kild.example/join#${TOKEN}`);
  });

  it("leaves the address at once and survives a reload of the tab", () => {
    open(`/join?a=1#${TOKEN}`);
    const h = takeLink() as Held;
    expect(h.token).toBe(TOKEN);
    expect(h.attempt.length).toBeGreaterThanOrEqual(16); // the server's shortest attempt key
    expect(location.href).not.toContain("kild_tsh_");
    expect(location.search).toBe("?a=1");
    expect(takeLink()).toEqual(h); // the reload: no hash any more
  });

  it("keeps the session for the same link and starts over for another one", () => {
    open(`/join#${TOKEN}`);
    const h = takeLink() as Held;
    const session = { sessionToken: "kild_tgs_x", service: "web", maker: "Ada", replica: 0, endsAt: "2026-12-27T00:00:00Z" };
    hold({ ...h, session });
    open(`/join#${TOKEN}`);
    expect((takeLink() as Held).session).toEqual(session);
    open(`/join#${OTHER}`);
    const o = takeLink() as Held;
    expect(o.session).toBeUndefined();
    expect(o.attempt).not.toBe(h.attempt);
  });

  it("says so when it is damaged, and still takes it out of the address", () => {
    open("/join#kild_tsh_short");
    expect(takeLink()).toBe("bad");
    expect(location.hash).toBe("");
    expect(readHeld()).toBeNull();
    expect(tokenOf(`#${TOKEN}<script>`)).toBeNull();
    expect(tokenOf(`# ${TOKEN} `)).toBe(TOKEN); // a chat's stray space
  });
});

describe("the guest's socket", () => {
  const start = () => {
    const urls: string[] = [];
    const sent: string[] = [];
    const states: ShellSnapshot[] = [];
    let ws!: SocketLike;
    const s = new ShellSession({
      resourceId: "", path: GUEST_SOCKET, auth: "kild_tgs_secret", base: "https://kild.example/join", cols: 100, rows: 30, delays: [10], window: 1000, ping: 0, random: () => 0,
      factory: (url) => {
        urls.push(url);
        ws = { binaryType: "blob", readyState: 1, send: (d) => void sent.push(String(d)), close() {}, onopen: null, onmessage: null, onclose: null, onerror: null };
        return ws;
      },
      onOutput: () => {},
      onChange: (x) => states.push(x),
    });
    s.connect();
    ws.onopen?.({} as Event);
    return { s, urls, sent, states, ws: () => ws, ctl: (m: object) => ws.onmessage?.({ data: JSON.stringify(m) } as MessageEvent) };
  };

  it("says the token as its first message, never in the address", () => {
    const g = start();
    expect(g.urls).toEqual(["wss://kild.example/v1/terminal-guest/socket"]);
    expect(JSON.parse(g.sent[0]!)).toEqual({ type: "auth", token: "kild_tgs_secret", offset: 0, cols: 100, rows: 30 });
  });

  it("comes back to the same shell from the byte it stopped at", () => {
    vi.useFakeTimers();
    const g = start();
    g.ctl({ type: "session", offset: 0, endsMs: 5000, warnMs: 1000 });
    expect(g.s.state).toMatchObject({ phase: "open", endsMs: 5000, warnMs: 1000 });
    g.ws().onmessage?.({ data: new TextEncoder().encode("hello").buffer } as MessageEvent);
    g.ws().onclose?.({ code: 1006, reason: "" } as CloseEvent);
    expect(g.s.state.phase).toBe("reconnecting");
    vi.advanceTimersByTime(20);
    g.ws().onopen?.({} as Event);
    expect(JSON.parse(g.sent.at(-1)!)).toMatchObject({ type: "auth", offset: 5 });
    vi.useRealTimers();
  });

  it("ends in the server's words, also when it comes back too late", () => {
    const a = start();
    a.ctl({ type: "session", offset: 0 });
    a.ctl({ type: "detached", reason: "claimed", title: "Grace took over this terminal", detail: "It goes on.", by: "Grace" });
    expect(a.s.state).toMatchObject({ phase: "ended", reason: "claimed", problem: { title: "Grace took over this terminal", detail: "It goes on." } });
    const own = start(); // their own other tab: no words, and they can take it back
    own.ctl({ type: "session", offset: 0 });
    own.ctl({ type: "detached", reason: "opened in another tab or window" });
    expect(own.s.state.phase).toBe("detached");
    const b = start();
    b.ctl({ type: "error", errorCode: "session_over", title: "Time is up", detail: "Ask Ada." });
    expect(b.s.state).toMatchObject({ phase: "ended", problem: { title: "Time is up" } });
    expect(b.urls).toHaveLength(1); // no fresh shell behind the guest's back
  });
});
