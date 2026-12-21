// External CI builds (b/gl, b/fj; D216, D299-D302). The builder writes a
// [kild:ci] line each time the pipeline's state changes (core/logmark.CI):
// "label · status · pipeline url[ · job url]". The deployment sheet shows the
// newest one as a card; the service settings show how to set the forge up.
import type { LogEntry } from "@/live/logs";

export type CiForge = "gitlab" | "forgejo";

export type CiRun = { label: string; status: string; url?: string; jobUrl?: string };

/** Only http(s) links reach an href: the text comes from the CI server. */
const link = (s: string | undefined) => (s && /^https?:\/\/[^\s]+$/i.test(s) ? s : undefined);

/** A [kild:ci] line's text as its parts; undefined when it is not one. */
export function parseCi(text: string): CiRun | undefined {
  const [label, status, url, jobUrl] = text.split(" · ");
  if (!label || !status) return undefined;
  return { label, status, url: link(url), jobUrl: link(jobUrl) };
}

/** The newest CI state of a deployment, from its log lines. */
export function latestCi(lines: readonly LogEntry[], deploymentId: string): CiRun | undefined {
  for (let i = lines.length - 1; i >= 0; i--) {
    const l = lines[i]!;
    if (l.deploymentId === deploymentId && l.marker === "ci") return parseCi(l.text);
  }
  return undefined;
}

export type CiTone = "running" | "success" | "failed" | "stopped";

/** GitLab and Forgejo/Gitea words for a run's state, as one of four looks. */
export function ciTone(status: string): CiTone {
  switch (status) {
    case "success":
      return "success";
    case "failed":
    case "failure":
      return "failed";
    case "canceled":
    case "cancelled":
    case "skipped":
    case "manual":
    case "blocked":
      return "stopped";
  }
  return "running"; // created, pending, preparing, waiting, running, scheduled…
}

/** A repository field ("gitlab.com/o/r", "https://git.example.com/o/r.git") as its web root. */
export function repoWeb(repo: string | undefined): string | undefined {
  const r = repo?.trim().replace(/\.git$/, "").replace(/\/+$/, "");
  if (!r) return undefined;
  const url = /^https?:\/\//i.test(r) ? r : `https://${r}`;
  try {
    const u = new URL(url);
    return u.pathname.split("/").filter(Boolean).length >= 2 ? `${u.origin}${u.pathname}` : undefined;
  } catch {
    return undefined;
  }
}

/** The forge page where the token is made, and the exact scopes it needs. */
export function tokenSetup(forge: CiForge, repo: string | undefined): { page?: string; scopes: string[]; role?: string; cancelScopes: string[] } {
  const web = repoWeb(repo);
  if (forge === "gitlab") return { page: web && `${web}/-/settings/access_tokens`, scopes: ["read_api"], role: "Reporter", cancelScopes: ["api", "Developer role"] };
  return { page: web && `${new URL(web).origin}/user/settings/applications`, scopes: ["read:repository"], cancelScopes: ["write:repository"] };
}

/** A CI file that builds the app and keeps it where the builder looks. */
export function ciSnippet(forge: CiForge, o: { job?: string; workflow?: string; artifact?: string; executable?: string }): { path: string; text: string } {
  const exe = o.executable?.trim() || "bin/server";
  if (forge === "gitlab") {
    const job = o.job?.trim().replaceAll("{arch}", "amd64") || "build";
    return {
      path: ".gitlab-ci.yml",
      text: `${job}:\n  image: golang:1.24\n  script:\n    - CGO_ENABLED=0 go build -o ${exe} .\n  artifacts:\n    paths: [${exe}]\n    expire_in: 1 week\n`,
    };
  }
  const file = o.workflow?.trim() || "build.yml";
  const name = o.artifact?.trim().replaceAll("{arch}", "amd64") || "app-linux-amd64";
  return {
    path: `.forgejo/workflows/${file.endsWith(".yml") || file.endsWith(".yaml") ? file : `${file}.yml`}`,
    text: `on: push\njobs:\n  build:\n    runs-on: docker\n    steps:\n      - uses: actions/checkout@v4\n      - uses: actions/setup-go@v5\n        with: { go-version: "1.24" }\n      - run: CGO_ENABLED=0 go build -o ${exe} .\n      - uses: actions/upload-artifact@v3\n        with:\n          name: ${name}\n          path: ${exe}\n`,
  };
}
