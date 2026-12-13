import { useNavigate } from "@tanstack/react-router";
import { useEffect } from "react";
import { setAppContext } from "@/app/context";
import { settingsRoute } from "@/app/router";
import { SettingsScreen } from "@/settings/SettingsScreen";

export function SettingsPage() {
  const { q, section } = settingsRoute.useSearch();
  const navigate = useNavigate({ from: settingsRoute.fullPath });
  useEffect(() => setAppContext({ view: "settings", selection: [] }), []);
  return (
    <SettingsScreen
      query={q ?? ""}
      section={section}
      onQueryChange={(next) => void navigate({ search: { q: next || undefined }, replace: true })}
    />
  );
}
