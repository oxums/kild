// Two environments and PR previews. The function runs once for each; env.pick and env.is say what differs.
import { database, defineProject, image, repo, secret, service } from "./kild.gen.ts";

export default defineProject({ project: "multi-env", environments: ["production", "staging"], pr: true }, (env) => {
  const db = database("db", {
    name: "Postgres",
    source: image("postgres:17"),
    variables: { POSTGRES_USER: "shop", POSTGRES_DB: "shop", POSTGRES_PASSWORD: secret("${{ secret(32) }}") },
  });

  const web = service("web", {
    name: "Web",
    source: repo("github.com/acme/shop", env.is("staging") ? "develop" : "main"),
    config: {
      healthcheckPath: "/health",
      replicas: env.pick({ production: 3, default: 1 }),
      cpuLimit: env.pick({ production: 4 }), // no limit elsewhere: the field is left out
      sleepWhenIdle: env.pick({ pr: true }),
      domains: [{ kind: "generated" }],
    },
    variables: {
      DATABASE_URL: db.ref("DATABASE_URL"),
      FEATURE_NEW_CHECKOUT: env.is("staging") ? "true" : "false",
    },
  });

  const analytics = service("analytics", {
    name: "Analytics",
    source: image("ghcr.io/umami-software/umami:postgresql-latest"),
    variables: { DATABASE_URL: db.ref("DATABASE_URL") },
  });

  return [web, db, env.isProduction && analytics]; // only production runs analytics
});
