// What an admin does about one sign-in, shared by the section, the cards, their
// menus and the palette. The off switch asks nobody and can be undone; what
// cannot be is confirmed first, and says what ends.
import { qk } from "@/api/queries";
import type { Session } from "@/api/types";
import { router } from "@/app/router";
import { queryClient } from "@/app/queryClient";
import { teamApi } from "@/team/api";
import { tm } from "@/team/queries";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { peersApi, type PeerView } from "../api";
import { pk } from "../keys";
import { putPeer } from "../queries";
import { signInApi, type IssuerView, type MainView } from "./api";
import { cutOffText, endings, many } from "./logic";
import { putIssuer, putMain, sk } from "./queries";

const swallow = () => {};
const nameOf = (m: MainView) => m.name || "the main instance";

// ---------------------------------------------------------------- the others sign in with accounts of this one

const setIssuing = (on: boolean) => signInApi.issue(on).then((v) => (putIssuer(v), v));

export async function issue(on: boolean): Promise<void> {
  await toast
    .promise(setIssuing(on), {
      loading: on ? "Switching it on…" : "Switching it off…",
      success: (v: IssuerView) =>
        on
          ? { title: "This instance signs people in on the ones you choose", description: v.clients.length ? undefined : "In the menu of a card, choose Let people sign in there." }
          : { title: "Nobody signs in elsewhere with an account of this one now", description: "Everybody uses the password they have there.", undo: () => setIssuing(true) },
      error: on ? "Couldn't switch it on" : "Couldn't switch it off",
    })
    .catch(swallow);
}

export async function rotate() {
  const ok = await confirm({
    title: "Change the sign-in key now?",
    body: "For the day somebody else may have it: from then on the old key signs nobody in. The other instances read the new one by themselves, and nobody is signed out.",
    confirmLabel: "Change it",
  });
  if (!ok) return;
  await toast.promise(signInApi.rotate().then(putIssuer), { loading: "Making a new key…", success: "A new sign-in key is in use", error: "Couldn't change the key" }).catch(swallow);
}

export async function stop(v: PeerView) {
  const c = queryClient.getQueryData<IssuerView>(sk.issuer)?.clients.find((x) => x.peerId === v.peer.id);
  const name = v.peer.name;
  const ok = await confirm({
    title: `Stop signing people in on ${name}?`,
    body: `Everybody needs the password they have there. ${c?.signedIn ? `Who is signed in there now (${many(c.signedIn, "person", "people")}) stays so until their session ends.` : ""} Starting again takes a new setup code.`.replace("  ", " "),
    confirmLabel: "Stop",
    danger: true,
  });
  if (!ok) return;
  await toast.promise(signInApi.stop(v.peer.id).then(putIssuer), { loading: "Stopping it…", success: `Nobody signs in on ${name} with an account of this one any more`, error: "Couldn't stop it" }).catch(swallow);
}

// ---------------------------------------------------------------- people come in here through another one

/** Their own session came through it and is over: back to the form, and then to where they were. */
const leave = (next = "/settings/instances") => location.assign(`/signin?${new URLSearchParams({ next })}`);

export const switchOn = (m: MainView) =>
  toast
    .promise(signInApi.on().then(putMain), { loading: "Switching it on…", success: `People sign in here with accounts of ${nameOf(m)} again`, error: "Couldn't switch it on" })
    .catch(swallow);

export async function switchOff(m: MainView) {
  const name = nameOf(m);
  if (m.you && !(await confirm({ title: "Switch it off, and sign you out?", body: `Your own session came through ${name}. Sign in again with your password for this instance.`, confirmLabel: "Switch it off" }))) return;
  await toast
    .promise(signInApi.off(), {
      loading: "Switching it off…",
      success: (v) => {
        putMain(v);
        if (m.you) leave();
        return { title: `Nobody signs in here through ${name} now`, description: v.end?.sessions ? `${many(v.end.sessions, "session")} ended.` : undefined, ...(!m.you && { undo: () => switchOn(m) }) };
      },
      error: "Couldn't switch it off",
    })
    .catch(swallow);
}

