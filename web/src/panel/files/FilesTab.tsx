// The service's "Files" tab (17-adopted-features.md "File mounts", D24, D46):
// its storage in one place. First the attached volumes (name, mount path, a
// used/size bar; a click opens the volume's panel, right-click its menu, plus
// "Attach volume"), then one list of mounted files: own files and shared files
// mounted here are the same row (a "Shared" badge, who else mounts it in the
// tooltip), same click (the file panel), same menu (Make shared / Unshare
// among the rest). Shared files not mounted here are offered by "Mount a file"
// (source Shared), which can also make a new one. Desktop files dropped on the
// tab are mounted at /config/<name>. Browse shows the live filesystem.
import { useQuery } from "@tanstack/react-query";
import { FilePlus, HardDrive, Plus, Trash2, Upload } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { lazy, Suspense, useRef, useState } from "react";
import { envQuery, useVariables } from "@/api/queries";
import type { EnvironmentView, FileSource, FileView, Resource, Volume } from "@/api/types";
import { usageLine, volumeUsage } from "@/canvas/attach";
import { canvasHandle } from "@/canvas/handle";
import { volumeMenu } from "@/canvas/menus";
import { attachVolume, cannotAttach, volumeLimit } from "@/canvas/ops";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { useOnSignal } from "@/panel/panel-store";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { Field, Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { fileSizeLabel } from "./FileTab";
import { sharedNameError, sharedTip, unmountedShared } from "./logic";
import { fileMenu } from "./menus";
import { cannotMount, deleteShared, fileDir, fileLimit, freeFilePath, mountFile, mountUpload, openFile, pathProblem, sharedFiles, stageShared } from "./ops";
import { DropArea, FileIcon } from "./parts";
import { requestFileFocus, takeCompose } from "./store";
import { NodeTag } from "@/nodes/parts";
import { nodeName } from "@/nodes/placement-logic";
import { useVolumePlace } from "@/nodes/placement-queries";

// The live file browser (src/files, D26), loaded when Browse is first picked.
const FileBrowser = lazy(() => import("@/files/FileBrowser").then((m) => ({ default: m.FileBrowser })));

const sources: { value: FileSource; label: string }[] = [
  { value: "text", label: "Text" },
  { value: "upload", label: "Upload" },
  { value: "variable", label: "Variable" },
  { value: "shared", label: "Shared" },
];

const rowClass =
  "flex h-11 w-full items-center gap-3 rounded-md bg-surface px-3 text-left shadow-[0_0_0_1px_var(--color-line)] transition-[background-color,scale] duration-150 ease-out hover:bg-surface-2 active:scale-[0.99]";

export function FilesTab({ envId, resource }: { envId: string; resource: Resource }) {
  const files = resource.files ?? [];
  const spring = useSpring("bouncy");
  const snappy = useSpring("snappy");
  const [compose, setCompose] = useState<FileSource | null>(() => takeCompose(resource.id) ?? null);
  useOnSignal("files.compose", () => setCompose(takeCompose(resource.id) ?? compose ?? "text"));
  const env = useQuery(envQuery(envId)).data; // limits and this service as they change
  const no = cannotMount(envId, resource.id, env);
  // Mounts: the volumes and files Kild mounts (staged). Browse: the running service's filesystem (live).
  const [view, setView] = useState<"mounts" | "browse">("mounts");
  const switcher = (
    <Segmented
      size="sm"
      aria-label="Files view"
      value={view}
      onChange={setView}
      items={[
        { value: "mounts", label: "Mounts", title: "Volumes and files Kild mounts into the service (staged, survive deploys)" },
        { value: "browse", label: "Browse", title: "The running service's filesystem, live" },
      ]}
    />
  );
  if (view === "browse")
    return (
      <div className="flex h-[min(680px,calc(100vh-200px))] flex-col gap-3">
        {switcher}
        <Suspense fallback={null}>
          <FileBrowser resourceId={resource.id} label={resource.name} className="flex-1" />
        </Suspense>
      </div>
    );

  return (
    <DropArea label={`Drop to mount in ${resource.name}`} onFiles={(fs) => void fs.reduce((p, f) => p.then(() => mountUpload(envId, resource.id, f)), Promise.resolve<unknown>(undefined))} className="flex min-h-full flex-col gap-5">
      {switcher}
      <VolumesSection envId={envId} resource={resource} />
      <section className="flex flex-col gap-2">
        <div className="flex h-7 items-center justify-between">
          <h3 className="text-xs font-medium text-fg-muted">
            Files <span className="font-mono text-fg-subtle tabular">{files.length}/{fileLimit(envId, env)}</span>
          </h3>
          <Tip content={no || undefined}>
            <span>
              <Button size="sm" variant={compose ? "ghost" : "secondary"} icon={FilePlus} disabled={!!no} onClick={() => setCompose(compose ? null : "text")}>
                {compose ? "Close" : "Mount a file"}
              </Button>
            </span>
          </Tip>
        </div>
        <AnimatePresence initial={false}>
          {compose && !no && (
            <motion.div key="compose" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={snappy} className="overflow-hidden">
              <Composer envId={envId} resource={resource} source={compose} onSource={setCompose} onDone={() => setCompose(null)} />
            </motion.div>
          )}
        </AnimatePresence>
        {files.length ? (
          <ul className="flex flex-col gap-1">
            <AnimatePresence initial={false}>
              {files.map((f) => (
                <motion.li key={f.id} layout="position" initial={{ opacity: 0, scale: 0.97 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.97, transition: { duration: 0.12 } }} transition={spring}>
                  <FileRow envId={envId} serviceId={resource.id} file={f} />
                </motion.li>
              ))}
            </AnimatePresence>
          </ul>
        ) : (
          <EmptyState
            icon={FilePlus}
            title="No files mounted"
            body="Mount config files such as nginx.conf or a certificate at any path. Type them here, upload them, mount a shared file, or drop them on this tab or the service's card."
          />
        )}
      </section>
    </DropArea>
  );
}

function Badge({ children, tone = "neutral" }: { children: string; tone?: "neutral" | "accent" }) {
  return (
    <span className={`max-w-24 shrink-0 truncate rounded-full px-1.5 font-mono text-2xs leading-4 ${tone === "accent" ? "bg-accent/14 text-accent" : "bg-tint/[0.06] text-fg-muted"}`}>{children}</span>
  );
}

/** One mounted file, own or shared: the same row, click and menu for both. A shared one names who else mounts it in its tooltip. */
function FileRow({ envId, serviceId, file: f }: { envId: string; serviceId: string; file: FileView }) {
  const others =
    useQuery({
      ...envQuery(envId),
      select: (v: EnvironmentView) => {
        const ids = v.sharedFiles?.find((s) => s.name === f.shared)?.mountedBy ?? [];
        return ids.filter((id) => id !== serviceId).map((id) => v.resources.find((r) => r.id === id)?.name ?? "a deleted service").join("\u0000");
      },
      enabled: f.source === "shared",
    }).data ?? "";
  const row = (
    <button type="button" onClick={() => openFile(f.id)} onContextMenu={(e) => openContextMenu(e, fileMenu(f.id))} className={rowClass}>
      <FileIcon file={f} className="shrink-0 text-fg-subtle" />
      <span className="min-w-0 flex-1">
        <span className="block truncate text-sm text-fg">{f.name}</span>
        <span className="block truncate font-mono text-2xs text-fg-subtle">{f.path}</span>
      </span>
      {f.source === "shared" && <Badge tone="accent">Shared</Badge>}
      {f.source === "variable" && <Badge>{f.variable ?? "variable"}</Badge>}
      {f.template && <Badge>template</Badge>}
      <span className="w-14 shrink-0 text-right font-mono text-2xs text-fg-subtle tabular">{fileSizeLabel(f)}</span>
    </button>
  );
  if (f.source !== "shared" || !f.shared) return row;
  return <Tip content={sharedTip(f.shared, others ? others.split("\u0000") : [])}>{row}</Tip>;
}

/** The service's attached volumes in mount order, and "Attach volume" (an unattached one, or a new one). */
function VolumesSection({ envId, resource }: { envId: string; resource: Resource }) {
  const spring = useSpring("bouncy");
  const groups = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => v.sizeGroups }).data;
  // Unattached volumes of the environment (canvas cards of kind volume), what Attach offers.
  const free =
    useQuery({
      ...envQuery(envId),
      select: (v: EnvironmentView) =>
        v.resources
          .filter((r) => r.kind === "volume")
          .map((r) => ({ id: r.id, name: r.name, sizeBytes: r.sizeBytes ?? 0 }))
          .sort((a, b) => a.name.localeCompare(b.name)),
    }).data ?? [];
  const env = useQuery(envQuery(envId)).data;
  const no = cannotAttach(envId, resource.id, env);
  const attach: MenuEntry[] = [
    ...(free.length ? [{ kind: "label", label: "Unattached" } as MenuEntry] : []),
    ...free.map((v): MenuEntry => ({ kind: "item", label: v.sizeBytes ? `${v.name} · ${bytes(v.sizeBytes)}` : v.name, icon: HardDrive, onSelect: () => void attachVolume(envId, resource.id, v.id) })),
    ...(free.length ? [{ kind: "separator" } as MenuEntry] : []),
    { kind: "item", label: "New volume…", icon: Plus, onSelect: () => canvasHandle.get()?.openAdd("volume", { attachTo: resource.id }) },
  ];
  const vols = resource.volumes;

  return (
    <section className="flex flex-col gap-2">
      <div className="flex h-7 items-center justify-between">
        <h3 className="text-xs font-medium text-fg-muted">
          Volumes <span className="font-mono text-fg-subtle tabular">{vols.length}/{volumeLimit(envId, env)}</span>
        </h3>
        {no ? (
          <Tip content={no}>
            <span>
              <Button size="sm" variant="secondary" icon={HardDrive} disabled>
                Attach volume
              </Button>
            </span>
          </Tip>
        ) : (
          <DropdownMenu
            align="end"
            entries={attach}
            trigger={
              <Button size="sm" variant="secondary" icon={HardDrive}>
                Attach volume
              </Button>
            }
          />
        )}
      </div>
      {vols.length ? (
        <ul className="flex flex-col gap-1">
          <AnimatePresence initial={false}>
            {vols.map((v) => (
              <motion.li key={v.id} layout="position" initial={{ opacity: 0, scale: 0.97 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.97, transition: { duration: 0.12 } }} transition={spring}>
                <VolumeRow envId={envId} volume={v} usage={volumeUsage(v, groups)} groupName={groups?.find((g) => g.id === v.sizeGroup)?.name} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      ) : (
        <p className="flex h-11 items-center rounded-md border border-dashed border-line px-3 text-xs text-fg-subtle">
          {no ? no : "No volumes. Attach one to keep data across deploys, e.g. a database's files or uploads."}
        </p>
      )}
    </section>
  );
}

/** One attached volume: the click opens its panel; right-click: Open, Browse, Snapshot, Resize, Change mount path, Detach… (the canvas tab's menu). */
function VolumeRow({ envId, volume: v, usage, groupName }: { envId: string; volume: Volume; usage: ReturnType<typeof volumeUsage>; groupName?: string }) {
  const spring = useSpring("bouncy");
  // In a group the numbers are the group's (measured sum); alone, only a measured volume has numbers.
  const known = usage.grouped || usage.state === "measured";
  const pct = known ? Math.round(usage.pct * 100) : 0;
  const line = usageLine(v, usage.grouped ? (groupName ?? "group") : undefined);
  const place = useVolumePlace(envId, v.id);
  return (
    <button
      type="button"
      aria-label={`Volume ${v.name}, mounted at ${v.mountPath}, ${known ? `${bytes(usage.used)} of ${bytes(usage.limit)} used${usage.grouped ? ` in ${groupName ?? "its size group"}` : ""}` : line.label}`}
      title={`${v.name} · mounted at ${v.mountPath}`}
      onClick={() => canvasHandle.get()?.openResource(v.id)}
      onContextMenu={(e) => openContextMenu(e, volumeMenu(v.id))}
      className={rowClass}
    >
      <HardDrive size={14} strokeWidth={1.8} aria-hidden className="shrink-0 text-fg-subtle" />
      <span className="min-w-0 flex-1">
        <span className="flex min-w-0 items-center gap-1.5 text-sm text-fg">
          <span className="truncate">{v.name}</span>
          <NodeTag name={place && nodeName({ node: place.node, name: place.nodeName })} />
        </span>
        <span className="block truncate font-mono text-2xs text-fg-subtle">{v.mountPath}</span>
      </span>
      {/* Fixed width and tabular digits: usage updates never move the row. */}
      <span className="flex w-32 shrink-0 flex-col gap-1">
        <span className="flex justify-end truncate font-mono text-2xs tabular">
          {known ? (
            <span className="text-fg-muted">{bytes(usage.used)}</span>
          ) : line.used === null ? (
            <Skeleton className="h-3 w-9" />
          ) : (
            <span className="text-fg-subtle">{line.used}</span>
          )}
          <span className="whitespace-pre text-fg-subtle">{known ? (usage.grouped ? ` · ${groupName ?? "group"}` : `/${bytes(usage.limit)}`) : line.rest}</span>
        </span>
        <span className="h-1 overflow-hidden rounded-full bg-surface-3" aria-hidden>
          <motion.span className={`block h-full origin-left rounded-full ${pct > 90 ? "bg-danger" : "bg-ram"}`} initial={false} animate={{ scaleX: known ? usage.pct : 0 }} transition={spring} style={{ width: "100%" }} />
        </span>
      </span>
    </button>
  );
}

/** "Mount a file": a path and a source; the new file opens in its panel. Shared: a shared file not mounted here yet, or a new one by name. */
function Composer({ envId, resource, source, onSource, onDone }: { envId: string; resource: Resource; source: FileSource; onSource(s: FileSource): void; onDone(): void }) {
  const [path, setPath] = useState<string | null>(null);
  const [pick, setPick] = useState("");
  const [fresh, setFresh] = useState("");
  const [err, setErr] = useState<string | undefined>();
  const pickRef = useRef<HTMLInputElement>(null);
  const allShared = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => v.sharedFiles }).data ?? [];
  const shared = unmountedShared(allShared, resource.files ?? []);
  const vars = useVariables(resource.id).data;
  const freshProblem = fresh ? sharedNameError(fresh, allShared.map((s) => s.name)) : undefined;
  const name = source === "variable" && pick ? pick.toLowerCase() : source === "shared" ? pick || fresh || "untitled.conf" : "untitled.conf";
  const env = useQuery(envQuery(envId)).data;
  const auto = freeFilePath(resource, name, fileDir(envId, env));
  const at = path ?? auto;
  const problem = path !== null ? pathProblem(resource, at) : undefined;
  const ready = !problem && (source === "text" || source === "upload" || (source === "shared" ? !!pick || (!!fresh && !freshProblem) : !!pick));

  const mount = async () => {
    if (!ready) return;
    if (source === "upload") return pickRef.current?.click();
    if (source === "shared" && !pick && fresh) {
      const e = await stageShared(envId, { [fresh]: { content: "" } });
      if (e) return setErr(`Couldn't create ${fresh}: ${e}`);
    }
    const id = await mountFile(envId, resource.id, source === "variable" ? { path: at, variable: pick } : source === "shared" ? { path: at, shared: pick || fresh } : { path: at, content: "" });
    if (!id) return;
    if (source === "text" || (source === "shared" && !pick)) requestFileFocus(id, "editor");
    onDone();
  };

  return (
    <div className="flex flex-col gap-3 rounded-lg bg-surface p-3.5 shadow-[0_0_0_1px_var(--color-line)]">
      <Segmented
        size="sm"
        aria-label="Content from"
        value={source}
        onChange={(s) => {
          onSource(s);
          setPick("");
          setFresh("");
          setErr(undefined);
        }}
        items={sources}
      />
      {source === "variable" && (
        <Select
          aria-label="Variable"
          placeholder={vars ? (vars.length ? "Pick a variable…" : "No variables yet: add one in Variables") : "Loading variables…"}
          value={pick || null}
          items={(vars ?? []).map((v) => ({ value: v.name, label: v.name, badge: v.sealed ? "Secret" : v.platform ? "Kild" : undefined }))}
          onChange={setPick}
          className="w-full"
        />
      )}
      {source === "shared" && (
        <div className="flex flex-col gap-2">
          <div className="flex items-center gap-2">
            <Select
              aria-label="Shared file"
              placeholder={shared.length ? "Pick a shared file…" : allShared.length ? "Every shared file is mounted here already" : "No shared files yet: name a new one below"}
              value={pick || null}
              items={shared.map((s) => ({ value: s.name, label: s.name, description: `${s.mountedBy.length ? `Mounted by ${s.mountedBy.length}` : "Not mounted anywhere"} · ${s.sealed ? "secret" : bytes(s.sizeBytes)}` }))}
              onChange={(v) => {
                setPick(v);
                setFresh("");
                setErr(undefined);
              }}
              className="min-w-0 flex-1"
            />
            <AnimatePresence initial={false}>
              {pick && (
                <motion.span key="del" initial={{ opacity: 0, scale: 0.8 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.8 }} className="shrink-0">
                  <IconButton
                    size="icon-sm"
                    label={`Delete the shared file ${pick}`}
                    icon={Trash2}
                    onClick={async () => {
                      await deleteShared(envId, pick);
                      if (!sharedFiles(envId).some((s) => s.name === pick)) setPick("");
                    }}
                  />
                </motion.span>
              )}
            </AnimatePresence>
          </div>
          <Field error={freshProblem ?? err} hint={freshProblem || err ? undefined : "Or a new, empty shared file: other services can mount it too"}>
            <Input
              aria-label="New shared file name"
              mono
              spellCheck={false}
              autoComplete="off"
              placeholder="New shared file, e.g. nginx.conf"
              value={fresh}
              aria-invalid={!!(freshProblem ?? err)}
              onChange={(e) => {
                setFresh(e.target.value.trim());
                setPick("");
                setErr(undefined);
              }}
              onKeyDown={(e) => e.key === "Enter" && void mount()}
            />
          </Field>
        </div>
      )}
      <div className="flex items-start gap-2">
        <Field className="flex-1" error={problem} hint={problem ? undefined : source === "upload" ? "Leave it to use the uploaded file's name" : "Absolute path inside the service"}>
          <Input
            aria-label="Path"
            mono
            spellCheck={false}
            autoComplete="off"
            value={at}
            aria-invalid={!!problem}
            onChange={(e) => setPath(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") void mount();
              if (e.key === "Escape") {
                e.preventDefault();
                onDone();
              }
            }}
          />
        </Field>
        <Button icon={source === "upload" ? Upload : FilePlus} disabled={!ready} onClick={mount}>
          {source === "upload" ? "Choose…" : source === "shared" && !pick && fresh ? "Create and mount" : "Mount"}
        </Button>
      </div>
      <input
        ref={pickRef}
        type="file"
        hidden
        onChange={(e) => {
          const f = e.target.files?.[0];
          e.target.value = "";
          if (!f) return;
          void mountUpload(envId, resource.id, f, path ?? undefined).then(onDone);
        }}
      />
    </div>
  );
}
