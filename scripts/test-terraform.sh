#!/usr/bin/env bash
# The Terraform provider (sdk/terraform, D376) with the real programs, against `kild dev`
# with its fake components. Linux on amd64; CI job `terraform`, or `just test-terraform`.
#
#   test-terraform.sh [tofu] [terraform] [pulumi]     default: all three
#
# For OpenTofu and Terraform: a project with a volume, a Postgres and a service is made,
# changed, imported into an empty state (from `kild pull --terraform`) and destroyed. After
# each step the next plan is empty, and no state holds a secret. Pulumi makes an SDK from
# the provider and previews a program, with its state in a folder.
#
# Everything is in one new temporary folder, which is left there: its path is printed at the
# end. KILD_TF_PORT (17690) is where the server listens. Nothing touches your ~/.terraformrc.
set -euo pipefail

TOFU=1.13.13 TOFU_SHA=fd5382d25a14f19fd03c6190407bd1e940492b81cbf72c00a6d0743a0eba7068
TERRAFORM=1.17.3 TERRAFORM_SHA=c020da3e2b9e6ab1484119034bfe4233aa2b1669fc10e2455edded020ccd0510
PULUMI=3.283.0 PULUMI_SHA=4b7eb35ecf9491ef3bb8f61a2c84f28ebdef07b8a04c53140f4550e364039125

die() { printf 'test-terraform: %s\n' "$*" >&2; exit 1; }
say() { printf '\n▸ %s\n' "$*"; }
[ "$(uname -s)/$(uname -m)" = Linux/x86_64 ] || die "this needs Linux on amd64 (it downloads those builds). The provider's own tests run anywhere: just test-terraform-provider"
for c in go curl unzip python3 sha256sum; do command -v "$c" >/dev/null || die "$c is not installed"; done
cd "$(dirname "$0")/.."
[ $# -gt 0 ] || set -- tofu terraform pulumi

W=$(mktemp -d)
PORT=${KILD_TF_PORT:-17690}
URL=http://127.0.0.1:$PORT
SERVER=
STEP="the start"
finish() {
	code=$?
	[ -z "$SERVER" ] || kill "$SERVER" 2>/dev/null || true
	if [ $code -ne 0 ] && [ -s "$W/server.log" ]; then
		echo "── failed after \"$STEP\"; the last lines of the server ──" >&2
		tail -n 40 "$W/server.log" >&2
	fi
	echo "What it made is in $W" >&2
}
trap finish EXIT

fetch() { # url sha256 file
	curl -fsSL --retry 5 --retry-all-errors -m 300 -o "$W/$3" "$1"
	echo "$2  $W/$3" | sha256sum -c - >/dev/null || die "$1 has another checksum than the one in this script"
}
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print($1)"; }

for p in "$@"; do
	case $p in tofu | terraform | pulumi) ;; *) die "no such program: $p (tofu, terraform or pulumi)" ;; esac
done

say "Build kild and the provider"
mkdir -p "$W/bin" "$W/provider"
go build -o "$W/bin/kild" ./cmd/kild
(cd sdk/terraform && go build -o "$W/provider/terraform-provider-kild" .)

say "Start kild dev on $URL"
export KILD_CLI_CONFIG=$W/cli.json
"$W/bin/kild" dev --data "$W/kild-dev" --listen "127.0.0.1:$PORT" --no-seed >"$W/server.log" 2>&1 &
SERVER=$!
ready() { [ -s "$W/kild-dev/setup-link" ] && curl -fsS -m 5 -o /dev/null "$URL/v1/health" 2>/dev/null; }
for _ in $(seq 120); do
	ready && break
	kill -0 "$SERVER" 2>/dev/null || die "the server stopped"
	sleep 0.5
