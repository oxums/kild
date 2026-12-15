// Phase 0 exit flow (docs/15-roadmap.md) against a real `kild dev --reset`:
// first-run setup → project → stage a service → review → apply & deploy →
// Building → Running live on the canvas; then a component instance: crash it
// and watch it back off and recover, and configure it through the generated form.
import { expect, test, type Page } from "@playwright/test";

const owner = { name: "Ada Lovelace", email: "ada@example.com", password: "correct horse battery staple" };
const project = `e2e-${Date.now().toString(36)}`;

test.describe.configure({ mode: "serial" });

let page: Page;
test.beforeAll(async ({ browser }) => {
  page = await browser.newPage();
});
test.afterAll(async () => {
  await page.close();
});

test("first run: the setup link creates the owner", async () => {
  const url = process.env.KILD_SETUP_URL;
  expect(url, "global-setup.ts sets the setup link").toBeTruthy();
  await page.goto(url!);
  // The token is checked as it arrives, so the screen moves straight to the account step.
  await expect(page.getByRole("heading", { name: "Create the owner account" })).toBeVisible({ timeout: 60_000 });
  await page.getByRole("textbox", { name: "Name" }).fill(owner.name);
  await page.getByRole("textbox", { name: "Email" }).fill(owner.email);
  await page.getByRole("textbox", { name: "Password" }).fill(owner.password);
  await page.getByRole("button", { name: "Create account" }).click();

  // The recovery key step: the master key's code, grouped 13×4 base32, can't be skipped.
  await expect(page.getByRole("heading", { name: "Save your recovery key" })).toBeVisible();
  const grid = page.getByRole("group", { name: /^Recovery key/ });
  await expect(grid.locator("span")).toHaveCount(13);
  const code = (await grid.locator("span").allTextContents()).join("-");
  expect(code).toMatch(/^([A-Z2-7]{4}-){12}[A-Z2-7]{4}$/);
  const next = page.getByRole("button", { name: "Continue" });
  await expect(next).toBeDisabled();

  // Copy puts the exact code on the clipboard.
  await page.context().grantPermissions(["clipboard-read", "clipboard-write"]);
  await page.getByRole("button", { name: "Copy" }).click();
  await expect(page.getByRole("button", { name: "Copied" })).toBeVisible();
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(code);

  // Download saves the recovery file (.txt) with the code inside.
  const [download] = await Promise.all([page.waitForEvent("download"), page.getByRole("button", { name: "Download .txt" }).click()]);
  expect(download.suggestedFilename()).toMatch(/^kild-recovery-key-.+\.txt$/);
  const { readFile } = await import("node:fs/promises");
  expect(await readFile((await download.path())!, "utf8")).toContain(code);
  await expect(next).toBeDisabled(); // saving alone isn't the confirmation

  await page.getByText("I saved my recovery key somewhere safe").click();
  await expect(page.getByRole("checkbox", { name: /I saved my recovery key/ })).toBeChecked();
  await expect(next).toBeEnabled();
  await next.click();

  // The host steps (docs/12 "First run"). Each step's form is scoped by its heading: the
  // previous one may still be animating out. On a dev host without root some chips are amber;
  // every step stays passable.
  const step = (title: string) => page.locator("form").filter({ has: page.getByRole("heading", { name: title }) });
  await expect(step("Your host")).toBeVisible();
  await expect(step("Your host").getByText(/\d+ cores?/)).toBeVisible({ timeout: 30_000 }); // the doctor answered
  await step("Your host").getByRole("button", { name: "Continue" }).click();
  await expect(step("Reachability").getByRole("radio", { name: /Public address/ })).toBeChecked();
  await step("Reachability").getByRole("button", { name: "Continue" }).click();
  await expect(step("Storage & database").getByRole("radio", { name: /SQLite/ })).toBeChecked();
  await step("Storage & database").getByRole("button", { name: "Continue" }).click();
  // The extra components (D76) are created here: Apply, then Continue. The button waits for the proposals.
  const summaryNext = step("Summary").getByRole("button", { name: /^(Apply|Continue)$/ });
  await expect(summaryNext).toBeEnabled({ timeout: 30_000 });
  if ((await summaryNext.textContent())?.includes("Apply")) {
    await summaryNext.click();
    await expect(step("Summary").getByText("Created").first()).toBeVisible({ timeout: 60_000 });
  }
  await step("Summary").getByRole("button", { name: "Continue" }).click();
  await step("Your first project").getByRole("button", { name: /Open the dashboard/ }).click();
  await expect(page.getByText("Welcome, Ada")).toBeVisible();
});

test("create a project", async () => {
  await page.goto("/new");
  await page.getByPlaceholder("my-app").fill(project);
  await page.getByRole("button", { name: "Create project" }).click();
  await expect(page).toHaveURL(/\/p\/prj_[^/]+\/e\/env_/);
  await expect(page.getByRole("application", { name: /Canvas/ })).toBeVisible();
});

