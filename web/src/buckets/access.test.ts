import { describe, expect, it } from "vitest";
import { accessOf, appOrigins, corsPresets, corsProblem, isPublicKey, matchCors, parseCors, prefixProblem, publicObjectUrl, ruleProblems, toS3Json, toXml, widening, wildMatch, type CorsRule } from "./access";

const rules: CorsRule[] = [
  { id: "app", allowedOrigins: ["https://*.example.com"], allowedMethods: ["GET", "PUT"], allowedHeaders: ["content-type", "x-amz-*"], exposeHeaders: ["ETag"], maxAgeSeconds: 600 },
  { allowedOrigins: ["*"], allowedMethods: ["GET"] },
];

describe("bucket access", () => {
  it("reads the access part of a config with defaults", () => {
    expect(accessOf(undefined)).toEqual({ publicRead: false, publicList: false, publicPrefixes: [], cors: [] });
    expect(accessOf({ publicRead: true, publicPrefixes: ["a/"], cors: "nope" })).toEqual({ publicRead: true, publicList: false, publicPrefixes: ["a/"], cors: [] });
  });

  it("matches like S3: first rule whose origin, method and headers all match", () => {
    expect(wildMatch("https://*.example.com", "https://App.Example.com")).toBe(true);
    expect(wildMatch("https://*.example.com", "https://example.com")).toBe(false);
    expect(wildMatch("http://localhost:*", "http://localhost:5173")).toBe(true);
    expect(matchCors(rules, "https://app.example.com", "PUT", ["Content-Type", "x-amz-date"])).toBe(0);
    expect(matchCors(rules, "https://app.example.com", "PUT", ["authorization"])).toBe(-1);
    expect(matchCors(rules, "https://other.org", "get")).toBe(1);
    expect(matchCors(rules, "https://other.org", "PUT")).toBe(-1);
    expect(matchCors([], "https://other.org", "GET")).toBe(-1);
  });

  it("validates rules the way the server does", () => {
    expect(corsProblem(rules)).toBeUndefined();
    expect(ruleProblems({ allowedOrigins: [], allowedMethods: [] })).toMatchObject({ allowedOrigins: expect.stringContaining("Add an origin"), allowedMethods: expect.stringContaining("at least one") });
    expect(ruleProblems({ allowedOrigins: ["https://a.com/x"], allowedMethods: ["GET"] }).allowedOrigins).toContain("has a path");
    expect(ruleProblems({ allowedOrigins: ["a.com"], allowedMethods: ["GET"] }).allowedOrigins).toContain("scheme://host");
    expect(ruleProblems({ allowedOrigins: ["https://*.*.com"], allowedMethods: ["GET"] }).allowedOrigins).toContain("more than one");
    expect(ruleProblems({ allowedOrigins: ["*"], allowedMethods: ["PATCH"] }).allowedMethods).toContain("PATCH");
    expect(ruleProblems({ allowedOrigins: ["*"], allowedMethods: ["GET"], exposeHeaders: ["x-*"] }).exposeHeaders).toContain("without *");
    expect(ruleProblems({ allowedOrigins: ["*"], allowedMethods: ["GET"], maxAgeSeconds: -1 }).maxAgeSeconds).toBeDefined();
    expect(corsProblem([rules[0]!, { allowedOrigins: ["*"], allowedMethods: [] }])).toMatch(/^Rule 2: /);
    expect(corsProblem([rules[1]!, rules[1]!], 1)).toContain("s3.gateway.cors.max_rules");
  });

  it("builds presets, using the environment's domains for my-apps", () => {
    const origins = appOrigins([{ appliedDomains: [{ kind: "generated", host: "web-x1.kild.app" }] }, { appliedDomains: [{ kind: "custom", host: "*.shop.com" }] }, {}]);
    expect(origins).toEqual(["https://*.shop.com", "https://web-x1.kild.app"]);
    for (const p of corsPresets) expect(corsProblem(p.rules({ origins }))).toBeUndefined();
    expect(corsPresets.find((p) => p.id === "my-apps")!.rules({ origins })[0]!.allowedOrigins).toEqual(origins);
    expect(corsPresets.find((p) => p.id === "my-apps")!.rules({ origins: [] })[0]!.allowedOrigins).toEqual(["https://app.example.com"]);
  });

  it("round-trips the aws CLI JSON and S3 XML forms", () => {
    expect(parseCors(toS3Json(rules))).toEqual({ rules });
    expect(parseCors(toXml(rules))).toEqual({ rules });
    expect(JSON.parse(toS3Json(rules)).CORSRules[0]).toEqual({ ID: "app", AllowedOrigins: ["https://*.example.com"], AllowedMethods: ["GET", "PUT"], AllowedHeaders: ["content-type", "x-amz-*"], ExposeHeaders: ["ETag"], MaxAgeSeconds: 600 });
    expect(toXml([{ allowedOrigins: ["https://a.com?x=<1>&"], allowedMethods: ["GET"] }])).toContain("<AllowedOrigin>https://a.com?x=&lt;1&gt;&amp;</AllowedOrigin>");
    expect(parseCors(toXml([{ allowedOrigins: ["https://a.com?x=<1>&"], allowedMethods: ["GET"] }]))).toEqual({ rules: [{ allowedOrigins: ["https://a.com?x=<1>&"], allowedMethods: ["GET"] }] });
  });

  it("reads other shapes: R2's list, Cloudflare's API, camelCase, a single string", () => {
    expect(parseCors('[{"AllowedOrigins": ["*"], "AllowedMethods": ["get"], "MaxAgeSeconds": 3600}]')).toEqual({ rules: [{ allowedOrigins: ["*"], allowedMethods: ["GET"], maxAgeSeconds: 3600 }] });
    expect(parseCors('{"rules": [{"allowed": {"origins": ["https://a.com"], "methods": ["PUT"], "headers": ["*"]}, "exposeHeaders": ["ETag"]}]}')).toEqual({
      rules: [{ allowedOrigins: ["https://a.com"], allowedMethods: ["PUT"], allowedHeaders: ["*"], exposeHeaders: ["ETag"] }],
    });
    expect(parseCors('{"cors": [{"allowedOrigins": "*", "allowedMethods": "GET"}]}')).toEqual({ rules: [{ allowedOrigins: ["*"], allowedMethods: ["GET"] }] });
    expect(parseCors("")).toEqual({ rules: [] });
    expect(parseCors("{")).toHaveProperty("error");
    expect(parseCors('{"x": 1}')).toHaveProperty("error");
    expect(parseCors("<Nope/>")).toHaveProperty("error");
  });

  it("checks public prefixes and builds public URLs", () => {
    expect(prefixProblem("", [])).toBeDefined();
    expect(prefixProblem("/assets/", [])).toContain("leading slash");
    expect(prefixProblem("assets/", ["assets/"])).toContain("already public");
    expect(prefixProblem("assets/img/", ["assets/"])).toContain("covered by assets/");
    expect(prefixProblem("img/", ["assets/"])).toBeUndefined();
    expect(publicObjectUrl("http://h:7690/b-1", "a b/ü?.png")).toBe("http://h:7690/b-1/a%20b/%C3%BC%3F.png");
    expect(isPublicKey({ publicRead: true, publicPrefixes: [] }, "x")).toBe(true);
    expect(isPublicKey({ publicRead: true, publicPrefixes: ["a/"] }, "b/x")).toBe(false);
    expect(isPublicKey({ publicRead: false, publicPrefixes: [] }, "x")).toBe(false);
  });
});