done
ready || die "the server was not ready within a minute"
post() { curl -fsS -m 60 -b "$W/jar" -c "$W/jar" -H 'Content-Type: application/json' -d "$2" "$URL$1"; }
post /v1/setup '{"token":"'"$(sed 's/.*token=//' "$W/kild-dev/setup-link")"'","name":"CI","email":"ci@example.com","password":"correct horse battery"}' >/dev/null
KILD_TOKEN=$(post /v1/me/tokens '{"type":"pat","name":"terraform","expiresAt":"'"$(date -u -d '+2 hours' +%FT%TZ)"'"}' | json 'd["secret"]')
export KILD_TOKEN KILD_URL=$URL
get() { curl -fsS -m 60 -H "Authorization: Bearer $KILD_TOKEN" "$URL$1"; }
# Its 15 fake components start one after another.
for _ in $(seq 60); do
	[ "$(get /v1/components | grep -o '"healthy":true' | wc -l)" -lt 15 ] || break
	sleep 0.5
done

# Terraform and OpenTofu take the provider straight from the folder: no init, no registry.
cat >"$W/dev.tfrc" <<EOF
provider_installation {
  dev_overrides { "oxums/kild" = "$W/provider" }
  direct {}
}
EOF
export TF_CLI_CONFIG_FILE=$W/dev.tfrc TF_IN_AUTOMATION=1 TF_INPUT=0 CHECKPOINT_DISABLE=1

quiet() { "$@" >out.txt 2>&1 || { cat out.txt; die "$* (at \"$STEP\")"; }; }
empty() { # program: the next plan has nothing to do
	"$1" plan -no-color -detailed-exitcode >out.txt 2>&1 || { cat out.txt; die "$1: the plan after \"$STEP\" is not empty"; }
}

lifecycle() { # tofu | terraform
	p=$1
	mkdir -p "$W/$p/new" "$W/$p/pulled"
	cd "$W/$p/new"
	cat >main.tf <<EOF
terraform {
  required_version = ">= 1.11"
  required_providers {
    kild = { source = "oxums/kild" }
  }
}

variable "replicas" { default = 1 }
variable "gone" { default = false }
variable "password" {
  default   = "hunter2-$p"
  ephemeral = true
}

resource "kild_project" "shop" {
  name = "shop-$p"
}
resource "kild_shared_variable" "region" {
  environment = kild_project.shop.environment_id
  name        = "REGION"
  value       = "eu"
}
resource "kild_volume" "db" {
  environment     = kild_project.shop.environment_id
  key             = "db-data"
  size_bytes      = 1024 * 1024 * 1024
  allow_data_loss = var.gone
}
resource "kild_database" "db" {
  environment     = kild_project.shop.environment_id
  key             = "db"
  image           = "postgres:17"
  variables       = { POSTGRES_USER = "app" }
  secrets         = { POSTGRES_PASSWORD = var.password }
  secrets_version = 1
  volumes         = [{ volume = kild_volume.db.key, mount_path = "/var/lib/postgresql/data" }]
  allow_data_loss = var.gone
}
resource "kild_service" "web" {
  environment = kild_project.shop.environment_id
  key         = "web"
  image       = "nginx:1.29"
  replicas    = var.replicas
  variables   = { DB_USER = "\$\${{ db.POSTGRES_USER }}" }
  depends_on  = [kild_database.db]
}
resource "kild_domain" "web" {
  environment = kild_project.shop.environment_id
  service     = kild_service.web.key
  host        = "$p.example.com"
  port        = 80
}
data "kild_environment" "production" {
  project = kild_project.shop.id
  name    = "production"
}
ephemeral "kild_token" "run" {
  type        = "dep"
  name        = "one run"
  environment = kild_project.shop.environment_id
}
output "same" { value = data.kild_environment.production.id == kild_project.shop.environment_id }
EOF
	STEP="$p: make it" && say "$STEP"
	quiet "$p" validate
	quiet "$p" apply -auto-approve -no-color
	[ "$("$p" output -raw same)" = true ] || die "the data source found another environment"
	empty "$p"

	STEP="$p: change it" && say "$STEP"
	sed -i 's/variable "replicas" { default = 1 }/variable "replicas" { default = 3 }/' main.tf
	quiet "$p" apply -auto-approve -no-color
	grep -q '0 added, 1 changed, 0 destroyed' out.txt || { cat out.txt; die "$p: more than one thing changed"; }
	empty "$p"

	STEP="$p: import what kild pull writes" && say "$STEP"
	cd ../pulled
	quiet kild pull --terraform --project "shop-$p"
	quiet "$p" plan -no-color
	grep -Eq '[1-9][0-9]* to import, 0 to add, 0 to change, 0 to destroy' out.txt || { cat kild.tf out.txt; die "$p: the pulled program does not only import"; }
	quiet "$p" apply -auto-approve -no-color
	empty "$p"

	STEP="$p: destroy it" && say "$STEP"
	cd ../new
	if "$p" destroy -auto-approve -no-color >out.txt 2>&1; then die "$p: a destroy deleted a database without being told so"; fi
	grep -q 'allow_data_loss = true' out.txt || { cat out.txt; die "$p: the refusal does not name the switch"; }
	quiet "$p" apply -auto-approve -no-color -var gone=true
	quiet "$p" destroy -auto-approve -no-color -var gone=true
	[ "$(get /v1/projects | json "sum(x['name'] == 'shop-$p' for x in d['projects'])")" = 0 ] || die "$p: the project is still there"

	STEP="$p: no secret in a state" && say "$STEP"
	if grep -rlF "hunter2-$p" --include='*.tfstate*' "$W/$p"; then die "$p: the state above holds the database's password"; fi
	cd "$W"
}

