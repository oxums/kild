#!/usr/bin/env bash
# Proves c/kubernetes and v/csi against a real cluster: makes one with kind, a
# control plane and two workers, with a CSI driver that has snapshots and can
# grow (csi-driver-host-path), gives Kild only the rights its own Test
# connection asks for, and runs the live tests and both conformance suites with them.
#   scripts/test-kubernetes.sh [kindest/node image]...   (default: the newest kind knows)
# Needs Linux with Docker, and kind, kubectl, git and curl. It downloads about
# 1 GB and takes some eight minutes a version. The cluster is deleted at the end;
# KILD_TEST_KEEP=1 keeps it: kind delete cluster --name kild-test
set -euo pipefail
cd "$(dirname "$0")/.."
missing=
for tool in docker kind kubectl git curl go; do command -v "$tool" >/dev/null || missing="$missing $tool"; done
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
    kubectl get pods,jobs,pvc,events -A -o wide 2>/dev/null | tail -n 200 || true
  fi
  [ "${KILD_TEST_KEEP:-}" = 1 ] || kind delete cluster --name $name >/dev/null 2>&1 || true
  rm -rf "$work"
  exit $code
}
trap clean EXIT

go build -o "$work/kild" ./cmd/kild
(cd plugins/container/kubernetes && go build -o "$work/c-kubernetes" ./cmd/c-kubernetes)
printf '#!/bin/sh\nexec %s csi "$@"\n' "$work/c-kubernetes" >"$work/v-csi"
chmod +x "$work/v-csi"
cat >"$work/kind.yaml" <<'YAML'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes: [{role: control-plane}, {role: worker}, {role: worker}]
YAML
git clone -q --depth 1 --branch "$HOSTPATH" https://github.com/kubernetes-csi/csi-driver-host-path "$work/hostpath"

[ $# -gt 0 ] || set -- ""
for image in "$@"; do
  echo "==== ${image:-the default of kind}"
  kind delete cluster --name $name >/dev/null 2>&1 || true
  kind create cluster --name $name --config "$work/kind.yaml" --wait 180s ${image:+--image "$image"}
  for part in client/config/crd deploy/kubernetes/snapshot-controller; do
    kubectl apply -k "https://github.com/kubernetes-csi/external-snapshotter/$part?ref=$SNAPSHOTTER"
  done
  bash "$work/hostpath/deploy/kubernetes-latest/deploy.sh"
  kubectl apply -f "$work/hostpath/examples/csi-storageclass.yaml" -f "$work/hostpath/examples/csi-volumesnapshotclass.yaml"

  # The live tests make Kild's service account and its rights, and leave the settings for the suites.
  (cd plugins/container/kubernetes && KILD_TEST_KUBERNETES="$work" go test . -run '^TestLive$' -count=1 -v -timeout 20m)
  "$work/kild" conformance --kind container --config "@$work/container.json" "$work/c-kubernetes"
  "$work/kild" conformance --kind volume --config "@$work/volume.json" "$work/v-csi"
done
