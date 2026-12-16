// Kild's platform-provided variables (docs/11-platform-core.md "Platform-provided
// variables", D25), in display order. Mirrors platformDefs in core/api/varrefs.go;
// the mock backend builds its values from this, the Variables tab its descriptions.
import type { CatalogFunction } from "@/api/types";

export const PLATFORM: { name: string; alias?: string; description: string }[] = [
  { name: "KILD", description: "Always 1. Lets code detect that it runs on Kild" },
  { name: "KILD_PROJECT_NAME", alias: "RAILWAY_PROJECT_NAME", description: "Name of the project the service belongs to" },
  { name: "KILD_PROJECT_ID", alias: "RAILWAY_PROJECT_ID", description: "ID of the project the service belongs to" },
  { name: "KILD_ENVIRONMENT_NAME", alias: "RAILWAY_ENVIRONMENT_NAME", description: "Name of the environment of this service instance" },
  { name: "KILD_ENVIRONMENT_ID", alias: "RAILWAY_ENVIRONMENT_ID", description: "ID of the environment of this service instance" },
  { name: "KILD_SERVICE_NAME", alias: "RAILWAY_SERVICE_NAME", description: "Name of the service" },
  { name: "KILD_SERVICE_ID", alias: "RAILWAY_SERVICE_ID", description: "ID of the service" },
  { name: "KILD_PRIVATE_DOMAIN", alias: "RAILWAY_PRIVATE_DOMAIN", description: "The private DNS name, <service>.internal" },
  { name: "KILD_PUBLIC_DOMAIN", alias: "RAILWAY_PUBLIC_DOMAIN", description: "The service's primary public domain, automatic or custom" },
  { name: "KILD_VERSION", description: "The Kild version running the instance" },
];

/** One-line descriptions, including run-time values the catalog doesn't list yet. */
export const platformHelp: Record<string, string> = {
  ...Object.fromEntries(PLATFORM.map((p) => [p.name, p.description])),
  KILD_ARCHITECTURE: "amd64, arm64 or riscv64",
  KILD_TCP_PROXY_DOMAIN: "Public host of the TCP port",
  KILD_TCP_PROXY_PORT: "Public port of the TCP port",
  KILD_TCP_APPLICATION_PORT: "Internal port the TCP port forwards to",
  KILD_UDP_PROXY_DOMAIN: "Public host of the first UDP port",
  KILD_UDP_PROXY_PORT: "Public port of the first UDP port",
  KILD_UDP_APPLICATION_PORT: "Internal port the UDP port forwards to",
  KILD_DEPLOYMENT_ID: "The running deployment",
  KILD_REPLICA_ID: "This replica's id",
  KILD_REPLICA_INDEX: "This replica's number, from 1",
  KILD_GIT_COMMIT_SHA: "The deployed commit",
  KILD_GIT_COMMIT_MESSAGE: "The deployed commit's message",
  KILD_GIT_AUTHOR: "The deployed commit's author",
  KILD_GIT_BRANCH: "The deployed branch",
  KILD_GIT_REPO_OWNER: "The repository's owner",
  KILD_GIT_REPO_NAME: "The repository's name",
  KILD_VOLUME_NAME: "The attached volume",
  KILD_VOLUME_MOUNT_PATH: "Where the volume is mounted",
  PORT: "The HTTP port, unless you set PORT yourself",
};

/** Mirrors templateFunctions in core/api/varrefs.go (the mock serves these). */
export const FUNCTIONS: CatalogFunction[] = [
  {
    name: "secret",
    signature: "secret(length, alphabet)",
    description: "Random string, generated once when deployed and stored",
    params: [
      { name: "length", description: "Number of characters", optional: true, default: "32" },
      { name: "alphabet", description: "Characters to pick from", optional: true, default: "a–z A–Z 0–9" },
    ],
  },
  {
    name: "randomInt",
    signature: "randomInt(min, max)",
    description: "Random integer between min and max inclusive, generated once",
    params: [
      { name: "min", description: "Smallest value" },
      { name: "max", description: "Largest value" },
    ],
  },
];
