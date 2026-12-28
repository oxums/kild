// The screen of a virtual machine: spice-html5 (src/vendor/spice-html5, a file
// of its own that only this page loads) with what Kild adds around it. The
// machine is not trusted, so here is also what it may not do: make a picture of
// any size, reach the clipboard, the microphone or the speakers.
import { sendCtrlAltDel, sendKey, SpiceMainConn, typeText, type SpiceMessage, type SpiceOptions } from "@/vendor/spice-html5/main.js";
import { wanted } from "./logic";

const MSG_CHANNELS_LIST = 104;
const MSG_SURFACE_CREATE = 314;
const MSG_SURFACE_DESTROY = 315;
const PRIMARY = 1;
const ANNOUNCE = 6;
/** The agent's clipboard messages: data, grab, request, release. */
const CLIPBOARD = new Set([4, 7, 8, 9]);
/** What is not announced to it: CLIPBOARD, CLIPBOARD_BY_DEMAND, CLIPBOARD_SELECTION. */
const CLIPBOARD_CAPS = (1 << 3) | (1 << 5) | (1 << 6);
/** What a message may have beside its pixels. */
const SPARE = 1 << 20;
/** A new picture that nothing draws on is shown after this. */
const REVEAL_MS = 400;
/** Characters typed before a stop is looked for. */
const CHUNK = 8;

export interface ViewerEnd {
  /** too_large: the machine asked for a picture above maxPixels. closed: a connection ended. */
  why: "too_large" | "closed";
  /** The WebSocket's close code and reason. */
  code?: number;
  reason?: string;
  width?: number;
  height?: number;
}

export interface ViewerOptions {
  /** The picture goes in here. Its first canvas is Kild's own: the last picture, kept for a change of size and a reconnect. */
  screen: HTMLElement;
  still: HTMLCanvasElement;
  socket(channel: number, id: number): WebSocket;
  maxPixels: number;
  trackpad: boolean;
  onSize(width: number, height: number): void;
  /** Something was drawn on the picture for the first time. */
  onPicture(): void;
  onEnd(e: ViewerEnd): void;
  onZoom?(ratio: number, x: number, y: number): void;
  onPan?(dx: number, dy: number): void;
}

interface Surface {
  width: number;
  height: number;
  canvas: HTMLCanvasElement;
}
interface Channel {
  wire_reader: { request(n: number): void };
}
interface Display extends Channel {
  surfaces?: Record<number, Surface>;
  primary_surface?: number;
  process_channel_message(m: SpiceMessage): boolean;
  delete_surface(id: number): void;
}

/** Keeps the machine away from the clipboard: the library shares it by itself. */
class Connection extends SpiceMainConn {
  opened?: (c: Channel, display: boolean) => void;

  override process_channel_message(m: SpiceMessage): boolean {
    if (m.type !== MSG_CHANNELS_LIST) return super.process_channel_message(m);
    const done = super.process_channel_message({ ...m, data: wanted(m.data) });
    const its = this as unknown as { display?: Channel; inputs?: Channel; cursor?: Channel };
    if (its.display) this.opened?.(its.display, true);
    for (const c of [its.inputs, its.cursor]) if (c) this.opened?.(c, false);
    return done;
  }
  override send_agent_message(type: number, message: unknown) {
    if (CLIPBOARD.has(type)) return;
    if (type === ANNOUNCE) (message as { caps: number }).caps &= ~CLIPBOARD_CAPS;
    super.send_agent_message(type, message);
  }
  override handle_clipboard_grab() {}
  override handle_clipboard_receive() {}
  override handle_clipboard_send() {}
  override handle_browser_paste() {}
  override handle_screen_focus() {}
  override handle_copy_key() {}
  override note_guest_copy() {}
}

/** What the page needs of a viewer; the demo has one of its own (mock/vm-display.ts). */
export type ScreenViewer = Pick<Viewer, "close" | "focus" | "release" | "follows" | "resize" | "keys" | "type" | "touch" | "picture">;

