// The Shell tab's in-browser backend for ?mock=1: replicas, sessions, SSH info
// and a fake terminal socket running a tiny pretend shell (echo, ls, pwd, …)
// that speaks the real protocol, sessions and resume included.
import { ApiError } from "@/api/api";
import type { ShellApi, ShellSessionInfo, SshKey } from "./api";
import type { SocketLike } from "./protocol";
import { vmTty, type Tty } from "@/mock/vm";
import { decodeBase64, fingerprint, parseWireKey } from "./sshkey";

interface Sess {
  info: ShellSessionInfo;
  out: Uint8Array[];
  bytes: number;
  line: string;
  cwd: string;
  sock: FakeShellSocket | null;
  /** A machine's console instead of a shell (mock/vm.ts). */
  tty?: Tty;
}

const sessions = new Map<string, Sess>();
let keys: SshKey[] = [];
const te = new TextEncoder();
const files: Record<string, string[]> = { "/app": ["node_modules", "package.json", "server.js", "README.md"], "/": ["app", "bin", "etc", "home", "tmp", "usr", "var"] };

function run(s: Sess, cmd: string): string | null {
  if (s.tty) return s.tty.enter(cmd);
  const [name = "", ...args] = cmd.trim().split(/\s+/);
  switch (name) {
    case "":
      return "";
    case "exit":
    case "logout":
      return null;
    case "echo":
      return args.join(" ") + "\n";
    case "pwd":
      return s.cwd + "\n";
    case "whoami":
      return "root\n";
    case "hostname":
      return `${s.info.resourceName}-${s.info.replica}\n`;
    case "date":
      return new Date().toString() + "\n";
    case "uname":
      return args.includes("-a") ? "Linux mock 6.8.0-kild #1 SMP x86_64 GNU/Linux\n" : "Linux\n";
    case "ls":
      return (files[args[0] ?? s.cwd] ?? []).map((f) => (f.includes(".") ? f : `\x1b[1;34m${f}\x1b[0m`)).join("  ") + "\n";
    case "cd":
      s.cwd = args[0] && files[args[0]] ? args[0] : args[0] ? s.cwd : "/app";
      return args[0] && !files[args[0]] ? `sh: cd: ${args[0]}: No such file or directory\n` : "";
    case "env":
      return "PORT=3000\nNODE_ENV=production\nHOME=/root\nTERM=xterm-256color\n";
    case "clear":
      return "\x1b[2J\x1b[H";
    case "help":
      return "Mock shell. Try: echo, ls, cd, pwd, whoami, hostname, date, uname -a, env, clear, exit\n";
    default:
      return `sh: ${name}: not found\n`;
  }
}

const prompt = (s: Sess) => s.tty?.prompt() ?? `root@${s.info.resourceName}-${s.info.replica}:${s.cwd}# `;

class FakeShellSocket implements SocketLike {
  binaryType: BinaryType = "arraybuffer";
  readyState = 0;
  onopen: SocketLike["onopen"] = null;
  onmessage: SocketLike["onmessage"] = null;
  onclose: SocketLike["onclose"] = null;
  onerror: SocketLike["onerror"] = null;
  private s: Sess | null = null;

  constructor(url: string) {
    const u = new URL(url);
    const rid = decodeURIComponent(u.pathname.split("/")[3] ?? "");
    const want = u.searchParams.get("session");
    const offset = Number(u.searchParams.get("offset") ?? 0);
    setTimeout(() => this.start(rid, want, offset, Number(u.searchParams.get("replica") ?? 0)), 180);
  }

  private start(rid: string, want: string | null, offset: number, replica: number) {
    this.readyState = 1;
    this.onopen?.(new Event("open"));
    let s = want ? sessions.get(want) : undefined;
    if (want && !s) return this.error("session_ended", "That session has ended", "It exited, timed out or was closed. Open a new one.");
    const resumed = !!s;
    if (!s) {
      const id = `tsn_${Math.random().toString(36).slice(2, 10)}`;
      s = { info: { id, resourceId: rid, resourceName: "app", environmentId: "", replica, shell: rid.startsWith("sandbox_") ? "/bin/zsh" : "/bin/sh", source: "web", startedMs: Date.now() }, out: [], bytes: 0, line: "", cwd: "/app", sock: null, tty: vmTty(rid) };
      if (s.tty) s.info.shell = "console";
      const it = s;
      s.tty?.onOff(() => (sessions.delete(id), it.sock?.exit(it, 0, "The machine went off.")));
      sessions.set(id, s);
    }
    if (s.sock && s.sock !== this) s.sock.kick();
    s.sock = this;
    this.s = s;
    this.ctl({ type: "session", id: s.info.id, replica: s.info.replica, shell: s.info.shell, resumed, offset: resumed ? offset : 0, startedMs: s.info.startedMs });
    if (resumed) {
      let at = 0;
      for (const chunk of s.out) {
        if (at + chunk.length > offset) this.bin(chunk.slice(Math.max(0, offset - at)));
        at += chunk.length;
      }
    } else this.emit(s.tty ? s.tty.greet + prompt(s) : `\x1b[2mConnected to a mock container. Type help.\x1b[0m\r\n${prompt(s)}`);
  }

