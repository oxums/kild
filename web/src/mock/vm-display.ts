// A pretend screen for the demo (?mock=1): a small desktop with a terminal in
// it that takes keys, follows the window's size and answers a few commands.
// `?mockDisplay=busy|moved|drop|denied|still` shows the rarer states (still: a
// machine that keeps its own size).
import { ApiError } from "@/api/api";
import type { DisplayApi, ScreenOptions } from "@/vm/display/api";
import { untypeable } from "@/vm/display/logic";
import type { ScreenViewer } from "@/vm/display/viewer";
import { mockServer } from "./index";
import { mockVM, vmTty } from "./vm";

const scene = (() => {
  try {
    const q = new URLSearchParams(location.search).get("mockDisplay");
    if (q !== null) sessionStorage.setItem("kild.mock.display", q);
    return sessionStorage.getItem("kild.mock.display") ?? "";
  } catch {
    return "";
  }
})();
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
let opened = 0;
/** The session that has the screen; the demo has one machine with one. */
let current: string | undefined;
const ANSI = new RegExp(`${String.fromCharCode(27)}\\[[0-9;]*[A-Za-z]`, "g");
const NAMED: Record<string, string> = { Space: " ", Minus: "-", Equal: "=", Period: ".", Comma: ",", Slash: "/", Semicolon: ";", Quote: "'", Backslash: "\\", BracketLeft: "[", BracketRight: "]", Backquote: "`" };

class Desktop implements ScreenViewer {
  private canvas = document.createElement("canvas");
  private lines: string[] = [];
  private line = "";
  private at = { x: -50, y: -50 };
  private o: ScreenOptions;
  private tty;
  private off: (() => void)[] = [];
  private frame = 0;

  constructor(id: string, o: ScreenOptions) {
    this.o = o;
    this.tty = vmTty(id);
    this.print((this.tty?.greet ?? "").replace("ttyS0", "tty1"));
    const c = this.canvas;
    c.tabIndex = 0;
    c.style.cursor = "none";
    c.style.touchAction = "none";
    c.setAttribute("role", "application");
    c.setAttribute("aria-label", o.screen.getAttribute("aria-label") ?? "Screen");
    c.addEventListener("keydown", (e) => {
      if (e.key.length === 1 && !e.ctrlKey && !e.metaKey && !e.altKey) this.key(e.key);
      else if (e.key === "Enter") this.key("\n");
      else if (e.key === "Backspace") this.key("\b");
      e.preventDefault();
    });
    c.addEventListener("pointermove", (e) => {
      this.at = { x: e.offsetX, y: e.offsetY };
      this.draw();
    });
    c.addEventListener("contextmenu", (e) => e.preventDefault());
    this.set(1280, 800);
    o.screen.append(c);
    if (this.tty) this.off.push(this.tty.onOff(() => this.end("closed")));
    if (scene === "moved" && opened === 1) this.later(2500, () => this.end("taken_over:Grace Hopper"));
    if (scene === "drop" && opened === 1) this.later(2500, () => this.end("closed"));
    this.later(60, () => o.onPicture());
  }
  private later(ms: number, f: () => void) {
    const t = setTimeout(f, ms);
    this.off.push(() => clearTimeout(t));
  }
  private end(reason: string) {
    this.close();
    this.o.onEnd({ why: "closed", code: 4000, reason });
  }
  private set(width: number, height: number) {
    this.canvas.width = width;
    this.canvas.height = height;
    this.o.onSize(width, height);
    this.draw();
  }
  private print(text: string) {
    this.lines.push(...text.replace(ANSI, "").replace(/\r/g, "").replace(/\n$/, "").split("\n"));
    this.lines = this.lines.slice(-200);
  }
  private key(k: string) {
    if (k === "\b") this.line = this.line.slice(0, -1);
    else if (k === "\n") {
      const said = this.line;
      this.lines.push(this.prompt() + (this.tty?.echo() === false ? "" : said));
      this.line = "";
      const out = this.tty?.enter(said) ?? "";
      if (out) this.print(out);
    } else this.line += k;
    this.draw();
  }
  private prompt = () => (this.tty?.prompt() ?? "").replace(ANSI, "");

