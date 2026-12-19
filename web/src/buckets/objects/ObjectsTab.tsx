// The object browser (docs/24-p2-storage.md) on the shared lazy tree
// (files/tree/FileTree.tsx over @pierre/trees, https://trees.software):
// folders are key prefixes with delimiter "/" like the AWS S3 console and the
// R2 dashboard ("view prefixes as directories"), listed page by page when you
// open them; rows are virtualised, so folders with thousands of objects stay
// fast. Finder's keys (arrows, ←/→ fold, Shift-extend, ⌘A, Enter or Space to
// preview, F2 rename, Delete), VS Code's explorer habits (toolbar actions land
// in the selected folder, a filter that keeps ancestors), drag and drop of
// files and folders onto any folder row, paste, and an upload tray.
import {
  ArrowDown,
  ArrowUp,
  ArrowUpDown,
  ClipboardPaste,
  Copy,
  Download,
  Eye,
  File,
  FileArchive,
  FileBraces,
  FileCode,
  FileImage,
  FileMusic,
  FileText,
  FileVideoCamera,
  FolderInput,
  FolderPlus,
  FolderUp,
  Globe,
  Info,
  Link,
  Pencil,
  RefreshCw,
  SquareDashedMousePointer,
  Trash2,
  Upload,
  type LucideIcon,
} from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, useSyncExternalStore, type DragEvent, type KeyboardEvent } from "react";
import { ApiError } from "@/api/api";
import { FileTree, type TreeHandle, type TreeItem } from "@/files/tree/FileTree";
import { ago, bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { SearchInput } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { toast } from "@/ui/toast";
import { buckets } from "../api";
import { bucketSetting, useBucketSetting } from "../config";
import { baseName, joinKey, nameMatcher, nameProblem, parentOf, parseExpiries, rowCompare, uploadKey, type Row, type Sort, type SortBy } from "../logic";
import { isPublicKey } from "../access";
import { configOf, copyPublicUrl, setAccess } from "../ops";
import { onObjectsChanged, useBucket } from "../queries";
import type { BucketObject } from "../types";
import { DetailsDialog, NameDialog, PreviewDialog } from "./dialogs";
import { copyKey, copyPresigned, download, move, newFolder, removeKeys } from "./ops";
import { listFolder, reloadTargets } from "./source";
import { TRAY_H, UploadTray } from "./UploadTray";
import { filesFromDrop, isRecent, pickFiles, pickFolder, queueFor, uploadFiles } from "./upload";

const EXT: [RegExp, LucideIcon][] = [
  [/\.(png|jpe?g|gif|webp|avif|svg|ico|bmp)$/i, FileImage],
  [/\.(mp4|webm|mov|m4v|mkv)$/i, FileVideoCamera],
  [/\.(mp3|wav|ogg|m4a|flac)$/i, FileMusic],
  [/\.json$/i, FileBraces],
  [/\.(zip|gz|tgz|tar|7z|rar|zst|bz2|xz)$/i, FileArchive],
  [/\.(js|mjs|ts|tsx|jsx|go|py|rs|rb|sh|css|html?|sql|ya?ml|toml)$/i, FileCode],
  [/\.(txt|md|csv|tsv|log|pdf)$/i, FileText],
];
const iconOf = (name: string) => EXT.find(([re]) => re.test(name))?.[1] ?? File;

const SORTS: { by: SortBy; label: string }[] = [
  { by: "name", label: "Name" },
  { by: "size", label: "Size" },
  { by: "modified", label: "Modified" },
  { by: "type", label: "Type" },
];

/** The folder an action lands in: the folder itself, or the folder a file is in. */
const dirOf = (path: string | null | undefined) => (!path ? "" : path.endsWith("/") ? path : parentOf(path));

/** The tree row under a (shadow-crossing) DOM event, or null on empty space. */
function rowPathAt(e: Event): string | null {
  for (const n of e.composedPath()) if (n instanceof HTMLElement && n.dataset.itemPath) return n.dataset.itemPath;
  return null;
}

type Dlg = { kind: "folder"; dir: string } | { kind: "move"; key: string } | null;

const pastedName = (f: File) => (/^image\.\w+$/.test(f.name) ? `pasted-${new Date().toISOString().replace(/[:.]/g, "-")}${f.name.slice(5)}` : f.name);
const objOf = (i: TreeItem<Row>) => (i.data.kind === "object" ? i.data.obj : null);

export function ObjectsTab({ envId, bucketId }: { envId: string; bucketId: string }) {
  "use no memo";
  const bucket = useBucket(envId, bucketId).data;
  const rowH = useBucketSetting("ui.buckets.row_height");
  const debounce = useBucketSetting("ui.buckets.filter_debounce");
  const spring = useSpring("snappy");
  const tree = useRef<TreeHandle>(null);
  const [text, setText] = useState("");
  const [filter, setFilter] = useState("");
  const [sort, setSort] = useState<Sort>({ by: "name", dir: 1 });
  const [visible, setVisible] = useState<TreeItem<Row>[]>([]);
  const [selected, setSelected] = useState<TreeItem<Row>[]>([]);
  const [preview, setPreview] = useState<string | null>(null);
  const [details, setDetails] = useState<BucketObject | null>(null);
  const [dlg, setDlg] = useState<Dlg>(null);
  const [drop, setDrop] = useState<string | null>(null);
  const dragDepth = useRef(0);
  const known = useRef(new Set<string>());
  const hasUploads = useSyncExternalStore(queueFor(envId, bucketId).subscribe, () => queueFor(envId, bucketId).get().length > 0);
  const root = bucket?.s3Name ?? bucket?.name ?? "the bucket root";
  const where = (dir: string) => (dir ? dir : root);

  useEffect(() => {
    const t = setTimeout(() => setFilter(text), debounce);
    return () => clearTimeout(t);
  }, [text, debounce]);

  // Operations anywhere (menus, uploads, the palette) say which keys changed; re-list just those folders.
  useEffect(
    () =>
      onObjectsChanged(envId, bucketId, (keys) => {
        const t = tree.current;
        if (!t) return;
        if (!keys) return void t.reload();
        for (const d of reloadTargets(keys, (dir) => known.current.has(dir))) void t.reload(d);
      }),
    [envId, bucketId],
  );

  const onVisible = (items: TreeItem<Row>[]) => {
    known.current = new Set(items.filter((i) => i.isDir).map((i) => i.path));
    setVisible(items);
  };

  const load = (dir: string, signal: AbortSignal) => listFolder((q) => buckets.objects(envId, bucketId, q), dir, bucketSetting("ui.buckets.page_size"), signal);
  const match = nameMatcher(filter);
  const compare = rowCompare(sort);
  const objects = visible.flatMap((i) => objOf(i) ?? []);
  const target = () => dirOf(tree.current?.focused());

  const remove = (keys: string[]) => void removeKeys(envId, bucketId, keys);
  const open = (i: TreeItem<Row>) => i.data.kind === "object" && setPreview(i.path);
  const sortBy = (by: SortBy) => setSort((s) => ({ by, dir: s.by === by ? (s.dir === 1 ? -1 : 1) : by === "name" ? 1 : -1 }));

  // ---- menus (primary actions first, the dangerous one last) ----

  const presignMenu = (key: string): MenuEntry => {
    const lifetimes = parseExpiries(bucketSetting("ui.buckets.presign_expiries"));
    const items = (dl: boolean) => lifetimes.map((x): MenuEntry => ({ kind: "item", label: `Valid for ${x.label}`, onSelect: () => void copyPresigned(envId, bucketId, key, x.seconds, x.label, dl) }));
    return {
      kind: "submenu",
      label: "Copy presigned link",
      icon: Link,
      items: [{ kind: "label", label: "Opens in the browser" }, ...items(false), { kind: "separator" }, { kind: "label", label: "Saves as a file" }, ...items(true)],
    };
  };

  // Public URLs follow the applied access (the bucket view), folders can be made public from the draft's (D164).
  const applied = { publicRead: !!bucket?.public, publicPrefixes: bucket?.publicPrefixes ?? [] };
  const publicUrlItem = (key: string): MenuEntry => ({
    kind: "item",
    label: "Copy public URL",
    icon: Globe,
    disabled: isPublicKey(applied, key) ? false : bucket?.public ? "Outside the public folders: use a presigned link" : "The bucket is private: use a presigned link, or make it public in Access",
    onSelect: () => void copyPublicUrl(envId, bucketId, key),
  });
  const makeFolderPublic = (dir: string): MenuEntry => {
    const cur = configOf(envId, bucketId);
    const covered = cur.publicRead && (!cur.publicPrefixes.length || cur.publicPrefixes.some((p) => dir.startsWith(p)));
    return {
      kind: "item",
      label: "Make folder public…",
      icon: Globe,
      disabled: covered ? "Already public (see Access)" : false,
      onSelect: () => void setAccess(envId, bucketId, cur.publicRead ? { publicPrefixes: [...cur.publicPrefixes, dir] } : { publicRead: true, publicPrefixes: [dir] }, "public folder"),
    };
  };

  const sortItems = (): MenuEntry[] => [
    ...SORTS.map((s): MenuEntry => ({ kind: "item", label: s.label, checked: sort.by === s.by, onSelect: () => sortBy(s.by) })),
    { kind: "separator" },
    { kind: "item", label: sort.dir > 0 ? "Descending" : "Ascending", icon: sort.dir > 0 ? ArrowDown : ArrowUp, onSelect: () => setSort((s) => ({ ...s, dir: s.dir === 1 ? -1 : 1 })) },
  ];
  const sortMenu = (): MenuEntry => ({ kind: "submenu", label: "Sort by", icon: ArrowUpDown, items: sortItems() });

  function rowMenu(item: TreeItem<Row>, sel: TreeItem<Row>[]): MenuEntry[] {
    if (sel.length > 1) {
      const keys = sel.map((i) => i.path);
      const files = keys.filter((k) => !k.endsWith("/"));
      return [
        { kind: "label", label: `${sel.length} selected` },
        {
          kind: "item",
          label: `Download ${files.length} ${files.length === 1 ? "file" : "files"}`,
          icon: Download,
          disabled: files.length ? false : "Folders download with a client (rclone, mc); see Connect",
          onSelect: () => files.forEach((k) => void download(envId, bucketId, k)),
        },
        { kind: "item", label: "Copy keys", icon: Copy, onSelect: () => void navigator.clipboard.writeText(keys.join("\n")).then(() => toast({ title: `Copied ${keys.length} keys`, tone: "success" })) },
        { kind: "separator" },
        { kind: "item", label: `Delete ${sel.length} items…`, icon: Trash2, danger: true, shortcut: ["delete"], onSelect: () => remove(keys) },
      ];
    }
    const k = item.path;
    if (item.isDir)
      return [
        { kind: "item", label: "Upload files here…", icon: Upload, onSelect: () => void pickFiles(envId, bucketId, k) },
        { kind: "item", label: "Upload folder here…", icon: FolderUp, onSelect: () => void pickFolder(envId, bucketId, k) },
        { kind: "item", label: "New folder inside…", icon: FolderPlus, onSelect: () => setDlg({ kind: "folder", dir: k }) },
        { kind: "separator" },
        { kind: "item", label: "Copy prefix", icon: Copy, onSelect: () => void copyKey(k) },
        makeFolderPublic(k),
        { kind: "item", label: "Rename", icon: Pencil, shortcut: ["f2"], onSelect: () => tree.current?.startRename(k) },
        { kind: "item", label: "Move folder…", icon: FolderInput, onSelect: () => setDlg({ kind: "move", key: k }) },
        { kind: "item", label: "Refresh", icon: RefreshCw, onSelect: () => void tree.current?.reload(k) },
        { kind: "separator" },
        { kind: "item", label: "Delete folder…", icon: Trash2, danger: true, shortcut: ["delete"], onSelect: () => remove([k]) },
      ];
    const obj = objOf(item)!;
    return [
      { kind: "item", label: "Preview", icon: Eye, shortcut: ["space"], onSelect: () => setPreview(k) },
      { kind: "item", label: "Download", icon: Download, onSelect: () => void download(envId, bucketId, k) },
      presignMenu(k),
      publicUrlItem(k),
      { kind: "item", label: "Copy key", icon: Copy, onSelect: () => void copyKey(k) },
      { kind: "separator" },
      { kind: "item", label: "Rename", icon: Pencil, shortcut: ["f2"], onSelect: () => tree.current?.startRename(k) },
      { kind: "item", label: "Move…", icon: FolderInput, onSelect: () => setDlg({ kind: "move", key: k }) },
      { kind: "item", label: "Details", icon: Info, onSelect: () => setDetails(obj) },
      { kind: "separator" },
      { kind: "item", label: "Delete…", icon: Trash2, danger: true, shortcut: ["delete"], onSelect: () => remove([k]) },
    ];
  }

  const canReadClipboard = typeof navigator !== "undefined" && !!navigator.clipboard?.read;
  async function pasteFromClipboard(dir: string) {
    try {
      const files: File[] = [];
      for (const item of await navigator.clipboard.read())
        for (const t of item.types.filter((x) => !x.startsWith("text/"))) {
          const b = await item.getType(t);
          files.push(new window.File([b], `image.${t.split("/")[1] ?? "bin"}`, { type: t }));
        }
      if (!files.length) return void toast({ title: "Nothing to paste", description: "The clipboard holds no file or image. Copy an image, or drop files onto the list." });
      uploadFiles(envId, bucketId, files.map((f) => ({ file: f, key: uploadKey(dir, { name: pastedName(f) }) })));
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't read the clipboard", description: `${errorText(e)}. Allow clipboard access for this site, or click the list and press ${navigator.platform.includes("Mac") ? "⌘V" : "Ctrl+V"}.` });
    }
  }

  const paneMenu = (): MenuEntry[] => [
    { kind: "item", label: "Upload files…", icon: Upload, onSelect: () => void pickFiles(envId, bucketId, "") },
    { kind: "item", label: "Upload folder…", icon: FolderUp, onSelect: () => void pickFolder(envId, bucketId, "") },
    { kind: "item", label: "New folder…", icon: FolderPlus, onSelect: () => setDlg({ kind: "folder", dir: "" }) },
    { kind: "item", label: "Paste", icon: ClipboardPaste, shortcut: ["mod", "v"], disabled: canReadClipboard ? false : "This browser can't read files from the clipboard: click the list and press Ctrl+V", onSelect: () => void pasteFromClipboard("") },
    { kind: "separator" },
    { kind: "item", label: "Select all", icon: SquareDashedMousePointer, shortcut: ["mod", "a"], disabled: visible.length ? false : "Nothing here", onSelect: () => tree.current?.select(visible.map((i) => i.path)) },
    sortMenu(),
    { kind: "item", label: "Refresh", icon: RefreshCw, onSelect: () => void tree.current?.reload() },
  ];

  // ---- keys the tree leaves to us (it handles arrows, Home/End, folding, ⌘A, F2) ----

  const onKey = (e: KeyboardEvent, focused: TreeItem<Row> | null, sel: TreeItem<Row>[]) => {
    const mod = e.metaKey || e.ctrlKey;
    if ((e.key === "Enter" || (e.key === " " && !mod)) && focused?.data.kind === "object") return (e.preventDefault(), setPreview(focused.path));
    if ((e.key === "Delete" || (e.key === "Backspace" && mod)) && sel.length) return (e.preventDefault(), remove(sel.map((i) => i.path)));
    if (e.key === "Escape" && sel.length) return (e.preventDefault(), tree.current?.select([]));
  };

  // ---- drops: onto a folder row lands in it, onto a file next to it, elsewhere in the root ----

  const hasFiles = (e: DragEvent) => [...e.dataTransfer.types].includes("Files");
  const onDrop = async (e: DragEvent) => {
    if (!hasFiles(e)) return;
    e.preventDefault();
    const dir = dirOf(rowPathAt(e.nativeEvent));
    dragDepth.current = 0;
    setDrop(null);
    try {
      const files = await filesFromDrop(e.dataTransfer);
      if (!files.length) return void toast({ title: "Nothing to upload", description: "The drop held no files. Empty folders aren't uploaded; use New folder for those." });
      uploadFiles(envId, bucketId, files.map((f) => ({ file: f.file, key: uploadKey(dir, f.file, f.rel) })));
    } catch (err) {
      toast({ tone: "danger", title: "Couldn't read the dropped files", description: `${errorText(err)}. Try Upload files… or Upload folder… instead.` });
    }
  };

  // ---- body ----

  const errorView = (err: unknown, retry: () => void) => {
    const code = err instanceof ApiError ? err.code : undefined;
    return (
      <EmptyState
        icon={RefreshCw}
        title={err instanceof Error ? err.message : "Couldn't list the objects"}
        body={err instanceof ApiError ? err.detail : errorText(err)}
        action={
          code === "bucket_deleted" || code === "not_deployed" ? undefined : (
            <Button icon={RefreshCw} onClick={retry}>
              Try again
            </Button>
          )
        }
      />
    );
  };
  const empty = filter ? (
    <EmptyState title="No matches" body={`Nothing loaded matches “${filter}”. The filter looks at the names in folders you have opened; * and ? work as wildcards.`} action={<Button onClick={() => setText("")}>Clear filter</Button>} />
  ) : (
    <EmptyState icon={Upload} title="An empty bucket" body="Drop files or whole folders anywhere here, or upload them. Services reach them with the bucket's keys (see Connect)." action={<Button icon={Upload} onClick={() => pickFiles(envId, bucketId, "")}>Upload files…</Button>} />
  );

  const selBytes = (selected.length ? selected : visible).reduce((n, i) => n + (objOf(i)?.size ?? 0), 0);
  const moveKey = dlg?.kind === "move" ? dlg.key : "";
  const folderDir = dlg?.kind === "folder" ? dlg.dir : "";
  const SortIcon = sort.dir > 0 ? ArrowUp : ArrowDown;

  return (
    <div className="flex h-full min-h-0 flex-col gap-2">
      <div className="flex shrink-0 items-center gap-1.5">
        <SearchInput value={text} onChange={setText} placeholder="Filter opened folders…  (*.png works)" aria-label="Filter objects by name" className="flex-1" />
        <Button
          variant="ghost"
          size="sm"
          aria-label={`Sorted by ${sort.by}, ${sort.dir > 0 ? "ascending" : "descending"}. Change sort`}
          onClick={(e) => openContextMenu(e, sortItems())}
          className="w-[92px] justify-between font-normal capitalize tabular"
        >
          {sort.by}
          <SortIcon size={12} aria-hidden />
        </Button>
        <IconButton label="Refresh" icon={RefreshCw} variant="ghost" onClick={() => void tree.current?.reload()} />
        <IconButton label="New folder (in the selected folder)" icon={FolderPlus} variant="secondary" onClick={() => setDlg({ kind: "folder", dir: target() })} />
        <IconButton label="Upload folder (into the selected folder)" icon={FolderUp} variant="secondary" onClick={() => pickFolder(envId, bucketId, target())} />
        <Button icon={Upload} onClick={() => pickFiles(envId, bucketId, target())}>
          Upload
        </Button>
      </div>
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- paste and file drops on the tree; the tree inside is the interactive element */}
      <div
        className="relative flex min-h-0 flex-1 flex-col overflow-hidden rounded-lg bg-surface p-1 shadow-[0_0_0_1px_var(--color-line)]"
        onPaste={(e) => {
          const files = [...e.clipboardData.files];
          if (!files.length) return;
          e.preventDefault();
          const dir = target();
          uploadFiles(envId, bucketId, files.map((f) => ({ file: f, key: uploadKey(dir, { name: pastedName(f) }) })));
        }}
        onDragEnter={(e) => {
          if (!hasFiles(e)) return;
          e.preventDefault();
          dragDepth.current++;
          setDrop(dirOf(rowPathAt(e.nativeEvent)));
        }}
        onDragOver={(e) => {
          if (!hasFiles(e)) return;
          e.preventDefault();
          e.dataTransfer.dropEffect = "copy";
          const dir = dirOf(rowPathAt(e.nativeEvent));
          if (dir !== drop) setDrop(dir);
        }}
        onDragLeave={() => {
          dragDepth.current = Math.max(0, dragDepth.current - 1);
          if (!dragDepth.current) setDrop(null);
        }}
        onDrop={(e) => void onDrop(e)}
      >
        <FileTree<Row>
          key={`${envId}/${bucketId}`}
          handleRef={tree}
          aria-label={`Objects in ${root}`}
          className="flex-1"
          style={{ paddingBottom: hasUploads ? TRAY_H + 8 : 0 }}
          rowHeight={rowH}
          load={load}
          view={`${sort.by}${sort.dir}:${filter}`}
          compare={(a, b) => compare(a.data, b.data)}
          match={match ? (i) => match(i.name) : undefined}
          decorate={(i) => {
            const o = objOf(i);
            return o ? { text: `${bytes(o.size, 1)} · ${ago(o.lastModified)}`, title: `${o.contentType ?? "unknown type"} · ${new Date(o.lastModified).toLocaleString()}`, parts: [{ text: `${bytes(o.size, 1)} · ${ago(o.lastModified)}`, color: "var(--color-fg-subtle)" }] } : null;
          }}
          icon={(i) => iconOf(i.name)}
          isFresh={isRecent}
          rowMenu={rowMenu}
          paneMenu={paneMenu}
          onOpen={open}
          onKeyDown={onKey}
          onSelectionChange={setSelected}
          onVisibleChange={onVisible}
          rename={{
            commit: (i, n) => {
              const bad = nameProblem(n, i.isDir ? "folder" : "file") ?? (n.includes("/") ? "Names can't hold “/”: use Move… to put it in another folder." : undefined);
              return bad ? Promise.resolve(bad) : move(envId, bucketId, i.path, joinKey(parentOf(i.path), n, i.isDir));
            },
          }}
          onRenameError={(m) => toast({ tone: "danger", title: "Couldn't rename", description: m })}
          renderError={errorView}
          empty={empty}
        />
        <AnimatePresence>
          {drop !== null && (
            <motion.div
              key="drop"
              initial={{ opacity: 0, scale: 0.98 }}
              animate={{ opacity: 1, scale: 1 }}
              exit={{ opacity: 0, transition: { duration: 0.12 } }}
              transition={spring}
              className="pointer-events-none absolute inset-1.5 grid place-items-end justify-items-center rounded-md bg-accent/[0.06] pb-4 shadow-[inset_0_0_0_1.5px_color-mix(in_oklab,var(--color-accent)_70%,transparent)]"
            >
              <div className="flex items-center gap-2 rounded-full bg-overlay/90 px-3 py-1.5 text-[13px] text-fg shadow-lg backdrop-blur-sm">
                <Upload size={14} className="text-accent" />
                <span>
                  Drop to upload to <span className="font-mono">{where(drop)}</span>
                </span>
                <span className="text-2xs text-fg-subtle">· folders keep their structure</span>
              </div>
            </motion.div>
          )}
        </AnimatePresence>
        <div className="pointer-events-none absolute inset-x-1.5 bottom-1.5 [&>*]:pointer-events-auto">
          <UploadTray envId={envId} bucketId={bucketId} />
        </div>
      </div>
      <div className="flex h-4 shrink-0 items-center justify-between font-mono text-2xs text-fg-subtle tabular">
        <span>
          {selected.length ? `${selected.length} selected · ` : ""}
          {visible.length} {visible.length === 1 ? "item" : "items"} shown
          {filter ? ` matching “${filter}”` : ""}
        </span>
        <span>{bytes(selBytes, 1)}</span>
      </div>

      <PreviewDialog
        envId={envId}
        id={bucketId}
        list={objects}
        at={preview}
        onAt={(k) => {
          setPreview(k);
          tree.current?.select([k]);
          tree.current?.reveal(k);
        }}
        onClose={() => setPreview(null)}
      />
      <DetailsDialog obj={details} onClose={() => setDetails(null)} />
      <NameDialog
        open={dlg?.kind === "folder"}
        title="New folder"
        description={`In ${where(folderDir)}. S3 has no real folders: this makes an empty “name/” marker so the folder shows before anything is in it.`}
        label="Folder name"
        initial=""
        hint="Slashes make nested folders: a/b"
        confirmLabel="Create"
        validate={(n) => nameProblem(n, "folder")}
        onSubmit={(n) => newFolder(envId, bucketId, joinKey(folderDir, n, true))}
        onClose={() => setDlg(null)}
      />
      <NameDialog
        open={dlg?.kind === "move"}
        title={moveKey.endsWith("/") ? "Move folder" : "Move"}
        description={
          moveKey.endsWith("/")
            ? "Every object in the folder is copied to the new path, then the old ones are deleted. Large folders take a while."
            : "Edit the path to move it into another folder (or rename it). The object is copied, then the old key is deleted."
        }
        label="Key"
        initial={moveKey}
        hint={`The full path from the bucket root; ${baseName(moveKey) ? `“${baseName(moveKey)}” keeps its name if you only change the folders` : "folders end in /"}`}
        confirmLabel={moveKey.endsWith("/") ? "Move folder" : "Move"}
        validate={(k) => nameProblem(k.replace(/\/$/, ""), moveKey.endsWith("/") ? "folder" : "file")}
        onSubmit={(k) => move(envId, bucketId, moveKey, moveKey.endsWith("/") && !k.endsWith("/") ? `${k}/` : k)}
        onClose={() => setDlg(null)}
      />
    </div>
  );
}
