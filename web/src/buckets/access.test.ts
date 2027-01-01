import { describe, expect, it } from "vitest";
import { accessOf, parseCors, toS3Json, toXml, widening, type CorsRule } from "./access";

const rules: CorsRule[] = [
  { id: "app", allowedOrigins: ["https://*.example.com"], allowedMethods: ["GET", "PUT"], allowedHeaders: ["content-type", "x-amz-*"], exposeHeaders: ["ETag"], maxAgeSeconds: 600 },
  { allowedOrigins: ["*"], allowedMethods: ["GET"] },
];

describe("bucket access", () => {
  it("round-trips the aws CLI JSON and S3 XML forms", () => {
    expect(parseCors(toS3Json(rules))).toEqual({ rules });
    expect(parseCors(toXml(rules))).toEqual({ rules });
    expect(JSON.parse(toS3Json(rules)).CORSRules[0]).toEqual({ ID: "app", AllowedOrigins: ["https://*.example.com"], AllowedMethods: ["GET", "PUT"], AllowedHeaders: ["content-type", "x-amz-*"], ExposeHeaders: ["ETag"], MaxAgeSeconds: 600 });
    expect(toXml([{ allowedOrigins: ["https://a.com?x=<1>&"], allowedMethods: ["GET"] }])).toContain("<AllowedOrigin>https://a.com?x=&lt;1&gt;&amp;</AllowedOrigin>");
    expect(parseCors(toXml([{ allowedOrigins: ["https://a.com?x=<1>&"], allowedMethods: ["GET"] }]))).toEqual({ rules: [{ allowedOrigins: ["https://a.com?x=<1>&"], allowedMethods: ["GET"] }] });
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
