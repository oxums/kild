// Parity checklist, UI half: canvas wires, the service panel's variables,
// metrics and logs, on the seeded demo project (Redis + Web app referencing it).
import { expect, test } from "@playwright/test";
import { demo, openPanel, parity, waitActive } from "../parity";

test.describe.configure({ mode: "serial" });

parity("canvas.wires", async ({ page, request }) => {
  const d = await demo(request);
  await page.goto(d.url);
  await expect(page.getByRole("application", { name: /Canvas/ })).toBeVisible();
  // Web app's REDIS_URL references Redis: the canvas draws one wire for it, never drawn by hand.
  await expect(page.locator("svg.k-wires g.k-wire")).toHaveCount(1);
});

parity("vars.service-variable", async ({ page, request }) => {
  const d = await demo(request);
  await page.goto(d.url);
  await openPanel(page, "Web app");
  await page.getByRole("tab", { name: "Variables" }).click();
  await expect(page.getByText("REDIS_URL", { exact: true })).toBeVisible();
  await expect(page.getByText("NODE_ENV", { exact: true })).toBeVisible();
});

parity("vars.platform", async ({ page, request }) => {
  const d = await demo(request);
  await page.goto(d.url);
  await openPanel(page, "Web app");
  await page.getByRole("tab", { name: "Variables" }).click();
  await expect(page.getByText(/\d+\s*variables added by Kild/)).toBeVisible();
});

parity("obs.metrics", async ({ page, request }) => {
  const d = await demo(request);
  await waitActive(request, d.envId, d.web.id);
  await page.goto(d.url);
  await openPanel(page, "Web app");
  await page.getByRole("tab", { name: "Metrics" }).click();
  await expect(page.getByRole("radiogroup", { name: "Range" }).or(page.getByRole("tablist", { name: "Range" }))).toBeVisible();
  await expect(page.getByText("CPU", { exact: true }).first()).toBeVisible();
  await expect(page.getByText("RAM", { exact: true }).first()).toBeVisible();
});

parity("obs.deploy-logs-sheet", async ({ page, request }) => {
  const d = await demo(request);
  await waitActive(request, d.envId, d.web.id);
  // A runtime line the fake container wrote, to look for in the sheet.
  let line = "";
  await expect
    .poll(async () => {
      const lines = await (await request.get(`/v1/resources/${d.web.id}/logs?streams=stdout,stderr`)).json();
      line = lines.at(-1)?.text ?? "";
      return line;
    }, { timeout: 60_000 })
    .not.toBe("");
  await page.goto(d.url);
  await openPanel(page, "Web app");
  await page.getByRole("tab", { name: "Deployments" }).click();
  await page.getByRole("button", { name: "Open deployment" }).first().click();
  await page.getByRole("tab", { name: "Runtime logs" }).click();
  const log = page.getByRole("log");
  await expect(log).toBeVisible();
  await expect(log).toContainText(line.slice(0, 40));
});

