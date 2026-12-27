import { describe, expect, it } from "vitest";
import { canRead, emptySource, missing, rowsOf, sentence, skipped, spinBody, summary, toggled, valuesFor, type SpinPreview, type SpinRow } from "./spin";

const row = (r: Partial<SpinRow> & { key: string }): SpinRow => ({ group: "becomes", kind: "function", title: r.key, action: "create", notes: [], optional: false, ...r });
const variable = (name: string, v: Partial<NonNullable<SpinRow["value"]>>, r: Partial<SpinRow> = {}) =>
  row({ key: `variable/${name}`, kind: "variable", value: { variable: name, secret: false, required: false, filled: false, ...v }, ...r });
const plan = (...rows: SpinRow[]): SpinPreview => ({ app: "shop", version: 2, planHash: "h", rows, notes: [], applied: false, report: { from: "spin", failed: [], notes: [], leftOut: [] } });

describe("a Spin import", () => {
  it("sends one source, no empty value, and no skip list until the user has one", () => {
    const s = { ...emptySource, url: " github.com/acme/shop ", manifest: "left from before" };
    expect(JSON.parse(JSON.stringify(spinBody("env_1", s, { a: "1", b: "" })))).toEqual({ environmentId: "env_1", repository: { url: "github.com/acme/shop" }, values: { a: "1" } });
    expect(spinBody("env_1", { ...s, by: "manifest" }, {}, [])).toEqual({ environmentId: "env_1", manifest: "left from before", values: {}, skip: [] });
    expect([canRead(emptySource), canRead(s), canRead({ ...s, by: "manifest", manifest: " \n" })]).toEqual([false, true, false]);
  });

  it("asks for required values only, and only while they are missing", () => {
    const p = plan(row({ key: "component/api" }), variable("region", { required: true }), variable("key", { secret: true }), variable("name", { required: true, filled: true }));
    expect(missing(p, {})).toEqual(["region"]);
    expect(missing(p, { region: "eu" })).toEqual([]);
    expect(valuesFor(p, { region: "eu", other: "x" })).toEqual({ region: "eu" });
  });

  it("says what the button does", () => {
    const p = plan(row({ key: "component/api" }), row({ key: "component/web", action: "update" }), variable("region", { filled: true }, { action: "unchanged" }));
    expect(summary(p, {})).toBe("1 new, 1 updated");
    expect(summary(p, { region: "us" })).toBe("1 new, 2 updated");
    expect(summary(plan(row({ key: "component/api", action: "unchanged" })), {})).toBe("");
    expect(summary(plan(row({ key: "component/api", action: "skip" }), row({ key: "kv/default", kind: "kv" })), {})).toBe("");
  });

  it("makes a reason a sentence and leaves names alone", () => {
    expect(["its registry wants a login", "apps/x.wasm is not in the repository", "ghcr.io answered 500", ""].map(sentence)).toEqual(["Its registry wants a login", "apps/x.wasm is not in the repository", "ghcr.io answered 500", ""]);
  });

  it("leaves rows out and takes them back", () => {
    const p = plan(row({ key: "component/api", action: "skip" }), row({ key: "component/web" }));
    expect(skipped(p)).toEqual(["component/api"]);
    expect(toggled(skipped(p), "component/web")).toEqual(["component/api", "component/web"]);
    expect(toggled(skipped(p), "component/api")).toEqual([]);
  });

  it("keeps variables that need nothing apart from the rest", () => {
    const p = plan(row({ key: "component/api" }), variable("region", { filled: true }), variable("key", { secret: true }, { group: "needs" }));
    expect(rowsOf(p, "becomes")).toMatchObject({ rows: [{ key: "component/api" }], variables: [{ key: "variable/region" }] });
    expect(rowsOf(p, "needs")).toMatchObject({ rows: [{ key: "variable/key" }], variables: [] });
  });
});
