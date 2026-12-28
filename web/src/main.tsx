import "./lib/random-uuid"; // first: plain-HTTP dashboards have no crypto.randomUUID
import "./lib/clipboard"; // and no navigator.clipboard
import { QueryClientProvider } from "@tanstack/react-query";
import { RouterProvider } from "@tanstack/react-router";
import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { boot } from "./app/boot";
import { queryClient } from "./app/queryClient";
import { router } from "./app/router";
import { LiveProvider } from "./live/LiveProvider";
import { startConfirming } from "./peers/signin/again";
import { startApplyingSettings } from "./settings/apply";
import { startTheme } from "./theme/theme";
import "./styles/app.css";

startConfirming();
startApplyingSettings();
startTheme();
await boot();

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <LiveProvider>
        <RouterProvider router={router} />
      </LiveProvider>
    </QueryClientProvider>
  </StrictMode>,
);
