// What the team can do with shared terminals, each asked for once, from the
// rows' buttons and their context menus alike.
import type { QueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { bootMode } from "@/app/boot";
import { Checkbox } from "@/envs/parts";
import { copyText } from "@/panel/CopyButton";
import { terminalPageUrl } from "@/sandboxes/SandboxTerminal";
import { errText } from "@/traces/http";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { termShareApi, termShareKey, type TerminalGuestView, type TerminalShareView } from "./api";
import { commandOf } from "./logic";
import { linkFor } from "./store";

const refresh = (qc: QueryClient, envId: string) => void qc.invalidateQueries({ queryKey: termShareKey(envId) });
const theirs = (g: TerminalGuestView) => (g.name === "Guest" ? "the guest's" : `${g.name}'s`);
const them = (g: TerminalGuestView) => (g.name === "Guest" ? "The guest" : g.name);

export async function copyAgain(s: TerminalShareView, command = false) {
  const link = linkFor(s.id);
  if (link && (await copyText(command ? commandOf(link) : link, command ? "the command" : "the link"))) toast({ title: command ? "Command copied" : "Link copied", tone: "success", duration: 1800 });
}

/** Why Copy link can't be offered any more; false while it can. */
export const copyBlocked = (s: TerminalShareView) => (linkFor(s.id) ? false : "A link is shown once, where it was made. Make a new one instead.");

function KeepChoice({ running, onChange }: { running: number; onChange(keep: boolean): void }) {
  const [end, setEnd] = useState(true);
  return (
    <label className="mt-3 flex cursor-default items-start gap-2.5 rounded-md bg-surface-2 px-3 py-2.5 text-fg shadow-[0_0_0_1px_var(--color-line)]">
      <span className="mt-0.5 flex">
        <Checkbox
          checked={end}
          onChange={(v) => {
            setEnd(v);
            onChange(!v);
          }}
        />
      </span>
      <span>
        {running === 1 ? "Also disconnect the guest who came through it" : `Also disconnect the ${running} guests who came through it`}
        <span className="block text-xs text-fg-subtle">{end ? "Their shells are stopped at once." : "They stay until their own time is up."}</span>
      </span>
    </label>
  );
}

export async function revokeShare(qc: QueryClient, s: TerminalShareView, running: number) {
  let keep = false;
  const ok = await confirm({
    title: "Revoke this link?",
    body: (
      <>
        Nobody gets in with it any more. This can't be undone; you can always make a new link.
        {running > 0 && <KeepChoice running={running} onChange={(k) => void (keep = k)} />}
      </>
    ),
    confirmLabel: "Revoke link",
    danger: true,
  });
  if (!ok) return;
  try {
    const { ended } = await termShareApi.revoke(s.id, keep);
    toast({ tone: "success", title: "Link revoked", description: ended ? (ended === 1 ? "One guest was disconnected." : `${ended} guests were disconnected.`) : keep ? "The guests who are in stay until their time is up." : undefined });
  } catch (e) {
    toast({ tone: "danger", title: "Couldn't revoke the link", description: errText(e) });
  }
  refresh(qc, s.environmentId);
}

export async function endGuest(qc: QueryClient, g: TerminalGuestView) {
  if (!(await confirm({ title: `End ${theirs(g)} session?`, body: "Their shell and everything running in it are stopped. If the link has uses left, they can open a new session with it.", confirmLabel: "End session", danger: true }))) return;
  try {
    await termShareApi.end(g.id);
    toast({ tone: "success", title: `${them(g)} was disconnected` });
  } catch (e) {
    toast({ tone: "danger", title: "Couldn't end the session", description: errText(e) });
  }
  refresh(qc, g.environmentId);
}

/** A terminal in a tab of its own, attached to a session. */
function pageOf(g: TerminalGuestView, resourceId: string, session: string) {
  if (resourceId.startsWith("sandbox_")) return terminalPageUrl(g.projectId, g.environmentId, resourceId, session);
  const e = encodeURIComponent;
  return `/p/${e(g.projectId)}/e/${e(g.environmentId)}/services/${e(resourceId)}/terminal?session=${e(session)}${bootMode() === "mock" ? "&mock=1" : ""}`;
}

export async function claimGuest(qc: QueryClient, g: TerminalGuestView) {
  const ok = await confirm({
    title: `Take over ${theirs(g)} terminal?`,
    body: `It opens in a new tab with everything that is on its screen, and goes on as your own shell, without the guest's time limit. ${them(g)} is disconnected for good and told that you took over.`,
    confirmLabel: "Take over",
  });
  if (!ok) return;
  // Opened before the request, while the click still allows it: browsers block a tab that comes later.
  const tab = window.open("about:blank", "_blank");
  try {
    const c = await termShareApi.claim(g.id);
    const url = pageOf(g, c.resourceId, c.sessionId);
    if (tab) {
      tab.opener = null;
      tab.location.replace(url);
      toast({ tone: "success", title: "The terminal is yours", description: `${them(g)} was disconnected. It is open in a new tab.` });
    } else {
      toast({ tone: "success", title: "The terminal is yours", description: "The browser blocked the new tab. The shell keeps running for a while and waits for you.", duration: Infinity, action: { label: "Open it", onClick: () => void window.open(url, "_blank", "noopener") } });
    }
  } catch (e) {
    tab?.close();
    toast({ tone: "danger", title: "Couldn't take over the terminal", description: errText(e) });
  }
  refresh(qc, g.environmentId);
}
