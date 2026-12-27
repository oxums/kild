import type { ReactElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { expect, it } from "vitest";
import { linkifySettings } from "./SettingLink";
import type { SettingDef } from "./types";

it("shows a command in backticks as code, and a setting in backticks as its link", () => {
  const html = renderToStaticMarkup(<>{linkifySettings("Start it with `sudo systemctl start incus`, then try again.", {}, [])}</>);
  expect(html.replace(/ class="[^"]*"/, "")).toBe("Start it with <code>sudo systemctl start incus</code>, then try again.");

  const parts = linkifySettings("Raise `vm.max_restarts`.", {}, [{ key: "vm.max_restarts" } as SettingDef]) as ReactElement<{ k: string }>[];
  expect(parts[1]?.props.k).toBe("vm.max_restarts");
});
