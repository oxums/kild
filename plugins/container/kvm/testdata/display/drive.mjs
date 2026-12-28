// A browser that does what TestRealIncus/display writes to it: one JSON message
// a line, one answer a line. `node drive.mjs <address>` beside a playwright-core.
import { createInterface } from "node:readline";
import { chromium } from "playwright-core";

const browser = await chromium.launch({ channel: "chrome", args: ["--no-sandbox"] });
const page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
page.on("console", (m) => console.error(m.text()));
page.on("pageerror", (e) => console.error(String(e)));
await page.goto(process.argv[2]);
const say = (x) => process.stdout.write(JSON.stringify(x) + "\n");
say({ ok: true });
for await (const line of createInterface({ input: process.stdin })) {
  const { js, keys, move, click, shot, viewport } = JSON.parse(line);
  try {
    let value = null;
    if (js) value = await page.evaluate(js);
    for (const k of keys ?? []) await page.keyboard.press(k, { delay: 30 }); // type() has no Shift
    if (move) await page.mouse.move(...move, { steps: 5 });
    if (click) await page.mouse.click(...click);
    if (viewport) await page.setViewportSize({ width: viewport[0], height: viewport[1] });
    if (shot) await page.screenshot({ path: shot });
    say({ ok: true, value });
  } catch (e) {
    say({ ok: false, error: String(e) });
  }
}
await browser.close();
