// The file browser of a service or volume (D26, docs/17 "File browser").
// VS Code's explorer over the current folder: an editable path bar (⌘L),
// the listing as a lazy tree (@pierre/trees through ./tree/FileTree: folders
// expand in place and load on demand), sort by name / size / modified with
// folders first, filter-as-you-type (globs work, ancestors of matches stay),
// hidden files toggle, Finder selection (click, ⌘-click, Shift-click,
// Shift+arrows), Enter opens a file, Backspace goes up, F2 renames inline,
// Delete deletes (confirmed), Space previews, ⌘↓ opens a folder as the root.
// Drop files or folders to upload them in resumable chunks. Rows are
// fixed-height; skeletons hold the space while the folder loads. Each row
// says what survives a redeploy; banners say what's risky before you write.
import { useQuery } from "@tanstack/react-query";
import {
  ArrowDown,
  ArrowUp,
  ArrowUpDown,
  ChevronRight,
  Copy,
  Database,
  Download,
  Eye,
  EyeOff,
  File,
  FileArchive,
  FileBraces,
  FileCode,
  FileImage,
  FileLock,
  FileMusic,
  FilePen,
  FilePlus,
  FileText,
  FileVideoCamera,
  FolderInput,
  FolderOpen,
  FolderPlus,
  FolderUp,
  HardDrive,
  Link2,
  Lock,
  RefreshCw,
  ShieldAlert,
  Trash2,
  TriangleAlert,
  Upload,
  type LucideIcon,
} from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type DragEvent, type KeyboardEvent } from "react";
import { ApiError } from "@/api/api";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { EmptyState } from "@/ui/empty-state";
import { Input, SearchInput } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Select } from "@/ui/select";
import { SpinnerScan } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { filesFromDrop } from "@/buckets/objects/upload";
import { useQueue } from "@/buckets/uploads";
import { NameDialog } from "@/buckets/objects/dialogs";
import { files } from "./api";
import { useFileSetting } from "./config";
import { baseName, cannotEdit, cannotOpen, clean, compareEntries, crumbs, join, nameMatcher, nameProblem, parentOf, previewKind, type Sort, type SortBy } from "./logic";
import { chmodEntry, copyPath, download, makeFile, makeFolder, removeEntries, renameEntry, type Ctx } from "./ops";
import { Badge, Banner, ChmodDialog, TRAY_H, UploadTray } from "./parts";
import { FileTree, type TreeHandle, type TreeItem } from "./tree/FileTree";
import { decorationOf, toItem } from "./rows";
import type { FileEntry, FileTarget } from "./types";
import { isRecent, onFilesChanged, pick, qkf, queueFor, uploadInto } from "./uploads";
import { Viewer } from "./Viewer";

const EXT: [RegExp, LucideIcon][] = [
  [/\.(png|jpe?g|gif|webp|avif|svg|ico|bmp)$/i, FileImage],
  [/\.(mp4|webm|mov|m4v|mkv)$/i, FileVideoCamera],
  [/\.(mp3|wav|ogg|m4a|flac)$/i, FileMusic],
  [/\.json$/i, FileBraces],
  [/\.(zip|gz|tgz|tar|7z|rar|zst|bz2|xz)$/i, FileArchive],
  [/\.(pem|key|crt)$/i, FileLock],
  [/\.(js|mjs|ts|tsx|jsx|go|py|rs|rb|sh|css|html?|sql|ya?ml|toml|conf)$/i, FileCode],
  [/\.(txt|md|csv|tsv|log|pdf)$/i, FileText],
];
const iconOf = (e: FileEntry): LucideIcon => (e.isLink ? Link2 : e.sealed ? Lock : (EXT.find(([re]) => re.test(e.name))?.[1] ?? File));

type Item = TreeItem<FileEntry>;

