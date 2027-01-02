// The file panel (docs/18-ui-design.md "Single-file attach", D24, D46): opened
// by selecting a file's tab under its service. Path (Enter saves, Esc
// cancels, checked as you type with the server's rules), where the content
// comes from (Text / Upload / Variable / Shared), the editor with ${{ }}
// completion and a rendered preview, Template and Secret switches (a secret is
// write-only: masked, Replace…), the mode, downloads, Detach and Delete.
// Desktop files dropped anywhere on the panel replace the content. Every edit
// is staged.
import { useQuery } from "@tanstack/react-query";
import { Download, FileDown, Info, Lock, RotateCcw, Share2, Trash2, Unlink, Upload, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type KeyboardEvent } from "react";
import { api } from "@/api/api";
import { envQuery, useStagedIds, useVariables } from "@/api/queries";
import type { EnvironmentView, FileSource, FileView, SharedFileView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { errorText } from "@/panel/ops";
import { useOnSignal } from "@/panel/panel-store";
import { useVarCatalog } from "@/panel/vars/catalog";
import { RefField } from "@/panel/vars/RefField";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { EmptyState } from "@/ui/empty-state";
import { inOrder } from "@/ui/in-order";
import { Field, Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerFill } from "@/ui/spinners";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { cannotShare, cannotUnshare, cleanFilePath, cleanMode, modeError, textDigest } from "./logic";
import { fileMenu } from "./menus";
import { deleteFile, detachFile, downloadFile, fileIn, pathProblem, readContent, readUpload, setFilePath, shareFile, stageShared, unshareFile, updateFile } from "./ops";
import { DropArea, FileIcon, MountedBy } from "./parts";
import { takeFileFocus } from "./store";
import { ReloadControl } from "./ReloadControl";

function focusField(what: string | undefined, path: HTMLInputElement | null, editor: { current: HTMLTextAreaElement | HTMLInputElement | null }) {
  if (what === "path") requestAnimationFrame(() => (path?.focus(), path?.select()));
  if (what === "editor") requestAnimationFrame(() => editor.current?.focus());
}

/** The query key of a file's fetched content (prefix: its rendered form too). */
export const fileContentKey = (fileId: string) => ["file-content", fileId] as const;

const textKey = (fileId: string, digest?: string) => [...fileContentKey(fileId), digest ?? ""] as const;
const asText = (b: ArrayBuffer) => new TextDecoder("utf-8", { ignoreBOM: true }).decode(b); // text() would drop a byte order mark

const sources: { value: FileSource; label: string }[] = [
  { value: "text", label: "Text" },
  { value: "upload", label: "Upload" },
  { value: "variable", label: "Variable" },
  { value: "shared", label: "Shared" },
];

export function FilePanel({ envId, fileId, onClose }: { envId: string; fileId: string; onClose(): void }) {
  const found = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => fileIn(v, fileId) }).data;
  const sharedList = useQuery({ ...envQuery(envId), select: (v: EnvironmentView) => v.sharedFiles }).data;
  const staged = useStagedIds(envId).has(found?.owner.id ?? "");
  const menu = useContextMenu(() => fileMenu(fileId));
  const pathRef = useRef<HTMLInputElement>(null);
  const editorRef = useRef<HTMLTextAreaElement | HTMLInputElement | null>(null);
  const uploadRef = useRef<HTMLInputElement>(null);
  const [path, setPath] = useState<string | null>(null);
  const [pathError, setPathError] = useState<string | undefined>();
  const [mode, setMode] = useState<string | null>(null);
  const [modeErr, setModeErr] = useState<string | undefined>();
  // A source picked but not committed yet (Upload waits for a file, Variable and Shared for a pick).
  const [pending, setPending] = useState<FileSource | null>(null);
  const [error, setError] = useState<string | undefined>();
  // Secret switched off: the content must be typed again (a secret is never sent back), so the editor opens empty.
  const [unseal, setUnseal] = useState(false);
  const snappy = useSpring("snappy");

  // "Change path…" and "Edit" from a menu: focus once the panel shows this file (on mount, or on the signal if it already does).
  useEffect(() => focusField(takeFileFocus(fileId), pathRef.current, editorRef), [fileId]);
  useOnSignal("file.focus", () => focusField(takeFileFocus(fileId), pathRef.current, editorRef));

  if (!found)
    return (
      <div className="flex h-full flex-col pt-4">
        <EmptyState icon={X} title="This file is gone" body="It was unmounted, or the draft that added it was discarded." action={<IconButton label="Close panel" icon={X} variant="outline" onClick={onClose} />} />
      </div>
    );

  const { file, owner } = found;
  const shared = file.shared ? sharedList?.find((s) => s.name === file.shared) : undefined;
  const shown = pending ?? file.source;

  const run = async (p: Promise<string | undefined>, ok?: string) => {
    const err = await p;
    setError(err);
    if (!err) {
      setPending(null);
      setUnseal(false);
      void queryClient.invalidateQueries({ queryKey: fileContentKey(fileId) });
      if (ok) toast({ title: ok, description: "Staged. Deploy to apply.", tone: "success", duration: 2500 });
    }
    return err;
  };
  /** New content: an own file's, or the shared file's (changes it for every service that mounts it). */
  const saveContent = (content: string, encoding: "" | "base64", sealed: boolean) =>
    file.source === "shared" && file.shared
      ? run(stageShared(envId, { [file.shared]: { content, encoding, sealed, ...(encoding === "" && { template: file.template }) } }))
      : run(updateFile(envId, fileId, { content, encoding, sealed }));

  const savePath = async () => {
    if (path === null || cleanFilePath(path) === file.path) return setPath(null);
    const err = await setFilePath(envId, fileId, path);
    setPathError(err);
    if (!err) setPath(null);
  };
  const saveMode = async () => {
    if (mode === null || cleanMode(mode) === file.mode) return setMode(null);
    const bad = modeError(mode);
    if (bad) return setModeErr(bad);
    const err = await run(updateFile(envId, fileId, { mode: cleanMode(mode) }));
    setModeErr(err);
    if (!err) setMode(null);
  };
  const setTemplate = (template: boolean) =>
    file.source === "shared" && file.shared ? run(stageShared(envId, { [file.shared]: { sealed: file.sealed, template } })) : run(updateFile(envId, fileId, { template }));
  const upload = async (f: File) => {
    const c = await readUpload(envId, f);
    if ("error" in c) return setError(c.error);
    await saveContent(c.content, c.encoding, !unseal && file.sealed && file.source !== "variable");
  };
  const pickSource = (s: FileSource) => {
    setError(undefined);
    if (s === file.source) return setPending(null);
    if (s === "text" && file.source !== "upload") return void ownText();
    setPending(s);
  };
  /** From a variable or a shared file, Text starts as an own copy of what it showed (shared: its content, read first unless it is a secret). */
  const ownText = async () => {
    try {
      const c = file.source === "shared" && !file.sealed ? await readContent(envId, fileId) : { content: "", encoding: "" as const };
      await run(updateFile(envId, fileId, { content: c.content, encoding: c.encoding, sealed: false }), `${file.name} is now its own text`);
    } catch (e) {
      setError(`Couldn't read ${file.name} to copy it: ${errorText(e)}`);
    }
  };

  /** Secret on: the content goes again, sealed (it is read back first: a secret can't be turned on without it). */
  const makeSecret = async () => {
    try {
      const c = await readContent(envId, fileId);
      await saveContent(c.content, c.encoding, true);
    } catch (e) {
      setError(`Couldn't read ${file.name} to seal it: ${errorText(e)}`);
    }
  };
  /** Secret off: a secret is never sent back, so the content has to be typed or uploaded again. */
  const unsealFile = () => {
    setPending(file.source === "upload" ? "upload" : null);
    setUnseal(true);
    requestAnimationFrame(() => editorRef.current?.focus());
  };

  const onKeyDown = (e: KeyboardEvent) => {
    if (e.key !== "Escape" || e.defaultPrevented) return;
    if ((e.target as HTMLElement).closest("input, textarea, [role=dialog]")) return;
    e.preventDefault();
    onClose();
  };

  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- Escape closes the panel from anywhere inside it
    <section ref={inOrder} aria-label={`${file.name} file panel`} className="h-full" onKeyDown={onKeyDown}>
      <DropArea label={`Drop to replace ${file.name}`} onFiles={(fs) => void upload(fs[0]!)} className="-mx-1 flex h-full flex-col gap-5 overflow-y-auto px-1 pt-4 pb-6">
        <header className="flex items-center gap-3" onContextMenu={menu}>
          <span className="grid size-11 shrink-0 place-items-center rounded-md bg-surface-2 text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
            <FileIcon file={file} size={22} />
          </span>
          <div className="min-w-0 flex-1">
            <div className="flex items-center gap-2">
              <h2 className="truncate font-display text-[26px] leading-9 font-semibold tracking-[-0.01em] text-fg">{file.name}</h2>
              {staged && (
                <Tip content="Its service has staged changes">
                  <span className="size-1.5 shrink-0 rounded-full bg-staged" />
                </Tip>
              )}
            </div>
            <div className="truncate text-xs text-fg-subtle">
              File of <span className="text-fg-muted">{owner.name}</span>
              {file.source === "shared" && (
                <>
                  , shared as <span className="font-mono text-fg-muted">{file.shared}</span>
                </>
              )}
            </div>
          </div>
          <IconButton label="Close panel" shortcut={["escape"]} icon={X} onClick={onClose} />
        </header>

        <div className="grid grid-cols-[1fr_88px] items-start gap-2">
          <Field label="Path" htmlFor="k-file-path" error={pathError} hint={pathError ? undefined : `Where ${owner.name} sees this file. Missing folders are created.`}>
            <Input
              id="k-file-path"
              ref={pathRef}
              mono
              spellCheck={false}
              autoComplete="off"
              value={path ?? file.path}
              aria-invalid={!!pathError}
              onChange={(e) => {
                setPath(e.target.value);
                setPathError(e.target.value.trim() ? pathProblem(owner, e.target.value, fileId) : undefined);
              }}
              onKeyDown={(e) => {
                if (e.key === "Enter") void savePath();
                if (e.key === "Escape") {
                  e.preventDefault();
                  setPath(null);
                  setPathError(undefined);
                }
              }}
              onBlur={() => void savePath()}
            />
          </Field>
          <Field label="Mode" htmlFor="k-file-mode" error={modeErr} hint={modeErr ? undefined : "Octal"}>
            <Input
              id="k-file-mode"
              mono
              spellCheck={false}
              autoComplete="off"
              inputMode="numeric"
              maxLength={5}
              value={mode ?? file.mode}
              aria-invalid={!!modeErr}
              title="Permission bits, e.g. 0444 (read-only, the default) or 0640"
              onChange={(e) => {
                setMode(e.target.value);
                setModeErr(e.target.value.trim() ? modeError(e.target.value) : undefined);
              }}
              onKeyDown={(e) => {
                if (e.key === "Enter") void saveMode();
                if (e.key === "Escape") {
                  e.preventDefault();
                  setMode(null);
                  setModeErr(undefined);
                }
              }}
              onBlur={() => void saveMode()}
            />
          </Field>
        </div>

        <div className="flex flex-col gap-3">
          <div className="flex h-6 items-center justify-between">
            <span className="text-xs font-medium text-fg-muted">Content</span>
            <Segmented size="sm" aria-label="Where the content comes from" value={shown} onChange={pickSource} items={sources} />
          </div>
          <AnimatePresence initial={false} mode="popLayout">
            <motion.div key={shown} initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} transition={snappy}>
              {shown === "upload" ? (
                <UploadBody file={file} pending={pending === "upload"} onPick={() => uploadRef.current?.click()} onDownload={() => void downloadFile(envId, fileId)} />
              ) : shown === "variable" ? (
                <VariableBody ownerId={owner.id} file={file} onPick={(variable) => void run(updateFile(envId, fileId, { variable }), `${file.name} now takes ${variable}'s value`)} />
              ) : shown === "shared" && pending === "shared" ? (
                <SharedPick list={sharedList ?? []} onPick={(name) => void run(updateFile(envId, fileId, { shared: name }), `${file.name} now mounts ${name}`)} />
              ) : (
                <Editor
                  key={unseal ? "unseal" : "edit"}
                  envId={envId}
                  ownerId={owner.id}
                  file={file}
                  shared={shared}
                  replace={unseal || file.source === "upload"}
                  sealed={unseal ? false : file.sealed}
                  editorRef={(el) => (editorRef.current = el)}
                  onSave={(text, sealed) => saveContent(text, "", sealed)}
                  onCancel={() => (setUnseal(false), setPending(null))}
                />
              )}
            </motion.div>
          </AnimatePresence>
          <input
            ref={uploadRef}
            type="file"
            hidden
            onChange={(e) => {
              const f = e.target.files?.[0];
              e.target.value = "";
              if (f) void upload(f);
            }}
          />
          <AnimatePresence initial={false}>
            {error && (
              <motion.p key="err" role="alert" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={snappy} className="overflow-hidden text-xs text-danger">
                {error}
              </motion.p>
            )}
          </AnimatePresence>
        </div>

        <div className="flex flex-col gap-2.5 rounded-lg bg-surface p-3.5 shadow-[0_0_0_1px_var(--color-line)]">
          <Toggle
            label="Template"
            hint={file.binary ? "Uploaded bytes are never templated" : file.source === "variable" ? "The variable's own references are filled already" : "Fill ${{ VAR }} and ${{ Service.VAR }} at deploy, like variables"}
            checked={file.template}
            disabled={file.binary || file.source === "variable"}
            onChange={(v) => void setTemplate(v)}
          />
          <Toggle
            label="Secret"
            hint={file.source === "variable" ? "Seal the variable to keep its value secret" : file.sealed ? "Encrypted at rest; never shown or sent back" : "Encrypt at rest, never show it again (keys, certificates)"}
            checked={file.sealed && !unseal}
            disabled={file.source === "variable"}
            onChange={(v) => void (v ? makeSecret() : unsealFile())}
          />
        </div>
        <ReloadControl envId={envId} file={file} onError={setError} /> {/* P2b live reload */}

        {file.source === "shared" && shared && (
          <div className="flex flex-col gap-1.5">
            <span className="text-xs font-medium text-fg-muted">Mounted by</span>
            <MountedBy envId={envId} ids={shared.mountedBy} />
            <p className="flex items-center gap-1.5 text-2xs text-fg-subtle">
              <Info size={11} aria-hidden className="shrink-0" />
              Editing a shared file stages the change for every service that mounts it.
            </p>
          </div>
        )}

        <div className="grid grid-cols-2 gap-2">
          <Tip content={file.sealed ? "Secret: write-only" : undefined}>
            <span className="block">
              <Button className="w-full" icon={Download} disabled={file.sealed} onClick={() => downloadFile(envId, fileId)}>
                Download
              </Button>
            </span>
          </Tip>
          <Tip content={file.template || file.source === "variable" ? "As a deployment would get it now, secrets masked" : "Not a template: the same as Download"}>
            <span className="block">
              <Button className="w-full" icon={FileDown} disabled={!file.template && file.source !== "variable"} onClick={() => downloadFile(envId, fileId, true)}>
                Download rendered
              </Button>
            </span>
          </Tip>
        </div>

        <div className="mt-auto flex flex-col gap-2 border-t border-line pt-4">
          {/* Make shared / Unshare (D46): same place for both, only the label changes. */}
          <Tip content={(file.source === "shared" ? cannotUnshare(shared) : cannotShare(file)) || (file.source === "shared" ? `Keep an own copy of ${file.shared}; the others keep the shared file` : "Turn it into a shared file other services can mount too")}>
            <span className="block">
              <Button
                className="w-full"
                variant="outline"
                icon={Share2}
                disabled={!!(file.source === "shared" ? cannotUnshare(shared) : cannotShare(file))}
                onClick={() => (file.source === "shared" ? unshareFile(envId, fileId) : shareFile(envId, fileId))}
              >
                {file.source === "shared" ? "Unshare (own copy)" : "Make shared"}
              </Button>
            </span>
          </Tip>
          <Button variant="outline" icon={Unlink} onClick={() => detachFile(envId, fileId)}>
            {file.source === "shared" ? `Unmount from ${owner.name}` : `Detach from ${owner.name}`}
          </Button>
          <Button variant="danger" icon={Trash2} onClick={() => deleteFile(envId, fileId)}>
            {file.source === "shared" ? "Delete shared file" : "Delete file"}
          </Button>
        </div>
      </DropArea>
    </section>
  );
}

