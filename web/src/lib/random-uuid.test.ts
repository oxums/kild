import { expect, it } from "vitest";
import { randomUUID } from "./random-uuid";

it("makes RFC 9562 version 4 UUIDs without crypto.randomUUID", () => {
  const a = randomUUID();
  expect(a).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
  expect(randomUUID()).not.toBe(a);
});
