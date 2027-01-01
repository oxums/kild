// What holds in a deployment's sheet (docs/18-ui-design.md, "Deployment page").
import { never } from "./check.ts";
import { watch } from "./page.ts";

/** The Runtime logs tab shows the lines this deployment wrote. */
export const runtimeLogsShow = never("runtimeLogsShow", (w) =>
  watch(w, "runtimeLogsShow", 5000, () => {
    const q = new URLSearchParams(w.location.search);
    const dep = (q.get("dep") ?? "").split(":")[0];
    const tab = w.document.querySelector("[aria-label='Deployment logs'] [aria-selected=true]")?.textContent;
    const service = q.get("sel")?.split(",")[0];
    if (!dep || tab !== "Runtime logs" || !service || q.get("logs")) return null; // a filter may leave nothing
    const wrote = (w.__kildMock?.server.logLines(service) ?? []).filter((l: any) => l.deploymentId === dep && /^std/.test(l.stream) && l.text.trim()).map((l: any) => l.text.trim().slice(0, 20));
    const log = w.document.querySelector<HTMLElement>("[role=log]")?.innerText ?? "";
    return wrote.length && !wrote.some((text: string) => log.includes(text)) ? `${dep} wrote ${wrote.length} lines and its Runtime logs show none` : null;
  }),
);
