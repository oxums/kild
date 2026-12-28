// What the sign-in section and the sign-in page say (D388). Pure: every state
// has its own words, and a test.
import type { StateTone } from "@/ui/status";
import { time } from "../logic";
import type { IssuerClient, IssuerUntold, MainEnd, MainPlan, MainView } from "./api";

export const hostOf = (url = "") => url.replace(/^https?:\/\//, "");
export const many = (n: number, one: string, more = `${one}s`) => `${n} ${n === 1 ? one : more}`;
/** People come in here through it, or would if it answered. */
export const follows = (m: MainView | undefined): m is MainView & { state: "on" | "silent" | "problem" } => !!m && ["on", "silent", "problem"].includes(m.state);
/** An instance is either the main one or uses one: otherwise somebody two machines away decides who gets in. */
export const EITHER = "An instance is either the main one or uses one";

export interface StateText {
  tone: StateTone;
  title: string;
  detail: string;
}

const OWN = "Everybody gets in with the password they have here.";
/** "at 14:02" today, else "on 3 Dec, 14:02". */
const when = (iso: string, now: number) => `${new Date(iso).toDateString() === new Date(now).toDateString() ? "at" : "on"} ${time(iso, now)}`;
const by = (e: MainEnd) => (e.by ? ` by ${e.by}` : "");

export function mainText(m: MainView, now: number): StateText {
  const name = m.name || "The main instance";
  const e = m.end;
  switch (m.state) {
    case "silent":
      return { tone: "crashed", title: m.silentSince ? `${name} has been silent since ${time(m.silentSince, now)}` : `${name} does not answer`, detail: [OWN, m.detail].filter(Boolean).join(" ") };
    case "problem":
      return { tone: "crashed", title: m.title || `Signing in through ${name} does not work`, detail: [m.detail, OWN].filter(Boolean).join(" ") };
    case "ended":
      return { tone: "queued", title: `${name} signs nobody in here any more`, detail: `${e ? `It said so ${when(e.at, now)}. ` : ""}${OWN} To use it again, enter a new setup code from it.` };
    case "off":
      return { tone: "old", title: `Signing in through ${name} is off`, detail: `${e ? `Switched off ${when(e.at, now)}${by(e)}. ` : ""}${OWN}` };
    case "cut_off":
      return { tone: "old", title: `${name} was cut off${e ? ` ${when(e.at, now)}${by(e)}` : ""}`, detail: `${e ? `${endedText(e)} ` : ""}${OWN} Using it again takes a new setup code.` };
    default:
      return { tone: "live", title: `People sign in here with accounts of ${name}`, detail: `${hostOf(m.url)} · ${m.connected} connected, ${m.sessions} signed in now` };
  }
}

/** "3 sessions, 2 access tokens, terminal links or tunnels made in them and 1 access of another Kild's page" */
export function endings(e: Pick<MainEnd, "sessions" | "made" | "accesses">): string {
  const parts = [
    e.sessions && many(e.sessions, "session"),
    e.made && many(e.made, "access token, terminal link or tunnel made in them", "access tokens, terminal links and tunnels made in them"),
    e.accesses && many(e.accesses, "access of another Kild's Instances page", "accesses of other Kilds' Instances pages"),
  ].filter(Boolean) as string[];
  return parts.length > 1 ? `${parts.slice(0, -1).join(", ")} and ${parts.at(-1)}` : (parts[0] ?? "");
}
const endedText = (e: MainEnd) => (endings(e) ? `It ended ${endings(e)}.` : "Nothing was open.");

/** The question before a cut-off. It names what ends, and what does not. */
export function cutOffText(m: MainView): string {
  const what = endings(m);
  const made = m.accounts && many(m.accounts, "account that somebody made here that way and whose address nobody checked", "accounts that people made here that way and whose addresses nobody checked");
  return [
    what ? `This ends ${what}, at once.` : "Nothing is open now.",
    `Accounts, rights and passwords stay${made ? `, also ${made}` : ""}. Using it again takes a new setup code, and everybody connects their account once more.`,
    m.you && "Your own session is one of them: sign in again with your password for this instance.",
  ]
    .filter(Boolean)
    .join(" ");
}

/** "12:33" for what still works, "2 h 05 min" over an hour, "" once it is over. */
export function left(until: string, now: number): string {
  const s = Math.ceil((Date.parse(until) - now) / 1000);
  if (!(s > 0)) return "";
  const two = (n: number) => String(n).padStart(2, "0");
  return s >= 3600 ? `${Math.floor(s / 3600)} h ${two(Math.floor((s % 3600) / 60))} min` : `${Math.floor(s / 60)}:${two(s % 60)}`;
}

export const whoText = (c: Pick<IssuerClient, "everyone" | "people">) => (c.everyone ? "Everybody" : c.people.length ? many(c.people.length, "person", "people") : "Nobody");

export function clientText(c: IssuerClient, now: number): { tone: StateTone; text: string } {
  const wait = c.offerUntil ? left(c.offerUntil, now) : "";
  const parts = (...p: (string | false)[]) => p.filter(Boolean).join(" · ");
  if (c.state === "on") return { tone: "live", text: parts(whoText(c), `${c.signedIn} signed in`, !!wait && `new setup code, ${wait} left`) };
  if (c.state === "left") return { tone: "old", text: parts("It stopped using this sign-in", !!wait && `new setup code, ${wait} left`) };
  return wait ? { tone: "queued", text: `Setup code waits there, ${wait} left` } : { tone: "old", text: "Its setup code ran out" };
}

export const untoldText = (u: IssuerUntold, now: number) =>
  `${u.name} left here, and ${u.instance} has not heard it yet. A session there ends ${when(u.until, now)} at the latest. ${u.trying ? "It is told again by itself." : "This server has stopped trying."}`;

/** What the preview of a setup code says, in plain words and in the order it matters. */
export function planLines(p: MainPlan): string[] {
  return [
    "Whoever runs it can sign in here as anyone who connects an account, except where you ask for this instance's password.",
    {
      confirm: "Owners and admins who come through it enter their password for this instance too (peers.signin.admins).",
      allow: "Owners and admins come in through it without another password (peers.signin.admins).",
      never: "Owners and admins do not come in through it (peers.signin.admins).",
    }[p.admins],
    "Nobody gets rights here that you did not give, and everybody keeps their password for this instance.",
    p.moved ? "It is the main instance you had, at a new address." : "",
    p.stay ? `${many(p.stay, "person stays", "people stay")} connected.` : "",
    p.again ? `${many(p.again, "person connects their", "people connect their")} account once more, because this is another main instance.` : "",
  ].filter(Boolean);
}

/** The two lines of the button on the sign-in page while the main instance lets nobody in. */
export function shutLines(name: string, detail = ""): [string, string] {
  const why = detail.split("Sign in with your password for this instance")[0]!.trim().replace(/\.$/, "");
  return [why || `${name} lets nobody in right now`, "Use the password you have here"]; // short: it is one line
}

/** "Ada, Grace or Linus" */
export const oneOf = (names: readonly string[]) => (names.length > 1 ? `${names.slice(0, -1).join(", ")} or ${names.at(-1)}` : (names[0] ?? ""));

/** Where the button on the sign-in page leads: a page of this server, which sends the browser on. */
export const mainStartUrl = (to: string) => `/v1/peers/signin/start?${new URLSearchParams({ to })}`;
