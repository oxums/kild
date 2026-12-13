import { describe, expect, it } from "vitest";
import { hostOf, reference, referenced, snippet, snippetTabs } from "./snippets";

const creds = { endpoint: "https://s3.example.com/", region: "us-east-1", bucket: "media-x1", accessKeyId: "AKID" };

describe("snippets", () => {
  it("writes references with the resource name", () => {
    expect(reference("Media", "BUCKET")).toBe("${{ Media.BUCKET }}");
    expect(referenced("Media").secretAccessKey).toBe("${{ Media.SECRET_ACCESS_KEY }}");
  });
  it("splits the endpoint for host-only clients", () => {
    expect(hostOf("http://localhost:9000/x")).toEqual({ host: "localhost:9000", secure: false });
    expect(hostOf("s3.local")).toEqual({ host: "s3.local", secure: true });
  });
  it("never invents a secret, and uses it when given", () => {
    expect(snippet("env", creds)).toContain("AWS_SECRET_ACCESS_KEY=<secret shown once");
    expect(snippet("mc", { ...creds, secretAccessKey: "s3cr3t" })).toContain("'s3cr3t'");
  });
  it("fills every client with the bucket and endpoint", () => {
    for (const t of snippetTabs) {
      const s = snippet(t.id, creds);
      expect(s, t.id).toContain("media-x1");
      if (t.id !== "go") expect(s, t.id).toContain("s3.example.com");
    }
    expect(snippet("go", creds)).toContain('minio.New("s3.example.com"');
    expect(snippet("curl", creds)).toContain("https://s3.example.com/media-x1/file.txt");
  });
});
