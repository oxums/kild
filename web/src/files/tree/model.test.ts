import { File } from "lucide-react";
import { describe, expect, it } from "vitest";

describe("icons", () => {
  it("can read a lucide-react icon's node (the wrapper's sprite depends on it)", () => {
    const el = (File as unknown as { render(p: object, r: null): { props: { icon?: { node?: unknown[] } } } }).render({}, null);
    expect(el.props.icon?.node?.length).toBeGreaterThan(0);
  });
});
