// Team actions for the palette (nav.team, team.invite, …). Imported once by
// shell/actions.ts; keeps its imports light (the screen loads lazily).
import { KeyRound, Link2, MailPlus, RectangleEllipsis, UserCog, Users, Gauge } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { router } from "@/app/router";
import { dialog, passwordTitle } from "@/password/logic";

registerActions([
  { id: "nav.team", title: "Team", group: "Navigate", icon: Users, keywords: ["members", "people", "roles", "workspace", "users", "team"], run: () => void router.navigate({ to: "/team" }) },
  { id: "team.invite", title: "Invite someone", group: "Account", icon: MailPlus, keywords: ["invite", "add member", "share", "link", "teammate"], run: () => void router.navigate({ to: "/team", search: { section: "invites", new: "invite" } }) },
  { id: "team.users", title: "Manage users", group: "Account", icon: UserCog, keywords: ["disable user", "delete user", "admin", "accounts"], run: () => void router.navigate({ to: "/team", search: { section: "users" } }) },
  { id: "team.quotas", title: "Quotas", group: "Navigate", icon: Gauge, keywords: ["limits", "quota", "usage", "cpu", "memory"], run: () => void router.navigate({ to: "/team", search: { section: "quotas" } }) },
  { id: "team.sso", title: "Single sign-on", group: "Account", icon: KeyRound, keywords: ["sso", "oidc", "okta", "entra", "google", "saml", "identity provider", "github login"], run: () => void router.navigate({ to: "/team", search: { section: "sso" } }) },
  { id: "team.password", title: passwordTitle, group: "Account", icon: RectangleEllipsis, keywords: ["password", "reset password", "new password", "set a password", "security"], run: dialog.open },
  { id: "team.account", title: "Linked accounts", group: "Account", icon: Link2, keywords: ["connect github", "identity", "unlink", "sso account"], run: () => void router.navigate({ to: "/team", search: { section: "account" } }) },
]);
