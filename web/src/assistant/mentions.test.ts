import { describe, expect, it } from "vitest";
import { appendMentions as append, insertMentionOf, labelled, liveMentions, mentionHref, partsOf, placeOf, relabel, shownName, type Mention } from "./mentions";

const here = { projectId: "prj_1", environmentId: "env_1" };
const appendMentions = (text: string, mentions: Mention[], add: Mention[]) => append(text, mentions, add, here);
const api: Mention = { kind: "service", id: "res_1", environmentId: "env_1", projectId: "prj_1", name: "api", environment: "production", project: "shop" };
const other: Mention = { ...api, id: "res_2", environmentId: "env_2", environment: "staging" };
const slow: Mention = { kind: "metric", id: "d/p", projectId: "prj_1", name: "Requests a second" };

describe("mentions", () => {
  it("adds at the end and keeps what is written", () => {
    const a = appendMentions("why is", [], [api]);
    expect(a.text).toBe("why is @api ");
    expect(appendMentions("", [], [api]).text).toBe("@api ");
    expect(appendMentions("line\n", [], [api]).text).toBe("line\n@api ");
    // the same thing again changes nothing; another one of the name says where it is
    expect(appendMentions(a.text, a.mentions, [api])).toEqual(a);
    const b = appendMentions(a.text, a.mentions, [other]);
    expect(b.text).toBe("why is @api @staging: api ");
    expect(b.mentions.map((m) => m.id)).toEqual(["res_1", "res_2"]);
    expect(appendMentions("", [], [api, { ...api, id: "res_3" }, { ...api, id: "res_4" }]).text).toBe("@api @api 2 @api 3 ");
  });

  it("finds them again in the text, and forgets a deleted one", () => {
    const b = appendMentions("", [], [api, other, slow]);
    expect(partsOf("x@api " + b.text, b.mentions).filter((p) => p.mention).map((p) => p.text)).toEqual(["@api", "@staging: api", "@Requests a second"]);
    expect(liveMentions("only @staging: api, please", b.mentions)).toEqual([b.mentions[1]]);
    expect(liveMentions("@api-gateway @apis a@api", b.mentions)).toEqual([]);
    expect(liveMentions("@api @api", b.mentions)).toHaveLength(1);
    // a label is free again once its mention is gone from the text
    expect(appendMentions("", b.mentions, [{ ...api, id: "res_9" }]).text).toBe("@api ");
    expect(partsOf("", [])).toEqual([]);
  });

  it("says where a thing is that is somewhere else", () => {
    const shop: Mention = { ...api, id: "res_5", projectId: "prj_2", environmentId: "env_5", project: "blog", environment: "staging" };
    expect(placeOf(api, here)).toBe("");
    expect(placeOf(other, here)).toBe("staging: ");
    expect(placeOf(shop, here)).toBe("blog/staging: ");
    expect(placeOf({ ...shop, kind: "environment" }, here)).toBe("blog: ");
    expect(placeOf({ ...other, kind: "environment" }, here)).toBe("");
    expect(placeOf({ ...shop, kind: "project" }, here)).toBe("");
    expect(placeOf({ ...slow, environment: undefined }, here)).toBe("");
    // another environment is opened with text in the field: the labels turn round
    const a = appendMentions("compare", [], [api, other]);
    const b = relabel(`${a.text}now`, a.mentions, { ...here, environmentId: "env_2" });
    expect(b.text).toBe("compare @production: api @api now");
    expect(b.mentions.map((m) => m.id)).toEqual(["res_1", "res_2"]);
    expect(relabel(b.text, b.mentions, here).text).toBe("compare @api @staging: api now");
  });

  it("tells two charts of a queue and two variables of a name apart", () => {
    const depth: Mention = { kind: "metric", name: "Depth of jobs", environmentId: "env_1", projectId: "prj_1", resourceId: "q1" };
    expect(appendMentions("", [], [depth, { ...depth, name: "Age of jobs" }]).text).toBe("@Depth of jobs @Age of jobs ");
    const port: Mention = { kind: "variable", id: "PORT", name: "PORT", environmentId: "env_1", projectId: "prj_1", resourceId: "res_1", resource: "api" };
    expect(appendMentions("", [], [port, { ...port, resourceId: "res_2", resource: "web" }]).text).toBe("@PORT @PORT (web) ");
  });

  it("takes the place of what was typed after @", () => {
    expect(insertMentionOf("see @re now", [], slow, here, 4, 7)).toMatchObject({ text: "see @Requests a second now", caret: 23 });
    expect(insertMentionOf("@re", [], slow, here, 0, 3)).toMatchObject({ text: "@Requests a second ", caret: 19 });
  });

  it("has a short label on one line", () => {
    const m = labelled({ kind: "error", id: "iss_1", name: `TypeError:\n${"x".repeat(400)}` }, [], {});
    expect(m.label).toHaveLength(60);
    expect(m.label).not.toContain("\n");
    expect(m.name!.length).toBe(200);
  });

  it("shows a renamed thing with its new name", () => {
    expect(shownName({ ...api, label: "api" })).toBe("api");
    expect(shownName({ ...api, label: "api (staging)" })).toBe("api (staging)");
    expect(shownName({ ...api, label: "api 2" })).toBe("api 2");
    expect(shownName({ ...api, label: "production: api" })).toBe("production: api");
    expect(shownName({ ...api, label: "production: api", name: "backend" })).toBe("production: backend");
    expect(shownName({ ...api, label: "shop/production: api 2", name: "backend" })).toBe("shop/production: backend");
    expect(shownName({ ...api, label: "api", name: "backend" })).toBe("backend");
    expect(shownName({ ...api, label: "backend", name: "api", gone: true })).toBe("backend");
  });

  it("links to the thing", () => {
    const env = () => "env_9";
    const href = (m: Partial<Mention>) => mentionHref({ projectId: "prj_1", ...m } as Mention, env);
    expect(mentionHref(api, env)).toBe("/p/prj_1/e/env_1?sel=res_1");
    expect(href({ kind: "variable", id: "PORT", resourceId: "res_1", environmentId: "env_1" })).toBe("/p/prj_1/e/env_1?sel=res_1&tab=variables");
    expect(href({ kind: "project" })).toBe("/p/prj_1/e/env_9");
    expect(href({ kind: "query", query: "http | rate", range: "1h" })).toBe("/p/prj_1/e/env_9/metrics?q=http%20%7C%20rate&range=1h");
    expect(href({ kind: "metric", id: "dash/p1" })).toBe("/p/prj_1/dashboards/dash");
    expect(href({ kind: "workflow", id: "run_1" })).toBe("/p/prj_1/workflows?run=run_1");
    expect(href({ kind: "workflow", id: "sign up", environmentId: "env_1", resourceId: "res_1" })).toBe("/p/prj_1/workflows?env=env_1&service=res_1&workflow=sign%20up");
    expect(href({ kind: "error", id: "iss_1" })).toBe("/p/prj_1/errors?issue=iss_1");
    expect(href({ kind: "trace", id: "abc", gone: true })).toBeUndefined();
    expect(mentionHref({ kind: "service", id: "x" }, env)).toBeUndefined();
  });
});
