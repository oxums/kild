// kildfn:/ — the function's working copy as files. Reads come from the
// session; every save, delete and rename is one PUT of the working copy, so
// "saved" means "in Kild" (nothing deploys until you deploy).
import * as vscode from "vscode";
import { ApiError, type FnFile } from "./api";
import { applySettings, childrenOf, fileBytes, fileOf, filesUnder, isBinary, kindOf, relPath, SETTINGS, SETTINGS_DIR, TYPES, withSettings } from "./logic";
import type { Session } from "./session";

export const SCHEME = "kildfn";

export class KildFS implements vscode.FileSystemProvider {
  private readonly emitter = new vscode.EventEmitter<vscode.FileChangeEvent[]>();
  readonly onDidChangeFile = this.emitter.event;
  /** Empty folders created in the explorer (they hold no file yet, so only this tab knows them). */
  private readonly dirs = new Set<string>();

  constructor(
    private readonly s: Session,
    private readonly root: vscode.Uri,
    /** Where a conflict's "theirs" goes for Compare. */
    private readonly snaps: Snapshots,
  ) {
    s.onFiles((d) => {
      const ev = (p: string, type: vscode.FileChangeType) => ({ type, uri: this.uri(p) });
      this.emitter.fire([
        ...d.created.map((p) => ev(p, vscode.FileChangeType.Created)),
        ...d.changed.map((p) => ev(p, vscode.FileChangeType.Changed)),
        ...d.deleted.map((p) => ev(p, vscode.FileChangeType.Deleted)),
      ]);
    });
  }

  uri = (p: string) => this.root.with({ path: "/" + p });

  watch(): vscode.Disposable {
    return new vscode.Disposable(() => undefined); // changes come from the session's live stream
  }

  stat(uri: vscode.Uri): vscode.FileStat {
    const p = relPath(uri.path);
    const k = kindOf(this.s.files, this.dirs, p);
    if (!k) throw vscode.FileSystemError.FileNotFound(uri);
    const f = this.s.files.find((x) => x.path === p);
    return {
      type: k === "dir" ? vscode.FileType.Directory : vscode.FileType.File,
      ctime: this.s.created,
      mtime: this.s.mtimes.get(p) ?? this.s.created,
      size: f ? fileBytes(f).byteLength : 0,
    };
  }

  readDirectory(uri: vscode.Uri): [string, vscode.FileType][] {
    const p = relPath(uri.path);
    if (kindOf(this.s.files, this.dirs, p) !== "dir") throw vscode.FileSystemError.FileNotADirectory(uri);
    return childrenOf(this.s.files, this.dirs, p).map(([n, k]) => [n, k === "dir" ? vscode.FileType.Directory : vscode.FileType.File]);
  }

  readFile(uri: vscode.Uri): Uint8Array {
    const f = this.s.files.find((x) => x.path === relPath(uri.path));
    if (!f) throw vscode.FileSystemError.FileNotFound(uri);
    return fileBytes(f);
  }

  createDirectory(uri: vscode.Uri): void {
    const p = relPath(uri.path);
    if (kindOf(this.s.files, this.dirs, p)) throw vscode.FileSystemError.FileExists(uri);
    this.dirs.add(p);
    this.emitter.fire([{ type: vscode.FileChangeType.Created, uri }]);
  }

  async writeFile(uri: vscode.Uri, content: Uint8Array, opts: { create: boolean; overwrite: boolean }): Promise<void> {
    const p = relPath(uri.path);
    const k = kindOf(this.s.files, this.dirs, p);
    if (k === "dir") throw vscode.FileSystemError.FileIsADirectory(uri);
    if (!k && !opts.create) throw vscode.FileSystemError.FileNotFound(uri);
    if (k && opts.create && !opts.overwrite) throw vscode.FileSystemError.FileExists(uri);
    if (p === SETTINGS) {
      const wc = this.s.wc;
      if (!wc) throw vscode.FileSystemError.Unavailable("The working copy is not loaded yet: wait a moment and save again.");
      let spec;
      try {
        spec = applySettings(wc.spec, new TextDecoder().decode(content));
      } catch (e) {
        throw vscode.FileSystemError.NoPermissions(e instanceof Error ? e.message : String(e));
      }
      const save = (overwrite = false) => this.s.save({ spec }, overwrite);
      return this.guard(p, () => save(), () => save(true), uri);
    }
    if (p === TYPES) throw vscode.FileSystemError.NoPermissions(`${TYPES} is written by Kild: it types the global kild API for your editor and is never bundled. Put your own types in another file.`);
    if (p.startsWith(SETTINGS_DIR + "/")) throw vscode.FileSystemError.NoPermissions(`${SETTINGS_DIR}/ is Kild's: only ${SETTINGS} and ${TYPES} live there. Put code files elsewhere.`);
    const f = fileOf(p, content);
    await this.guard(p, () => this.s.save({ files: [f] }), () => this.s.save({ files: [f] }, true), uri);
  }

  async delete(uri: vscode.Uri, opts: { recursive: boolean }): Promise<void> {
    const p = relPath(uri.path);
    const k = kindOf(this.s.files, this.dirs, p);
    if (!k || p === "") throw vscode.FileSystemError.FileNotFound(uri);
    if (p === SETTINGS || p === SETTINGS_DIR) throw vscode.FileSystemError.NoPermissions(`${SETTINGS} holds the function's triggers and limits: edit it instead of deleting it.`);
    const paths = k === "file" ? [p] : filesUnder(this.s.codeFiles, p);
    if (k === "dir") {
      if (paths.length && !opts.recursive) throw vscode.FileSystemError.NoPermissions("The folder is not empty.");
      for (const d of [...this.dirs]) if (d === p || d.startsWith(p + "/")) this.dirs.delete(d);
    }
    if (paths.length && paths.length === this.s.codeFiles.length)
      throw vscode.FileSystemError.NoPermissions("A function needs at least one file: add another file before deleting this one.");
    if (paths.length) await this.guard(p, () => this.s.save({ delete: paths }), () => this.s.save({ delete: paths }, true));
    else this.emitter.fire([{ type: vscode.FileChangeType.Deleted, uri }]);
  }

