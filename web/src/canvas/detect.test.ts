import { describe, expect, it } from "vitest";
import { detect, guessIcon, joinImage, parseCompose, parseDockerRun, registryLabel, splitImage } from "./detect";

describe("detect", () => {
  it("recognises repositories", () => {
    expect(detect("https://github.com/acme/shop")).toMatchObject({ kind: "repo", repo: "https://github.com/acme/shop", name: "shop" });
    expect(detect("github.com/acme/shop.git")).toMatchObject({ kind: "repo", name: "shop" });
    expect(detect("https://github.com/acme/shop/tree/dev")).toMatchObject({ kind: "repo", branch: "dev" });
    expect(detect("git@gitlab.com:acme/api.git")).toMatchObject({ kind: "repo", host: "gitlab.com", name: "api" });
  });

  it("recognises images", () => {
    expect(detect("redis:7")).toEqual({ kind: "image", image: "redis:7", name: "redis" });
    expect(detect("ghcr.io/acme/api:1.2.3")).toMatchObject({ kind: "image", name: "api" });
    expect(detect("bitnami/postgresql")).toMatchObject({ kind: "image", name: "postgresql" });
  });

  it("finds the image in docker run", () => {
    expect(detect("docker run -d -p 6379:6379 --name cache redis:7-alpine")).toMatchObject({ kind: "docker-run", image: "redis:7-alpine", name: "cache" });
  });

  it("recognises any Git URL ending in .git", () => {
    expect(detect("https://git.example.com/acme/web.git")).toMatchObject({ kind: "repo", host: "git.example.com", name: "web", repo: "https://git.example.com/acme/web.git" });
    expect(detect("ssh://git@gitea.local:2222/team/sub/api.git")).toMatchObject({ kind: "repo", host: "gitea.local:2222", name: "api" });
    expect(detect("https://example.com/about")).toEqual({ kind: "unknown" });
  });

  it("spots compose and nonsense", () => {
    expect(detect("services:\n  web:\n    image: nginx")).toEqual({ kind: "compose" });
    expect(detect("hello world!")).toEqual({ kind: "unknown" });
    expect(detect("  ")).toEqual({ kind: "empty" });
  });

  it("guesses brand icons", () => {
    expect(guessIcon("postgres:16")).toEqual({ kind: "svgl", value: "postgresql" });
    expect(guessIcon("acme/thing")).toEqual({ kind: "lucide", value: "box" });
  });
});

describe("splitImage / joinImage", () => {
  it("separates registry, path, tag and digest like Docker", () => {
    expect(splitImage("redis:7")).toEqual({ registry: "", path: "redis", tag: "7", digest: "" });
    expect(splitImage("bitnami/redis")).toEqual({ registry: "", path: "bitnami/redis", tag: "", digest: "" });
    expect(splitImage("ghcr.io/acme/api:1.2")).toEqual({ registry: "ghcr.io", path: "acme/api", tag: "1.2", digest: "" });
    expect(splitImage("localhost:5000/app")).toEqual({ registry: "localhost:5000", path: "app", tag: "", digest: "" });
    expect(splitImage("nginx@sha256:abc").digest).toBe("sha256:abc");
  });
  it("joins back, dropping docker.io", () => {
    expect(joinImage("docker.io", "redis", "7")).toBe("redis:7");
    expect(joinImage("https://ghcr.io/", "acme/api", "")).toBe("ghcr.io/acme/api");
    expect(registryLabel("")).toBe("Docker Hub");
    expect(registryLabel("ghcr.io")).toBe("GitHub Container Registry");
    expect(registryLabel("registry.acme.dev")).toBe("registry.acme.dev");
  });
});

describe("parseDockerRun", () => {
  it("reads image, name, env and the command; reports what it drops", () => {
    const r = parseDockerRun(`docker run -d --name=api -e "GREETING=hello world" --env PORT=3000 -p 8080:3000 \\
  -v data:/data ghcr.io/acme/api:2 node server.js`);
    expect(r).toEqual({ image: "ghcr.io/acme/api:2", name: "api", env: { GREETING: "hello world", PORT: "3000" }, ignored: ["-p 8080:3000", "-v data:/data"], command: "node server.js" });
  });
  it("handles docker container run and rejects other commands", () => {
    expect(parseDockerRun("docker container run --rm -it alpine")?.image).toBe("alpine");
    expect(parseDockerRun("docker ps")).toBeNull();
    expect(parseDockerRun("docker run -d")).toBeNull();
  });
});

describe("parseCompose", () => {
  it("reads services with image, build, environment and depends_on", () => {
    const c = parseCompose(`version: "3.9"
services:
  web:
    build: ./web
    ports:
      - "3000:3000"
    environment:
      - DATABASE_URL=postgres://db/app
      NODE_ENV: production # mixed forms are tolerated
    depends_on:
      db:
        condition: service_healthy
      cache:
        condition: service_started
  db:
    image: "postgres:17"
    environment: [POSTGRES_DB=app]
  cache:
    image: redis:7
    depends_on: [db, ghost]
volumes:
  data:
`);
    expect(c.error).toBeUndefined();
    expect(c.services).toEqual([
      { name: "web", build: "./web", env: { DATABASE_URL: "postgres://db/app", NODE_ENV: "production" }, dependsOn: ["db", "cache"], ignored: ["ports"] },
      { name: "db", image: "postgres:17", env: { POSTGRES_DB: "app" }, dependsOn: [], ignored: [] },
      { name: "cache", image: "redis:7", env: {}, dependsOn: ["db"], ignored: [] },
    ]);
  });
  it("explains what's missing", () => {
    expect(parseCompose("name: x").error).toMatch(/services/);
    expect(parseCompose("services:\nvolumes:\n  a:").error).toMatch(/empty/);
  });
});
