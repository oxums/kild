// Parity checklist, UI half, P2b (ui agent): themes, canvas notes and the
// architecture export, on the seeded demo project.
import { expect, test } from "@playwright/test";
import { demo, parity } from "../parity";

test.describe.configure({ mode: "serial" });

const setTheme = (request: import("@playwright/test").APIRequestContext, mode: string) => request.put("/v1/config/user/ui.theme.mode", { data: { value: mode } });

parity("canvas.themes", async ({ page, request }) => {
  const d = await demo(request);
  await setTheme(request, "light");
  await page.goto(d.url);
  await expect(page.locator("html")).toHaveAttribute("data-theme", "light");
  // On a reload the head script applies the cached theme before any stylesheet paints.
  await page.reload();
  expect(await page.evaluate(() => document.documentElement.dataset.theme)).toBe("light");
  await page.keyboard.press(process.platform === "darwin" ? "Meta+k" : "Control+k");
  await page.keyboard.type("Theme: high contrast");
  await page.keyboard.press("Enter");
  await expect(page.locator("html")).toHaveAttribute("data-theme", "hc");
  await setTheme(request, "dark");
});

parity("canvas.notes", async ({ page, request }) => {
  const d = await demo(request);
  await page.goto(d.url);
  await page.getByRole("application", { name: /Canvas/ }).click({ position: { x: 40, y: 40 } });
  await page.keyboard.press("n");
  const area = page.getByRole("textbox", { name: /Note text/ });
  await expect(area).toBeFocused();
  await area.fill("## Parity note\n- [ ] check");
  await area.press("Escape");
  const note = page.locator('[aria-roledescription="note"]', { hasText: "Parity note" });
  await expect(note.getByRole("heading", { name: "Parity note" })).toBeVisible();
  await expect(note.getByRole("checkbox")).toHaveAttribute("aria-checked", "false");
  // Saved on the server.
  await expect.poll(async () => (await (await request.get(`/v1/environments/${d.envId}/notes`)).json()).items.some((n: { text: string }) => n.text.includes("Parity note"))).toBe(true);
  for (const n of (await (await request.get(`/v1/environments/${d.envId}/notes`)).json()).items) await request.delete(`/v1/environments/${d.envId}/notes/${n.id}`);
});

parity("canvas.export", async ({ page, request }) => {
  const d = await demo(request);
  await page.goto(d.url);
  await expect(page.getByRole("application", { name: /Canvas/ })).toBeVisible();
  await page.keyboard.press(process.platform === "darwin" ? "Meta+Shift+e" : "Control+Shift+e");
  const dialog = page.getByRole("dialog", { name: "Export architecture" });
  await expect(dialog).toBeVisible();
  await dialog.getByRole("radio", { name: "Mermaid" }).or(dialog.getByRole("tab", { name: "Mermaid" })).click();
  await expect(dialog.getByText(/flowchart LR/)).toBeVisible();
  await dialog.getByRole("radio", { name: "SVG" }).or(dialog.getByRole("tab", { name: "SVG" })).click();
  const [file] = await Promise.all([page.waitForEvent("download"), dialog.getByRole("button", { name: /Download \.svg/ }).click()]);
  expect(file.suggestedFilename()).toMatch(/architecture\.svg$/);
});