describe("widening", () => {
  const priv = accessOf({});
  const pub = accessOf({ publicRead: true });
  it("asks before exposing more, never before narrowing", () => {
    expect(widening("media", priv, pub)?.confirmLabel).toBe("Make public");
    expect(widening("media", priv, pub)?.body).toContain("every object in the bucket. Listing stays private");
    expect(widening("media", priv, { ...pub, publicPrefixes: ["assets/"] })?.body).toContain("only objects under assets/");
    expect(widening("media", pub, { ...pub, publicList: true })?.title).toBe("Allow public listing?");
    expect(widening("media", { ...pub, publicPrefixes: ["a/"] }, pub)?.title).toBe("Make the whole bucket public?");
    expect(widening("media", { ...pub, publicPrefixes: ["a/"] }, { ...pub, publicPrefixes: ["a/", "b/"] })?.title).toBe("Make b/ public?");
    expect(widening("media", { ...pub, publicPrefixes: ["a/"] }, { ...pub, publicPrefixes: ["a/", "a/x/"] })).toBeUndefined();
    expect(widening("media", pub, { ...pub, publicPrefixes: ["a/"] })).toBeUndefined(); // narrowing
    expect(widening("media", pub, priv)).toBeUndefined();
    expect(widening("media", { ...pub, publicList: true }, pub)).toBeUndefined();
    expect(widening("media", pub, { ...pub, cors: [{ allowedOrigins: ["*"], allowedMethods: ["GET"] }] })).toBeUndefined();
  });
});
