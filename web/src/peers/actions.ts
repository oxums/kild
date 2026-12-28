// Instance actions for the command palette (D377, D388). Imported once by
// shell/actions.ts; the page loads lazily.
import { KeyRound, Layers, LogOut, Plus, ShieldOff } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { Session } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { router } from "@/app/router";

const adminsOnly = () => {
  const role = queryClient.getQueryData<Session | null>(qk.session)?.user.role;
  return role === "owner" || role === "admin" ? false : "Only instance admins can do this";
};

registerActions([
  {
    id: "nav.instances",
    title: "Open instances",
    group: "Navigate",
    icon: Layers,
    keywords: ["other kild", "servers", "peers", "all my kilds", "alerts everywhere", "update all", "fleet"],
    disabled: adminsOnly,
    run: () => void router.navigate({ to: "/settings/instances" }),
  },
  {
    id: "instances.add",
    title: "Add an instance",
    group: "Instances",
    icon: Plus,
    keywords: ["peer", "another kild", "connect", "second", "watch"],
    disabled: adminsOnly,
    run: () => void router.navigate({ to: "/settings/instances", search: { add: true } }),
  },
  {
    id: "instances.use_main",
    title: "Use a main instance",
    group: "Instances",
    icon: KeyRound,
    keywords: ["one sign-in", "single sign-on", "sso", "login", "setup code", "federation"],
    disabled: adminsOnly,
    run: () => void router.navigate({ to: "/settings/instances", search: { main: true } }),
  },
  {
    id: "instances.cut_off_main",
    title: "Cut off the main instance…",
    group: "Instances",
    icon: ShieldOff,
    keywords: ["one sign-in", "compromised", "hacked", "taken over", "sign out everybody", "revoke"],
    disabled: adminsOnly,
    run: () => void import("./signin/ops").then((m) => m.cutOffNow()),
  },
  {
    id: "session.sign_out_elsewhere",
    title: "Sign out everywhere else…",
    group: "Account",
    icon: LogOut,
    keywords: ["other browsers", "all devices", "sessions", "log out", "lost laptop", "stolen"],
    run: () => void import("./signin/ops").then((m) => m.signOutElsewhere()),
  },
]);
