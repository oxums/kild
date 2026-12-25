// Mock of a project as code (?mock=1): both formats of the demo project, and
// Terraform managing the Web app, its Redis and the bucket. Forgetting one lasts until the page reloads.
import { ApiError } from "@/api/api";
import type { IacApi, Managed } from "@/iac/api";
import { getSetting } from "@/settings/store";

const lag = () => {
  const lo = getSetting("ui.mock.latency_min");
  return new Promise((r) => setTimeout(r, lo + Math.random() * Math.max(0, getSetting("ui.mock.latency_max") - lo)));
};

const yaml = (name: string) => `# yaml-language-server: $schema=https://kild.example.com/v1/schemas/project-file.json
version: 1
project: ${name}
resources:
  redis:
    kind: database
    name: Redis
    spec:
      source:
        image: redis:7.4-alpine
    variables:
      REDIS_PASSWORD: { secret: true }
    volumes:
      - volume: redis-data
        mountPath: /data
  redis-data:
    kind: volume
    spec:
      config:
        sizeBytes: 3221225472
  web-app:
    kind: service
    name: Web app
    spec:
      source:
        repo: https://github.com/example/web-app
      config:
        domains:
          - kind: generated
    variables:
      REDIS_URL: \${{ redis.REDIS_URL }}
environments:
  production: {}
  staging:
    resources:
      web-app:
        spec:
          source:
            branch: develop
`;

const terraform = (name: string, id: string) => `# ${name} from Kild, for Terraform or OpenTofu 1.11 and newer.
# Secrets are not here: Kild never sends them. It keeps the ones it has.

terraform {
  required_version = ">= 1.11"
  required_providers {
    kild = { source = "oxums/kild" }
  }
}

provider "kild" {
  url = "https://kild.example.com" # the token: KILD_TOKEN
}

import {
  to = kild_project.this
  id = "${id}"
}

resource "kild_project" "this" {
  name = "${name}"
}

import {
  to = kild_database.redis
  id = "env_prod/redis"
}

resource "kild_database" "redis" {
  environment = kild_project.this.environment_id
  key         = "redis"
  name        = "Redis"
  image       = "redis:7.4-alpine"
  secrets     = { REDIS_PASSWORD = null } # Kild keeps the one it has
  volumes     = [{ volume = kild_volume.redis_data.key, mount_path = "/data" }]
}

import {
  to = kild_service.web_app
  id = "env_prod/web-app"
}

resource "kild_service" "web_app" {
  environment = kild_project.this.environment_id
  key         = "web-app"
  name        = "Web app"
  repo        = "https://github.com/example/web-app"
  variables = {
    REDIS_URL = "$\${{ redis.REDIS_URL }}"
  }
  depends_on = [kild_database.redis]
}
`;

export function mockIac(): IacApi {
  const since = new Date(Date.now() - 6 * 86_400_000).toISOString();
  const managed: Record<string, Managed[]> = { env_prod: ["res_web", "res_redis", "vol_redis", "bkt_media"].map((id) => ({ id, by: "terraform", since })) };
  return {
    code: async (projectId, format) => {
      await lag();
      const name = projectId === "prj_sidequest" ? "side-quest" : "example-project";
      return { content: format === "terraform" ? terraform(name, projectId) : yaml(name), environments: ["production"] };
    },
    managed: async (envId) => {
      await lag();
      return managed[envId] ?? [];
    },
    forget: async (envId, id) => {
      await lag();
      if (!managed[envId]?.some((m) => m.id === id)) throw new ApiError(404, "Nothing manages this", "It was forgotten already.", "not_found");
      managed[envId] = managed[envId].filter((m) => m.id !== id);
    },
  };
}
