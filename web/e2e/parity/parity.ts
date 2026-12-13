// parity(id, body): one Playwright test per checklist item, driven by the same
// test/parity/checklist.json as the Go suite. Items that are not active skip
// with the area that owns them; TestChecklistDrift (Go) checks every parity()
// id against the checklist.
import { readFileSync } from "node:fs";
import { expect, test, type APIRequestContext, type Page } from "@playwright/test";

type Item = { id: string; title: string; area: string; issue: string; status: "active" | "pending" | "out-of-scope"; ui?: string };

const items = new Map<string, Item>(
  (JSON.parse(readFileSync(new URL("../../../test/parity/checklist.json", import.meta.url), "utf8")).items as Item[]).map((it) => [it.id, it]),
);

export function parity(id: string, body: (ctx: { page: Page; request: APIRequestContext }) => Promise<void>) {
  const it = items.get(id);
  if (!it?.ui) throw new Error(`${id} is not a checklist item with a ui spec (test/parity/checklist.json)`);
  test(`${id}: ${it.ui}`, async ({ page, request }) => {
    test.skip(it.status !== "active", `pending: ${it.area} (${it.issue}) — enable in test/parity/checklist.json when it lands`);
    await body({ page, request });
  });
}

type Resource = { id: string; name: string; status?: { state: string; deploymentId: string } };

/** The seeded demo project (Redis with a volume, and Web app referencing it): ids and its canvas URL. */
export async function demo(request: APIRequestContext) {
  const list = await (await request.get("/v1/projects")).json();
  const project = list.projects.find((p: { name: string }) => p.name === "example-project");
  expect(project, "kild dev seeds example-project").toBeTruthy();
  const envs = await (await request.get(`/v1/projects/${project.id}/environments`)).json();
  const env = envs[0];
  const view = await (await request.get(`/v1/environments/${env.id}/view`)).json();
  const byName = (n: string) => view.resources.find((r: Resource) => r.name === n) as Resource;
  return { projectId: project.id as string, envId: env.id as string, url: `/p/${project.id}/e/${env.id}`, web: byName("Web app"), redis: byName("Redis") };
}

/** Waits until a resource of the environment is active (the demo deploys on start). */
export async function waitActive(request: APIRequestContext, envId: string, resId: string) {
  await expect
    .poll(async () => {
      const view = await (await request.get(`/v1/environments/${envId}/view`)).json();
      return view.resources.find((r: Resource) => r.id === resId)?.status?.state;
    }, { timeout: 60_000 })
    .toBe("active");
}

/** Opens a resource's panel by clicking its card on the canvas. */
export async function openPanel(page: Page, name: string) {
  const card = page.locator(`[aria-roledescription="service"]`, { hasText: name });
  await expect(card).toBeVisible();
  await card.click();
  return card;
}
