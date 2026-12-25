#!/usr/bin/env bash
# Proves c/kubernetes and v/csi against a real cluster: makes one with kind, a
# control plane and two workers, with a CSI driver that has snapshots and can
# grow (csi-driver-host-path), gives Kild only the rights its own Test
# connection asks for, and runs the live tests and both conformance suites with them.
#   scripts/test-kubernetes.sh [kindest/node image]...   (default: the newest kind knows)
# Needs Linux with Docker, and kind, kubectl, git and Go. It downloads about
# 1 GB and takes some six minutes a version, and the first build two to ten more.
# The cluster is deleted at the end; KILD_TEST_KEEP=1 keeps it: kind delete cluster --name kild-test
set -euo pipefail
cd "$(dirname "$0")/.."
missing=
for tool in docker kind kubectl git go; do command -v "$tool" >/dev/null || missing="$missing $tool"; done
if [ -n "$missing" ]; then
  echo "test-kubernetes.sh: missing:$missing. kind: https://kind.sigs.k8s.io/docs/user/quick-start#installation, kubectl: https://kubernetes.io/docs/tasks/tools" >&2; exit 1
fi
docker info >/dev/null 2>&1 || { echo "test-kubernetes.sh: Docker does not answer. Start it, or run this as a user in the docker group" >&2; exit 1; }

HOSTPATH=v1.19.0 SNAPSHOTTER=v8.7.1
name=kild-test
work=$(mktemp -d)
export KUBECONFIG=$work/admin.kubeconfig GOFLAGS=-buildvcs=false
clean() {
  code=$?
  if [ $code != 0 ]; then
    echo "::group::What is in the cluster" # GitHub folds it
    kubectl get pods,jobs,pvc,events -A -o wide 2>/dev/null | tail -n 200 || true
    echo "::endgroup::"
    echo "==== Failed in: $(sed -n 's/^==== //p' "$work/log" | tail -n 1). All of it is above; the lines that tell what went wrong:"
    grep -iE -- '--- FAIL|\.go:[0-9]+:|✗ |^      [^ ]|error[: ]|fatal:' "$work/log" | tail -n 40 || true
  fi
  [ "${KILD_TEST_KEEP:-}" = 1 ] || kind delete cluster --name $name >/dev/null 2>&1 || true
  rm -rf "$work"
  exit $code
}
trap clean EXIT

# again <command>: what comes from the internet fails now and then.
again() {
  for wait in 5 20 60; do
    "$@" && return
    echo "test-kubernetes.sh: that failed, trying again in $wait s: $*" >&2
    sleep $wait
  done
  "$@"
}

# get <repository> <release> <folder>...: only these folders, into $work.
get() {
  rm -rf "${work:?}/$1"
  git -c advice.detachedHead=false clone -q --depth 1 --filter=blob:none --sparse --branch "$2" "https://github.com/kubernetes-csi/$1" "$work/$1" &&
    git -C "$work/$1" sparse-checkout set "${@:3}"
}

driver=$work/csi-driver-host-path/deploy/kubernetes-latest sidecars="provisioner attacher resizer"
# download [image]...: what comes from the internet, except Go's modules.
download() {
  again get csi-driver-host-path "$HOSTPATH" deploy examples
  again get external-snapshotter "$SNAPSHOTTER" client/config deploy
  # The driver's deploy.sh would load the roles of its sidecars itself, from raw.githubusercontent.com, and
  # apply whatever comes: "429: Too Many Requests" too. Git is not limited like that.
  for sidecar in $sidecars; do
    again get "external-$sidecar" "$(sed -n "s|.*image: .*/csi-$sidecar:||p" "$driver/hostpath/csi-hostpath-plugin.yaml")" deploy
  done
  for image in "$@"; do # kind takes the one that is there
    docker image inspect "$image" >/dev/null 2>&1 || again docker pull -q "$image"
  done
}

# The suites come from their package: `kild conformance` would be the same, after compiling twice as much.
build() (
  go test -c -o "$work/conformance" ./test/conformance &&
    cd plugins/container/kubernetes &&
    go build -o "$work/c-kubernetes" ./cmd/c-kubernetes &&
    go test -c -o "$work/live" .
)

run() {
  echo "==== Build, and download meanwhile"
  download "$@" >"$work/downloads" 2>&1 &
  downloads=$!
  build || { wait; return 1; }
  [ -z "${GITHUB_OUTPUT:-}" ] || echo built=true >>"$GITHUB_OUTPUT" # the job may keep the build cache now
  printf '#!/bin/sh\nexec %s csi "$@"\n' "$work/c-kubernetes" >"$work/v-csi"
  chmod +x "$work/v-csi"
  cat >"$work/kind.yaml" <<'YAML'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes: [{role: control-plane}, {role: worker}, {role: worker}]
YAML

  echo "==== Get the CSI driver $HOSTPATH, the snapshot controller $SNAPSHOTTER and the images of the nodes"
  code=0
  wait $downloads || code=$?
  cat "$work/downloads"
  [ $code = 0 ] || return 1
  for sidecar in $sidecars; do export "CSI_${sidecar^^}_RBAC=$work/external-$sidecar/deploy/kubernetes/rbac.yaml"; done
  export CSI_SNAPSHOTTER_RBAC=$work/external-snapshotter/deploy/kubernetes/csi-snapshotter/rbac-csi-snapshotter.yaml

  [ $# -gt 0 ] || set -- ""
  for image in "$@"; do
    echo "==== Make the cluster, with ${image:-the default image of kind}"
    kind delete cluster --name $name >/dev/null 2>&1 || true
    kind create cluster --name $name --config "$work/kind.yaml" --wait 300s ${image:+--image "$image"}

    echo "==== Install the snapshot controller"
    kubectl apply -k "$work/external-snapshotter/client/config/crd"
    kubectl wait --for condition=established --timeout 60s crd --all
    kubectl apply -k "$work/external-snapshotter/deploy/kubernetes/snapshot-controller"
    kubectl rollout status deployment/snapshot-controller -n kube-system --timeout 300s

    echo "==== Install the CSI driver"
    bash "$driver/deploy.sh"
    kubectl apply -f "$work/csi-driver-host-path/examples/csi-storageclass.yaml" -f "$work/csi-driver-host-path/examples/csi-volumesnapshotclass.yaml"

    # The live tests make Kild's service account and its rights, and leave the settings for the suites.
    # What fails in one does not hide what fails in the next.
    failed=
    rm -f "$work/container.json" "$work/volume.json"
    echo "==== Live tests"
    (cd plugins/container/kubernetes && KILD_TEST_KUBERNETES="$work" "$work/live" -test.run '^TestLive$' -test.v -test.timeout 20m) || failed="$failed, live tests"
    for suite in container:c-kubernetes volume:v-csi; do
      kind=${suite%:*}
      [ -f "$work/$kind.json" ] || continue # the live tests ended before that
      echo "==== Conformance suite $kind"
      KILD_TEST_COMPONENT="$work/${suite#*:}" KILD_TEST_COMPONENT_KIND=$kind KILD_TEST_COMPONENT_CONFIG="$work/$kind.json" \
        "$work/conformance" -test.run '^TestComponent$' -test.v -test.timeout 20m || failed="$failed, conformance suite $kind"
    done
    [ -z "$failed" ] || { echo "==== ${failed#, }"; return 1; }
  done
}
run "$@" 2>&1 | tee "$work/log"
