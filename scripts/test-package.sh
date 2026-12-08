#!/usr/bin/env bash
# Copyright (C) ConfigHub, Inc.
# SPDX-License-Identifier: MIT
#
# Renders the installer package in manifests/package the way an operator
# would, with `installer setup`, for each controller and preset, and checks the
# renders it has to refuse. The package's validators (vet-schemas, vet-images,
# vet-pod-security-standard, ...) run in every render. It also checks that the
# plain manifests run the same release as the package, with the same
# environment.
#
# Needs installer 0.3.0 or later (or $INSTALLER) and yq on PATH, and no
# ConfigHub server.
#
# Usage: scripts/test-package.sh

set -euo pipefail

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
pkg="${repo}/manifests/package"
installer="${INSTALLER:-installer}"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

common=(--non-interactive --namespace k8sbot)

failures=0
fail() {
  echo "FAIL: $*" >&2
  failures=$((failures + 1))
}

# The package's version is the k8sbot release it runs.
version="$(yq -r .installerMetadata.version "${pkg}/installer.yaml")"
tag="$(yq -r '.images[] | select(.name == "ghcr.io/confighub/k8sbot") | .newTag' "${pkg}/bases/default/kustomization.yaml")"
[ "$version" = "$tag" ] || fail "installerMetadata.version is ${version}, but the package runs k8sbot ${tag}"
"${repo}/scripts/set-version.sh" --check "$tag" >/dev/null || fail "the deployments in manifests/ don't all run k8sbot ${tag}"

# render <case> <installer setup args...> renders the package.
render() {
  local name=$1
  shift
  "$installer" setup --pull "$pkg" --work-dir "${work}/${name}" "${common[@]}" "$@" \
    > "${work}/${name}.log" 2>&1
}

# env_of <case> <variable>: the variable's value in k8sbot's environment.
env_of() {
  yq -r ".spec.template.spec.containers[0].env[] | select(.name == \"$2\") | .value" \
    "${work}/$1/out/manifests/deployment-k8sbot-k8sbot.yaml"
}

# env_list <file>: the environment of the k8sbot Deployment in file, sorted
# by name, one variable per line.
env_list() {
  yq -o json -I 0 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env | sort_by(.name) | .[] | sort_keys(..)' "$1"
}

# expect_render <case> <controller> <installer setup args...>: the render
# succeeds, selects exactly that controller's component (or the components
# WANT_COMPONENTS lists), and configures k8sbot for it.
expect_render() {
  local name=$1 controller=$2
  shift 2
  if ! render "$name" "$@"; then
    fail "${name}: render failed"
    sed 's/^/  /' "${work}/${name}.log" >&2
    return
  fi
  local out="${work}/${name}/out"
  local components
  components="$(yq -r '.spec.components | join(",")' "${out}/record/selection.yaml")"
  local want="${WANT_COMPONENTS:-$controller}"
  [ "$components" = "$want" ] || fail "${name}: selected ${components}, want ${want}"
  local got
  got="$(env_of "$name" GITOPS_CONTROLLER)"
  [ "$got" = "$controller" ] || fail "${name}: GITOPS_CONTROLLER=${got}, want ${controller}"
  [ -z "$(ls -A "${out}/secrets" 2>/dev/null)" ] || fail "${name}: rendered a Secret; k8sbot-secrets is supplied out of band"
  echo "ok: ${name}"
}

# expect_refusal <case> <message> <installer setup args...>: the render fails,
# saying message.
expect_refusal() {
  local name=$1 want=$2
  shift 2
  if render "$name" "$@"; then
    fail "${name}: rendered, want a refusal saying: ${want}"
    return
  fi
  if ! grep -qF -- "$want" "${work}/${name}.log"; then
    fail "${name}: refused without saying: ${want}"
    sed 's/^/  /' "${work}/${name}.log" >&2
    return
  fi
  echo "ok: ${name}"
}

