// Parity checklist, UI half: staged changes. A new service lands in the changeset
// and the canvas bar counts it; nothing is live until Review → Apply & deploy.
import { expect } from "@playwright/test";
import { parity } from "../parity";

parity("staged.edit-stays-staged", async ({ page }) => {
  await page.goto("/new");
  await page.getByPlaceholder("my-app").fill(`parity-${Date.now().toString(36)}`);
  await page.getByRole("button", { name: "Create project" }).click();
  await expect(page).toHaveURL(/\/p\/prj_[^/]+\/e\/env_/);

  await page.getByRole("toolbar", { name: "Canvas" }).getByRole("button", { name: "Add" }).click();
  const dialog = page.getByRole("dialog", { name: "Add to the canvas" });
  await dialog.getByRole("option", { name: /GitHub repository/ }).click();
  await dialog.getByPlaceholder(/github\.com\/acme\/web/).fill("github.com/acme/parity-shop");
  await dialog.getByRole("button", { name: "Add", exact: true }).click();
  await expect(dialog).toBeHidden();

  const bar = page.getByRole("toolbar", { name: "Canvas" });
  await expect(bar.getByText(/1\s*change/)).toBeVisible();
  const card = page.locator(`[aria-roledescription="service"]`, { hasText: "parity-shop" });
  await expect(card).toBeVisible();
  await expect(card.getByText("Running")).toBeHidden(); // staged, not live

  await bar.getByRole("button", { name: "Review" }).click();
  const review = page.getByRole("dialog", { name: "Review changes" });
  await expect(review.getByText("parity-shop").first()).toBeVisible();
  await review.getByRole("button", { name: /Apply & deploy/ }).click();
  await expect(review).toBeHidden();
  await expect(bar.getByText(/change/)).toBeHidden();
  await expect(card.getByText("Running")).toBeVisible({ timeout: 60_000 });
});