  private emit(text: string) {
    const b = te.encode(text);
    this.s!.out.push(b);
    this.s!.bytes += b.length;
    this.bin(b);
  }
  private bin(b: Uint8Array) {
    const copy = new Uint8Array(b);
    this.onmessage?.(new MessageEvent("message", { data: copy.buffer }));
  }
  private ctl(m: object) {
    this.onmessage?.(new MessageEvent("message", { data: JSON.stringify(m) }));
  }
  private error(code: string, title: string, detail: string) {
    this.ctl({ type: "error", errorCode: code, title, detail });
    this.close(1008, code);
  }
  kick() {
    this.ctl({ type: "detached", reason: "Opened in another tab or window." });
    this.s = null;
    this.close(1000, "detached");
  }

  send(data: string | ArrayBufferLike | ArrayBufferView) {
    const s = this.s;
    if (!s || this.readyState !== 1) return;
    if (typeof data === "string") {
      const m = JSON.parse(data) as { type: string };
      if (m.type === "ping") this.ctl({ type: "pong" });
      if (m.type === "close") this.exit(s, 0, "closed");
      return;
    }
    const bytes = ArrayBuffer.isView(data) ? new Uint8Array(data.buffer, data.byteOffset, data.byteLength) : new Uint8Array(data);
    for (const ch of new TextDecoder().decode(bytes)) {
      if (ch === "\r" || ch === "\n") {
        const out = run(s, s.line);
        s.line = "";
        if (out === null) return this.exit(s, 0, "exited");
        this.emit(`\r\n${out.replace(/\n/g, "\r\n")}${prompt(s)}`);
      } else if (ch === "\x7f" || ch === "\b") {
        if (s.line) {
          s.line = s.line.slice(0, -1);
          this.emit("\b \b");
        }
      } else if (ch === "\x03") {
        s.line = "";
        this.emit(`^C\r\n${prompt(s)}`);
      } else if (ch === "\x0c") {
        this.emit(`\x1b[2J\x1b[H${prompt(s)}${s.line}`);
      } else if (ch >= " ") {
        s.line += ch;
        if (s.tty?.echo() !== false) this.emit(ch);
      }
    }
  }

  private exit(s: Sess, code: number, reason: string) {
    if (!s.tty) this.emit("\r\nlogout\r\n");
    sessions.delete(s.info.id);
    this.ctl({ type: "exit", code, reason });
    this.close(1000, "session ended");
  }

  close(code = 1000, reason = "") {
    if (this.readyState === 3) return;
    this.readyState = 3;
    if (this.s?.sock === this) this.s.sock = null;
    setTimeout(() => this.onclose?.(new CloseEvent("close", { code, reason })), 0);
  }
}

export function mockShellApi(): ShellApi {
  return {
    replicas: async () => ({
      replicas: [
        { index: 0, handle: "mock-0", startedMs: Date.now() - 3_600_000, healthy: true },
        { index: 1, handle: "mock-1", startedMs: Date.now() - 1_800_000, healthy: true },
      ],
      deploymentId: "dep_mock",
      shell: true,
      files: true,
      portForward: true,
    }),
    sessions: async () => [...sessions.values()].map((s) => s.info),
    endSession: async (id) => {
      const s = sessions.get(id);
      if (!s) throw new ApiError(404, "That session has ended", "It already exited or was closed.", "session_ended");
      s.sock?.send(JSON.stringify({ type: "close" }));
      sessions.delete(id);
    },
    ssh: async (rid) => {
      const user = /^(sandbox|devbox)_/.test(rid ?? "") ? rid : rid ? "app.production.demo" : undefined; // a sandbox is reached by its id
      return {
        enabled: true,
        listening: true,
        port: 2222,
        host: location.hostname,
        fingerprint: "SHA256:mOcKk1ldH0stK3yF1ngerpr1ntAbCdEfGhIjKlMnOp",
        publicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockKildHostKeyMockKildHostKey",
        command: user ? `ssh ${user}@${location.hostname} -p 2222` : undefined,
        user,
        knownHosts: `[${location.hostname}]:2222 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockKildHostKeyMockKildHostKey`,
        keys,
      };
    },
    setSshKeys: async (text) => {
      const out: SshKey[] = [];
      text.split("\n").forEach((raw, i) => {
        const line = raw.trim();
        if (!line || line.startsWith("#")) return;
        const [type = "", body = "", ...c] = line.split(/\s+/);
        if (!/^(ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp\d+|sk-ssh-ed25519@openssh\.com|sk-ecdsa-sha2-nistp256@openssh\.com)$/.test(type) || body.length < 20)
          throw new ApiError(422, "Not a public key", `Line ${i + 1} is not an SSH public key. Paste the .pub file (e.g. ~/.ssh/id_ed25519.pub), never the private key. Make one with: ssh-keygen -t ed25519`, "invalid");
        out.push({ type, fingerprint: `SHA256:${body.slice(-43)}`, comment: c.join(" "), line });
      });
      // Real fingerprints for real keys, so /ssh/authorize recognises a key it added.
      for (const k of out) {
        const w = decodeBase64(k.line.split(/\s+/)[1] ?? "");
        if (w && typeof parseWireKey(w) !== "string") k.fingerprint = await fingerprint(w);
      }
      keys = out;
      return out;
    },
    socket: (url) => new FakeShellSocket(url),
  };
}