function SortBar({ sort, onSort }: { sort: Sort; onSort(by: SortBy): void }) {
  const col = (by: SortBy, label: string) => {
    const on = sort.by === by;
    const Icon = on ? (sort.dir > 0 ? ArrowUp : ArrowDown) : ArrowUpDown;
    return (
      <button
        type="button"
        aria-label={`Sort by ${label}${on ? (sort.dir > 0 ? ", ascending" : ", descending") : ""}`}
        onClick={() => onSort(by)}
        className={cn("k-ring group/sort flex h-6 items-center gap-1 rounded-xs text-2xs font-medium outline-none transition-[color,scale] duration-150 active:scale-[0.96]", on ? "text-fg-muted" : "text-fg-subtle hover:text-fg-muted")}
      >
        {label}
        <Icon size={11} aria-hidden className={cn("transition-opacity", on ? "opacity-100" : "opacity-0 group-hover/sort:opacity-60")} />
      </button>
    );
  };
  return (
    <div className="flex shrink-0 items-center gap-3 border-b border-line px-3">
      {col("name", "Name")}
      <span className="flex-1" />
      {col("size", "Size")}
      {col("modified", "Modified")}
    </div>
  );
}

function PathBar({ path, root, onGo }: { path: string; root: string; onGo(p: string): void }) {
  const [editing, setEditing] = useState(false);
  const [v, setV] = useState(path);
  const all = crumbs(path);
  const shown = all.length > 5 ? [all[0]!, { label: "…", path: all[all.length - 4]!.path }, ...all.slice(-3)] : all;
  const edit = () => {
    setV(path);
    setEditing(true);
  };
  useEffect(() => {
    const k = (e: globalThis.KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "l" && document.activeElement?.closest("[data-k-files]")) {
        e.preventDefault();
        setV(path);
        setEditing(true);
      }
    };
    window.addEventListener("keydown", k);
    return () => window.removeEventListener("keydown", k);
  }, [path]);
  if (editing)
    return (
      <Input
        mono
        autoFocus
        aria-label="Go to path"
        value={v}
        spellCheck={false}
        autoComplete="off"
        className="h-7 flex-1"
        onFocus={(e) => e.currentTarget.select()}
        onChange={(e) => setV(e.target.value)}
        onBlur={() => setEditing(false)}
        onKeyDown={(e) => {
          if (e.key === "Enter") {
            onGo(clean(v));
            setEditing(false);
          }
          if (e.key === "Escape") {
            e.stopPropagation();
            setEditing(false);
          }
        }}
      />
    );
  return (
    <nav aria-label="Path" className="flex h-7 min-w-0 flex-1 items-center gap-0.5 overflow-hidden rounded-sm text-[13px] hover:bg-white/[0.02]">
      {shown.map((c, i) => {
        const last = i === shown.length - 1;
        return (
          <span key={`${c.path}-${i}`} className="flex min-w-0 items-center gap-0.5">
            {i > 0 && <ChevronRight size={12} aria-hidden className="shrink-0 text-fg-faint" />}
            <button
              type="button"
              aria-current={last ? "location" : undefined}
              onClick={() => (last ? edit() : onGo(c.path))}
              title={last ? "Click to type a path (⌘L)" : c.path}
              className={cn("k-ring truncate rounded-xs px-1 py-0.5 outline-none transition-[background-color,color,scale] duration-150 active:scale-[0.97]", last ? "font-medium text-fg" : "text-fg-subtle hover:bg-white/[0.05] hover:text-fg", i > 0 && "font-mono text-xs")}
            >
              {i === 0 ? root : c.label}
            </button>
          </span>
        );
      })}
      {/* The bar's empty end edits the path, like a browser's address bar (⌘L). */}
      <button type="button" tabIndex={-1} aria-label="Type a path" onClick={edit} className="h-full min-w-6 flex-1 cursor-text" />
    </nav>
  );
}

type Dlg = { kind: "folder" } | { kind: "file" } | { kind: "move"; e: FileEntry } | null;

