// Token actions (nav.tokens, token.create, trust.add): one behaviour for the
// palette and buttons. Imported once by shell/actions.ts; keeps its imports
// light (the screen loads lazily).
import { KeyRound, Plus, ShieldCheck } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { router } from "@/app/router";

const project = (c: ActionCtx) => c.projectId || undefined;

registerActions([
  {
    id: "nav.tokens",
    title: "API tokens",
    group: "Navigate",
    icon: KeyRound,
    keywords: ["token", "pat", "personal access token", "api key", "cli", "ci", "secret", "federation", "oidc"],
    run: () => void router.navigate({ to: "/tokens" }),
  },
  {
    id: "token.create",
    title: "Create API token",
    group: "Account",
    icon: Plus,
    keywords: ["new token", "pat", "deploy token", "project token", "api key", "ci"],
    run: () => void router.navigate({ to: "/tokens", search: { new: "token" } }),
  },
  {
    id: "token.createDeploy",
    title: "Create deploy token",
    group: "Account",
    icon: Plus,
    keywords: ["ci", "deploy key", "environment token"],
    run: () => void router.navigate({ to: "/tokens", search: { new: "token", type: "dep" } }),
  },
  {
    id: "trust.add",
    title: "Add trust rule",
    group: "Account",
    icon: ShieldCheck,
    keywords: ["oidc", "github actions", "federation", "workload identity", "ci without secrets", "token exchange"],
    run: (c) => void router.navigate({ to: "/tokens", search: { new: "trust", project: project(c) } }),
  },
]);
