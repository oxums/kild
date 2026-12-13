// Audit log actions (nav.audit, audit.verify, audit.recent): one behaviour for
// the palette and buttons. Imported once by shell/actions.ts; keeps its imports
// light (the screen loads lazily).
import { Clock, ScrollText, ShieldCheck } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { router } from "@/app/router";

registerActions([
  {
    id: "nav.audit",
    title: "Audit log",
    group: "Navigate",
    icon: ScrollText,
    keywords: ["audit", "activity", "history", "who did", "security", "log", "compliance", "events"],
    run: () => void router.navigate({ to: "/audit" }),
  },
  {
    id: "audit.verify",
    title: "Verify audit log integrity",
    group: "Account",
    icon: ShieldCheck,
    keywords: ["tamper", "hash chain", "integrity", "audit"],
    run: () => void router.navigate({ to: "/audit", search: { verify: true } }),
  },
  {
    id: "audit.recent",
    title: "Audit log: last 24 hours",
    group: "Navigate",
    icon: Clock,
    keywords: ["audit", "today", "recent"],
    run: () => void router.navigate({ to: "/audit", search: { range: "24h" } }),
  },
]);
