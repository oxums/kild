// Settings › Status page › Static copy (D218, D286): the page published as
// files to a static site, like Upptime's static status page
// (https://upptime.js.org/docs), so it keeps answering while this server is
// down. The site brings its custom domains (records written by Kild when the
// zone is connected, shown here to copy otherwise) and its access policy,
// which is the page's protected mode: no second sign-in.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { CircleAlert, Copy, ExternalLink, Lock, RefreshCw, Upload } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { call } from "@/imports/http";
import { writeSetting } from "@/settings/screen-write";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";

interface Site {
  id: string;
  name: string;
  projectName: string;
  environmentName: string;
  protected: boolean;
}
interface Rec {
  type: string;
  /** Relative to the zone; @ is its apex. */
  name: string;
  data: string;
}
interface Domain {
  host: string;
  ready: boolean;
  step?: string;
  mode?: "auto" | "manual" | "none" | "";
  records?: Rec[];
  message?: string;
}
export interface PublishView {
  site?: Site;
  error?: string;
  domains: Domain[];
  state: { lastSuccess?: string; lastAttempt?: string; lastError?: string; failures: number; files: number; bytes: number; running: boolean };
  pageUrl: string;
  staleAfterSeconds: number;
  choices: Site[];
  pagePublic: boolean;
}

const KEY = ["statuspage", "publish"] as const;
export const SITE_KEY = "statuspage.publish.site";

/** Old: older than stale_after, the copy itself says it may be out of date. */
export function copyAge(v: Pick<PublishView, "state" | "staleAfterSeconds">, now = Date.now()): { text: string; old: boolean } {
  if (!v.state.lastSuccess) return { text: "Not published yet", old: false };
  const age = (now - Date.parse(v.state.lastSuccess)) / 1000;
  return { text: `Published ${ago(v.state.lastSuccess, now)}`, old: age > v.staleAfterSeconds };
}