export function FileBrowser({ resourceId, initialPath, label, className }: { resourceId: string; initialPath?: string; label?: string; className?: string }) {
  "use no memo";
  const id = resourceId;
  const rowH = useFileSetting("ui.files.row_height");
  const debounce = useFileSetting("ui.files.filter_debounce");
  const hiddenDefault = useFileSetting("ui.files.show_hidden");
  const spring = useSpring("snappy");
  const [path, setPathRaw] = useState(() => clean(initialPath ?? "/"));
  const [replica, setReplica] = useState<number | undefined>(undefined);
  const [text, setText] = useState("");
  const [filter, setFilter] = useState("");
  const [sort, setSort] = useState<Sort>({ by: "name", dir: 1 });
  const [hidden, setHidden] = useState<boolean | null>(null);
  const showHidden = hidden ?? hiddenDefault;
  const [target, setTarget] = useState<FileTarget | undefined>();
  const [truncated, setTruncated] = useState(false);
  const [rootError, setRootError] = useState<unknown>(null);
  const [visible, setVisible] = useState<Item[]>([]);
  const [selected, setSelected] = useState<Item[]>([]);
  const [loading, setLoading] = useState(0);
  const [viewing, setViewing] = useState<FileEntry | null>(null);
  const [chmod, setChmod] = useState<FileEntry | null>(null);
  const [dlg, setDlg] = useState<Dlg>(null);
  const [drag, setDrag] = useState(false);
  const [mountKey, setMountKey] = useState(0);
  const dragDepth = useRef(0);
  const tree = useRef<TreeHandle>(null);
  const history = useRef<string[]>([]);

  const setPath = (p: string, from?: string) => {
    if (p === path) return;
    setPathRaw(p);
    setText("");
    setFilter("");
    setSelected([]);
    if (from) history.current.push(from);
  };

  useEffect(() => {
    const t = setTimeout(() => setFilter(text), debounce);
    return () => clearTimeout(t);
  }, [text, debounce]);

  // Writes anywhere (uploads, ops, the editor) reload the folders this tree has loaded.
  useEffect(() => onFilesChanged((x) => x === id && void tree.current?.reload()), [id]);

  const ctx: Ctx = { id, replica, target };
  const ro = target?.readOnly ? "You can browse and download here, not change files: you need the editor role, or files.read_only is on." : false;
  const name = target?.name ?? label ?? "files";
  const reasons = useQuery({ queryKey: [...qkf.all(id), "replicas"], queryFn: () => files.replicas(id), enabled: !!rootError, retry: false });
  const queue = queueFor(id, replica, name);
  const uploads = useQueue(queue);
  const rootNames = visible.filter((i) => !i.path.slice(0, -1).includes("/")).map((i) => i.name);
  const hiddenOn = (i: Item) => i.name.startsWith(".");

  const load = async (dir: string, signal: AbortSignal): Promise<Item[]> => {
    setLoading((n) => n + 1);
    try {
      const l = await files.list(id, join(path, dir), replica);
      if (signal.aborted) return [];
      if (!dir) {
        setTarget(l.target);
        setTruncated(l.truncated);
        setRootError(null);
      }
      return l.entries.map((e) => toItem(path, e));
    } catch (e) {
      if (!dir) setRootError(e);
      throw e;
    } finally {
      setLoading((n) => n - 1);
    }
  };

  const open = (e: FileEntry) => {
    if (e.isDir) return setPath(e.path, path);
    if (e.isLink && !previewKind(e.name)) return setPath(clean(e.linkTarget?.startsWith("/") ? e.linkTarget : join(parentOf(e.path), e.linkTarget ?? "")), path);
    const why = cannotOpen(e, target ?? { maxPreviewBytes: Infinity });
    if (why && e.special) return void toast({ title: `${e.name} isn't opened`, description: why });
    setViewing(e);
  };
  const up = () => void (path !== "/" && setPath(parentOf(path), path));
  const remove = async (es: FileEntry[]) => {
    if (ro) return void toast({ title: "Read-only here", description: ro });
    if (await removeEntries(ctx, es)) setSelected([]);
  };
  const startRename = (e: FileEntry) => {
    if (ro) return void toast({ title: "Read-only here", description: ro });
    tree.current?.startRename(toItem(path, e).path.replace(/\/$/, ""));
  };
  const upload = (got: { file: File; rel: string }[]) => {
    if (ro) return void toast({ title: "Read-only here", description: ro });
    void uploadInto({ id, replica, label: name, dir: path, existing: rootNames, maxBytes: target?.maxUploadBytes ?? Infinity, items: got });
  };
  const sortBy = (by: SortBy) => setSort((s) => ({ by, dir: s.by === by ? (s.dir === 1 ? -1 : 1) : by === "name" ? 1 : -1 }));

  // ---- menus ----

  function rowMenu(item: Item, sel: Item[]): MenuEntry[] {
    const e = item.data;
    const many = sel.length > 1 ? sel.map((s) => s.data) : null;
    if (many)
      return [
        { kind: "label", label: `${many.length} selected` },
        { kind: "item", label: `Download ${many.length} items`, icon: Download, onSelect: () => many.forEach((x) => void download(ctx, x)) },
        { kind: "item", label: "Copy paths", icon: Copy, onSelect: () => void copyPath(many.map((x) => x.path).join("\n")) },
        { kind: "separator" },
        { kind: "item", label: `Delete ${many.length} items…`, icon: Trash2, danger: true, shortcut: ["delete"], disabled: ro, onSelect: () => void remove(many) },
      ];
    const kind = previewKind(e.name);
    const openWhy = e.isDir ? false : cannotOpen(e, target ?? { maxPreviewBytes: Infinity });
    const editWhy = !e.isDir && kind === "text" && target ? cannotEdit(e, target) : "Not a text file";
    return [
      e.isDir
        ? { kind: "item", label: "Open as root", icon: FolderOpen, shortcut: ["mod", "arrowdown"], onSelect: () => open(e) }
        : kind === "text"
          ? { kind: "item", label: editWhy ? "View" : "Edit", icon: editWhy ? Eye : FilePen, shortcut: ["enter"], disabled: openWhy || false, onSelect: () => open(e) }
          : { kind: "item", label: "Preview", icon: Eye, shortcut: ["space"], disabled: openWhy || false, onSelect: () => open(e) },
      { kind: "item", label: e.isDir ? "Download as .tar.gz" : "Download", icon: Download, disabled: e.special ? "Device and kernel files can't be read" : false, onSelect: () => void download(ctx, e) },
      { kind: "item", label: "Copy path", icon: Copy, onSelect: () => void copyPath(e.path) },
      { kind: "separator" },
      { kind: "item", label: "Rename", icon: FilePen, shortcut: ["f2"], disabled: ro, onSelect: () => startRename(e) },
      { kind: "item", label: "Move to…", icon: FolderInput, disabled: ro, onSelect: () => setDlg({ kind: "move", e }) },
      { kind: "item", label: "Permissions…", icon: ShieldAlert, disabled: ro, onSelect: () => setChmod(e) },
      { kind: "separator" },
      { kind: "item", label: e.isDir ? "Delete folder…" : "Delete…", icon: Trash2, danger: true, shortcut: ["delete"], disabled: ro || (e.mount ? `A ${e.mount} is mounted here: detach it in the service's settings instead` : false), onSelect: () => void remove([e]) },
    ];
  }

  const paneMenu = (): MenuEntry[] => [
    { kind: "item", label: "Upload files…", icon: Upload, disabled: ro, onSelect: () => void pick(false).then(upload) },
    { kind: "item", label: "Upload folder…", icon: FolderUp, disabled: ro, onSelect: () => void pick(true).then(upload) },
    { kind: "item", label: "New folder…", icon: FolderPlus, disabled: ro, onSelect: () => setDlg({ kind: "folder" }) },
    { kind: "item", label: "New file…", icon: FilePlus, disabled: ro, onSelect: () => setDlg({ kind: "file" }) },
    { kind: "separator" },
    { kind: "item", label: "Show hidden files", icon: showHidden ? EyeOff : Eye, checked: showHidden, onSelect: () => setHidden(!showHidden) },
    { kind: "submenu", label: "Sort by", icon: ArrowUpDown, items: (["name", "size", "modified"] as SortBy[]).map((by): MenuEntry => ({ kind: "item", label: by[0]!.toUpperCase() + by.slice(1), checked: sort.by === by, onSelect: () => sortBy(by) })) },
    { kind: "separator" },
    { kind: "item", label: "Copy folder path", icon: Copy, onSelect: () => void copyPath(path) },
    { kind: "item", label: "Download folder as .tar.gz", icon: Download, onSelect: () => void download(ctx, { path, name: baseName(path), isDir: true } as FileEntry) },
    { kind: "item", label: "Refresh", icon: RefreshCw, onSelect: () => void tree.current?.reload() },
  ];

  // ---- keys the tree leaves to us ----

  const onKey = (ev: KeyboardEvent, focused: Item | null, sel: Item[]) => {
    const mod = ev.metaKey || ev.ctrlKey;
    const f = focused?.data;
    const done = () => (ev.preventDefault(), ev.stopPropagation());
    if (ev.key === "Enter" && f && !f.isDir) return (done(), open(f));
    if (ev.key === " " && !mod && f && !f.isDir) return (done(), open(f));
    if (ev.key === "ArrowDown" && mod && f) return (done(), open(f));
    if ((ev.key === "ArrowUp" && mod) || (ev.key === "Backspace" && !mod)) return (done(), up());
    if ((ev.key === "Delete" || (ev.key === "Backspace" && mod)) && (sel.length || f)) return (done(), void remove(sel.length ? sel.map((s) => s.data) : [f!]));
  };

  const hasFiles = (e: DragEvent) => [...e.dataTransfer.types].includes("Files");
  const onDrop = async (e: DragEvent) => {
    if (!hasFiles(e)) return;
    e.preventDefault();
    dragDepth.current = 0;
    setDrag(false);
    try {
      const got = await filesFromDrop(e.dataTransfer);
      if (!got.length) return void toast({ title: "Nothing to upload", description: "The drop held no files. Empty folders aren't uploaded; use New folder for those." });
      upload(got);
    } catch (err) {
      toast({ tone: "danger", title: "Couldn't read the dropped files", description: `${errorText(err)}. Try Upload files… or Upload folder… instead.` });
    }
  };

  // ---- tree view settings ----

  const matcher = nameMatcher(filter);
  const compare = compareEntries(sort);
  const view = `${filter}|${showHidden}|${sort.by}:${sort.dir}`;

  const errorView = (err: unknown, retry: () => void) => {
    const code = err instanceof ApiError ? err.code : undefined;
    if (code === "not_found") return <EmptyState icon={FolderOpen} title={`${path} doesn't exist`} body="It may have been moved or deleted, or the path has a typo." action={<Button onClick={() => setPath(parentOf(path))}>Go up</Button>} />;
    return (
      <EmptyState
        icon={code === "not_created" ? HardDrive : RefreshCw}
        title={code === "not_created" ? "This volume doesn't exist yet" : err instanceof Error ? err.message : "Couldn't list the files"}
        body={code === "not_created" ? "Volumes are created on their first deploy. Deploy the environment (Review → Deploy), then browse it." : (reasons.data?.filesReason ?? (err instanceof ApiError ? err.detail : errorText(err)))}
        action={
          <Button icon={RefreshCw} onClick={retry}>
            Try again
          </Button>
        }
      />
    );
  };

  const empty = filter ? (
    <EmptyState title="No matches" body={`Nothing loaded here matches “${filter}”. * and ? work as wildcards; folders you haven't opened aren't searched.`} action={<Button onClick={() => setText("")}>Clear filter</Button>} />
  ) : (
    <EmptyState
      icon={FolderOpen}
      title="This folder is empty"
      body={!showHidden ? "Hidden files aren't shown." : ro ? "Nothing here." : "Drop files or folders here, or upload them."}
      action={
        !showHidden ? (
          <Button icon={Eye} onClick={() => setHidden(true)}>
            Show hidden files
          </Button>
        ) : ro ? undefined : (
          <Button icon={Upload} onClick={() => pick(false).then(upload)}>
            Upload files…
          </Button>
        )
      }
    />
  );

  const replicas = target?.replicas ?? [];
  const mounts = target?.mounts?.filter((m) => m.kind === "volume") ?? [];
  const persistentHere = !target?.ephemeral || mounts.some((m) => path === m.path || path.startsWith(`${m.path}/`));
  const openable = visible.map((i) => i.data).filter((e) => !e.isDir);

  return (
    <div data-k-files className={cn("flex h-full min-h-0 flex-col gap-2", className)}>
      <div className="flex h-7 shrink-0 items-center gap-1">
        <IconButton label="Up one folder" shortcut={["backspace"]} icon={ArrowUp} size="icon-sm" disabled={path === "/"} onClick={up} />
        <PathBar path={path} root={target?.kind === "volume" ? name : "/"} onGo={(p) => setPath(p, path)} />
        <span className={cn("grid size-7 place-items-center text-fg-subtle transition-opacity duration-150", loading > 0 ? "opacity-100" : "opacity-0")} aria-hidden>
          <SpinnerScan size={13} />
        </span>
        {replicas.length > 1 && (
          <Select
            aria-label="Replica"
            variant="bare"
            className="w-28"
            value={String(replica ?? target?.replica ?? replicas[0]!.index)}
            onChange={(r) => setReplica(Number(r))}
            items={replicas.map((r) => ({ value: String(r.index), label: `Replica ${r.index + 1}`, description: `${r.healthy ? "healthy" : "unhealthy"}${r.startedMs ? ` · up ${ago(r.startedMs).replace(" ago", "")}` : ""}` }))}
          />
        )}
        <IconButton label={showHidden ? "Hide hidden files" : "Show hidden files"} icon={showHidden ? Eye : EyeOff} size="icon-sm" aria-pressed={showHidden} onClick={() => setHidden(!showHidden)} />
        <IconButton label="Refresh" icon={RefreshCw} size="icon-sm" onClick={() => tree.current?.reload()} />
      </div>

      {target && (target.ephemeral || target.database || target.readOnly || truncated) && (
        <div className="flex shrink-0 flex-col gap-1">
          {target.database && (
            <Banner icon={Database} tone="danger">
              These are a database's files. Writing them while it runs can corrupt it: stop the service or take a snapshot first, and prefer the database's own tools.
            </Banner>
          )}
          {target.ephemeral && (
            <Banner icon={TriangleAlert} tone="warn">
              Changes outside a mount are lost on the next deploy.{" "}
              {mounts.length ? (
                <>
                  Persistent here:{" "}
                  {mounts.map((m, i) => (
                    <span key={m.path}>
                      {i > 0 && ", "}
                      <button type="button" className="k-ring rounded-xs font-mono text-fg underline decoration-fg-faint underline-offset-2 hover:decoration-fg" onClick={() => setPath(m.path, path)}>
                        {m.path}
                      </button>
                    </span>
                  ))}
                  .
                </>
              ) : (
                "Attach a volume to keep files."
              )}
            </Banner>
          )}
          {target.readOnly && (
            <Banner icon={Lock} tone="info">
              Read-only: you can browse and download. Writing needs the editor role on this environment, and files.read_only off (Settings → Config).
            </Banner>
          )}
          {truncated && (
            <Banner icon={TriangleAlert} tone="info">
              This folder has more entries than files.list_limit; only the first ones are listed. Filter, or open a subfolder, to narrow it down.
            </Banner>
          )}
        </div>
      )}

      <div className="flex shrink-0 items-center gap-1.5">
        <SearchInput value={text} onChange={setText} placeholder="Filter…  (*.log works)" aria-label="Filter files" className="flex-1" />
        <Tip content={ro || undefined}>
          <span className="inline-flex gap-1.5">
            <IconButton label="New folder" icon={FolderPlus} variant="secondary" disabled={!!ro} onClick={() => setDlg({ kind: "folder" })} />
            <IconButton label="New file" icon={FilePlus} variant="secondary" disabled={!!ro} onClick={() => setDlg({ kind: "file" })} />
            <IconButton label="Upload folder" icon={FolderUp} variant="secondary" disabled={!!ro} onClick={() => pick(true).then(upload)} />
            <Button icon={Upload} disabled={!!ro} onClick={() => pick(false).then(upload)}>
              Upload
            </Button>
          </span>
        </Tip>
      </div>

      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- a drop zone around the tree; the tree is the keyboard surface */}
      <div
        className="relative flex min-h-0 flex-1 flex-col overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]"
        onMouseUp={(e) => {
          // Mouse "back" button (Finder, VS Code): previous folder.
          if (e.button === 3 && history.current.length) setPath(history.current.pop()!);
        }}
        onDragEnter={(e) => {
          if (!hasFiles(e)) return;
          e.preventDefault();
          dragDepth.current++;
          setDrag(true);
        }}
        onDragOver={(e) => {
          if (!hasFiles(e)) return;
          e.preventDefault();
          e.dataTransfer.dropEffect = ro ? "none" : "copy";
        }}
        onDragLeave={() => {
          dragDepth.current = Math.max(0, dragDepth.current - 1);
          if (!dragDepth.current) setDrag(false);
        }}
        onDrop={(e) => void onDrop(e)}
      >
        <SortBar sort={sort} onSort={sortBy} />
        <FileTree<FileEntry>
          key={`${path}@${replica ?? -1}#${mountKey}`}
          handleRef={tree}
          aria-label={`Files in ${path}`}
          className="flex-1"
          style={{ paddingBottom: uploads.length ? TRAY_H + 8 : 0 }}
          rowHeight={rowH}
          load={load}
          view={view}
          compare={(a, b) => compare(a.data, b.data)}
          include={(i) => showHidden || !hiddenOn(i)}
          match={(i) => matcher(i.name)}
          decorate={(i) => decorationOf(i.data)}
          icon={(i) => iconOf(i.data)}
          isFresh={(p) => isRecent(join(path, p))}
          rowMenu={rowMenu}
          paneMenu={paneMenu}
          onOpen={(i) => open(i.data)}
          onKeyDown={onKey}
          onSelectionChange={setSelected}
          onVisibleChange={setVisible}
          rename={{
            can: (i) => !ro && !i.data.mount && !i.data.special,
            commit: (i, n) => {
              const bad = nameProblem(n, [], i.name);
              return bad ? Promise.resolve(bad) : renameEntry(ctx, i.data, join(parentOf(i.data.path), n));
            },
          }}
          onRenameError={(m) => toast({ tone: "danger", title: "Couldn't rename", description: m })}
          renderError={(err) => errorView(err, () => setMountKey((k) => k + 1))}
          empty={empty}
        />
        <AnimatePresence>
          {drag && (
            <motion.div
              key="drop"
              initial={{ opacity: 0, scale: 0.98 }}
              animate={{ opacity: 1, scale: 1 }}
              exit={{ opacity: 0, transition: { duration: 0.12 } }}
              transition={spring}
              className={cn(
                "pointer-events-none absolute inset-1.5 grid place-items-center rounded-md backdrop-blur-[1px]",
                ro ? "bg-danger/10 shadow-[inset_0_0_0_1.5px_color-mix(in_oklab,var(--color-danger)_60%,transparent)]" : "bg-accent/10 shadow-[inset_0_0_0_1.5px_color-mix(in_oklab,var(--color-accent)_70%,transparent)]",
              )}
            >
              <div className="flex flex-col items-center gap-1.5 text-center">
                <Upload size={20} className={ro ? "text-danger" : "text-accent"} />
                <span className="text-[13px] text-fg">
                  {ro ? (
                    "Read-only here"
                  ) : (
                    <>
                      Drop to upload to <span className="font-mono">{path}</span>
                    </>
                  )}
                </span>
                <span className="text-2xs text-fg-subtle">{ro ? "Uploads need the editor role" : persistentHere ? "Folders keep their structure · resumable" : "Not persistent: lost on the next deploy"}</span>
              </div>
            </motion.div>
          )}
        </AnimatePresence>
        <div className="pointer-events-none absolute inset-x-1.5 bottom-1.5 [&>*]:pointer-events-auto">
          <UploadTray queue={queue} />
        </div>
      </div>

      <div className="flex h-4 shrink-0 items-center justify-between font-mono text-2xs text-fg-subtle tabular">
        <span>
          {selected.length ? `${selected.length} selected · ` : ""}
          {visible.length} {visible.length === 1 ? "item" : "items"} shown
          {filter ? ` matching “${filter}”` : ""}
          {persistentHere ? "" : " · not persistent"}
        </span>
        <span className="flex items-center gap-1.5">
          {target?.kind === "volume" && <Badge tone="live">persistent</Badge>}
          {bytes((selected.length ? selected : visible).reduce((n, r) => n + (r.isDir ? 0 : r.data.size), 0), 1)}
        </span>
      </div>

      <Viewer ctx={ctx} entry={viewing} list={openable} onAt={(e) => (setViewing(e), tree.current?.select([toItem(path, e).path]), tree.current?.reveal(toItem(path, e).path))} onClose={() => setViewing(null)} />
      <ChmodDialog entry={chmod} onSubmit={(e, m) => chmodEntry(ctx, e, m)} onClose={() => setChmod(null)} />
      <NameDialog
        open={dlg?.kind === "folder"}
        title="New folder"
        description={`In ${path}.`}
        label="Folder name"
        initial=""
        hint="Slashes make nested folders: a/b"
        confirmLabel="Create"
        validate={(n) => (n.trim().startsWith("/") ? "Use a name relative to this folder." : n.split("/").map((s) => nameProblem(s, n.includes("/") ? [] : rootNames)).find(Boolean))}
        onSubmit={(n) => makeFolder(ctx, path, n.trim())}
        onClose={() => setDlg(null)}
      />
      <NameDialog
        open={dlg?.kind === "file"}
        title="New file"
        description={`An empty file in ${path}; it opens in the editor.`}
        label="File name"
        initial=""
        hint="e.g. config.yaml"
        confirmLabel="Create"
        validate={(n) => nameProblem(n, rootNames)}
        onSubmit={async (n) => {
          const r = await makeFile(ctx, path, n.trim());
          if (typeof r === "string") return r;
          setViewing(r);
        }}
        onClose={() => setDlg(null)}
      />
      <NameDialog
        open={dlg?.kind === "move"}
        title={dlg?.kind === "move" ? `Move ${dlg.e.name}` : "Move"}
        description="Type the full destination path. Moving across mounts (into or out of a volume) may be refused by the kernel: download and upload instead."
        label="Destination"
        initial={dlg?.kind === "move" ? dlg.e.path : ""}
        hint="An absolute path, e.g. /app/data/archive/report.csv"
        confirmLabel="Move"
        validate={(p) => (!p.trim().startsWith("/") ? "Use an absolute path starting with /." : clean(p) === "/" ? "Pick a path below /." : undefined)}
        onSubmit={(p) => (dlg?.kind === "move" ? renameEntry(ctx, dlg.e, clean(p)) : Promise.resolve(undefined))}
        onClose={() => setDlg(null)}
      />
    </div>
  );
}
