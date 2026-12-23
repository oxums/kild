// Components › Drop-in packages (D99): the .kpkg files in the server's drop-in
// folder. Each is verified (checksums, signature), negotiated and loaded, or
// refused with the reason and the fix. Drop a .kpkg anywhere on the section,
// or use Add package…; Rescan picks up files copied in by hand. Remove asks
// first and is refused while instances still run the package.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { AnimatePresence, motion } from "motion/react";
import { Copy, Cpu, Ellipsis, FileUp, FolderOpen, Package, RefreshCw, Replace, Trash2 } from "lucide-react";
import { useRef, useState, type DragEvent } from "react";
import { ApiError } from "@/api/api";
import { qk } from "@/api/queries";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { packagesApi, packagesKey, type ComponentPackage } from "./api";
import { SandboxChip } from "./SandboxChip";
import { TierBadge } from "./TierBadge";

export function PackagesSection() {
  const qc = useQueryClient();
  const { data, isPending, error, refetch } = useQuery({ queryKey: packagesKey, queryFn: () => packagesApi.list() });
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const input = useRef<HTMLInputElement>(null);
  const replaceTarget = useRef<string | null>(null);
  const [over, setOver] = useState(false);
  const depth = useRef(0);

  const refresh = () => {
    void qc.invalidateQueries({ queryKey: packagesKey });
    void qc.invalidateQueries({ queryKey: qk.components });
  };

  const upload = async (f: File, replace = false, name = f.name): Promise<void> => {
    try {
      const p = await packagesApi.upload(f, replace, name);
      if (p.state === "loaded") toast({ title: `${p.id} is ready`, description: `Loaded from ${p.file}. Add an instance with Components › Add.`, tone: "success" });
      else toast({ title: `${p.file} was refused`, description: p.error, tone: "danger", duration: Infinity });
    } catch (e) {
      if (e instanceof ApiError && e.status === 409 && !replace && (await confirm({ title: `Replace ${name}?`, body: "A package with this file name is already in the drop-in folder. Its instances pick up the new version at their next restart.", confirmLabel: "Replace" })))
        return upload(f, true, name);
      toast({ title: `Couldn't add ${name}`, description: errorText(e), tone: "danger" });
    } finally {
      refresh();
    }
  };
  // Replace… stores the picked file under the old name, so the new version takes its place.
  const uploadAll = (files: FileList | File[], replacing = replaceTarget.current) =>
    Promise.all([...files].map((f, i) => (replacing && i === 0 ? upload(f, true, replacing) : upload(f))));

  const remove = async (p: ComponentPackage) => {
    const ok = await confirm({
      title: `Remove ${p.id || p.file}?`,
      body: `Deletes ${p.file} from the drop-in folder and unregisters its component. Copy the file back (or upload it) to undo.`,
      confirmLabel: "Remove",
      danger: true,
    });
    if (!ok) return;
    try {
      await packagesApi.remove(p.file);
      toast({ title: `Removed ${p.file}`, tone: "success" });
    } catch (e) {
      toast({ title: `Couldn't remove ${p.file}`, description: errorText(e), tone: "danger" });
    }
    refresh();
  };
  const pick = (replacing?: string) => {
    replaceTarget.current = replacing ?? null;
    input.current?.click();
  };
  const rescan = async () => {
    try {
      qc.setQueryData(packagesKey, await packagesApi.rescan());
      void qc.invalidateQueries({ queryKey: qk.components });
    } catch (e) {
      toast({ title: "Couldn't rescan the drop-in folder", description: errorText(e), tone: "danger" });
    }
  };

  const hasFiles = (e: DragEvent) => [...e.dataTransfer.types].includes("Files");
  const items = data?.items ?? [];

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- a drop target; Add package… does the same
    <section
      className="relative flex flex-col gap-3"
      onDragEnter={(e) => hasFiles(e) && (depth.current++, setOver(true))}
      onDragLeave={() => --depth.current <= 0 && ((depth.current = 0), setOver(false))}
      onDragOver={(e) => hasFiles(e) && e.preventDefault()}
      onDrop={(e) => {
        if (!hasFiles(e)) return;
        e.preventDefault();
        depth.current = 0;
        setOver(false);
        void uploadAll(e.dataTransfer.files, null);
      }}
    >
      <header className="flex items-end justify-between gap-4">
        <div className="min-w-0">
          <h2 className="text-[15px] font-semibold">Drop-in packages</h2>
          <p className="text-[13px] text-fg-muted">
            Components from outside this build. Drop a <span className="font-mono text-[12px]">.kpkg</span> here, or copy it into the folder and rescan.
          </p>
          {data && (
            <div className="mt-1.5 flex flex-wrap items-center gap-1.5 text-[11px] text-fg-subtle">
              <Tip content="Copy the folder path">
                <button type="button" onClick={() => void copy(data.dir, "folder path")} className="inline-flex items-center gap-1 rounded-full bg-tint/[0.05] px-2 py-0.5 font-mono transition-colors hover:text-fg">
                  <FolderOpen size={11} aria-hidden /> {data.dir}
                </button>
              </Tip>
              <Tip content={data.allowUnsigned ? "component.packages.allow_unsigned is on: unsigned packages load as Community tier." : "Only packages signed by Kild or by a key in component.packages.trusted_keys load."}>
                <span className={cn("rounded-full px-2 py-0.5", data.allowUnsigned ? "bg-warning/12 text-warning" : "bg-tint/[0.05]")}>{data.allowUnsigned ? "Unsigned allowed" : "Signed only"}</span>
              </Tip>
              <span className="rounded-full bg-tint/[0.05] px-2 py-0.5">
                {data.trustedKeys} trusted {data.trustedKeys === 1 ? "key" : "keys"}
              </span>
              <span className="rounded-full bg-tint/[0.05] px-2 py-0.5 font-mono">{data.platform}</span>
            </div>
          )}
        </div>
        <div className="flex shrink-0 items-center gap-2">
          <Tip content="Verify and load new or changed files in the drop-in folder">
            <Button size="md" icon={RefreshCw} onClick={rescan}>
              Rescan
            </Button>
          </Tip>
          <Button size="md" icon={FileUp} onClick={() => pick()}>
            Add package…
          </Button>
          <input
            ref={input}
            type="file"
            accept=".kpkg,application/octet-stream"
            multiple
            hidden
            onChange={(e) => {
              const files = e.currentTarget.files;
              if (files?.length) void uploadAll([...files]);
              e.currentTarget.value = "";
            }}
          />
        </div>
      </header>

      <div className="relative">
        {isPending ? (
          <Skeleton className="h-[60px] rounded-lg" />
        ) : error ? (
          <div className="flex items-center justify-between gap-3 rounded-lg bg-surface p-3.5 text-[13px] text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
            <span>Couldn't load the packages: {errorText(error)}</span>
            <Button size="sm" icon={RefreshCw} onClick={() => refetch()}>
              Try again
            </Button>
          </div>
        ) : items.length === 0 ? (
          <div className="flex items-center gap-3 rounded-lg border border-dashed border-line-strong p-4 text-[13px] text-fg-muted">
            <Package size={18} className="shrink-0 text-fg-subtle" aria-hidden />
            <span>
              No packages yet. Build one with <span className="font-mono text-[12px] text-fg">kild components pack &lt;folder&gt;</span> and drop the file here.
            </span>
          </div>
        ) : (
          <ul className="flex flex-col gap-2">
            <AnimatePresence initial={false}>
              {items.map((p) => (
                <motion.li
                  key={p.file}
                  layout={!reduce}
                  initial={{ opacity: 0, scale: 0.97 }}
                  animate={{ opacity: 1, scale: 1 }}
                  exit={{ opacity: 0, scale: 0.97 }}
                  transition={spring}
                >
                  <PackageRow p={p} onRemove={() => void remove(p)} onReplace={() => pick(p.file)} />
                </motion.li>
              ))}
            </AnimatePresence>
          </ul>
        )}
        <AnimatePresence>
          {over && (
            <motion.div
              key="drop"
              initial={{ opacity: 0, scale: 0.98 }}
              animate={{ opacity: 1, scale: 1 }}
              exit={{ opacity: 0, scale: 0.98 }}
              transition={spring}
              className="pointer-events-none absolute -inset-1.5 grid place-items-center rounded-xl border-2 border-dashed border-accent bg-accent/8 text-[13px] font-medium text-accent backdrop-blur-[2px]"
            >
              <span className="inline-flex items-center gap-2">
                <FileUp size={15} aria-hidden /> Drop to verify and load
              </span>
            </motion.div>
          )}
        </AnimatePresence>
      </div>
    </section>
  );
}