  private draw() {
    cancelAnimationFrame(this.frame);
    this.frame = requestAnimationFrame(() => this.paint());
  }
  private paint() {
    const { width: w, height: h } = this.canvas;
    const g = this.canvas.getContext("2d");
    if (!g) return;
    const sky = g.createLinearGradient(0, 0, w, h);
    sky.addColorStop(0, "#1b2a4a");
    sky.addColorStop(0.55, "#5a3f7d");
    sky.addColorStop(1, "#d9795d");
    g.fillStyle = sky;
    g.fillRect(0, 0, w, h);
    g.fillStyle = "#0b0d12e0";
    g.fillRect(0, 0, w, 30);
    g.fillStyle = "#e8eaf0";
    g.font = "600 13px Inter, system-ui, sans-serif";
    g.textBaseline = "middle";
    g.fillText("Activities", 14, 16);
    g.textAlign = "center";
    g.fillText(new Date().toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }), w / 2, 16);
    g.textAlign = "left";
    const [ww, wh] = [Math.min(780, w - 80), Math.min(460, h - 140)];
    const [x, y] = [Math.round((w - ww) / 2), Math.round((h - wh) / 2) + 10];
    g.shadowColor = "#0008";
    g.shadowBlur = 40;
    g.shadowOffsetY = 14;
    g.fillStyle = "#14161c";
    g.beginPath();
    g.roundRect(x, y, ww, wh, 12);
    g.fill();
    g.shadowColor = "transparent";
    g.fillStyle = "#23262f";
    g.beginPath();
    g.roundRect(x, y, ww, 36, [12, 12, 0, 0]);
    g.fill();
    ["#ff5f57", "#febc2e", "#28c840"].forEach((c, i) => {
      g.fillStyle = c;
      g.beginPath();
      g.arc(x + 20 + i * 20, y + 18, 6, 0, 7);
      g.fill();
    });
    g.fillStyle = "#aab0bd";
    g.textAlign = "center";
    g.fillText("Terminal", x + ww / 2, y + 19);
    g.textAlign = "left";
    g.font = "14px 'JetBrains Mono', ui-monospace, monospace";
    const room = Math.floor((wh - 60) / 20);
    const all = [...this.lines, `${this.prompt()}${this.tty?.echo() === false ? "" : this.line}▏`].slice(-room);
    g.save();
    g.beginPath();
    g.rect(x, y + 36, ww, wh - 36);
    g.clip();
    g.fillStyle = "#d7dce5";
    all.forEach((l, i) => g.fillText(l, x + 16, y + 58 + i * 20));
    g.restore();
    const { x: px, y: py } = this.at;
    g.beginPath();
    [[0, 0], [0, 17], [4, 13], [7, 20], [10, 19], [7, 12], [12, 12]].forEach(([dx, dy], i) => (i ? g.lineTo(px + dx!, py + dy!) : g.moveTo(px, py)));
    g.closePath();
    g.fillStyle = "#fff";
    g.strokeStyle = "#111";
    g.fill();
    g.stroke();
  }

  close() {
    current = undefined;
    cancelAnimationFrame(this.frame);
    for (const f of this.off.splice(0)) f();
    this.paint();
    const s = this.o.still;
    s.width = this.canvas.width;
    s.height = this.canvas.height;
    s.getContext("2d")?.drawImage(this.canvas, 0, 0);
    this.canvas.remove();
  }
  focus() {
    this.canvas.focus({ preventScroll: true });
  }
  release() {}
  touch() {}
  readonly follows = true;
  resize(width: number, height: number) {
    if (scene !== "still" && (width !== this.canvas.width || height !== this.canvas.height)) this.later(160, () => this.set(width, height));
  }
  keys(...codes: string[]) {
    const last = codes.at(-1) ?? "";
    if (codes.length > 1) {
      this.lines.push(`[${codes.join(" + ")}]`);
      return this.draw();
    }
    this.key(last === "Backspace" ? "\b" : last === "Enter" ? "\n" : last === "Tab" ? "  " : (NAMED[last] ?? /^(?:Key|Digit)(.)$/.exec(last)?.[1]?.toLowerCase() ?? ""));
  }
  async type(text: string, delay: number, stop?: AbortSignal, progress?: (n: number) => void) {
    const lost = untypeable(text);
    let n = 0;
    for (const c of text) {
      if (stop?.aborted) return { skipped: [], aborted: true };
      if (!lost.includes(c)) this.key(c);
      progress?.(++n);
      await sleep(delay);
    }
    return { skipped: lost, aborted: false };
  }
  picture() {
    return new Promise<Blob | null>((done) => this.canvas.toBlob(done, "image/png"));
  }
}

export const mockDisplay: DisplayApi = {
  machine: async (id) => {
    const r = mockServer()?.headResource(id);
    if (r?.kind !== "vm") throw new ApiError(404, "No such machine", "It was deleted.", "not_found");
    const v = (await mockVM().list(r.environmentId)).find((x) => x.id === id);
    if (!v) throw new ApiError(404, "No such machine", "It was deleted.", "not_found");
    return { ...v, environmentId: r.environmentId };
  },
  open: async (_id, how) => {
    await sleep(opened ? 900 : 450);
    if (scene === "denied") throw new ApiError(403, "Not allowed", "This needs the editor role on the environment. Ask an admin of the project for it.", "forbidden");
    // As the server: one at a time, and only the session before this one is replaced unasked.
    if (current && how.resume !== current && !how.takeOver) throw new ApiError(409, "Open in another window", "You have the screen of build-box open somewhere else, and it goes to one window at a time. Take over to continue here; the other one is disconnected.", "display_in_use");
    if (scene === "busy" && !how.takeOver)
      throw new ApiError(409, "Grace Hopper is using this screen", "A screen goes to one person at a time, because everyone would move the same mouse. Take over to continue here; Grace Hopper is disconnected and told that it was you.", "display_in_use");
    return (current = `dsp_${++opened}`);
  },
  viewer: async (id, _session, options) => new Desktop(id, options),
};
