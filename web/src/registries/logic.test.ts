import { describe, expect, it } from "vitest";
import { dockerConfigHosts, failedImage, health, hostOf, imageHost, isHost, presetOf, removal } from "./logic";
import type { Preset, RegistryLoginView } from "./api";
import presets from "./presets.gen.json";

describe("registry logins", () => {
  it("knows a registry by what people type", () => {
    for (const [typed, host] of [
      ["https://GHCR.io/v2/", "ghcr.io"],
      ["index.docker.io", "docker.io"],
      ["https://index.docker.io/v1/", "docker.io"],
      ["registry.example.com:5000", "registry.example.com:5000"],
    ])
      expect(hostOf(typed!)).toBe(host);
    for (const [image, host] of [
      ["nginx", "docker.io"],
      ["acme/api:1", "docker.io"],
      ["localhost/x", "localhost"],
      ["localhost:5000/x", "localhost:5000"],
      ["ghcr.io/acme/api", "ghcr.io"],
      ["ghcr.io.evil.example/acme/api", "ghcr.io.evil.example"],
    ])
      expect(imageHost(image!)).toBe(host);
    expect(["ghcr.io", "localhost:5000", "10.0.0.5:5000"].every(isHost)).toBe(true);
    expect(["nginx", "nginx:1.27", "acme/api", "ghcr.io/acme/api", "redis:7.2"].some(isHost)).toBe(false);
  });

  it("finds what a failed pull asked for", () => {
    expect(failedImage("whatever", "ghcr.io/acme/api:1")).toEqual({ host: "ghcr.io", image: "ghcr.io/acme/api:1" });
    expect(failedImage("failed to resolve source metadata for ghcr.io/acme/base:2: denied")).toEqual({ host: "ghcr.io", image: "ghcr.io/acme/base:2" });
    expect(failedImage('Head "https://registry-1.docker.io/v2/library/redis/manifests/7": toomanyrequests')?.host).toBe("docker.io");
    expect(failedImage('Head "https://quay.io/v2/acme/x/manifests/1": unauthorized')?.host).toBe("quay.io");
    expect(failedImage("toomanyrequests: You have reached your unauthenticated pull rate limit. https://www.docker.com/increase-rate-limit")).toEqual({ host: "docker.io" });
    expect(failedImage("npm error 401 Unauthorized - GET https://npm.pkg.github.com/@acme%2fui")).toBeNull();
  });

  it("picks the preset, and no look-alike", () => {
    const id = (h: string) => presetOf(presets as Preset[], h)!.id;
    expect(["ghcr.io", "docker.io", "europe-docker.pkg.dev", "1.dkr.ecr.eu-central-1.amazonaws.com", "x.azurecr.io", "ghcr.io.evil.example", "evilpkg.dev"].map(id)).toEqual(["github", "dockerhub", "google", "aws", "azure", "other", "other"]);
  });

  it("tells a Docker config from Google's key file", () => {
    expect(dockerConfigHosts('{"auths":{"https://index.docker.io/v1/":{},"docker.io":{},"ghcr.io":{}}}')).toEqual(["docker.io", "ghcr.io"]);
    expect(dockerConfigHosts('{"credsStore":"desktop"}')).toEqual([]);
    expect(dockerConfigHosts('{"type":"service_account"}')).toBeNull();
    expect(dockerConfigHosts('{"auths":')).toBeNull();
    expect(dockerConfigHosts("ghp_x")).toBeNull();
  });

  it("says what removing does, and how a login is doing", () => {
    const use = { projectId: "p", projectName: "shop", environmentId: "e", environmentName: "production", resourceId: "r", name: "web", image: "x" };
    expect(removal({ uses: [use] } as unknown as RegistryLoginView)).toMatch(/^web \(shop, production\) uses it\./);
    expect(removal({ uses: Array(7).fill(use) } as unknown as RegistryLoginView)).toContain("and 2 more use it");
    expect(health({ ended: "somebody revoked it" }).why).toBe("somebody revoked it."); // its button says the rest
    expect(health({}).tone).toBe("none");
  });
});