const stateDot: Record<ComponentPackage["state"], string> = { loaded: "bg-live", rejected: "bg-crashed", missing: "bg-warning" };
const stateLabel: Record<ComponentPackage["state"], string> = { loaded: "Loaded", rejected: "Refused", missing: "File missing" };

function PackageRow({ p, onRemove, onReplace }: { p: ComponentPackage; onRemove(): void; onReplace(): void }) {
  const entries = (): MenuEntry[] => [
    { kind: "item", label: "Replace with a new version…", icon: Replace, onSelect: onReplace },
    { kind: "item", label: "Copy file name", icon: Copy, onSelect: () => void copy(p.file, "file name") },
    { kind: "item", label: "Copy SHA-256", icon: Copy, onSelect: () => void copy(p.sha256, "SHA-256") },
    ...(p.id ? [{ kind: "item", label: "Copy component id", icon: Copy, onSelect: () => void copy(p.id!, "component id") } as const] : []),
    { kind: "separator" },
    {
      kind: "item",
      label: "Remove…",
      icon: Trash2,
      danger: true,
      disabled: p.instances > 0 && `${p.instances} ${p.instances === 1 ? "instance runs" : "instances run"} it: delete ${p.instances === 1 ? "it" : "them"} first`,
      onSelect: onRemove,
    },
  ];
  const menu = useContextMenu(entries);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- every entry is also in the More menu
    <div onContextMenu={menu} className="flex flex-col gap-1.5 rounded-lg bg-surface p-3.5 shadow-[0_0_0_1px_var(--color-line)] transition-shadow duration-150 hover:shadow-[0_0_0_1px_var(--color-line-strong)]">
      <div className="flex items-center gap-2">
        <Tip content={stateLabel[p.state]}>
          <span className={cn("size-1.5 shrink-0 rounded-full", stateDot[p.state])} aria-label={stateLabel[p.state]} />
        </Tip>
        <span className="min-w-0 truncate text-[14px] font-medium">{p.id || p.file}</span>
        {p.version && <span className="rounded-full bg-tint/[0.05] px-1.5 font-mono text-[11px] text-fg-subtle">v{p.version}</span>}
        <TierBadge tier={p.tier} pkg={p} />
        <SandboxChip sandbox={p.sandbox} />
        {p.mode === "native" && (
          <Tip content="A native library (.so/.dll/.dylib) that runs in its own kild-shim process, so a crash in it never reaches Kild.">
            <span className="inline-flex h-5 items-center gap-1 rounded-full bg-tint/[0.06] px-1.5 text-[10.5px] font-medium text-fg-muted">
              <Cpu size={11} aria-hidden /> native
            </span>
          </Tip>
        )}
        <span className="flex-1" />
        {p.state !== "rejected" && (
          <span className="text-[11px] whitespace-nowrap text-fg-subtle">{p.instances === 0 ? "no instances" : p.instances === 1 ? "1 instance" : `${p.instances} instances`}</span>
        )}
        <DropdownMenu align="end" trigger={<IconButton label={`More actions for ${p.file}`} icon={Ellipsis} size="icon-sm" variant="ghost" />} entries={entries()} />
      </div>
      <div className="flex flex-wrap items-center gap-x-2 font-mono text-[11px] text-fg-subtle">
        <span>{p.file}</span>
        <span>·</span>
        <span>{bytes(p.size, 1)}</span>
        {p.kind && (
          <>
            <span>·</span>
            <span>{p.kind}</span>
          </>
        )}
        {!!p.platforms?.length && (
          <>
            <span>·</span>
            {p.mode === "wasm" ? <span className="font-sans">any platform</span> : <span className={cn(!p.platforms.includes(p.platform) && "text-crashed")}>{p.platforms.join(", ")}</span>}
          </>
        )}
        <span>·</span>
        <span className="font-sans">checked {ago(p.checkedAt)}</span>
      </div>
      {p.error && <p className="rounded-md bg-crashed/8 px-2.5 py-2 text-[12.5px] leading-relaxed text-fg select-text">{p.error}</p>}
      {p.description && !p.error && <p className="text-[12.5px] text-fg-muted">{p.description}</p>}
    </div>
  );
}
