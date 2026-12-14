// Deploy-gates actions (gates.*): one behaviour for the palette, the
// environment pill's context menu and buttons. Imported once by shell/actions.ts.
import { CalendarClock, ShieldAlert, Snowflake } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { setGatesUi } from "./store";

const needEnv = (c: ActionCtx) =>
  c.envId ? false : "Open an environment first";

registerActions([
  {
    id: "gates.open",
    title: "Deploy gates…",
    group: "Environment",
    icon: ShieldAlert,
    keywords: [
      "approval",
      "approve",
      "freeze",
      "window",
      "change freeze",
      "deploy window",
      "break glass",
      "reviewers",
      "gate",
    ],
    disabled: needEnv,
    run: (c) => setGatesUi({ sheet: { envId: c.envId! } }),
  },
  {
    id: "gates.freeze",
    title: "Freeze windows…",
    group: "Environment",
    icon: Snowflake,
    keywords: ["freeze", "holiday", "maintenance", "deny", "block deploys"],
    disabled: needEnv,
    run: (c) => setGatesUi({ sheet: { envId: c.envId!, focus: "windows" } }),
  },
  {
    id: "gates.schedule",
    title: "Schedule changes…",
    group: "Environment",
    icon: CalendarClock,
    keywords: [
      "schedule",
      "later",
      "tonight",
      "scheduled deploy",
      "maintenance window",
    ],
    disabled: needEnv,
    run: (c) => setGatesUi({ schedule: { envId: c.envId! } }),
  },
]);
