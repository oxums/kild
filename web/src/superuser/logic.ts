// Pure helpers for the Superuser setup card (tested in logic.test.ts).
import { ApiError } from "@/api/api";

/** Whether a resource's config carries a superuser setup (services and databases). */
export const hasSuperuserSetup = (config: Record<string, unknown> | undefined) => {
  const su = config?.superuserSetup as { from?: unknown } | undefined;
  return !!su && Array.isArray(su.from) && su.from.length > 0;
};

/** Whether to offer the setup: it has one and has been deployed (before that there is nothing to read). */
export const showSuperuser = (r: { config?: Record<string, unknown>; status?: unknown } | undefined) =>
  !!r?.status && hasSuperuserSetup(r.config);

/**
 * The link only when it is http(s): it comes from the app's logs or a command,
 * and a javascript: link set on a window we opened would run in Kild's origin.
 */
export function safeUrl(raw: string | undefined): string | null {
  if (!raw) return null;
  try {
    const u = new URL(raw);
    return u.protocol === "https:" || u.protocol === "http:" ? u.href : null;
  } catch {
    return null;
  }
}

/** A failed lookup as the card shows it; 4xx answers are not retried (403 would never change, 429 says when). */
export function problemOf(e: unknown): { title: string; detail: string; retryAfter?: number; final: boolean } {
  if (e instanceof ApiError)
    return {
      title: e.message,
      detail: e.detail ?? "",
      retryAfter: e.status === 429 ? e.retryAfter : undefined,
      final: e.status >= 400 && e.status < 500,
    };
  return { title: "Couldn't load the superuser setup", detail: e instanceof Error ? e.message : String(e), final: false };
}

/**
 * The setup's hint without the sentences saying that the login is only the first one: services made
 * from older templates still have them, and the guide has the fact (site: guides/templates).
 */
export function hintOf(hint: string | undefined): string {
  return (hint ?? "")
    .split(/(?<=\.)\s+/)
    .filter((s) => !/\bon (the )?first start only\b|\bno longer works\b|^Created by the first start\b|^Set when the database was first created\b/i.test(s))
    .join(" ");
}

/** Masked stand-in for a hidden value: a fixed width, so revealing doesn't reflow the row much. */
export const MASK = "••••••••••••";
