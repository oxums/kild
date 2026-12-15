import { useNavigate, useRouterState } from "@tanstack/react-router";
import { useEffect } from "react";
import { setAppContext } from "@/app/context";
import { settingsRoute } from "@/app/router";
import { decodeHash } from "@/settings/links";
import { SettingsScreen } from "@/settings/SettingsScreen";

export function SettingsPage() {
  const { q, section, scope } = settingsRoute.useSearch();
  // The hash names one setting (/settings#ui.motion.speed, settings/links.ts).
  const hash = useRouterState({ select: (s) => s.location.hash });
  const navigate = useNavigate({ from: settingsRoute.fullPath });
  useEffect(() => setAppContext({ view: "settings", selection: [] }), []);
  return (
    <SettingsScreen
      query={q ?? ""}
      section={section}
      scope={scope}
      target={hash ? decodeHash(hash) : undefined}
      // Typing a search leaves the linked setting (the hash goes); the deep link itself clears a hiding query and keeps it.
      onQueryChange={(next, keepHash) => void navigate({ search: (s) => ({ ...s, q: next || undefined, section: undefined }), hash: keepHash || undefined, replace: true })}
      onScopeChange={(next) => void navigate({ search: (s) => ({ ...s, scope: next }), hash: true })}
    />
  );
}