  async rename(from: vscode.Uri, to: vscode.Uri, opts: { overwrite: boolean }): Promise<void> {
    const a = relPath(from.path);
    const b = relPath(to.path);
    const k = kindOf(this.s.files, this.dirs, a);
    if (!k) throw vscode.FileSystemError.FileNotFound(from);
    if ([a, b].some((x) => x === SETTINGS_DIR || x.startsWith(SETTINGS_DIR + "/")))
      throw vscode.FileSystemError.NoPermissions(`${SETTINGS} stays where it is: it holds the function's triggers and limits, and code files cannot move into ${SETTINGS_DIR}/.`);
    if (kindOf(this.s.files, this.dirs, b) && !opts.overwrite) throw vscode.FileSystemError.FileExists(to);
    const map: Record<string, string> = {};
    for (const p of k === "file" ? [a] : filesUnder(this.s.codeFiles, a)) map[p] = b + p.slice(a.length);
    if (k === "dir" && this.dirs.delete(a)) this.dirs.add(b);
    if (Object.keys(map).length) await this.guard(a, () => this.s.save({ rename: map }), () => this.s.save({ rename: map }, true));
    else this.emitter.fire([{ type: vscode.FileChangeType.Deleted, uri: from }, { type: vscode.FileChangeType.Created, uri: to }]);
  }

  /**
   * Runs a save. The server merges saves that touch different files, so a clash means this file
   * changed here and elsewhere: one dialog asks what to do, and the save only ends once you chose
   * (no raw "Unavailable" error from VS Code unless you close it).
   */
  private async guard(p: string, run: () => Promise<unknown>, overwrite: () => Promise<unknown>, uri?: vscode.Uri) {
    const bad = (e: unknown) => vscode.FileSystemError.Unavailable(e instanceof Error ? e.message : String(e));
    try {
      return void (await run());
    } catch (e) {
      if (!(e instanceof ApiError && e.code === "workcopy_changed")) throw bad(e);
      const OVER = "Overwrite Theirs";
      const LOAD = "Load Theirs";
      const COMPARE = "Compare";
      let pick = await vscode.window.showWarningMessage(`${p} changed in two places`, { modal: true, detail: e.detail }, OVER, LOAD, ...(uri ? [COMPARE] : []));
      if (pick === COMPARE && uri) {
        const theirs = await this.s.api.workcopy().catch(() => undefined);
        this.snaps.put("theirs", withSettings(theirs?.spec, this.s.schema));
        await vscode.commands.executeCommand("vscode.diff", this.snaps.uri("theirs", p), uri, `${p} (theirs ↔ yours, not saved yet)`);
        pick = await vscode.window.showWarningMessage(`Theirs is on the left, yours on the right. Keep which ${p}?`, OVER, LOAD);
      }
      try {
        if (pick === OVER) return void (await overwrite());
        if (pick === LOAD) {
          await this.s.refresh();
          if (uri) setTimeout(() => void this.loadTheirs(uri, p), 0); // after VS Code finished this save
          return;
        }
      } catch (e2) {
        throw bad(e2);
      }
      throw vscode.FileSystemError.Unavailable(`Not saved: ${p} still differs from the copy saved elsewhere. Save again to choose.`);
    }
  }

  /** Puts the server's version of p into its open editor (and saves it: a save without changes). */
  private async loadTheirs(uri: vscode.Uri, p: string) {
    const f = this.s.files.find((x) => x.path === p);
    const doc = vscode.workspace.textDocuments.find((d) => d.uri.toString() === uri.toString());
    if (!f || isBinary(f) || !doc || doc.getText() === f.content) return;
    const edit = new vscode.WorkspaceEdit();
    edit.replace(uri, new vscode.Range(doc.positionAt(0), doc.positionAt(doc.getText().length)), f.content);
    if (await vscode.workspace.applyEdit(edit)) await doc.save();
  }
}

/** kild-base:/path — read-only text of the deployed (head revision) code, or of an earlier working copy, for diffs. */
export class Snapshots implements vscode.TextDocumentContentProvider {
  static readonly SCHEME = "kild-base";
  private readonly emitter = new vscode.EventEmitter<vscode.Uri>();
  readonly onDidChange = this.emitter.event;
  private readonly sets = new Map<string, Map<string, string>>();

  /** Keep a set of files under name; uri(name, path) shows one. */
  put(name: string, files: FnFile[]) {
    const text = (f: FnFile) => (isBinary(f) ? `(binary file, ${fileBytes(f).byteLength} bytes: not shown as text)` : f.content);
    this.sets.set(name, new Map(files.map((f) => [f.path, text(f)])));
    for (const f of files) this.emitter.fire(this.uri(name, f.path));
  }

  uri = (name: string, path: string) => vscode.Uri.from({ scheme: Snapshots.SCHEME, authority: name, path: "/" + path });

  provideTextDocumentContent(uri: vscode.Uri): string {
    return this.sets.get(uri.authority)?.get(relPath(uri.path)) ?? "";
  }
}
