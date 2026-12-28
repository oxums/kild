import { describe, expect, it } from "vitest";
import { time } from "../logic";
import type { IssuerClient, MainPlan, MainView } from "./api";
import { clientText, cutOffText, endings, follows, left, mainText, oneOf, planLines, shutLines, untoldText } from "./logic";

const NOW = new Date(2026, 11, 23, 14, 30).getTime(); // local, like the times it writes
const MIN = 60_000;
const iso = (ago: number) => new Date(NOW - ago).toISOString();
const main = (p: Partial<MainView>): MainView => ({ state: "on", name: "Frankfurt", url: "https://f.example", connected: 12, sessions: 3, made: 2, accesses: 4, accounts: 0, admins: "confirm", you: false, ...p }) as MainView;
const end = (why: "off" | "cut_off" | "ended", p = {}) => ({ why, at: iso(28 * MIN), by: "Grace", sessions: 3, made: 0, accesses: 1, accounts: 0, signIns: 0, ...p });
const client = (p: Partial<IssuerClient>): IssuerClient => ({ peerId: "peer_1", state: "on", everyone: true, people: [], signedIn: 4, ...p }) as IssuerClient;

describe("the main instance, in every state", () => {
  it("has its own words for each, and says every time that passwords work here", () => {
    const states: MainView[] = [
      main({}),
      main({ state: "silent", silentSince: iso(28 * MIN), detail: "Nothing answers at https://f.example." }),
      main({ state: "problem", title: "The keys do not fit", detail: "Make a new setup code." }),
      main({ state: "ended", end: end("ended") }),
      main({ state: "off", end: end("off") }),
      main({ state: "cut_off", end: end("cut_off") }),
    ];
    const texts = states.map((m) => mainText(m, NOW));
    expect(texts.map((t) => t.title)).toEqual([
      "People sign in here with accounts of Frankfurt",
      `Frankfurt has been silent since ${time(iso(28 * MIN), NOW)}`,
      "The keys do not fit",
      "Frankfurt signs nobody in here any more",
      "Signing in through Frankfurt is off",
      `Frankfurt was cut off at ${time(iso(28 * MIN), NOW)} by Grace`,
    ]);
    expect(texts[0]!.detail).toBe("f.example · 12 connected, 3 signed in now");
    for (const t of texts.slice(1)) expect(t.detail).toContain("Everybody gets in with the password they have here.");
    expect(texts[5]!.detail).toContain("It ended 3 sessions and 1 access of another Kild's Instances page.");
    expect(states.map(follows)).toEqual([true, true, true, false, false, false]);
  });
  it("names the day when it was not today", () => {
    const at = new Date(2026, 11, 3, 9, 5).toISOString();
    expect(mainText(main({ state: "off", end: end("off", { at }) }), NOW).detail).toContain(`Switched off on ${time(at, NOW)} by Grace.`);
  });
});

describe("a cut-off", () => {
  it("names what ends with its counts, what stays, and that you are among them", () => {
    expect(endings({ sessions: 3, made: 2, accesses: 4 })).toBe("3 sessions, 2 access tokens, terminal links and tunnels made in them and 4 accesses of other Kilds' Instances pages");
    expect(endings({ sessions: 1, made: 1, accesses: 0 })).toBe("1 session and 1 access token, terminal link or tunnel made in them");
    expect(cutOffText(main({ you: true }))).toMatch(/^This ends 3 sessions, .* at once\. Accounts, rights and passwords stay\..* Your own session is one of them/);
    expect(cutOffText(main({ sessions: 0, made: 0, accesses: 0 }))).toMatch(/^Nothing is open now\. /);
    expect(cutOffText(main({ accounts: 1 }))).toContain("Accounts, rights and passwords stay, also 1 account that somebody made here that way and whose address nobody checked. Using it again");
  });
});

describe("an instance that uses this sign-in", () => {
  it("says who may, how many are there, and how long a setup code still works", () => {
    expect(left(iso(-12.55 * MIN), NOW)).toBe("12:33");
    expect(left(iso(-125 * MIN), NOW)).toBe("2 h 05 min");
    expect(left(iso(0), NOW)).toBe("");
    expect(clientText(client({}), NOW)).toEqual({ tone: "live", text: "Everybody · 4 signed in" });
    expect(clientText(client({ everyone: false, people: ["a", "b"], offerUntil: iso(-MIN) }), NOW).text).toBe("2 people · 4 signed in · new setup code, 1:00 left");
    expect(clientText(client({ everyone: false }), NOW).text).toBe("Nobody · 4 signed in");
    expect(clientText(client({ state: "offered", offerUntil: iso(-MIN) }), NOW)).toEqual({ tone: "queued", text: "Setup code waits there, 1:00 left" });
    expect(clientText(client({ state: "offered", offerUntil: iso(MIN) }), NOW).text).toBe("Its setup code ran out");
    expect(clientText(client({ state: "left" }), NOW).text).toBe("It stopped using this sign-in");
  });
  it("says who left here and is not known to have left there", () => {
    const u = { peerId: "peer_1", instance: "Berlin", url: "https://b.example", name: "Ken", since: iso(MIN), until: iso(-28 * MIN), trying: true };
    expect(untoldText(u, NOW)).toBe(`Ken left here, and Berlin has not heard it yet. A session there ends at ${time(u.until, NOW)} at the latest. It is told again by itself.`);
    expect(untoldText({ ...u, trying: false }, NOW)).toContain("This server has stopped trying.");
  });
});

it("a setup code's preview says first what it lets the main instance do, then what admins are asked", () => {
  const plan = (p: Partial<MainPlan>): MainPlan => ({ name: "Frankfurt", url: "https://f.example", instanceId: "inst_f", admins: "confirm", moved: false, stay: 0, again: 0, ...p }) as MainPlan;
  const lines = planLines(plan({}));
  expect(lines).toHaveLength(3);
  expect(lines[0]).toBe("Whoever runs it can sign in here as anyone who connects an account, except where you ask for this instance's password.");
  expect(lines[1]).toContain("enter their password for this instance too");
  expect(lines[2]).toContain("Nobody gets rights here that you did not give");
  expect(planLines(plan({ admins: "never" }))[1]).toContain("do not come in through it");
  expect(planLines(plan({ admins: "allow" }))[1]).toContain("without another password");
  expect(planLines(plan({ moved: true, stay: 1, again: 2 })).slice(3)).toEqual(["It is the main instance you had, at a new address.", "1 person stays connected.", "2 people connect their account once more, because this is another main instance."]);
});

it("the silent button says why in one line and what to do in the other", () => {
  expect(shutLines("Frankfurt", "Frankfurt does not answer. Sign in with your password for this instance.")).toEqual(["Frankfurt does not answer", "Use the password you have here"]);
  expect(shutLines("Frankfurt")).toEqual(["Frankfurt lets nobody in right now", "Use the password you have here"]);
  expect(oneOf(["Ada", "Grace", "Linus"])).toBe("Ada, Grace or Linus");
});
