#!/usr/bin/env bash
# Copyright 2026 The kpt Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Installs the CloudNativePG operator into the current cluster via Helm.
# Usage: ./install-cnpg.sh [--version <version>] [--namespace <ns>] [--help]
#
# The operator is installed cluster-wide. By default it is placed in the
# cnpg-system namespace. After this script succeeds, you can create CNPG
# Cluster resources in any namespace.

set -e
set -u
set -o pipefail

CNPG_CHART_VERSION="${CNPG_CHART_VERSION:-0.29.2}"
CNPG_NAMESPACE="${CNPG_NAMESPACE:-cnpg-system}"
CNPG_RELEASE_NAME="${CNPG_RELEASE_NAME:-cloudnative-pg}"
TIMEOUT="${CNPG_INSTALL_TIMEOUT:-500s}"

HELM_REPO_NAME="cnpg"
HELM_REPO_URL="https://cloudnative-pg.github.io/charts"
CHART_NAME="cloudnative-pg"

RED='\033[0;31m'
GREEN='\033[0;32m'
NC='\033[0m'

log_info()  { echo -e "${GREEN}[INFO]${NC}  $*"; }
log_error() { echo -e "${RED}[ERROR]${NC} $*"; }

usage() {
  cat <<EOF
Usage: $0 [OPTIONS]

Installs the CloudNativePG operator (https://cloudnative-pg.io) into the
current Kubernetes cluster using Helm.

OPTIONS:
  --version <version>     Helm chart version to install (default: ${CNPG_CHART_VERSION})
  --namespace <namespace> Operator namespace (default: ${CNPG_NAMESPACE})
  --release <name>        Helm release name (default: ${CNPG_RELEASE_NAME})
  --timeout <duration>    Helm wait timeout (default: ${TIMEOUT})
  --help, -h              Show this help message

EXAMPLES:
  $0
  CNPG_CHART_VERSION=0.28.0 $0
EOF
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case $1 in
      --version)
        CNPG_CHART_VERSION="${2:?'--version requires an argument'}"
        shift 2
        ;;
      --namespace)
        CNPG_NAMESPACE="${2:?'--namespace requires an argument'}"
        shift 2
        ;;
      --release)
        CNPG_RELEASE_NAME="${2:?'--release requires an argument'}"
        shift 2
        ;;
      --timeout)
        TIMEOUT="${2:?'--timeout requires an argument'}"
        shift 2
        ;;
      --help|-h)
        usage
        exit 0
        ;;
      *)
        log_error "Unknown option: $1"
        usage
        exit 1
        ;;
    esac
  done
}

check_prerequisites() {
  if ! command -v helm &>/dev/null; then
    log_error "helm not found. Install helm: https://helm.sh/docs/intro/install/"
    exit 1
  fi

  if ! command -v kubectl &>/dev/null; then
    log_error "kubectl not found."
    exit 1
  fi

  if ! kubectl cluster-info &>/dev/null; then
    log_error "Cannot reach the Kubernetes cluster. Check KUBECONFIG."
    exit 1
  fi
}

install_cnpg() {
  log_info "Adding Helm repo '${HELM_REPO_NAME}'..."
  helm repo add "${HELM_REPO_NAME}" "${HELM_REPO_URL}" --force-update

  log_info "Installing CloudNativePG chart v${CNPG_CHART_VERSION} (release: ${CNPG_RELEASE_NAME}, namespace: ${CNPG_NAMESPACE})..."
  helm upgrade --install "${CNPG_RELEASE_NAME}" "${HELM_REPO_NAME}/${CHART_NAME}" \
    --namespace "${CNPG_NAMESPACE}" \
    --create-namespace \
    --version "${CNPG_CHART_VERSION}" \
    --timeout "${TIMEOUT}" \
    --wait
}

main() {
  parse_args "$@"
  check_prerequisites

  log_info "CloudNativePG chart version : ${CNPG_CHART_VERSION}"
  log_info "Namespace                   : ${CNPG_NAMESPACE}"
  log_info "Cluster                     : $(kubectl config current-context 2>/dev/null || echo '<unknown>')"

  install_cnpg

  log_info "CloudNativePG operator is ready. Create Cluster resources (e.g. porch-postgresql-cluster.yaml)."
}

main "$@"