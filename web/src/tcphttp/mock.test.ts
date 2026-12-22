import { expect, it } from "vitest";
import { seed } from "@/mock/data";
import { mockTcpHttp } from "@/mock/tcphttp";
import { appliedTcpPorts } from "./logic";

it("the mock's addresses belong to a port its data has: one in use, one switched off", async () => {
  const api = mockTcpHttp();
  const list = await api.list("env_prod");
  const redis = [...Object.values(seed().resources)].flat().find((r) => r.id === "res_redis")!;
  expect(appliedTcpPorts({ resources: [redis], changeset: null } as never, "res_redis")).toEqual([list[0]!.publicPort]);
  expect(list.map((a) => [a.open > 0, a.disabled])).toEqual([[true, false], [false, true]]);
  expect(await api.update(list[0]!.id, { disabled: true })).toMatchObject({ disabled: true, open: 0 });
  await api.revoke(list[0]!.id);
  await expect(api.get(list[0]!.id)).rejects.toMatchObject({ status: 404 });
});
