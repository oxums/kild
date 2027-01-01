// "Use the build cache" in a service's Build settings (D481): the switch, what
// its cache is right now, and Clear. The switch shows what counts for the
// service; back at what it would have anyway, it follows its environment again.
// For a builder on somebody else's machines it says whose cache that is.
import { Eraser, HardDrive } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { elsewhere } from "@/buildlimits/logic";
import { ago, bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { SettingLink } from "@/settings/SettingLink";
import { Button } from "@/ui/button";
import { FieldTitle } from "@/ui/input";
import { Switch } from "@/ui/switch";
import { Tip } from "@/ui/tooltip";
import { layersApi } from "./layers/api";
import { lk, useLayersLive } from "./layers/queries";
import { clearServiceCache, shareServiceCache } from "./service";

export function BuildCacheField({ id, value, onChange, readOnly, label, hint, builder, resourceId, name }: { id: string; value: unknown; onChange(v: string): void; readOnly?: boolean; label: ReactNode; hint?: ReactNode; builder?: unknown; resourceId?: string; name: string }) {
  useLayersLive(); // a build fills it while this is open
  const c = useQuery({ queryKey: lk.service(resourceId ?? ""), queryFn: () => layersApi.service(resourceId!), enabled: !!resourceId, staleTime: 5000 }).data;
  const share = async () => {
    const button = document.activeElement;
    // The button goes with its line: the keyboard stays in this field.
    if ((await shareServiceCache(resourceId!, name)) && document.activeElement === button) document.getElementById(id)?.focus({ preventScroll: true });
  };
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const forge = elsewhere(builder);
  if (forge)
    return (
      <div className="flex min-h-7 items-center gap-2 text-xs text-fg-subtle">
        <HardDrive size={13} aria-hidden className="shrink-0" />
        {forge} builds on its own machines, with its own cache
      </div>
    );
  const inherited = c?.default ?? true;
  const own = value === "on" || value === "off";
  const on = own ? value === "on" : inherited;
  const used = c && !c.noBuild ? c : undefined; // never built here as it is now: nothing to say or clear
  const line = !on ? (
    own ? "Every build starts from nothing and leaves nothing" : <>Off here by <SettingLink k="deploy.build.cache" /></>
  ) : used?.own && !used.own.built ? (
    used.own.cleared ? "Cleared. The next build starts from nothing" : "The next build starts from nothing"
  ) : used?.bytes ? (
    `${bytes(used.bytes)} on this server`
  ) : (
    "Builds take over what the last ones made"
  );
  return (
    <div className="flex flex-col pb-1">
      <div className="flex min-h-10 items-start gap-3 py-1.5">
        <Switch id={id} checked={on} disabled={readOnly} aria-describedby={`${id}-line`} onCheckedChange={(v) => onChange(v === inherited ? "default" : v ? "on" : "off")} className="mt-px" />
        <div className="min-w-0 flex-1">
          <FieldTitle label={label} hint={hint} htmlFor={id} className="block text-[13px] leading-[18px] text-fg" />
          <div id={`${id}-line`} className="min-h-4 text-2xs leading-4 text-pretty text-fg-subtle">
            {line}
          </div>
        </div>
        {used && (
          <Tip content={used.mayDeploy ? undefined : "You need the Deploy right on this project"}>
            <span>
              <Button size="xs" icon={Eraser} disabled={!used.mayDeploy} onClick={() => clearServiceCache(resourceId!, name)}>
                Clear…
              </Button>
            </span>
          </Tip>
        )}
      </div>
      <AnimatePresence initial={false}>
        {on && used?.own && (
          <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={reduce ? { duration: 0 } : spring} className="overflow-hidden">
            <div className="mb-1 flex min-h-7 items-center gap-2 pl-[42px] text-2xs text-fg-subtle">
              <span className="min-w-0 flex-1 text-pretty">Its own cache since {ago(used.own.since)}. It shares nothing, which costs time and space.</span>
              <Tip content={used.mayDeploy ? "Its next build may take what others made, and what was ignored if it is still there" : "You need the Deploy right on this project"}>
                <span>
                  <Button size="xs" variant="ghost" disabled={!used.mayDeploy} onClick={share}>
                    Share again
                  </Button>
                </span>
              </Tip>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
