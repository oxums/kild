// Pure logic of a database's image switch (core/api/ops_db_image.go): image
// references read the way core/templates reads them, and the risk of a typed
// image worked out from the server's choices, so the form can say what a
// custom tag means before anything is sent. The server decides in the end.
import type { DatabaseImages, ImageRisk } from "./types";

/** An image reference without tag, digest, docker.io/ or library/ (templates.Repo). */
export function repoOf(image: string): string {
  let s = image.trim().toLowerCase().split("@")[0] ?? "";
  const colon = s.lastIndexOf(":");
  if (colon > s.lastIndexOf("/")) s = s.slice(0, colon);
  for (const p of ["docker.io/", "index.docker.io/"]) if (s.startsWith(p)) s = s.slice(p.length);
  return s.startsWith("library/") ? s.slice("library/".length) : s;
}

/** An image reference's tag, or "" (templates.Tag). */
export function tagOf(image: string): string {
  const s = image.trim().split("@")[0] ?? "";
  const colon = s.lastIndexOf(":");
  return colon > s.lastIndexOf("/") ? s.slice(colon + 1) : "";
}

/** The major version in a tag ("16-alpine", "pg17" → the number, "v2.2.0" → 2), or "". */
export function majorOf(image: string): string {
  return /\d+/.exec(tagOf(image))?.[0] ?? "";
}

/** A reference the server would take: repository[:tag], no spaces or quotes. */
export function validImage(image: string): boolean {
  const s = image.trim();
  return !!s && !/[\s"'$`]/.test(s) && !!repoOf(s) && !s.endsWith(":");
}

/** How risky running image instead of what v runs is (none when unchanged). */
export function riskOf(v: DatabaseImages, image: string): ImageRisk {
  const repo = repoOf(image);
  const known = v.images.find((c) => c.repo === repo);
  if (!known) return repo === v.repo && majorOf(image) === majorOf(v.image) ? "none" : "unknown";
  if (known.risk === "product") return "product";
  if (!v.templateId) return "unknown";
  return majorOf(image) === majorOf(v.image) ? "none" : "major";
}

/** Whether a switch starts on an empty volume unless the user says otherwise. */
export function freshByDefault(risk: ImageRisk, setting: boolean, volumes: number): boolean {
  return setting && volumes > 0 && (risk === "major" || risk === "product");
}

/** One line per risk: what it means for the data. */
export const riskText: Record<ImageRisk, string> = {
  none: "Same data files: the database restarts on the new image and keeps its data.",
  major: "Another major version: it may not read the old data files (Postgres refuses to start on them). Back up, start on an empty volume, then restore.",
  product: "Another product of the engine: its data files may not carry over (MariaDB can't open MySQL 8's; Valkey can't load Redis 7.4+ snapshots). Back up, start on an empty volume, then restore.",
  unknown: "Kild doesn't know this image, so it can't tell whether it reads the current data. Back up first.",
};
