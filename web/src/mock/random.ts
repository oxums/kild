// `?mockSeed=7` (sticky for the tab, like ?mock=1): every random number of the page comes from that seed, the mock's
// latencies, failures and ids too, so that a run of web/bombadil can be repeated. Each load goes on with numbers of its own.
import { randomUUID } from "@/lib/random-uuid";

const KEY = "kild.mock.seed";

export function seedRandom(): void {
  const param = new URLSearchParams(location.search).get("mockSeed");
  let stored = "";
  try {
    stored = sessionStorage.getItem(KEY) ?? "";
  } catch {} // storage is blocked: the seed holds for this load only
  let [seed, loads] = stored.split(":") as [string, string?];
  if (param && param !== seed) [seed, loads] = [param, "0"];
  if (!seed) return;
  try {
    sessionStorage.setItem(KEY, `${seed}:${Number(loads) + 1}`);
  } catch {}
  // mulberry32, https://gist.github.com/tommyettinger/46a874533244883189143505d203312c
  let a = (Number(seed) * 1000 + Number(loads)) >>> 0;
  Math.random = () => {
    a = (a + 0x6d2b79f5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
  crypto.getRandomValues = <T extends ArrayBufferView | null>(into: T): T => {
    if (into) new Uint8Array(into.buffer, into.byteOffset, into.byteLength).forEach((_, i, bytes) => (bytes[i] = Math.random() * 256));
    return into;
  };
  crypto.randomUUID = randomUUID;
}