function Toggle({ label, hint, checked, disabled, onChange }: { label: string; hint: string; checked: boolean; disabled?: boolean; onChange(v: boolean): void }) {
  const id = `k-file-${label.toLowerCase()}`;
  return (
    <div className="flex items-center justify-between gap-3">
      <div className="min-w-0">
        <label htmlFor={id} className="text-sm text-fg">
          {label}
        </label>
        <div className="truncate text-2xs text-fg-subtle">{hint}</div>
      </div>
      <Switch id={id} checked={checked} disabled={disabled} onCheckedChange={onChange} />
    </div>
  );
}

/**
 * The text editor: ${{ }} completion when the file is a template, a rendered preview, a masked
 * box with Replace… for a secret. Unsaved edits show a bar; ⌘S or ⌘↵ stages them.
 */
export function Editor({
  envId,
  ownerId,
  file,
  shared,
  replace,
  sealed,
  editorRef,
  onSave,
  onCancel,
}: {
  envId: string;
  ownerId: string;
  file: FileView;
  shared?: SharedFileView;
  /** Start with an empty editor that replaces the content (unsealing, or an uploaded binary becoming text). */
  replace: boolean;
  /** Whether the saved content is a secret. */
  sealed: boolean;
  editorRef(el: HTMLTextAreaElement | HTMLInputElement | null): void;
  onSave(text: string, sealed: boolean): Promise<string | undefined>;
  onCancel(): void;
}) {
  const catalog = useVarCatalog(envId).data;
  const spring = useSpring("snappy");
  const [view, setView] = useState<"source" | "rendered">("source");
  const [draft, setDraft] = useState<string | null>(null);
  // Replacing a secret (or turning it off, or an uploaded binary into text): an empty editor, nothing read back.
  const [replacing, setReplacing] = useState(replace);
  const writeOnly = file.sealed || file.binary;
  const needFetch = file.content === undefined && !writeOnly;
  const fetched = useQuery({
    queryKey: textKey(file.id, file.digest), // another text is another entry: an old one is never edited and saved over it
    queryFn: async () => asText(await (await api.fileContent(ownerId, file.id)).arrayBuffer()),
    enabled: needFetch,
    staleTime: 0,
  });
  const rendered = useQuery({
    queryKey: [...textKey(file.id, file.digest), "rendered"],
    queryFn: async () => (await api.fileContent(ownerId, file.id, { rendered: true })).text(),
    enabled: view === "rendered",
    staleTime: 0,
  });
  const base = writeOnly || replacing ? "" : (file.content ?? fetched.data);
  const text = draft ?? base ?? "";
  const dirty = draft !== null && draft !== base;

  const save = async () => {
    // The view answers with the new digest; its text is here already, so nothing old shows in between.
    if (!sealed) queryClient.setQueryData(textKey(file.id, textDigest(text)), text);
    const err = await onSave(text, sealed);
    if (!err) {
      setDraft(null);
      setReplacing(false);
    }
  };
  const keys = (e: KeyboardEvent<HTMLTextAreaElement | HTMLInputElement>) => {
    if ((e.key === "s" || e.key === "Enter") && (e.metaKey || e.ctrlKey)) {
      e.preventDefault();
      if (dirty || replacing) void save();
    }
  };

  if (writeOnly && !replacing && !replace)
    return (
      <div className="flex items-center gap-3 rounded-lg bg-surface p-3.5 shadow-[0_0_0_1px_var(--color-line)]">
        <span className="grid size-8 shrink-0 place-items-center rounded-md bg-surface-2 text-fg-muted">{file.sealed ? <Lock size={15} aria-hidden /> : <Upload size={15} aria-hidden />}</span>
        <div className="min-w-0 flex-1">
          <div className="font-mono text-sm tracking-widest text-fg-muted">{file.sealed ? "••••••••••••" : `${bytes(file.sizeBytes)} of bytes`}</div>
          <div className="truncate text-2xs text-fg-subtle">{file.sealed ? "Secret: encrypted, write-only. Replace it to change it." : "Binary: download it, or drop a new file here."}</div>
        </div>
        <Button size="sm" variant="outline" onClick={() => (setReplacing(true), setDraft(""))}>
          Replace…
        </Button>
      </div>
    );

  const canPreview = file.template && !replacing;
  return (
    <div className="flex flex-col gap-2">
      {(canPreview || replacing) && (
        <div className="flex h-6 items-center justify-between">
          <span className="truncate text-2xs text-fg-subtle">
            {replacing ? (sealed ? "The new secret content. It is encrypted and never shown again." : file.sealed ? "Type or paste the content again: a secret is never sent back. Saved as a normal file." : "New content: it replaces the current file when you save.") : view === "rendered" ? "Your saved draft as a deployment would get it now; secrets masked" : "Type ${{ for variables"}
          </span>
          {canPreview && (
            <Segmented
              size="sm"
              aria-label="Show"
              value={view}
              onChange={setView}
              items={[
                { value: "source", label: "Source" },
                { value: "rendered", label: "Rendered" },
              ]}
            />
          )}
        </div>
      )}
      <div className="relative min-h-56">
        <AnimatePresence initial={false} mode="popLayout">
          {view === "rendered" && canPreview ? (
            <motion.pre
              key="rendered"
              initial={{ opacity: 0 }}
              animate={{ opacity: 1 }}
              exit={{ opacity: 0 }}
              transition={spring}
              aria-busy={rendered.isFetching}
              className="max-h-[50vh] min-h-56 overflow-auto rounded-md bg-surface-2 px-2.5 py-1.5 font-mono text-xs leading-5 whitespace-pre-wrap text-fg-muted shadow-[0_0_0_1px_var(--color-line)]"
            >
              {rendered.isError ? <span className="text-danger">{errorText(rendered.error)}</span> : rendered.data === undefined ? <Pending /> : rendered.data || <span className="text-fg-subtle">(empty)</span>}
            </motion.pre>
          ) : needFetch && fetched.isError && draft === null && !replacing ? (
            // No editor: what is typed into an empty one would replace the file.
            <motion.div key="failed" role="alert" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={spring} className="flex min-h-56 flex-col items-center justify-center gap-2.5 rounded-md bg-surface-2 p-4 text-center text-xs text-pretty text-danger">
              Couldn't load the content: {errorText(fetched.error)}
              <Button size="sm" variant="outline" icon={RotateCcw} onClick={() => fetched.refetch()}>
                Try again
              </Button>
            </motion.div>
          ) : needFetch && fetched.isPending && draft === null && !replacing ? (
            <motion.div key="loading" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} className="flex min-h-56 flex-col gap-2 rounded-md bg-surface-2 p-2.5">
              <Skeleton className="h-3 w-3/4" />
              <Skeleton className="h-3 w-1/2" />
              <Skeleton className="h-3 w-2/3" />
            </motion.div>
          ) : (
            <motion.div key="source" data-keeps-keys initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={spring}>
              {fetched.isError && !replacing ? (
                <p role="alert" className="mb-2 text-xs text-danger">
                  Couldn't load the content: {errorText(fetched.error)}
                </p>
              ) : null}
              {file.template && !replacing ? (
                <RefField
                  multiline
                  fieldRef={editorRef}
                  aria-label={`${file.name} content`}
                  className="max-h-[50vh] min-h-56 leading-5"
                  value={text}
                  catalog={catalog}
                  selfId={ownerId}
                  placeholder={"# Type ${{ to reference a variable\nlisten 8080;"}
                  onChange={setDraft}
                  onKeyDown={keys}
                />
              ) : (
                <Textarea
                  ref={editorRef}
                  mono
                  spellCheck={false}
                  aria-label={`${file.name} content`}
                  className="max-h-[50vh] min-h-56 w-full"
                  value={text}
                  placeholder={replacing ? "Paste or type the new content" : ""}
                  onChange={(e) => setDraft(e.target.value)}
                  onKeyDown={keys}
                />
              )}
            </motion.div>
          )}
        </AnimatePresence>
      </div>
      {/* The save bar's row is always reserved, so it appearing never moves what's below. */}
      <div className="flex h-8 items-center justify-between gap-2">
        <AnimatePresence initial={false}>
          {(dirty || replacing) && (
            <motion.div key="bar" className="flex w-full items-center justify-between gap-2" initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, y: 4, transition: { duration: 0.1 } }} transition={spring}>
              <span className="truncate text-2xs text-fg-subtle">
                {shared ? `Unsaved: changes ${shared.name} for ${shared.mountedBy.length} ${shared.mountedBy.length === 1 ? "service" : "services"}` : "Unsaved"} · {bytes(new TextEncoder().encode(text).length)}
              </span>
              <span className="flex shrink-0 gap-1.5">
                <Button
                  size="sm"
                  variant="ghost"
                  icon={RotateCcw}
                  onClick={() => {
                    setDraft(null);
                    setReplacing(false);
                    if (replace) onCancel();
                  }}
                >
                  {replacing ? "Cancel" : "Revert"}
                </Button>
                <Button size="sm" onClick={save}>
                  Save
                </Button>
              </span>
            </motion.div>
          )}
        </AnimatePresence>
      </div>
    </div>
  );
}

