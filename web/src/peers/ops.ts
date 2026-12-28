// What an admin does to an instance on the page, shared by the card, its menus
// and the sheets: each confirms what is dangerous, puts the answer into the
// cache, and says how it went with the server's what, why and fix.
import { createElement } from "react";
import { router } from "@/app/router";
import { copy } from "@/panel/ops";
import { getSetting } from "@/settings/store";
import { updates } from "@/update/api";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { peersApi, remoteApi, type AllowedOrigin, type InstanceInfo, type PeerLeft, type PeerList, type PeerView } from "./api";
import { leftText, namesOf, readStatus, updateSummary, type UpdateTarget } from "./logic";
import { hrefThere, openThere } from "./open";
import { askAgain, askAll, forgetToken, guarded, putPeer, readList, whoami } from "./queries";
import { confirmHere } from "./signin/again";
import { runUpdates, updating } from "./update-store";
import { UpdateOrder } from "./parts";

export { copy, hrefThere, openThere };
const swallow = () => {};
const act = (p: Promise<PeerView>, loading: string, success: string, error: string, description?: string) =>
  toast.promise(p, { loading, success: (v) => (putPeer(v), { title: success, description }), error }).catch(swallow);

/** The password for this instance, then every card once more. */
export const unlock = async () => void ((await confirmHere()) && askAll());

export async function checkNow(v: PeerView) {
  await toast
    .promise(peersApi.check(v.peer.id), {
      loading: `Asking ${v.peer.name}…`,
      success: (x) => {
        putPeer(x);
        return x.peer.state.up ? { title: `${x.peer.name} answers this server`, description: `Kild ${x.peer.version}${x.ms ? `, in ${x.ms} ms` : ""}` } : { title: `${x.peer.name} does not answer this server`, description: x.peer.state.problem, tone: "danger" };
      },
      error: `Couldn't ask ${v.peer.name}`,
    })
    .catch(swallow);
  void askAgain(v.peer.id);
}

export const setWatch = (v: PeerView, on: boolean) =>
  act(
    peersApi.watch(v.peer.id, on),
    on ? `Watching ${v.peer.name}…` : `No longer watching ${v.peer.name}…`,
    on ? `This server watches ${v.peer.name}` : `${v.peer.name} is not watched any more`,
    on ? `Couldn't watch ${v.peer.name}` : `Couldn't stop watching ${v.peer.name}`,
    on ? "You are told when it is silent for peers.down_after, and when it is back." : v.peer.probes.length ? "The uptime checks this server ran for it have stopped too." : undefined,
  );

export const stopProbe = async (v: PeerView, probe: { id: string; name: string }) => {
  if (!(await confirm({ title: `Stop running the checks of ${probe.name} from here?`, body: `${v.peer.name} then hears nothing from this server about them. Delete the probe there too, or it counts as silent.`, confirmLabel: "Stop" }))) return;
  await act(peersApi.removeProbe(v.peer.id, probe.id), "Stopping its checks…", `The checks of ${probe.name} no longer run from here`, "Couldn't stop them");
};

export async function removePeer(v: PeerView) {
  const p = v.peer;
  const ok = await confirm({
    title: `Take ${p.name} off this page?`,
    body: "Everybody here loses their access to it, and nobody is told any more when it is silent. The instance itself keeps running and nothing on it changes.",
    confirmLabel: "Remove",
    danger: true,
  });
  if (!ok) return;
  await toast
    .promise(peersApi.remove(p.id, p.name), {
      loading: `Removing ${p.name}…`,
      success: (left: PeerLeft[]) => {
        forgetToken(p.id);
        void readList();
        return left.length ? { title: `${p.name} is off the page`, description: leftText(left), tone: "info", duration: Infinity } : { title: `${p.name} is off the page`, description: "Every access to it was given back." };
      },
      error: `Couldn't remove ${p.name}`,
    })
    .catch(swallow);
}

export async function cutOff(o: AllowedOrigin) {
  const ok = await confirm({
    title: `Cut off ${o.origin}?`,
    body: `Everybody who sees this instance on the page of that Kild (${namesOf(o)}) is signed out there at once and has to sign in again. Do this when that Kild was taken over or you no longer use it.`,
    confirmLabel: "Cut off",
    danger: true,
  });
  if (!ok) return;
  await toast.promise(peersApi.cutOff(o.origin), { loading: "Revoking its access…", success: `${o.origin} sees nothing here any more`, error: "Couldn't cut it off" }).catch(swallow);
  void readList();
}

// ---------------------------------------------------------------- updates


export const targetOf = (v: PeerView): UpdateTarget => ({
  id: v.peer.id,
  name: v.peer.name,
  // Who is there is asked before the token goes, also after the restart.
  check: () => guarded(v, (t) => remoteApi.post<unknown>(t, "/v1/admin/update/check", {}, { timeout: getSetting("peers.slow_timeout") })).then(readStatus),
  status: () => guarded(v, (t) => remoteApi.get<unknown>(t, "/v1/admin/update")).then(readStatus),
  apply: (version) => guarded(v, (t) => remoteApi.post(t, "/v1/admin/update/apply", { version, confirm: true })),
  after: () => void askAgain(v.peer.id),
});

export const selfTarget = (self: InstanceInfo): UpdateTarget => ({
  id: self.id,
  name: self.name,
  check: () => updates.check().then(readStatus),
  status: () => updates.status().then(readStatus),
  apply: (version) => updates.apply(version),
});

/** What is updated, in this order: this instance goes last, because it restarts under this page. */
export const targetsOf = (list: PeerList, ready: { view: PeerView }[], self: boolean) => [...ready.map((r) => targetOf(r.view)), ...(self ? [selfTarget(list.self)] : [])];

/** Asks, shows the order and who is left out, and updates them one after the other. */
export async function updateAll(list: PeerList, ready: { view: PeerView; info: InstanceInfo }[], self: boolean, left: string[] = []) {
  if (updating()) return;
  const targets = targetsOf(list, ready, self);
  if (!targets.length) return;
  const one = targets.length === 1;
  const rows = [...ready.map((r) => ({ name: r.view.peer.name, from: r.info.version, to: r.info.update?.latest })), ...(self ? [{ name: list.self.name, from: list.self.version, to: list.self.update?.latest }] : [])];
  const ok = await confirm({
    title: one ? `Update ${targets[0]!.name}?` : `Update ${targets.length} instances?`,
    body: createElement(UpdateOrder, { rows, self, left }),
    confirmLabel: one ? "Update" : "Update all",
  });
  if (!ok || updating()) return;
  const me = whoami();
  const steps = await runUpdates(targets, {
    wait: getSetting("peers.update.health_timeout") as number,
    every: getSetting("peers.update.poll_interval") as number,
    stop: () => (whoami() === me ? undefined : "You signed out here, so this page stopped. An update that had begun there goes on."),
  });
  const s = updateSummary(steps);
  // On the page the panel above the cards says it, with the command.
  if (router.state.location.pathname !== "/settings/instances")
    toast({ title: s.title, description: s.command ? "The Instances page says why, and what to do." : s.detail, tone: s.command ? "danger" : "success", ...(s.command && { duration: Infinity, action: { label: "Show", onClick: () => void router.navigate({ to: "/settings/instances" }) } }) });
  void readList();
}
