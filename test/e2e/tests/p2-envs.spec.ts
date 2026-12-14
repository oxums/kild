// Runs after p0-flow (file order: p0-flow needs a fresh instance for first-run setup).
// Environments against `kild dev`: duplicate one from the command palette,
// protect it, then delete it with a typed confirmation. Runs on its own or after
// the other specs: it creates the owner through the API when setup is still open,
// else signs in.
import { expect, test, type Page } from "@playwright/test";
import { WEB_URL } from "../playwright.config";

const owner = { name: "Ada Lovelace", email: "ada@example.com", password: "correct horse battery staple" };
const project = `envs-${Date.now().toString(36)}`;

test.describe.configure({ mode: "serial" });

let page: Page;
test.beforeAll(async ({ browser }) => {
  page = await browser.newPage();
  const headers = { Origin: WEB_URL, "Content-Type": "application/json" };
  const token = new URL(process.env.KILD_SETUP_URL ?? "http://x/").searchParams.get("token") ?? "";
  const check = await page.request.post("/v1/setup/check", { headers, data: { token } });
  if (check.ok() && (await check.json()).valid === true) {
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

// `option` names the row Enter must run. An action stays disabled until its data has loaded, the
// palette reads that once when it opens, and Enter would run the next enabled match: reopen until ready.
async function palette(text: string, option?: RegExp) {
  const input = page.getByPlaceholder("Type a command, a service, a setting…");
  await expect(async () => {
    if (await input.isVisible()) await input.press("Escape");
    await page.keyboard.press("ControlOrMeta+k");
    await input.fill(text);
    if (option) await expect(page.getByRole("option", { name: option }).first()).toHaveAttribute("aria-disabled", "false", { timeout: 1000 });
  }).toPass();
  await input.press("Enter");
}

test("duplicate, protect and delete an environment", async () => {
  await page.goto("/new");
  await page.getByPlaceholder("my-app").fill(project);
  await page.getByRole("button", { name: "Create project" }).click();
  await expect(page).toHaveURL(/\/p\/prj_[^/]+\/e\/env_/);
  const firstEnv = page.url();
  await palette("Duplicate", /^Duplicate “production”/);
  const dup = page.getByRole("dialog", { name: /^Duplicate/ });
  await dup.getByRole("textbox", { name: "Name" }).fill("staging");
  await dup.getByRole("button", { name: "Duplicate", exact: true }).click();
  await expect(dup).toBeHidden();
  await expect(page).not.toHaveURL(firstEnv);
  await expect(page.getByText("Created “staging”")).toBeVisible();

  await palette("Protect “staging”", /^Protect “staging”/);
  const prot = page.getByRole("dialog", { name: "Protect “staging”" });
  await prot.getByRole("switch", { name: "Protected" }).click();
  await prot.getByRole("switch", { name: "Require approval" }).click();
  await prot.getByRole("button", { name: "Save" }).click();
  await expect(prot).toBeHidden();
  await expect(page.getByText("“staging” is protected")).toBeVisible();

  await palette("Delete “staging”", /^Delete “staging”/);
  const del = page.getByRole("dialog", { name: "Delete environment “staging”?" });
  const go = del.getByRole("button", { name: "Delete environment" });
  await expect(go).toBeDisabled(); // typed confirmation first
  await del.getByRole("textbox").fill("staging");
  await go.click();
  await expect(page.getByText("Deleted “staging”")).toBeVisible();
  await expect(page).toHaveURL(firstEnv);
});
