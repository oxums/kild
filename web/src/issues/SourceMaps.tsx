// The source maps of a deployment, as a tab of its sheet (D384): which ones
// Kild has, why some are missing, and more by drop. Only names and sizes: the
// files hold the source code, and nobody gets them back.
import { FileCode2, FileUp, Upload } from "lucide-react";
import { useQuery } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState, type DragEvent } from "react";
import { ApiError } from "@/api/api";
import { envQuery } from "@/api/queries";
import type { Deployment, ResourceKind } from "@/api/types";
import { Problem } from "@/data/parts";
import { DocsLink } from "@/forms/widgets/common";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { closeDeployment, getPanel } from "@/panel/panel-store";
import { SettingText } from "@/settings/SettingLink";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerFill } from "@/ui/spinners";
import { useSetting } from "@/settings/store";
import { droppedMaps, sendMaps, useUpload } from "./map-upload";
import { copy } from "./ops";
import { HELP, Note } from "./parts";
import { useErrorsKey, useIssuesLive, useSourceMaps } from "./queries";
import { isMapFile, mapPath } from "./sdk";
import { openSdk } from "./sdk-store";

const useProjectId = (envId: string) => useQuery({ ...envQuery(envId), select: (v) => v.environment.projectId }).data;
const hasScripts = (kind: ResourceKind | undefined) => kind === "service" || kind === "static" || kind === "function";

/** Whether the service takes errors from SDKs: without them nobody needs source maps. */
export function useMapsTab(d: Deployment, kind: ResourceKind | undefined): boolean {
  const projectId = useProjectId(d.environmentId);
  const on = useErrorsKey(projectId, d.resourceId, hasScripts(kind)).data?.enabled;
  return !!on;
}

const hasFiles = (e: DragEvent) => e.dataTransfer.types.includes("Files");
/** Kild reads the source maps of what goes live, and of nothing before it. */
const PAST = new Set(["removed", "failed", "crashed", "skipped", "cancelled", "draining"]);