connected=(--input channel=test/k8sbot --input target=test/target --input confighub_url=https://hub.example.com)
expect_render base argocd
expect_render default argocd --components default "${connected[@]}"
expect_render minimal argocd --components minimal "${connected[@]}"
WANT_COMPONENTS=argocd,observe expect_render all argocd --components all "${connected[@]}"
WANT_COMPONENTS=argocd,observe expect_render observe argocd --select observe "${connected[@]}"
expect_render flux flux --select flux "${connected[@]}"
expect_render sveltos sveltos --select sveltos "${connected[@]}"

# The Argo CD Role stays in Argo CD's namespace; k8sbot's own resources move.
ns="$(yq -r '.metadata.namespace' "${work}/default/out/manifests/role-argocd-k8sbot-argocd.yaml")"
[ "$ns" = argocd ] || fail "default: the Role is in ${ns}, want argocd"
# A base, rendered with no inputs, leaves the Channel and Target for each
# variant to set.
for v in CONFIGHUB_CHANNEL CONFIGHUB_TARGET; do
  [ "$(env_of base "$v")" = confighubplaceholder ] || fail "base: ${v} is $(env_of base "$v"), want confighubplaceholder"
done
[ "$(env_of base CONFIGHUB_URL)" = https://hub.confighub.com ] || fail "base: CONFIGHUB_URL is $(env_of base CONFIGHUB_URL)"
for v in CONFIGHUB_CHANNEL:test/k8sbot CONFIGHUB_TARGET:test/target CONFIGHUB_URL:https://hub.example.com; do
  [ "$(env_of flux "${v%%:*}")" = "${v#*:}" ] || fail "flux: ${v%%:*} is $(env_of flux "${v%%:*}"), want ${v#*:}"
done
# Rendered with no inputs, as a base, each controller's Deployment has the
# environment of its plain manifest.
expect_render flux-base flux --select flux
expect_render sveltos-base sveltos --select sveltos
for case in base:k8sbot.yaml flux-base:flux/k8sbot.yaml sveltos-base:sveltos/k8sbot.yaml; do
  if ! diff -u <(env_list "${repo}/manifests/${case#*:}") \
    <(env_list "${work}/${case%%:*}/out/manifests/deployment-k8sbot-k8sbot.yaml") >&2; then
    fail "${case%%:*}: the environment differs from manifests/${case#*:}"
  fi
done
# The observe component mounts the observe file where OBSERVE_CONFIG_FILE says,
# as a ConfigMap ConfigHub takes for an AppConfig/YAML Unit, and without it
# k8sbot has neither.
obs="${work}/observe/out/manifests"
[ "$(env_of observe OBSERVE_CONFIG_FILE)" = /etc/k8sbot/observe.yaml ] || fail "observe: OBSERVE_CONFIG_FILE is $(env_of observe OBSERVE_CONFIG_FILE)"
[ "$(yq -r '.spec.template.spec.volumes[0].configMap.name' "${obs}/deployment-k8sbot-k8sbot.yaml")" = k8sbot-observe ] || fail "observe: the Deployment does not mount the k8sbot-observe ConfigMap"
[ "$(yq -r '.spec.template.spec.containers[0].volumeMounts[0].mountPath' "${obs}/deployment-k8sbot-k8sbot.yaml")" = /etc/k8sbot ] || fail "observe: the observe file is not mounted at /etc/k8sbot"
[ "$(yq -r '.metadata.annotations."confighub.com/toolchain"' "${obs}/configmap-k8sbot-k8sbot-observe.yaml")" = AppConfig/YAML ] || fail "observe: the ConfigMap is not marked as an AppConfig/YAML Unit"
[ "$(yq -r '.subjects[0].namespace' "${obs}/clusterrolebinding-k8sbot-observe.yaml")" = k8sbot ] || fail "observe: the ClusterRoleBinding does not name k8sbot's ServiceAccount in the install namespace"
[ -z "$(env_of base OBSERVE_CONFIG_FILE)" ] || fail "base: OBSERVE_CONFIG_FILE is set without the observe component"
[ ! -e "${work}/base/out/manifests/configmap-k8sbot-k8sbot-observe.yaml" ] || fail "base: rendered the observe ConfigMap without the observe component"

# Metrics are on unless the metrics input turns them off.
[ "$(env_of base METRICS_ENABLED)" = true ] || fail "base: METRICS_ENABLED is $(env_of base METRICS_ENABLED), want true"
expect_render no-metrics argocd --input metrics=false
[ "$(env_of no-metrics METRICS_ENABLED)" = false ] || fail "no-metrics: METRICS_ENABLED is $(env_of no-metrics METRICS_ENABLED), want false"
ports="$(yq -o json -I 0 '.spec.template.spec.containers[0].ports' "${work}/no-metrics/out/manifests/deployment-k8sbot-k8sbot.yaml")"
[ "$ports" = null ] || fail "no-metrics: ports are ${ports}, want none"
ports="$(yq -r '.spec.template.spec.containers[0].ports[].name' "${work}/base/out/manifests/deployment-k8sbot-k8sbot.yaml")"
[ "$ports" = metrics ] || fail "base: ports are ${ports:-none}, want metrics"
# Scrape annotations come and go with the port.
ann="$(yq -o json -I 0 '.spec.template.metadata.annotations | sort_keys(.)' "${work}/base/out/manifests/deployment-k8sbot-k8sbot.yaml")"
[ "$ann" = '{"prometheus.io/path":"/metrics","prometheus.io/scrape":"true"}' ] ||
  fail "base: pod annotations are ${ann}, want the prometheus.io scrape annotations"
ann="$(yq -o json -I 0 '.spec.template.metadata.annotations' "${work}/no-metrics/out/manifests/deployment-k8sbot-k8sbot.yaml")"
[ "$ann" = null ] || fail "no-metrics: pod annotations are ${ann}, want none"
# Turning metrics off removes only the prometheus.io annotations: another pod
# annotation stays. Rendered from a copy of the package that adds one.
cp -r "$pkg" "${work}/pkg-annotated"
yq -i '.spec.template.metadata.annotations."example.com/keep" = "yes"' \
  "${work}/pkg-annotated/bases/default/deployment.yaml"
if "$installer" setup --pull "${work}/pkg-annotated" --work-dir "${work}/no-metrics-annotated" "${common[@]}" \
  --input metrics=false > "${work}/no-metrics-annotated.log" 2>&1; then
  ann="$(yq -o json -I 0 '.spec.template.metadata.annotations' "${work}/no-metrics-annotated/out/manifests/deployment-k8sbot-k8sbot.yaml")"
  [ "$ann" = '{"example.com/keep":"yes"}' ] || fail "no-metrics-annotated: pod annotations are ${ann}, want example.com/keep alone"
else
  fail "no-metrics-annotated: render failed"
  sed 's/^/  /' "${work}/no-metrics-annotated.log" >&2
fi
# The HealthCheck and ClusterHealthCheck are cluster-scoped.
for f in healthcheck-k8sbot-live-status.yaml clusterhealthcheck-k8sbot-live-status.yaml; do
  [ -s "${work}/sveltos/out/manifests/${f}" ] || fail "sveltos: ${f} was not rendered"
done

expect_refusal two-controllers 'are alternatives in group "controller"' --select argocd --select flux
expect_refusal latest-image vet-images \
  --set-image ghcr.io/confighub/k8sbot=ghcr.io/confighub/k8sbot:latest

if [ "$failures" -gt 0 ]; then
  echo "${failures} check(s) failed" >&2
  exit 1
fi
echo "All package checks passed."