/** The network spinner, only once the request has taken a moment (no flash on fast answers). */
function Pending() {
  const [show, setShow] = useState(false);
  useEffect(() => {
    const t = setTimeout(() => setShow(true), 300);
    return () => clearTimeout(t);
  }, []);
  return <span className="inline-flex items-center gap-2 text-fg-subtle">{show && <SpinnerFill size={12} />}Rendering…</span>;
}

function UploadBody({ file, pending, onPick, onDownload }: { file: FileView; pending: boolean; onPick(): void; onDownload(): void }) {
  return (
    <div className="flex flex-col items-center gap-2 rounded-lg border border-dashed border-line bg-surface px-4 py-6 text-center">
      <Upload size={20} aria-hidden className="text-fg-subtle" />
      <div className="text-sm text-fg">{pending ? "Drop a file here, or choose one" : `${file.name} · ${file.sealed ? "secret" : bytes(file.sizeBytes)}`}</div>
      <div className="text-2xs text-fg-subtle">Text files stay editable; anything else is stored as bytes and never templated.</div>
      <div className="mt-1 flex gap-2">
        <Button size="sm" icon={Upload} onClick={onPick}>
          {pending ? "Choose file…" : "Upload a new one…"}
        </Button>
        {!pending && !file.sealed && (
          <Button size="sm" variant="ghost" icon={Download} onClick={onDownload}>
            Download
          </Button>
        )}
      </div>
    </div>
  );
}

