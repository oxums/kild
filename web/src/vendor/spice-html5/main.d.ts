// The part of spice-html5 that Kild uses (src/vm/display/viewer.ts). Written by
// Kild; the .js files here are the library's own and are not changed.
export interface SpiceState {
  channel: number;
  name: string;
  id: number;
  state: "connecting" | "start" | "link" | "ticket" | "ready" | "error" | "closing" | "closed";
  detail?: { code: number; reason: string; clean: boolean };
}
export interface SpiceMessage {
  type: number;
  size: number;
  data: ArrayBuffer;
}
export interface SpiceOptions {
  uri: string;
  screen_id: string;
  password: string;
  websocket_factory(uri: string, channel: number, id: number): WebSocket;
  onerror?(e: unknown): void;
  onagent?(): void;
  onstate?(s: SpiceState): void;
  onmodifiers?(m: { caps_lock: boolean; num_lock: boolean; scroll_lock: boolean }): void;
  preferred_compression?: string;
  sync_lock_keys?: boolean;
  touch_mode?: "direct" | "trackpad";
  ontouchzoom?(ratio: number, x: number, y: number): void;
  ontouchpan?(dx: number, dy: number): void;
  touch_panning?: boolean;
}
export class SpiceMainConn {
  constructor(o: SpiceOptions);
  touch_mode?: "direct" | "trackpad";
  touch_panning?: boolean;
  touch_focus?: boolean;
  agent_connected?: boolean;
  process_channel_message(m: SpiceMessage): boolean;
  announce_agent_capabilities(request: number): void;
  handle_clipboard_grab(m: unknown): void;
  handle_clipboard_receive(m: unknown): void;
  handle_clipboard_send(): void;
  handle_browser_paste(e: ClipboardEvent): void;
  handle_screen_focus(): void;
  handle_copy_key(): void;
  note_guest_copy(): void;
  send_agent_message(type: number, message: unknown): void;
  resize_window(flags: number, width: number, height: number, depth: number, x: number, y: number): void;
  stop(): void;
}
export function sendCtrlAltDel(sc: SpiceMainConn): void;
/** Presses or releases a key by its KeyboardEvent.code. */
export function sendKey(sc: SpiceMainConn, code: string, down: boolean): boolean;
export function typeText(sc: SpiceMainConn, text: string, delayMs?: number): Promise<{ typed: number; skipped: string[]; aborted: boolean }>;