export async function cutOff(m: MainView) {
  const name = nameOf(m);
  if (!(await confirm({ title: `Cut off ${name}?`, body: cutOffText(m), confirmLabel: "Cut off", danger: true }))) return;
  await toast
    .promise(signInApi.cutOff(), {
      loading: "Cutting it off…",
      success: (v) => {
        putMain(v);
        void queryClient.invalidateQueries({ queryKey: pk.origins }); // the accesses of other Instances pages are gone
        if (m.you) leave();
        return { title: `${name} is cut off`, description: v.end && endings(v.end) ? `It ended ${endings(v.end)}.` : undefined, action: v.accounts ? { label: toCheck(v.accounts), onClick: showUnchecked } : undefined };
      },
      error: "Couldn't cut it off",
    })
    .catch(swallow);
}

/** From the palette: the counts are read first, because the question names them. */
export async function cutOffNow() {
  let m: MainView;
  try {
    m = await queryClient.fetchQuery({ queryKey: sk.main, queryFn: () => signInApi.main(), staleTime: 0 });
  } catch (e) {
    toast({ title: "Couldn't read which instance that is", description: e instanceof Error ? e.message : undefined, tone: "danger" });
    return;
  }
  if (m.state === "none" || m.state === "cut_off") {
    toast({ title: m.state === "none" ? "Nobody signs in here through another instance" : `${nameOf(m)} is cut off already`, tone: "info" });
    return;
  }
  await cutOff(m);
}

/** Your own account over there, from the account page. */
export async function disconnect(name: string) {
  const you = !!queryClient.getQueryData<Session | null>(qk.session)?.throughMain;
  const ok = await confirm({
    title: `Disconnect ${name}?`,
    body: `Nobody comes in here as you through ${name} any more, and what is open that way ends${you ? ", this session too" : ""}. You sign in with your password for this instance. Continue with ${name} on the sign-in page connects it again.`,
    confirmLabel: "Disconnect",
    danger: true,
  });
  if (!ok) return;
  await toast
    .promise(teamApi.unlink("main"), {
      loading: "Disconnecting it…",
      success: () => {
        if (you) leave("/team?section=account");
        else void queryClient.invalidateQueries({ queryKey: tm.identities });
        return `${name} is disconnected`;
      },
      error: "Couldn't disconnect it",
    })
    .catch(swallow);
}

/** Your own sessions. A main instance also tells the others that you left (Back-Channel Logout). */
export async function signOutElsewhere() {
  const ok = await confirm({
    title: "Sign out everywhere else?",
    body: "Every other browser is signed out of this instance, and you are signed out of the instances you entered with your account here. This browser stays signed in here.",
    confirmLabel: "Sign out there",
    danger: true,
  });
  if (!ok) return;
  await toast
    .promise(signInApi.elsewhere(), {
      loading: "Signing out…",
      success: (n) => ({ title: "You are signed out everywhere else", description: n ? `${many(n, "other browser was", "other browsers were")} signed in here.` : "No other browser was signed in here." }),
      error: "Couldn't sign out there",
    })
    .catch(swallow);
}

/** The audit log, with only the sessions that came through it. */
export const showDone = (m: MainView) => void router.navigate({ to: "/audit", search: { actorKind: "main", since: m.since } });
export const showConnected = () => void router.navigate({ to: "/team", search: { section: "users" } });
/** The accounts that people made here themselves when they came through it. A cut-off leaves them. */
export const showUnchecked = () => void router.navigate({ to: "/team", search: { section: "users", show: "unchecked" } });
export const toCheck = (n: number) => `${many(n, "account")} to check`;

/** Its card, so that this page shows how it is doing. */
export const addCard = (m: MainView) =>
  toast
    .promise(peersApi.add(m.url ?? "", m.name), {
      loading: `Adding ${nameOf(m)}…`,
      success: (v) => (putPeer(v), { title: `${v.peer.name} is on the page`, description: "Sign in there once to see how it is doing." }),
      error: "Couldn't add it",
    })
    .catch(swallow);