test("add a service, review, apply & deploy, watch it go live", async () => {
  await page.getByRole("toolbar", { name: "Canvas" }).getByRole("button", { name: "Add" }).click();
  const dialog = page.getByRole("dialog", { name: "Add to the canvas" });
  await expect(dialog).toBeVisible();
  await dialog.getByRole("option", { name: /GitHub repository/ }).click();
  await dialog.getByPlaceholder(/github\.com\/acme\/web/).fill("github.com/acme/storefront"); // a repository: the pipeline builds it
  await dialog.getByRole("button", { name: "Add", exact: true }).click();
  await expect(dialog).toBeHidden();

  // Staged, not live: the bar counts it and the card carries the staged flag.
  const bar = page.getByRole("toolbar", { name: "Canvas" });
  await expect(bar.getByText(/1\s*change/)).toBeVisible();
  const card = page.locator(`[aria-roledescription="service"]`, { hasText: "storefront" });
  await expect(card).toBeVisible();

  // Record every status the card shows from here on, so a short phase can't slip between polls.
  const resId = await card.getAttribute("data-node-id");
  await page.evaluate((id) => {
    const el = document.getElementById(`k-status-${id}`)!;
    const seen: string[] = ((window as unknown as { __statuses: string[] }).__statuses = [el.textContent ?? ""]);
    new MutationObserver(() => {
      const t = el.textContent ?? "";
      if (seen.at(-1) !== t) seen.push(t);
    }).observe(el, { subtree: true, childList: true, characterData: true });
  }, resId);

  await bar.getByRole("button", { name: "Review" }).click();
  const review = page.getByRole("dialog", { name: "Review changes" });
  await expect(review).toBeVisible();
  await expect(review.getByText("storefront").first()).toBeVisible();
  await review.getByRole("button", { name: /Apply & deploy/ }).click();
  await expect(review).toBeHidden();
  await expect(bar.getByText(/change/)).toBeHidden();

  // Live over the WebSocket: the fake pipeline builds (deploy.fake.build_time) then runs it.
  await expect(card.getByText("Running")).toBeVisible({ timeout: 60_000 });
  const seen = await page.evaluate(() => (window as unknown as { __statuses: string[] }).__statuses);
  const building = seen.findIndex((t) => t.includes("Building"));
  expect(building, `statuses seen: ${seen.join(" → ")}`).toBeGreaterThanOrEqual(0);
  expect(seen.findIndex((t) => t.includes("Running"))).toBeGreaterThan(building);
});

test("recolour the service: a Lucide icon tinted from the picker's colour row, applied at once", async () => {
  const red = "rgb(255, 107, 107)"; // "Red #FF6B6B", the first of ui.canvas.brand.presets after Auto
  const card = page.locator(`[aria-roledescription="service"]`, { hasText: "storefront" });
  await card.click(); // selecting a node opens its panel
  await page.getByRole("button", { name: "Change icon", exact: true }).click();
  const picker = page.getByRole("dialog").filter({ has: page.getByRole("tablist", { name: "Icon source" }) });
  await expect(picker).toBeVisible();
  await picker.getByRole("tab", { name: "Icons" }).click();

  const colours = picker.getByRole("radiogroup", { name: "Icon colour" });
  await colours.getByRole("radio", { name: "Red" }).click();
  await expect(colours.getByRole("radio", { name: "Red" })).toHaveAttribute("aria-checked", "true");
  await picker.getByPlaceholder("Filter…").fill("database");
  const glyph = picker.getByRole("button", { name: "database", exact: true });
  await expect(glyph.locator("svg")).toHaveCSS("color", red); // the grid previews the tint live
  await glyph.click();
  await expect(picker).toBeHidden();

  // The node's glyph carries Icon.color; an icon needs no restart, so it applies at once (D74) and nothing waits in the draft.
  await expect(card.locator("svg").first()).toHaveCSS("color", red); // the icon is the card's first glyph (lazy-loaded)
  await expect(page.getByRole("toolbar", { name: "Canvas" }).getByText(/\d+\s*changes?/)).toHaveCount(0);
});

test("a component instance crashes, backs off and recovers", async () => {
  await page.goto("/components");
  await page.getByRole("button", { name: "Open Fake containers" }).click();
  await expect(page.getByRole("heading", { name: "Fake containers", level: 1 })).toBeVisible();
  const header = page.locator("header", { has: page.getByRole("heading", { name: "Fake containers", level: 1 }) });
  await expect(header.getByText(/Healthy|Serving/)).toBeVisible({ timeout: 30_000 });

  await header.getByRole("button", { name: "More actions" }).click();
  await page.getByRole("menuitem", { name: /Crash to test recovery/ }).click();
  const confirm = page.getByRole("alertdialog").or(page.getByRole("dialog", { name: /Crash Fake containers/ }));
  await confirm.getByRole("button", { name: "Crash it" }).click();

  await expect(header.getByText("Backing off")).toBeVisible();
  await expect(header.getByText(/Healthy|Serving/)).toBeVisible({ timeout: 60_000 });
  await expect(header.getByText(/[1-9]\d* restarts?/)).toBeVisible();
});

test("configure a component through the generated form", async () => {
  const header = page.locator("header", { has: page.getByRole("heading", { name: "Fake containers", level: 1 }) });
  await header.getByRole("button", { name: "Configure" }).click();
  const sheet = page.getByRole("dialog", { name: "Configure Fake containers", exact: true });
  await expect(sheet).toBeVisible();
  const node = sheet.getByRole("textbox", { name: "Node name" });
  const cpu = sheet.getByRole("spinbutton", { name: "CPU cores reported" }).or(sheet.getByRole("textbox", { name: "CPU cores reported" }));
  await cpu.fill("0");
  await sheet.getByRole("button", { name: "Save" }).click();
  await expect(sheet.getByText("At least 1").first()).toBeVisible(); // the schema's minimum, checked before sending
  await cpu.fill("12");
  await node.fill("e2e-node-7");
  await sheet.getByRole("button", { name: "Save" }).click();
  // In use as the default container backend: reconfiguring it is confirmed.
  await page.getByRole("button", { name: "Apply configuration" }).click();
  await expect(sheet).toBeHidden();
  await expect(page.getByText("e2e-node-7").first()).toBeVisible();
  await expect(header.getByText(/Healthy|Serving/)).toBeVisible({ timeout: 60_000 });
});