export class Viewer {
  private sc: Connection;
  private held = new Set<string>();
  private off: (() => void)[] = [];
  private ended = false;
  private size = { width: 0, height: 0 };
  private asked?: { width: number; height: number };

  constructor(private o: ViewerOptions) {
    const options: SpiceOptions = {
      uri: "kild",
      screen_id: o.screen.id,
      password: "",
      sync_lock_keys: true,
      touch_mode: o.trackpad ? "trackpad" : "direct",
      websocket_factory: (_uri, channel, id) => o.socket(channel, id),
      onagent: () => this.asked && this.resize(this.asked.width, this.asked.height),
      onerror: () => {}, // onstate says it too, with the reason
      onstate: (s) => {
        if (s.state === "closed" || s.state === "error") this.end({ why: "closed", code: s.detail?.code, reason: s.detail?.reason });
      },
      ontouchzoom: o.onZoom,
      ontouchpan: o.onPan,
    };
    this.sc = new Connection(options);
    this.sc.opened = (c, display) => {
      this.bound(c);
      if (display) this.watch(c as Display);
    };
    this.bound(this.sc as unknown as Channel);
    const on = <K extends keyof WindowEventMap>(t: Window | HTMLElement, k: K, f: (e: WindowEventMap[K]) => void) => {
      t.addEventListener(k, f as EventListener, true);
      this.off.push(() => t.removeEventListener(k, f as EventListener, true));
    };
    // A key that goes up while another window has the focus would repeat in the machine for ever.
    on(o.screen, "keydown", (e) => this.held.add(e.code));
    on(o.screen, "keyup", (e) => this.held.delete(e.code));
    on(window, "blur", () => this.release());
  }

  private end(e: ViewerEnd) {
    if (this.ended) return;
    this.close();
    this.o.onEnd(e);
  }

  /** Lets go of everything; the last picture stays in `still`. */
  close() {
    if (this.ended) return;
    this.release();
    this.ended = true;
    for (const f of this.off) f();
    this.sc.stop();
  }

  /** The server cannot make this page keep more than a picture's worth. */
  private bound(c: Channel) {
    const reader = c.wire_reader;
    const request = reader.request.bind(reader);
    const most = this.o.maxPixels * 4 + SPARE;
    reader.request = (n) => {
      if (n > most) this.end({ why: "too_large" });
      else request(n);
    };
  }

  private watch(d: Display) {
    const take = d.process_channel_message.bind(d);
    const drop = d.delete_surface.bind(d);
    let reveal: (() => void) | undefined;
    d.process_channel_message = (m) => {
      if (m.type === MSG_SURFACE_CREATE) {
        const v = new DataView(m.data);
        const [width, height, flags] = [v.getUint32(4, true), v.getUint32(8, true), v.getUint32(16, true)];
        // The library adds a picture at once but takes the old one away in its queue. When
        // both come in one message, the old canvas would stay, and be taken for the new one.
        const id = v.getUint32(0, true);
        if (d.surfaces?.[id]) d.delete_surface(id);
        const used = Object.values(d.surfaces ?? {}).reduce((n, s) => n + s.width * s.height, 0);
        if (used + width * height > this.o.maxPixels) {
          this.end({ why: "too_large", width, height });
          return true;
        }
        const had = document.activeElement;
        const done = take(m);
        const canvas = flags & PRIMARY ? d.surfaces?.[id]?.canvas : undefined;
        if (!canvas) return done;
        // The library gives the picture the focus: not while somebody uses the bar or a dialog.
        if (had instanceof HTMLElement && had !== document.body && !this.o.screen.contains(had)) had.focus({ preventScroll: true });
        canvas.setAttribute("aria-label", this.o.screen.getAttribute("aria-label") ?? "Screen");
        canvas.setAttribute("role", "application");
        // The old picture stays until there is something on the new one.
        canvas.style.opacity = "0";
        const show = () => {
          reveal = undefined;
          canvas.style.opacity = "1";
          this.o.onPicture();
        };
        const timer = setTimeout(show, REVEAL_MS);
        reveal = () => {
          reveal = undefined;
          clearTimeout(timer);
          requestAnimationFrame(() => requestAnimationFrame(show));
        };
        this.size = { width, height };
        this.o.onSize(width, height);
        return done;
      }
      const done = take(m);
      if (reveal && m.type >= 302 && m.type !== MSG_SURFACE_DESTROY) reveal();
      return done;
    };
    d.delete_surface = (id) => {
      const s = d.surfaces?.[id];
      if (s && id === d.primary_surface) this.keep(s.canvas);
      drop(id);
    };
  }