export function SourceMaps({ d }: { d: Deployment }) {
  const projectId = useProjectId(d.environmentId);
  useIssuesLive(projectId);
  const q = useSourceMaps(projectId, d.id);
  const key = useErrorsKey(projectId, d.resourceId).data;
  const [over, setOver] = useState(0);
  const [all, setAll] = useState(false);
  const most = useSetting("ui.issues.maps");
  const up = useUpload(d.id);
  const pick = useRef<HTMLInputElement>(null);
  const spring = useSpring("bouncy");
  const v = q.data;
  const may = key?.canEdit !== false;

  const button = may && (
    <Button size="sm" icon={up?.busy ? undefined : Upload} disabled={up?.busy} onClick={() => pick.current?.click()}>
      {up?.busy ? (
        <span className="tabular inline-flex items-center gap-1.5">
          <SpinnerFill size={12} /> {up.of ? `${up.done} of ${up.of}` : "Reading…"}
        </span>
      ) : (
        "Upload…"
      )}
    </Button>
  );
  const turnOn = () => {
    closeDeployment();
    getPanel()?.setTab("errors");
    openSdk({ envId: d.environmentId, serviceId: d.resourceId });
  };

  return (
    <div
      className="relative flex min-h-60 flex-col gap-2"
      onDragEnter={(e) => may && hasFiles(e) && setOver((n) => n + 1)}
      onDragLeave={(e) => may && hasFiles(e) && setOver((n) => Math.max(0, n - 1))}
      onDragOver={(e) => {
        if (!may || !hasFiles(e)) return;
        e.preventDefault();
        e.dataTransfer.dropEffect = "copy";
      }}
      onDrop={(e) => {
        if (!may || !hasFiles(e)) return;
        e.preventDefault();
        setOver(0);
        void sendMaps(projectId, d.id, droppedMaps(e.dataTransfer));
      }}
    >
      <input
        ref={pick}
        type="file"
        accept=".map"
        multiple
        hidden
        aria-label="Source maps"
        onChange={(e) => {
          const files = [...(e.target.files ?? [])].filter((f) => isMapFile(f.name));
          e.target.value = "";
          void sendMaps(projectId, d.id, files.map((file) => ({ path: mapPath("", file.name), file })));
        }}
      />
      {up?.failed && <Problem error={up.failed.error instanceof ApiError ? new ApiError(up.failed.error.status, `${up.failed.what}: ${up.failed.error.message}`, up.failed.error.detail, up.failed.error.code) : up.failed.error} />}
      {q.isError && !v ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : !v ? (
        <div className="flex flex-col gap-1" aria-busy aria-label="Loading the source maps">
          {[0, 1, 2, 3].map((k) => (
            <Skeleton key={k} className="h-8" />
          ))}
        </div>
      ) : (
        <>
          {v.note && (
            <Note tone="warn">
              <SettingText text={v.note} scope={projectId && `project:${projectId}`} /> <DocsLink href={HELP.noMap}>What to do</DocsLink>
            </Note>
          )}
          {v.items.length ? (
            <>
              <div className="flex h-7 items-center gap-2 text-xs text-fg-muted">
                <span className="tabular min-w-0 flex-1 truncate">
                  {v.items.length} {v.items.length === 1 ? "file" : "files"}, {bytes(v.items.reduce((n, m) => n + m.bytes, 0), 1)}
                </span>
                {button}
              </div>
              <ul className="overflow-hidden rounded-md shadow-[0_0_0_1px_var(--color-line)]">
                {(all ? v.items : v.items.slice(0, most)).map((m) => (
                  // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: a path can be selected and copied
                  <li
                    key={m.path}
                    className="flex h-8 items-center gap-2 border-line px-2.5 text-xs not-first:border-t"
                    onContextMenu={(e) =>
                      openContextMenu(e, [
                        { kind: "item", label: "Copy path", onSelect: () => void copy(m.path, "the path") },
                        ...(m.debugId ? [{ kind: "item" as const, label: "Copy debug id", onSelect: () => void copy(m.debugId!, "the debug id") }] : []),
                      ])
                    }
                  >
                    <FileCode2 size={13} aria-hidden className="shrink-0 text-fg-subtle" />
                    <span className="min-w-0 flex-1 truncate font-mono text-2xs text-fg" title={m.path}>
                      {m.path}
                    </span>
                    <span className="tabular shrink-0 text-2xs text-fg-subtle">{bytes(m.bytes, 1)}</span>
                  </li>
                ))}
              </ul>
              {!all && v.items.length > most && (
                <Button size="xs" variant="ghost" className="self-start" onClick={() => setAll(true)}>
                  Show all {v.items.length}
                </Button>
              )}
            </>
          ) : key && !key.enabled ? (
            <EmptyState
              icon={FileCode2}
              title="Not in use"
              body="Kild keeps source maps once the service takes errors from an SDK."
              action={
                <Button size="sm" onClick={turnOn}>
                  Errors from SDKs…
                </Button>
              }
            />
          ) : v.read ? (
            <EmptyState icon={FileCode2} title="No source maps" body={<>Turn them on in your build, or drop its folder here. <DocsLink href={HELP.maps}>How</DocsLink></>} action={button} />
          ) : PAST.has(d.state) ? (
            <EmptyState icon={FileCode2} title="No source maps" body="Kild reads them when a deployment goes live. You can drop them here, too." action={button} />
          ) : (
            <EmptyState icon={FileCode2} title="Not read yet" body="Kild reads them once this deployment is live. You can drop them here, too." action={button} />
          )}
        </>
      )}
      <AnimatePresence>
        {over > 0 && (
          <motion.div initial={{ opacity: 0, scale: 0.97 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.98, transition: { duration: 0.12 } }} transition={spring} className="pointer-events-none absolute inset-0 z-10 grid place-items-center rounded-md border border-dashed border-accent/60 bg-canvas/85 backdrop-blur-sm">
            <div className="flex flex-col items-center gap-2 text-center">
              <FileUp size={22} className="text-accent" aria-hidden />
              <p className="text-sm font-medium text-fg">Drop to upload</p>
              <p className="text-2xs text-fg-subtle">.js.map files, or your build's folder</p>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
