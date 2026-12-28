// The page TestRealIncus/display looks at a machine with: Kild's viewer and nothing around it.
import { Viewer, type ViewerEnd } from "../../../../../web/src/vm/display/viewer";

const at = (id: string) => document.getElementById(id) as HTMLElement;
const w = window as unknown as Record<string, unknown>;
const log: string[] = [];
w.log = log;
/** What the display channel sent, to play it again when a picture is wrong. */
let raw: ArrayBuffer[] = [];
w.raw = () => raw.map((b) => btoa(Array.from(new Uint8Array(b), (x) => String.fromCharCode(x)).join(""))).join("\n");
w.canvases = () => Array.from(document.querySelectorAll("canvas"), (c) => `${c.id} ${c.width}x${c.height} ${c.style.opacity}`);
/** Plays a size that goes and one that comes in one message, as a busy machine sends them, and says how many canvases are left. */
w.atOnce = async () => {
  const d = (w.view as { sc: { display: { surfaces: Record<string, unknown>; process_channel_message(m: unknown): boolean } } }).sc.display;
  const id = Number(Object.keys(d.surfaces)[0]);
  const message = (type: number, ...values: number[]) => {
    const data = new DataView(new ArrayBuffer(4 * values.length));
    values.forEach((x, i) => data.setUint32(4 * i, x, true));
    d.process_channel_message({ type, size: data.byteLength, data: data.buffer });
  };
  message(315, id); // the surface goes
  message(314, id, 640, 480, 32, 1); // the next one comes: size, format, the main one
  await new Promise((f) => setTimeout(f, 1000));
  return document.querySelectorAll("canvas[id^=spice_surface_]").length;
};
w.open = () => {
  w.end = undefined;
  w.view = new Viewer({
    screen: at("screen"),
    still: at("still") as HTMLCanvasElement,
    maxPixels: Number(new URLSearchParams(location.search).get("pixels") ?? 33_554_432),
    trackpad: false,
    socket: (channel) => {
      const ws = new WebSocket(`ws://${location.host}/socket?channel=${channel}`);
      if (channel === 2) {
        const got: ArrayBuffer[] = (raw = []);
        ws.addEventListener("message", (e) => got.push(e.data as ArrayBuffer));
      }
      return ws;
    },
    onSize: (width, height) => {
      w.size = [width, height];
      log.push(`size ${width}x${height}`);
    },
    onPicture: () => log.push("picture"),
    onEnd: (e: ViewerEnd) => {
      w.end = e;
      log.push(`end ${JSON.stringify(e)}`);
    },
  });
};
/** What is on the screen: its size, how many colours it has, and the colour at some places. */
w.look = (...places: [number, number][]) => {
  const c = document.querySelector<HTMLCanvasElement>("canvas[id^=spice_surface_]");
  if (!c) return null;
  const g = c.getContext("2d") as CanvasRenderingContext2D;
  const d = g.getImageData(0, 0, c.width, c.height).data;
  const colours = new Set<number>();
  for (let i = 0; i < d.length; i += 4) colours.add((d[i]! << 16) | (d[i + 1]! << 8) | d[i + 2]!);
  return { width: c.width, height: c.height, shown: c.style.opacity === "1", colours: colours.size, at: places.map(([x, y]) => Array.from(g.getImageData(Math.floor(x * c.width), Math.floor(y * c.height), 1, 1).data.slice(0, 3))) };
};
(w.open as () => void)();
