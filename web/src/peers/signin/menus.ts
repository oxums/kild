// Context menus of one sign-in: the entries on the cards, and those of the
// section's rows. Every row also has its own "more" button.
import { ExternalLink, KeyRound, Layers, LogIn, Power, PowerOff, RefreshCw, ScrollText, ShieldOff, SlidersHorizontal, UserSearch, UserX, Users } from "lucide-react";
import { router } from "@/app/router";
import type { MenuEntry } from "@/ui/menu-types";
import type { PeerView } from "../api";
import { openThere } from "../open";
import type { MainView } from "./api";
import { EITHER, follows } from "./logic";
import * as ops from "./ops";

export interface SignInActions {
  /** People come in here through another instance. */
  main?: MainView;
  /** This one signs people in on others. */
  issuing: boolean;
  offer(v: PeerView): void;
  people(v: PeerView): void;
  /** The sheet for a setup code. */
  enterCode(): void;
}
const sep: MenuEntry = { kind: "separator" };
const settings = (key: string): MenuEntry => ({ kind: "item", label: "Settings", icon: SlidersHorizontal, onSelect: () => void router.navigate({ to: "/settings", hash: key }) });

/** On the card of another instance. */
export function cardMenu(v: PeerView, a: SignInActions): MenuEntry[] {
  const m = a.main;
  if (v.main && follows(m))
    return [
      { kind: "item", label: "Switch off its sign-in", icon: PowerOff, onSelect: () => void ops.switchOff(m) },
      { kind: "item", label: "Cut off its sign-in…", icon: ShieldOff, danger: true, onSelect: () => void ops.cutOff(m) },
    ];
  const code: MenuEntry = {
    kind: "item",
    label: v.signIn === "on" ? "New setup code…" : "Let people sign in there…",
    icon: LogIn,
    disabled: follows(m) && `People sign in here with accounts of ${m.name}. ${EITHER}.`,
    onSelect: () => a.offer(v),
  };
  if (!v.signIn) return [code];
  return [
    { kind: "item", label: "Who may sign in there…", icon: Users, onSelect: () => a.people(v) },
    code,
    { kind: "item", label: "Stop signing people in there…", icon: UserX, danger: true, onSelect: () => void ops.stop(v) },
  ];
}

export const clientMenu = (v: PeerView, a: SignInActions): MenuEntry[] => [...cardMenu(v, a).slice(0, -1), { kind: "item", label: "Open its dashboard", icon: ExternalLink, onSelect: () => openThere(v.peer.url) }, sep, ...cardMenu(v, a).slice(-1)];

export function issueMenu(a: SignInActions): MenuEntry[] {
  const m = a.main;
  return [
    { kind: "item", label: a.issuing ? "Switch off" : "Switch on", icon: a.issuing ? PowerOff : Power, disabled: follows(m) && `People sign in here with accounts of ${m.name}. ${EITHER}.`, onSelect: () => void ops.issue(!a.issuing) },
    { kind: "item", label: "Change the key now…", icon: RefreshCw, disabled: !a.issuing && "It has one once it is switched on", onSelect: () => void ops.rotate() },
    settings("peers.signin.issue"),
    sep,
    { kind: "item", label: "Use a main instance…", icon: KeyRound, disabled: a.issuing && `This one signs people in on others. ${EITHER}.`, onSelect: a.enterCode },
  ];
}

export function mainMenu(m: MainView, a: SignInActions, onPage: boolean): MenuEntry[] {
  const on = follows(m);
  return [
    on
      ? { kind: "item", label: "Switch off", icon: PowerOff, onSelect: () => void ops.switchOff(m) }
      : m.state === "off"
        ? { kind: "item", label: "Switch on again", icon: Power, onSelect: () => void ops.switchOn(m) }
        : { kind: "item", label: "Use a main instance…", icon: KeyRound, onSelect: a.enterCode },
    { kind: "item", label: "Audit log of these sessions", icon: ScrollText, onSelect: () => ops.showDone(m) },
    { kind: "item", label: "Who is connected", icon: Users, onSelect: ops.showConnected },
    ...(m.accounts ? [{ kind: "item" as const, label: ops.toCheck(m.accounts), icon: UserSearch, onSelect: ops.showUnchecked }] : []),
    { kind: "item", label: "Open its dashboard", icon: ExternalLink, onSelect: () => openThere(m.url ?? "") },
    ...(onPage ? [] : [{ kind: "item" as const, label: "Add its card to this page", icon: Layers, onSelect: () => void ops.addCard(m) }]),
    ...(on || m.state === "off" ? [{ kind: "item" as const, label: "New setup code…", icon: KeyRound, onSelect: a.enterCode }] : []),
    settings("peers.signin.admins"),
    sep,
    { kind: "item", label: "Cut off…", icon: ShieldOff, danger: true, disabled: m.state === "cut_off" && "It is cut off already", onSelect: () => void ops.cutOff(m) },
  ];
}
