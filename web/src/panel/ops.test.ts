import { describe, expect, it } from "vitest";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { restoreView } from "./ops";

describe("restoreView (optimistic rollback)", () => {
  const v = (seq: number, name: string) => ({ seq, resources: [{ id: "a", name }] }) as unknown as EnvironmentView;
  const state = () => queryClient.getQueryState(qk.env("e"))!;

  it("puts the old view back, and refetches only when live events landed meanwhile", () => {
    queryClient.setQueryData(qk.env("e"), v(10, "optimistic"));
    restoreView("e", v(10, "before"));
    expect(queryClient.getQueryData<EnvironmentView>(qk.env("e"))!.resources[0]!.name).toBe("before");
    expect(state().isInvalidated).toBe(false);

    queryClient.setQueryData(qk.env("e"), v(11, "optimistic")); // a status change arrived during the request
    restoreView("e", v(10, "before"));
    expect(state().isInvalidated).toBe(true);
  });
});
