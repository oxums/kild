// The service card's release entries while a release runs: the actions of its
// strategy, the ones its state does not allow disabled with the reason.
import { actionItem } from "@/actions/registry";
import type { MenuEntry } from "@/ui/menu-types";
import { pct, running, type ReleaseAction } from "./api";
import { rolloutOf } from "./live";

export function releaseMenu(envId: string, id: string): MenuEntry[] {
  const r = rolloutOf(envId, id);
  if (!r || !running(r)) return [];
  const ids: ReleaseAction[] =
    r.strategy === "canary" ? ["promote", "promote-full", r.state === "paused" ? "resume" : "pause", "abort"] : r.step === 0 ? ["switch", r.state === "paused" ? "resume" : "pause", "abort"] : ["switch-back", "promote-full"];
  const items = ids.map((a) => actionItem(`release.${a}`, { envId, targets: [id] }));
  const what = r.strategy === "canary" ? `Canary at ${pct(r.weight)}` : r.step === 0 ? "Blue-green: not switched" : "Blue-green: switched";
  return [{ kind: "separator" }, { kind: "label", label: what }, ...items];
}
