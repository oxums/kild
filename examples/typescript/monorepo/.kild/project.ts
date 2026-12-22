// Three services built from one repository. A function says once what they share.
import { type ServiceConfig, type Variable, defineProject, fromEnv, repo, service } from "./kild.gen.ts";

interface App {
  name: string;
  /** What it is built from besides its own folder. */
  uses: string[];
  shared: string[];
  config?: ServiceConfig;
  variables: Record<string, Variable>;
}

/** An app of the monorepo: it builds from its own folder and deploys only when a push changes its files. */
function app(key: string, { name, uses, shared, config, variables }: App) {
  return service(key, {
    name,
    source: repo("github.com/acme/monorepo", "main"),
    sharedVariables: shared,
    config: { rootDirectory: `/apps/${key}`, watchPaths: [`/apps/${key}/**`, ...uses.map((p) => `/packages/${p}/**`)], ...config },
    variables,
  });
}

export default defineProject({ project: "monorepo", environments: ["production"] }, () => {
  const api = app("api", {
    name: "API",
    uses: ["shared"],
    shared: ["LOG_LEVEL", "SENTRY_DSN"],
    config: { builder: "dockerfile", dockerfilePath: "Dockerfile", healthcheckPath: "/healthz" },
    variables: { PORT: "8080" },
  });
  const web = app("web", {
    name: "Web",
    uses: ["ui"],
    shared: ["LOG_LEVEL"],
    config: { builder: "static", staticDir: "dist", domains: [{ kind: "generated" }] },
    // A build-time variable: baked into the static bundle.
    variables: { VITE_API_URL: { value: `https://${api.ref("KILD_PUBLIC_DOMAIN")}`, scope: "build" } },
  });
  const worker = app("worker", {
    name: "Worker",
    uses: ["shared"],
    shared: ["LOG_LEVEL", "SENTRY_DSN"],
    config: { startCommand: "node dist/worker.js" },
    variables: { API_URL: `http://${api.ref("KILD_PRIVATE_DOMAIN")}:8080` },
  });

  return {
    resources: [api, web, worker],
    sharedVariables: { LOG_LEVEL: "info", SENTRY_DSN: fromEnv("SENTRY_DSN") },
  };
});
