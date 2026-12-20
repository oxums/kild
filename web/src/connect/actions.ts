// kild connect actions (connect.open): the palette and the environment pill's
// context menu open the environment's kild connect settings. Imported once by
// shell/actions.ts.
import { Laptop } from "lucide-react";
import { registerActions } from "@/actions/registry";
import { router } from "@/app/router";
import { SETTING_ENABLED } from "./logic";

registerActions([
  {
    id: "connect.open",
    title: "kild connect…",
    group: "Environment",
    icon: Laptop,
    keywords: ["connect", "tunnel", "wireguard", "port forward", "proxy", "vpn", "devices", "laptop", "local"],
    disabled: (c) => (c.envId ? false : "Open an environment first"),
    run: (c) => void router.navigate({ to: "/settings", search: { scope: `environment:${c.envId}` }, hash: SETTING_ENABLED }),
  },
]);
