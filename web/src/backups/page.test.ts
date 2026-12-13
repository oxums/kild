import { describe, expect, it } from "vitest";
import { validateDestination } from "./BackupsPage";

describe("destination form", () => {
  it("validates destinations inline", () => {
    expect(validateDestination("local", "local", { path: "relative" }, true)).toHaveProperty("path");
    expect(validateDestination("local", "local", { path: "/srv/b" }, true)).toEqual({});
    const e = validateDestination("s3", "off site", { endpoint: "nope", bucket: "A", accessKeyId: "" }, true);
    expect(Object.keys(e).sort()).toEqual(["accessKeyId", "bucket", "endpoint", "name", "secretAccessKey"]);
    expect(validateDestination("s3", "offsite", { endpoint: "https://s3.example.com", bucket: "kild-b", accessKeyId: "a" }, false)).toEqual({});
  });
});