function VariableBody({ ownerId, file, onPick }: { ownerId: string; file: FileView; onPick(name: string): void }) {
  const vars = useVariables(ownerId).data;
  const value = useQuery({
    queryKey: [...fileContentKey(file.id), "variable", file.variable],
    queryFn: async () => (await api.fileContent(ownerId, file.id)).text(),
    enabled: file.source === "variable",
    staleTime: 0,
  });
  const items = (vars ?? []).map((v) => ({
    value: v.name,
    label: v.name,
    description: v.sealed ? "Sealed: the file stays secret" : v.platform ? "Set by Kild" : (v.value ?? "").slice(0, 60) || "(empty)",
    badge: v.sealed ? "Secret" : v.platform ? "Kild" : undefined,
  }));
  return (
    <div className="flex flex-col gap-2">
      <Field hint="The file is this variable's value at deploy (its references filled). Add variables in the Variables tab.">
        <Select aria-label="Variable" placeholder={vars ? (items.length ? "Pick a variable…" : "No variables yet") : "Loading variables…"} value={file.variable ?? null} items={items} onChange={onPick} className="w-full" />
      </Field>
      {file.source === "variable" && (
        <pre className="max-h-48 min-h-16 overflow-auto rounded-md bg-surface-2 px-2.5 py-1.5 font-mono text-xs leading-5 whitespace-pre-wrap text-fg-muted shadow-[0_0_0_1px_var(--color-line)]">
          {value.isError ? <span className="text-danger">{errorText(value.error)}</span> : value.data === undefined ? <Pending /> : value.data || <span className="text-fg-subtle">(empty)</span>}
        </pre>
      )}
    </div>
  );
}

function SharedPick({ list, onPick }: { list: SharedFileView[]; onPick(name: string): void }) {
  return (
    <Field hint={list.length ? "Every service that mounts it gets the same content, each at its own path." : "No shared files yet: use Make shared on a file, or create one from a service's Files tab (Mount a file, Shared)."}>
      <Select
        aria-label="Shared file"
        placeholder={list.length ? "Pick a shared file…" : "No shared files yet"}
        value={null}
        items={list.map((s) => ({
          value: s.name,
          label: s.name,
          description: `${s.mountedBy.length ? `Mounted by ${s.mountedBy.length}` : "Not mounted"} · ${s.sealed ? "secret" : bytes(s.sizeBytes)}`,
        }))}
        onChange={onPick}
        className="w-full"
      />
    </Field>
  );
}
