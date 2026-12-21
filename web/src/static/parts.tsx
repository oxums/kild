// Small pieces shared by the static site screens.
import { ExternalLink, Info } from "lucide-react";
import { copy } from "@/backups/ops";
import { IconButton } from "@/ui/button";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { settingNode } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { SpinnerClassic, SpinnerFill } from "@/ui/spinners";
import { useStaticSite, type ServeStatus } from "./api";
import { openPreview } from "./ops";
import { useStaticSetting } from "./settings";

/** Now, refreshed every ui.static.time_refresh, for relative times without impure renders (one interval per tab). */
export function useNow(): number {
  const tick = useStaticSetting("ui.static.time_refresh");
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), tick);
    return () => clearInterval(t);
  }, [tick]);
  return now;
}

/** True once `on` has held for ui.feedback.spinner_delay (the fill spinner's rule: only for waits over 300 ms). */
export function useDelayed(on: boolean): boolean {
  const delay = useSetting("ui.feedback.spinner_delay");
  const [shown, setShown] = useState(false);
  useEffect(() => {
    if (!on) return;
    const t = setTimeout(() => setShown(true), delay);
    return () => {
      clearTimeout(t);
      setShown(false);
    };
  }, [on, delay]);
  return on && shown;
}

/** Building: the classic spinner at once. Waiting on the network (queued, deploying, uploading): fill, only past the delay. A fixed box, so nothing moves. */
export function StateSpinner({ kind, size = 13, className }: { kind: "build" | "network"; size?: number; className?: string }) {
  const late = useDelayed(kind === "network");
  return (
    <span className={cn("grid shrink-0 place-items-center", className)} style={{ width: size, height: size }} aria-hidden>
      {kind === "build" ? <SpinnerClassic size={size} /> : late ? <SpinnerFill size={size} /> : null}
    </span>
  );
}

/** kild static-serve isn't answering: a calm note with its reason (it says what, why and how to fix it). */
export function ServeBanner({ serve }: { serve: ServeStatus | undefined }) {
  const spring = useSpring("snappy");
  const down = !!serve && !serve.running;
  return (
    <AnimatePresence initial={false}>
      {down && (
        <motion.div key="serve" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
          <output className="mb-3 flex gap-2 rounded-md bg-warning/[0.07] px-3 py-2 text-xs text-fg-muted shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-warning)_25%,transparent)]">
            <Info size={13} className="mt-px shrink-0 text-warning" aria-hidden />
            <span className="min-w-0 text-pretty">
              <span className="font-medium text-fg">Sites aren't being served right now.</span> {settingNode(serve.reason || "kild static-serve is not running. Check the server's logs: journalctl -u kild.")}
            </span>
          </output>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/** The green dot of the live deployment, softly pulsing (still with reduced motion). */
export function LiveDot({ className }: { className?: string }) {
  return (
    <span aria-hidden className={cn("relative inline-grid size-2 shrink-0 place-items-center", className)}>
      <span className="absolute inset-0 rounded-full bg-live/40 motion-safe:animate-ping motion-safe:[animation-duration:2.4s]" />
      <span className="relative size-2 rounded-full bg-live" />
    </span>
  );
}

/** The deployment sheet's Preview row for a static site's deployment (D308): its own address (click copies), open beside it. */
export function PreviewRow({ siteId, deploymentId }: { siteId: string; deploymentId: string }) {
  const url = useStaticSite(siteId).data?.deployments.find((d) => d.deploymentId === deploymentId)?.previewUrl;
  if (!url) return null;
  return (
    <>
      <dt className="text-fg-subtle">Preview</dt>
      <dd className="flex min-w-0 items-center gap-1">
        <button type="button" title="Copy the preview's URL" onClick={() => void copy(url, "the preview's URL")} className="truncate font-mono text-xs text-fg-muted hover:text-fg">
          {url.replace(/^https:\/\//, "")}
        </button>
        <IconButton label="Open preview" icon={ExternalLink} size="icon-sm" className="size-5 shrink-0" onClick={() => openPreview(url)} />
      </dd>
    </>
  );
}
