import { create } from "@bufbuild/protobuf";
import { QueryClient } from "@tanstack/react-query";
import { describe, expect, it } from "vitest";
import { qk } from "@/api/queries";
import { EventSchema } from "@/gen/kild/live/v1/live_pb";
import { jsonBytes } from "@/live/frames";
import { previewsKey, requestsKey, type ChangeRequest } from "./api";
import { applyEnvsEvent } from "./live";
import { fieldLabel } from "./parts";

const ev = (topic: string, kind: string, id: string, body?: unknown) => create(EventSchema, { topic, kind, id, payload: body === undefined ? { case: undefined } : { case: "json", value: jsonBytes(body) } });
const cr = (o: Partial<ChangeRequest>): ChangeRequest => ({
  id: "crq_1",
  environmentId: "e1",
  projectId: "p1",
  changesetId: "cs1",
  authorId: "u1",
  state: "open",
  changes: 2,
  deploy: true,
  createdAt: "2026-12-13T10:00:00Z",
  updatedAt: "2026-12-13T10:00:00Z",
  canDecide: true,
  author: { id: "u1", name: "Ada", initials: "A", color: "#123456" },
  ...o,
});
const stale = (qc: QueryClient, key: readonly unknown[]) => qc.getQueryState(key)?.isInvalidated;

describe("environment live events", () => {
  it("merges an update to a known open request, keeping the author and canDecide", () => {
    const qc = new QueryClient();
    qc.setQueryData(requestsKey("e1"), [cr({})]);
    const bare = { ...cr({ message: "edited" }), author: undefined, canDecide: undefined };
    expect(applyEnvsEvent(qc, ev("env.e1", "change_request.updated", "crq_1", bare))).toBe(true);
    const [r] = qc.getQueryData<ChangeRequest[]>(requestsKey("e1"))!;
    expect(r!.message).toBe("edited");
    expect(r!.author?.name).toBe("Ada");
    expect(r!.canDecide).toBe(true);
    expect(stale(qc, requestsKey("e1"))).toBe(false);
  });

  it("refetches on a new request or a decision, and an approval refreshes the canvas", () => {
    const qc = new QueryClient();
    qc.setQueryData(requestsKey("e1"), [cr({})]);
    qc.setQueryData(qk.env("e1"), { environment: { id: "e1" } });
    applyEnvsEvent(qc, ev("env.e1", "change_request.updated", "crq_2", cr({ id: "crq_2" })));
    expect(stale(qc, requestsKey("e1"))).toBe(true);

    qc.setQueryData(requestsKey("e1"), [cr({})]);
    applyEnvsEvent(qc, ev("env.e1", "change_request.updated", "crq_1", cr({ state: "approved", revision: 3 })));
    expect(stale(qc, requestsKey("e1"))).toBe(true);
    expect(stale(qc, qk.env("e1"))).toBe(true);
  });

  it("preview events on the project topic refresh previews and the environment list; env-topic copies are ignored", () => {
    const qc = new QueryClient();
    qc.setQueryData(previewsKey("p1"), { previews: [], settings: { enabled: true, baseEnvironment: "production" } });
    qc.setQueryData(qk.projects, { projects: [], environments: [] });
    applyEnvsEvent(qc, ev("env.e9", "preview.updated", "e9", {}));
    expect(stale(qc, previewsKey("p1"))).toBe(false);
    applyEnvsEvent(qc, ev("project.p1", "preview.deleted", "e9"));
    expect(stale(qc, previewsKey("p1"))).toBe(true);
    expect(stale(qc, qk.projects)).toBe(true);
  });

  it("leaves other events alone", () => {
    expect(applyEnvsEvent(new QueryClient(), ev("env.e1", "deployment.updated", "d1", {}))).toBe(false);
  });
});

describe("fieldLabel", () => {
  it("drops array indexes from JSON pointers", () => {
    expect(fieldLabel("/config/domains/0/host")).toBe("config › domains › host");
    expect(fieldLabel("/variables/API_KEY")).toBe("variables › API_KEY");
  });
});
