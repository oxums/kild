// A web app with a Postgres database and a volume for uploads.
import { database, defineProject, repo, secret, service, volume } from "./kild.gen.ts";

const GiB = 1024 ** 3;

export default defineProject({ project: "web-db", environments: ["production"] }, () => {
  const uploads = volume("uploads", { name: "Uploads", config: { sizeBytes: 5 * GiB } });
  const pgdata = volume("pgdata", { name: "Postgres data", config: { sizeBytes: 10 * GiB } });

  // database("db", { template: "postgres" }) would fill all of this in; here it is written out.
  const db = database("db", {
    name: "Postgres",
    source: { image: "postgres:17" },
    config: { memoryLimit: 1 * GiB, backups: "daily" },
    variables: { POSTGRES_USER: "app", POSTGRES_DB: "app", POSTGRES_PASSWORD: secret("${{ secret(32) }}") },
    volumes: [{ volume: pgdata, mountPath: "/var/lib/postgresql/data" }],
  });

  const web = service("web", {
    name: "Web",
    source: repo("github.com/acme/web", "main"),
    config: { startCommand: "bun run start", healthcheckPath: "/health", domains: [{ kind: "generated", port: 3000 }] },
    variables: {
      DATABASE_URL: db.ref("DATABASE_URL"),
      NODE_ENV: "production",
      // Generated once on the first apply, then kept; never written here.
      SESSION_SECRET: secret("${{ secret(48) }}"),
    },
    volumes: [{ volume: uploads, mountPath: "/app/uploads" }],
  });

  return [web, db, uploads, pgdata];
});
