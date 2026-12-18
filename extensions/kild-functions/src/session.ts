// One function's state in this editor: the function, your working copy, the
// runner's check, recent invocations, and the live stream that keeps them
// current. The file system and the panel both read from here.
import * as vscode from "vscode";
import { Api, ApiError, type Check, type FnFile, type FunctionView, type Invocation, type Spec, type Workcopy } from "./api";
import { diffFiles, prepend, serial, withSettings } from "./logic";

export type CheckState = { state: "idle" | "checking" | "done"; result?: Check; error?: string };

export class Session {
  fn?: FunctionView;
  wc?: Workcopy;
  check: CheckState = { state: "idle" };
  invocations: Invocation[] = [];
  error?: string;
  /** Last modified time per path, so VS Code sees a newer file after a change from elsewhere. */
  readonly mtimes = new Map<string, number>();
  readonly created = Date.now();

  private readonly changed = new vscode.EventEmitter<void>();
  /** The state changed (the panel and status bar redraw). */
  readonly onChange = this.changed.event;
  private readonly filesChanged = new vscode.EventEmitter<{ created: string[]; changed: string[]; deleted: string[] }>();
  /** Files changed on the server side (another editor, the agent, a discard): the file system fires them. */
  readonly onFiles = this.filesChanged.event;

  private live?: EventSource;
  private checkTimer?: ReturnType<typeof setTimeout>;
  private checkSeq = 0;

  constructor(readonly api: Api) {}

  /** This tab's id on its saves and in their live events. */
  readonly sessionId = Array.from(crypto.getRandomValues(new Uint8Array(12)), (b) => b.toString(16).padStart(2, "0")).join(""); // not randomUUID: it needs HTTPS
  /** Saves and adopting a working copy saved elsewhere run one at a time, so each save sends the version before it. */
  private readonly queue = serial();

  /** Where the settings file's JSON schema is ($schema in .kild/function.json). */
  schema?: string;

  /** The files the editor shows: the code, and .kild/function.json (triggers and limits). */
  get files(): FnFile[] {
    return withSettings(this.wc?.spec, this.schema);
  }

  /** Only the function's code files. */
  get codeFiles(): FnFile[] {
    return this.wc?.spec.files ?? [];
  }

  async load() {
    try {
      const [fn, wc, inv] = await Promise.all([this.api.fn(), this.api.workcopy(), this.api.invocations(this.limit()).catch(() => ({ items: [] }))]);
      this.fn = fn;
      this.invocations = inv.items ?? [];
      this.error = undefined;
      this.adopt(wc);
      this.connect();
      this.scheduleCheck(true);
    } catch (e) {
      this.error = e instanceof ApiError ? e.message : String(e);
      this.changed.fire();
      throw e;
    }
  }

  limit = () => vscode.workspace.getConfiguration("kild").get<number>("invocations.limit", 25);

  /** Take a working copy from the server, firing file changes for what differs. */
  adopt(wc: Workcopy) {
    const before = this.files;
    this.wc = wc;
    const d = diffFiles(before, withSettings(wc.spec, this.schema));
    const now = Date.now();
    for (const p of [...d.created, ...d.changed]) this.mtimes.set(p, now);
    for (const p of d.deleted) this.mtimes.delete(p);
    if (d.any) this.filesChanged.fire(d);
    this.changed.fire();
  }

  /** Save a change of the working copy (a file save, delete or rename). */
  save(change: { files?: FnFile[]; delete?: string[]; rename?: Record<string, string>; spec?: Spec }, overwrite = false) {
    return this.queue(async () => {
      const wc = await this.api.save({ ...change, baseVersion: overwrite ? undefined : this.wc?.version, client: "vscode", session: this.sessionId });
      this.adopt(wc);
      this.scheduleCheck();
      return wc;
    });
  }

  async refresh() {
    const [fn, wc] = await Promise.all([this.api.fn(), this.api.workcopy()]);
    this.fn = fn;
    this.adopt(wc);
    this.scheduleCheck(true);
  }

  /** The runner checks the working copy kild.check.delay after the last save. */
  scheduleCheck(now = false) {
    clearTimeout(this.checkTimer);
    if (!this.wc?.dirty) {
      this.check = { state: "idle" };
      this.changed.fire();
      return;
    }
    const delay = now ? 0 : vscode.workspace.getConfiguration("kild").get<number>("check.delay", 600);
    if (delay <= 0 && !now) return; // 0: check only when deploying
    this.checkTimer = setTimeout(() => void this.runCheck(), delay);
  }

  async runCheck(): Promise<CheckState> {
    if (!this.wc) return this.check;
    const seq = ++this.checkSeq;
    this.check = { ...this.check, state: "checking" };
    this.changed.fire();
    try {
      const result = await this.api.check(this.wc.spec);
      if (seq === this.checkSeq) this.check = { state: "done", result };
    } catch (e) {
      if (seq === this.checkSeq) this.check = { state: "done", error: e instanceof ApiError ? e.message : String(e) };
    }
    this.changed.fire();
    return this.check;
  }

  addInvocation(inv: Invocation) {
    this.invocations = prepend(this.invocations, inv, this.limit());
    this.changed.fire();
  }

  /** The live stream (Server-Sent Events of env.<id>): saves elsewhere, invocations, deployments. */
  private connect() {
    if (this.live || !this.fn || typeof EventSource === "undefined") return;
    const es = new EventSource(this.api.liveURL(this.fn.environmentId), { withCredentials: true });
    this.live = es;
    const data = (ev: MessageEvent) => {
      try {
        return JSON.parse(ev.data as string) as { id?: string; payload?: Record<string, unknown> };
      } catch {
        return undefined;
      }
    };
    es.addEventListener("function.workcopy", (ev) => {
      const d = data(ev as MessageEvent);
      const p = d?.payload;
      if (p?.functionId !== this.fn?.id || p?.version === this.wc?.version || (p?.session && p.session === this.sessionId)) return; // our own save
      void this.queue(async () => {
        const wc = await this.api.workcopy();
        if (wc.version !== this.wc?.version) (this.adopt(wc), this.scheduleCheck());
      }).catch(() => undefined);
    });
    es.addEventListener("function.invocation", (ev) => {
      const d = data(ev as MessageEvent);
      const inv = d?.payload as Invocation | undefined;
      if (inv && inv.functionId === this.fn?.id) this.addInvocation(inv);
    });
    let soon: ReturnType<typeof setTimeout> | undefined;
    const onDeploy = (ev: Event) => {
      const res = data(ev as MessageEvent)?.payload?.resourceId;
      if (res !== undefined && res !== this.fn?.id) return; // another resource's deployment
      clearTimeout(soon); // a deploy sends several events: refetch once
      soon = setTimeout(() => {
        void this.api.fn().then((fn) => ((this.fn = fn), this.changed.fire()), () => undefined);
        void this.api.workcopy().then((wc) => this.adopt(wc), () => undefined);
      }, 250);
    };
    for (const k of ["deployment.created", "deployment.state", "deployment.updated", "deployment.live", "deployment.failed", "deployment.crashed"]) es.addEventListener(k, onDeploy);
    es.addEventListener("resync", () => void this.refresh().catch(() => undefined));
  }

  dispose() {
    this.live?.close();
    clearTimeout(this.checkTimer);
  }
}
