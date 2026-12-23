# Shop from Kild, for Terraform or OpenTofu 1.11 and newer. Guide: https://github.com/oxums/kild/blob/master/site/src/content/docs/guides/terraform.mdx
# If the provider is not in a registry yet, install it first: the guide says how.
# The import blocks take over what is there: nothing is made anew. Delete them after the first apply.
# The values of secrets are not in here. null keeps the one Kild has.

terraform {
  required_version = ">= 1.11"

  required_providers {
    kild = { source = "oxums/kild" }
  }
}

provider "kild" {
  url = "https://kild.example.com"
  # The token comes from the environment variable KILD_TOKEN.
}

import {
  to = kild_project.shop
  id = "prj_1"
}

resource "kild_project" "shop" {
  name        = "Shop"
  environment = "production"
  protected   = true
}

import {
  to = kild_shared_variable.log_level
  id = "env_1/LOG_LEVEL"
}

resource "kild_shared_variable" "log_level" {
  environment = kild_project.shop.environment_id
  name        = "LOG_LEVEL"
  value       = "info"
}

import {
  to = kild_volume.data
  id = "env_1/data"
}

resource "kild_volume" "data" {
  environment = kild_project.shop.environment_id
  key         = "data"
}

import {
  to = kild_database.db
  id = "env_1/db"
}

resource "kild_database" "db" {
  environment = kild_project.shop.environment_id
  key         = "db"
  image       = "postgres:17"
  volumes     = [{ volume = kild_volume.data.key, mount_path = "/data" }]
}

import {
  to = kild_service.api
  id = "env_1/api"
}

resource "kild_service" "api" {
  environment = kild_project.shop.environment_id
  key         = "api"
  icon = {
    kind  = "emoji"
    value = "🚀"
  }
  repo        = "acme/api"
  branch      = "main"
  replicas    = 2
  watch_paths = ["api/**"]
  settings = {
    domains = [
      {
        host       = "shop.example.com"
        kind       = "custom"
        targetPort = 8080
      },
    ]
  }
  variables = {
    DB  = "$${{ db.DATABASE_URL }}"
    ODD = "a \"b\" \\ \u0024$${x} %%{ if } 100%\nend"
    WEB = "$${{ Web.A }}"
  }
  secrets = {
    FILE_ETC_TLS_KEY = null
  }
  variable_scopes = {
    ODD = "build"
  }
  shared_variables = [kild_shared_variable.log_level.name]
  files = [
    {
      path   = "/etc/tls.key"
      secret = "FILE_ETC_TLS_KEY"
    },
    {
      content = "x\ny\n"
      path    = "/etc/a"
    },
  ]
  depends_on = [kild_database.db, kild_service.web]
}

import {
  to = kild_service.web
  id = "env_1/web"
}

resource "kild_service" "web" {
  environment = kild_project.shop.environment_id
  key         = "web"
  name        = "Web"
  image       = "nginx:1"
  replicas    = 2
  variables = {
    A   = "1"
    API = "$${{ api.DB }}"
  }
  secrets = {
    KEY = null
  }
  shared_variables = [kild_shared_variable.log_level.name]
  files = [
    {
      content = "x"
      path    = "/etc/app.conf"
    },
  ]
  depends_on = [kild_database.db]
}

import {
  to = kild_service.web_2
  id = "env_1/web-2"
}

resource "kild_service" "web_2" {
  environment = kild_project.shop.environment_id
  key         = "web-2"
  name        = "Web!"
  image       = "nginx:1"
}

# Not managed by the provider, and left as it is in production: sandbox box.

import {
  to = kild_environment.staging
  id = "env_2"
}

resource "kild_environment" "staging" {
  project   = kild_project.shop.id
  name      = "staging"
  protected = true
}

import {
  to = kild_shared_variable.staging_log_level
  id = "env_2/LOG_LEVEL"
}

resource "kild_shared_variable" "staging_log_level" {
  environment = kild_environment.staging.id
  name        = "LOG_LEVEL"
  value       = "info"
}

import {
  to = kild_volume.staging_data
  id = "env_2/data"
}

resource "kild_volume" "staging_data" {
  environment = kild_environment.staging.id
  key         = "data"
}

import {
  to = kild_database.staging_db
  id = "env_2/db"
}

resource "kild_database" "staging_db" {
  environment = kild_environment.staging.id
  key         = "db"
  image       = "postgres:17"
  volumes     = [{ volume = kild_volume.staging_data.key, mount_path = "/data" }]
}

import {
  to = kild_service.staging_web
  id = "env_2/web"
}

resource "kild_service" "staging_web" {
  environment = kild_environment.staging.id
  key         = "web"
  name        = "Web"
  image       = "nginx:1"
  replicas    = 2
  variables = {
    A = "1"
  }
  secrets = {
    KEY = null
  }
  shared_variables = [kild_shared_variable.staging_log_level.name]
  files = [
    {
      content = "x"
      path    = "/etc/app.conf"
    },
  ]
}

import {
  to = kild_service.staging_web_2
  id = "env_2/web-2"
}

resource "kild_service" "staging_web_2" {
  environment = kild_environment.staging.id
  key         = "web-2"
  name        = "Web!"
  image       = "nginx:1"
}
