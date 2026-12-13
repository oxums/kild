// The Shell tab against `kild dev` (fake containers, whose pretend shell
// prints `root@<handle>:/app# `): deploy a service, open its Shell tab, run a
// command and see its output. Runs on its own or after p0-flow: it creates the
// owner through the API when setup is still open, else signs in.
import { expect, test, type Page } from "@playwright/test";
import { WEB_URL } from "../playwright.config";

const owner = { name: "Ada Lovelace", email: "ada@example.com", password: "correct horse battery staple" };
const project = `shell-${Date.now().toString(36)}`;

test.describe.configure({ mode: "serial" });

let page: Page;
test.beforeAll(async ({ browser }) => {
  page = await browser.newPage();
  const headers = { Origin: WEB_URL, "Content-Type": "application/json" };
  const token = new URL(process.env.KILD_SETUP_URL ?? "http://x/").searchParams.get("token") ?? "";
  const check = await page.request.post("/v1/setup/check", { headers, data: { token } });
  const fresh = check.ok() && (await check.json()).valid === true;
  if (fresh) {
    const r = await page.request.post("/v1/setup", { headers, data: { token, ...owner } });
    expect(r.ok(), await r.text()).toBeTruthy();
    await page.request.post("/v1/setup/recovery-key/saved", { headers, data: {} });
  } else {
    const r = await page.request.post("/v1/session", { headers, data: { email: owner.email, password: owner.password } });
    expect(r.ok(), await r.text()).toBeTruthy();
  }
});
test.afterAll(async () => {
  await page.close();
});

test("deploy a service and run a command in its Shell tab", async () => {
  await page.goto("/new");
  await page.getByPlaceholder("my-app").fill(project);
  await page.getByRole("button", { name: "Create project" }).click();
  await expect(page).toHaveURL(/\/p\/prj_[^/]+\/e\/env_/);

  const bar = page.getByRole("toolbar", { name: "Canvas" });
  await bar.getByRole("button", { name: "Add" }).click();
  const dialog = page.getByRole("dialog", { name: "Add to the canvas" });
  await dialog.getByRole("option", { name: /GitHub repository/ }).click();
  await dialog.getByPlaceholder(/github\.com\/acme\/web/).fill("github.com/acme/shellbox");
  await dialog.getByRole("button", { name: "Add", exact: true }).click();
  await expect(dialog).toBeHidden();
  await bar.getByRole("button", { name: "Review" }).click();
  const review = page.getByRole("dialog", { name: "Review changes" });
  await review.getByRole("button", { name: /Apply & deploy/ }).click();
  await expect(review).toBeHidden();

  const card = page.locator(`[aria-roledescription="service"]`, { hasText: "shellbox" });
  await expect(card.getByText("Running")).toBeVisible({ timeout: 90_000 });
  await card.click();
  await page.getByRole("tablist", { name: "Service sections" }).getByRole("tab", { name: "Shell" }).click();

  const tab = page.getByTestId("shell-tab");
  const term = page.getByTestId("shell-terminal");
  await expect(tab.getByTestId("shell-status")).toContainText("Connected", { timeout: 30_000 });
  await expect(term).toContainText(":/app# ", { timeout: 30_000 });

  await term.click();
  await page.keyboard.type("echo kild-e2e");
  await page.keyboard.press("Enter");
  // The echoed command line plus the output line, then a fresh prompt.
  await expect.poll(async () => ((await term.textContent()) ?? "").split("kild-e2e").length - 1, { timeout: 15_000 }).toBeGreaterThanOrEqual(2);
  await expect.poll(async () => ((await term.textContent()) ?? "").split(":/app# ").length - 1).toBeGreaterThanOrEqual(2);
});
