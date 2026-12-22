#!/usr/bin/env bash

set -euo pipefail

if (( $# > 1 )) || [[ $# == 1 && $1 != --render ]]; then
  echo "Usage: $0 [--render]" >&2
  exit 2
fi

KUBE_CONTEXT="admin@btkostner"
cluster="$(cd "$(dirname "$0")/../../cluster" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# Render everything before the first write. Use the same sources as Argo CD.
# Cilium needs Gateway API on startup and registers its own custom APIs via the operator.
kustomize build "$cluster/crds" |
  yq -e 'select(.spec.group == "gateway.networking.k8s.io")' > "$work/gateway.yaml"
kustomize build --enable-helm "$cluster/kube-system/cilium" > "$work/cilium-full.yaml"
yq -e 'select(.apiVersion | test("^cilium[.]io/"))' \
  "$work/cilium-full.yaml" > "$work/cilium-custom-resources.yaml"
yq -e 'select((.apiVersion | test("^cilium[.]io/")) | not)' \
  "$work/cilium-full.yaml" > "$work/cilium.yaml"

yq -e 'select(.kind == "Namespace" and .metadata.name == "argocd")' \
  "$cluster/namespaces.yaml" > "$work/namespace.yaml"
kustomize build "$cluster/argocd/argo-cd" > "$work/argo.yaml"
yq -e 'select(.kind == "CustomResourceDefinition")' "$work/argo.yaml" > "$work/argocd-crds.yaml"
# Let GitOps install resources whose APIs or providers come from other applications.
yq -e 'select(.kind != "CustomResourceDefinition" and .kind != "Application" and
  .kind != "ExternalSecret" and .kind != "HTTPRoute")' "$work/argo.yaml" > "$work/argocd.yaml"
yq -e 'select(.kind == "Application" and .metadata.name == "application-sets")' \
  "$work/argo.yaml" > "$work/root.yaml"

if [[ ${1:-} == --render ]]; then
  yq '.' "$work"/{gateway,cilium,cilium-custom-resources,namespace,argocd-crds,argocd,root}.yaml
  exit 0
fi

kube() {
  kubectl --context "$KUBE_CONTEXT" "$@"
}

install_crds() {
  kube apply --server-side -f "$1"
  kube wait --for=condition=Established --timeout=2m -f "$1"
}

echo "=== Installing Gateway API and Cilium on $KUBE_CONTEXT"
install_crds "$work/gateway.yaml"
kube apply --server-side -f "$work/cilium.yaml"
kube -n kube-system rollout status deployment/cilium-operator --timeout=10m
kube wait --for=condition=Established --timeout=2m \
  crd/ciliumbgpadvertisements.cilium.io \
  crd/ciliumbgpclusterconfigs.cilium.io \
  crd/ciliumbgppeerconfigs.cilium.io \
  crd/ciliumloadbalancerippools.cilium.io
kube -n kube-system rollout status daemonset/cilium --timeout=10m
kube apply --server-side -f "$work/cilium-custom-resources.yaml"

echo "=== Installing Argo CD"
kube apply --server-side -f "$work/namespace.yaml"
install_crds "$work/argocd-crds.yaml"
kube apply --server-side -f "$work/argocd.yaml"
kube -n argocd rollout status deployment/argocd-repo-server --timeout=10m
kube -n argocd rollout status statefulset/argocd-application-controller --timeout=10m
kube -n argocd rollout status deployment/argocd-applicationset-controller --timeout=10m

echo "=== Handing off to the application-sets Application"
kube apply --server-side -f "$work/root.yaml"