preview() {
	STEP="pulumi: an SDK from the provider, and a preview" && say "$STEP"
	command -v npm >/dev/null || die "npm is not installed (Pulumi's TypeScript SDK needs Node.js)"
	mkdir -p "$W/pulumi" && cd "$W/pulumi"
	export PULUMI_HOME=$W/pulumi-home PULUMI_BACKEND_URL=file://$W/pulumi PULUMI_CONFIG_PASSPHRASE=ci PULUMI_SKIP_UPDATE_CHECK=1
	printf 'name: shop\nruntime: nodejs\n' >Pulumi.yaml
	cat >package.json <<EOF
{ "name": "shop", "main": "index.ts", "dependencies": { "@pulumi/pulumi": "$PULUMI" }, "devDependencies": { "typescript": "^5.9.0", "@types/node": "^24.0.0" } }
EOF
	cat >tsconfig.json <<EOF
{ "compilerOptions": { "strict": true, "target": "es2022", "module": "commonjs", "moduleResolution": "node", "skipLibCheck": true }, "files": ["index.ts"] }
EOF
	cat >index.ts <<EOF
import * as kild from "@pulumi/kild";

const shop = new kild.Project("shop", { name: "shop-pulumi" });
new kild.Service("web", { environment: shop.environmentId, key: "web", image: "nginx:1.29", replicas: 2 });
export const environment = shop.environmentId;
EOF
	quiet npm install --no-audit --no-fund
	quiet pulumi stack init dev
	quiet pulumi package add terraform-provider "$W/provider/terraform-provider-kild"
	quiet npx --no-install tsc --noEmit
	quiet pulumi preview --non-interactive --stack dev
	grep -q 'kild:index' out.txt || { cat out.txt; die "the preview shows nothing of Kild"; }
	cd "$W"
}

for p in "$@"; do
	case $p in
	tofu)
		fetch "https://github.com/opentofu/opentofu/releases/download/v$TOFU/tofu_${TOFU}_linux_amd64.zip" $TOFU_SHA tofu.zip
		unzip -qo "$W/tofu.zip" tofu -d "$W/bin"
		;;
	terraform)
		fetch "https://releases.hashicorp.com/terraform/$TERRAFORM/terraform_${TERRAFORM}_linux_amd64.zip" $TERRAFORM_SHA terraform.zip
		unzip -qo "$W/terraform.zip" terraform -d "$W/bin"
		;;
	pulumi)
		fetch "https://github.com/pulumi/pulumi/releases/download/v$PULUMI/pulumi-v$PULUMI-linux-x64.tar.gz" $PULUMI_SHA pulumi.tar.gz
		tar -xzf "$W/pulumi.tar.gz" -C "$W/bin" --strip-components=1
		;;
	esac
done
export PATH=$W/bin:$PATH
for p in "$@"; do
	if [ "$p" = pulumi ]; then preview; else lifecycle "$p"; fi
done
say "All of it works: $*"