  private keep(from: HTMLCanvasElement) {
    if (from.style.opacity === "0" || !from.width || !from.height) return; // nothing was drawn on it yet
    this.o.still.width = from.width;
    this.o.still.height = from.height;
    this.o.still.getContext("2d")?.drawImage(from, 0, 0);
  }

  private get canvas() {
    return this.o.screen.querySelector<HTMLCanvasElement>("canvas[id^=spice_surface_]");
  }
  focus() {
    this.canvas?.focus({ preventScroll: true });
  }
  /** Lets go of every key: the keyboard belongs to the page now. */
  release() {
    for (const code of this.held) sendKey(this.sc, code, false);
    this.held.clear();
  }

  /** The machine can follow a size: its SPICE agent runs. QEMU throws the request away without one. */
  get follows() {
    return !!this.sc.agent_connected;
  }
  /** Asks the machine for a screen of this size, now or as soon as it can follow. */
  resize(width: number, height: number) {
    const w = width & ~7; // X.org takes multiples of 8
    const h = height & ~7;
    if (this.ended || w <= 0 || h <= 0) return;
    this.asked = undefined;
    if (!this.follows) this.asked = { width, height };
    else if (w !== this.size.width || h !== this.size.height) this.sc.resize_window(0, w, h, 32, 0, 0);
  }
  /** Presses the keys in order and lets go of them in reverse; the codes of KeyboardEvent. */
  keys(...codes: string[]) {
    if (codes.join() === "ControlLeft,AltLeft,Delete") return sendCtrlAltDel(this.sc);
    for (const c of codes) sendKey(this.sc, c, true);
    for (const c of codes.toReversed()) sendKey(this.sc, c, false);
  }
  /** Types the text key by key, as on a US keyboard. What that has no key for is left out, and answered. */
  async type(text: string, delay: number, stop?: AbortSignal, progress?: (done: number) => void): Promise<{ skipped: string[]; aborted: boolean }> {
    const skipped = new Set<string>();
    const all = [...text.replace(/\r\n?/g, "\n")];
    for (let i = 0; i < all.length; i += CHUNK) {
      if (stop?.aborted || this.ended) return { skipped: [...skipped], aborted: true };
      const r = await typeText(this.sc, all.slice(i, i + CHUNK).join(""), delay);
      for (const c of r.skipped) skipped.add(c);
      if (r.aborted) return { skipped: [...skipped], aborted: true };
      progress?.(Math.min(all.length, i + CHUNK));
    }
    return { skipped: [...skipped], aborted: false };
  }
  /** How fingers work: as a trackpad, two of them moving the picture, and whether a tap takes the focus. */
  touch(o: { trackpad: boolean; panning: boolean; focus: boolean }) {
    this.sc.touch_mode = o.trackpad ? "trackpad" : "direct";
    this.sc.touch_panning = o.panning;
    this.sc.touch_focus = o.focus;
  }
  picture(): Promise<Blob | null> {
    const c = this.canvas;
    return c ? new Promise((done) => c.toBlob(done, "image/png")) : Promise.resolve(null);
  }
}
