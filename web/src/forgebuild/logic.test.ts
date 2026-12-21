import { describe, expect, it } from "vitest";
import type { LogEntry } from "@/live/logs";
import { ciSnippet, ciTone, latestCi, parseCi, repoWeb, tokenSetup } from "./logic";

const line = (deploymentId: string, text: string, marker?: string) => ({ deploymentId, text, marker }) as LogEntry;

describe("forgebuild", () => {
  it("parses the ci marker text", () => {
    expect(parseCi("job build of pipeline #7 · running · https://g.example/p/7 · https://g.example/j/9")).toEqual({
      label: "job build of pipeline #7",
      status: "running",
      url: "https://g.example/p/7",
      jobUrl: "https://g.example/j/9",
    });
    expect(parseCi("build run #3 · waiting · ")).toEqual({ label: "build run #3", status: "waiting", url: undefined, jobUrl: undefined });
    expect(parseCi("x · y · javascript:alert(1)")?.url).toBeUndefined();
    expect(parseCi("no parts")).toBeUndefined();
  });

  it("takes the newest ci line of the deployment", () => {
    const lines = [line("d1", "a · pending · https://x/1", "ci"), line("d1", "a · running · https://x/1", "ci"), line("d2", "b · success · https://x/2", "ci"), line("d1", "plain")];
    expect(latestCi(lines, "d1")?.status).toBe("running");
    expect(latestCi(lines, "d3")).toBeUndefined();
  });

  it("maps both forges' words", () => {
    expect(ciTone("success")).toBe("success");
    expect(ciTone("failure")).toBe("failed");
    expect(ciTone("cancelled")).toBe("stopped");
    expect(ciTone("waiting_for_resource")).toBe("running");
  });

  it("builds token pages from the repository field", () => {
    expect(repoWeb("gitlab.com/acme/hello.git")).toBe("https://gitlab.com/acme/hello");
    expect(repoWeb("https://git.example.com/acme/hello/")).toBe("https://git.example.com/acme/hello");
    expect(repoWeb("gitlab.com")).toBeUndefined();
    expect(tokenSetup("gitlab", "gitlab.com/acme/hello").page).toBe("https://gitlab.com/acme/hello/-/settings/access_tokens");
    expect(tokenSetup("forgejo", "codeberg.org/acme/hello").page).toBe("https://codeberg.org/user/settings/applications");
    expect(tokenSetup("forgejo", "").page).toBeUndefined();
  });

  it("writes a CI file from the service's names", () => {
    expect(ciSnippet("gitlab", { job: "build-{arch}", executable: "bin/app" })).toMatchObject({ path: ".gitlab-ci.yml", text: expect.stringContaining("build-amd64:\n") });
    const fj = ciSnippet("forgejo", { workflow: "release", artifact: "app-{arch}" });
    expect(fj.path).toBe(".forgejo/workflows/release.yml");
    expect(fj.text).toContain("name: app-amd64");
  });
});
