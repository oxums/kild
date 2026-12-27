import { useNavigate, useRouterState } from "@tanstack/react-router";
import { useEffect } from "react";
import { setAppContext } from "@/app/context";
import { settingsRoute } from "@/app/router";
import { isHost } from "@/registries/logic";
import { openLogin } from "@/registries/store";
import { decodeHash, parseScope } from "@/settings/links";
import { SettingsScreen } from "@/settings/SettingsScreen";

export function SettingsPage() {
  const { q, section, scope, login } = settingsRoute.useSearch();
  // The hash names one setting (/settings#ui.motion.speed, settings/links.ts).
  // Only while on /settings: leaving for /components/<id>#configure updates the location before this page
  // unmounts, and reading that hash as a setting name sent the navigation back here (?q=configure).
  const hash = useRouterState({ select: (s) => (s.location.pathname === settingsRoute.fullPath ? s.location.hash : "") });
  const navigate = useNavigate({ from: settingsRoute.fullPath });
  useEffect(() => setAppContext({ view: "settings", selection: [] }), []);
  // A link into the registry login sheet, filled in with a host or an image. It opens once: the address loses it.
  useEffect(() => {
    if (!login) return;
    const at = parseScope(scope);
    openLogin({ ...(isHost(login) ? { host: login } : { image: login }), projectId: at?.scope === "project" ? at.id : undefined, workspaceId: at?.scope === "workspace" ? at.id : undefined });
    void navigate({ search: (s) => ({ ...s, login: undefined }), replace: true });
  }, [login, scope, navigate]);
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
