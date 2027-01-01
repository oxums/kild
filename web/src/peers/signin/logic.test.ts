import { describe, expect, it } from "vitest";
import { time } from "../logic";
import type { MainPlan, MainView } from "./api";
import { follows, mainText, planLines, untoldText } from "./logic";

const NOW = new Date(2026, 11, 23, 14, 30).getTime(); // local, like the times it writes
const MIN = 60_000;
const iso = (ago: number) => new Date(NOW - ago).toISOString();
const main = (p: Partial<MainView>): MainView => ({ state: "on", name: "Frankfurt", url: "https://f.example", connected: 12, sessions: 3, made: 2, accesses: 4, accounts: 0, admins: "confirm", you: false, ...p }) as MainView;
const end = (why: "off" | "cut_off" | "ended", p = {}) => ({ why, at: iso(28 * MIN), by: "Grace", sessions: 3, made: 0, accesses: 1, accounts: 0, signIns: 0, ...p });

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

describe("an instance that uses this sign-in", () => {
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