export function PublishSection() {
  const spring = useSpring("snappy");
  const qc = useQueryClient();
  const q = useQuery({ queryKey: KEY, queryFn: () => call<PublishView>("/v1/status-page/publish"), retry: false, refetchInterval: 60_000 });
  const v = q.data;
  const pick = async (id: string) => {
    await writeSetting(SITE_KEY, id);
    void qc.invalidateQueries({ queryKey: KEY });
  };
  const publish = async () => {
    try {
      qc.setQueryData(KEY, await call<PublishView>("/v1/status-page/publish", { method: "POST" }));
      toast({ tone: "success", title: "Copy published", description: "The site switched to it in one step." });
    } catch (e) {
      toast({ tone: "danger", title: "The copy was not published", description: errorText(e) });
      void qc.invalidateQueries({ queryKey: KEY });
    }
  };
  const recheck = async () => {
    qc.setQueryData(KEY, await call<PublishView>("/v1/status-page/publish?fresh=true"));
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Publish now", icon: Upload, disabled: v?.site ? false : "Pick a static site first", onSelect: () => void publish() },
    { kind: "item", label: "Check domains again", icon: RefreshCw, disabled: v?.domains.length ? false : "The site has no custom domains", onSelect: () => void recheck() },
    { kind: "item", label: "Open the copy", icon: ExternalLink, disabled: v?.state.lastSuccess ? false : "Not published yet", onSelect: () => void window.open(v!.pageUrl, "_blank", "noopener") },
    { kind: "item", label: "Copy its address", icon: Copy, disabled: v ? false : "Still loading", onSelect: () => void copy(v!.pageUrl, "the address") },
  ]);
  const age = v ? copyAge(v) : null;
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; each action is also a button
    <div onContextMenu={menu} className="flex flex-col gap-2 px-4 py-2.5">
      <div className="flex min-h-10 items-center gap-6">
        <div className="min-w-0 flex-1">
          <p className="text-[13px] text-fg">Publish to a static site</p>
          <p className="mt-0.5 text-xs text-pretty text-fg-subtle">
            A copy that stays up while this server is down, on the site's own domains. Give the site an access policy to make it private; turn the page above off to serve only the copy.
          </p>
        </div>
        {v ? (
          <Select
            className="w-56"
            aria-label="Static site"
            value={v.site?.id ?? ""}
            onChange={(id) => void pick(id)}
            items={[{ value: "", label: "No copy" }, ...v.choices.map((c) => ({ value: c.id, label: `${c.projectName} / ${c.environmentName} / ${c.name}` }))]}
          />
        ) : q.error ? (
          <span className="w-56" /> // the text beside it keeps its width
        ) : (
          <Skeleton className="h-8 w-56" />
        )}
      </div>
      {q.error && <p className="text-xs text-danger">Couldn't read the copy's state: {errorText(q.error)}</p>}
      <AnimatePresence initial={false}>
        {v && (v.site || v.error) && (
          <motion.div key="state" initial={{ opacity: 0, height: 0 }} animate={{ opacity: 1, height: "auto" }} exit={{ opacity: 0, height: 0 }} transition={spring} className="overflow-hidden">
            <div className="flex flex-col gap-2 rounded-md bg-surface-2/70 px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
              {v.error ? (
                <p className="flex items-start gap-2 text-xs text-danger">
                  <CircleAlert size={13} className="mt-px shrink-0" aria-hidden />
                  {v.error}
                </p>
              ) : (
                <>
                  <div className="flex items-center gap-3 text-xs">
                    <span className={cn("size-2 shrink-0 rounded-full", v.state.failures ? "bg-danger" : age?.old ? "bg-warning" : v.state.lastSuccess ? "bg-live" : "bg-fg-faint")} aria-hidden />
                    <span className="min-w-0 flex-1 truncate text-fg-muted">
                      {age?.text}
                      {age?.old && ", older than statuspage.publish.stale_after: it says it may be out of date"}
                      {v.state.files > 0 && ` · ${v.state.files} files`}
                    </span>
                    {v.site?.protected && (
                      <span className="flex items-center gap-1 text-fg-subtle" title="The site's access policy applies to the copy">
                        <Lock size={11} aria-hidden /> Protected
                      </span>
                    )}
                    <Button size="xs" variant="ghost" icon={Upload} onClick={publish}>
                      Publish now
                    </Button>
                  </div>
                  {v.state.failures > 0 && (
                    <p role="alert" className="text-xs text-pretty text-danger">
                      {v.state.failures} {v.state.failures === 1 ? "attempt" : "attempts in a row"} failed: {v.state.lastError} The previous copy keeps serving; Kild retries with backoff.
                    </p>
                  )}
                  {v.domains.map((d) => (
                    <DomainRow key={d.host} d={d} />
                  ))}
                  {!v.domains.length && <p className="text-xs text-fg-subtle">The site has no custom domain; add one on the site's Domains tab, and links in mail move to it once its certificate is issued.</p>}
                  <p className="truncate text-xs text-fg-subtle">
                    Links in mail and feeds go to{" "}
                    <a href={v.pageUrl} target="_blank" rel="noopener noreferrer" className="k-ring rounded-[3px] text-fg-muted transition-colors hover:text-fg">
                      {v.pageUrl.replace(/^https?:\/\//, "")}
                    </a>
                  </p>
                </>
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function DomainRow({ d }: { d: Domain }) {
  const records = d.records ?? [];
  return (
    <div className="flex flex-col gap-1 text-xs">
      <div className="flex items-center gap-2">
        <span className={cn("size-1.5 shrink-0 rounded-full", d.ready ? "bg-live" : "bg-warning")} aria-hidden />
        <span className="font-mono text-fg">{d.host}</span>
        <span className="min-w-0 flex-1 truncate text-fg-subtle">{d.ready ? "Ready" : (d.step ?? "Waiting for DNS or its certificate")}</span>
      </div>
      {!d.ready && records.length > 0 && (
        <div className="ml-3.5 flex flex-col gap-0.5">
          <span className="text-fg-subtle">{d.mode === "auto" ? "Kild writes these records." : "Add these records at your DNS provider:"}</span>
          {records.map((r) => (
            <button
              key={`${r.type}${r.name}${r.data}`}
              type="button"
              onClick={() => void copy(r.data, `the ${r.type} value`)}
              title="Copy the value"
              className="k-ring grid grid-cols-[52px_1fr_1fr] gap-2 rounded-[3px] px-1 py-0.5 text-left font-mono text-fg-muted transition-[background-color,scale] duration-150 hover:bg-tint/[0.05] active:scale-[0.99]"
            >
              <span>{r.type}</span>
              <span className="truncate">{r.name}</span>
              <span className="truncate">{r.data}</span>
            </button>
          ))}
        </div>
      )}
    </div>
  );
}
