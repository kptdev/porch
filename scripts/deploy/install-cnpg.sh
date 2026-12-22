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

# Installs the CloudNativePG operator from a pinned upstream release manifest.
# Usage: ./install-cnpg.sh [--version <operator-version>] [--help]

set -e
set -u
set -o pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
git_root="$(cd "${script_dir}/../.." && pwd)"

CNPG_OPERATOR_VERSION="${CNPG_OPERATOR_VERSION:-1.29.2}"
CNPG_NAMESPACE="${CNPG_NAMESPACE:-cnpg-system}"
TIMEOUT="${CNPG_INSTALL_TIMEOUT:-500s}"

CNPG_RELEASE_BRANCH="release-${CNPG_OPERATOR_VERSION%.*}"
MANIFEST_URL="https://raw.githubusercontent.com/cloudnative-pg/cloudnative-pg/${CNPG_RELEASE_BRANCH}/releases/cnpg-${CNPG_OPERATOR_VERSION}.yaml"
BUILD_DIR="${git_root}/.build/cnpg-operator"

RED='\033[0;31m'
GREEN='\033[0;32m'
NC='\033[0m'

log_info()  { echo -e "${GREEN}[INFO]${NC}  $*"; }
log_error() { echo -e "${RED}[ERROR]${NC} $*"; }

usage() {
  cat <<EOF
Usage: $0 [OPTIONS]

Installs the CloudNativePG operator (https://cloudnative-pg.io) from the
pinned release manifest:
  ${MANIFEST_URL}

OPTIONS:
  --version <version>     Operator version to install (default: ${CNPG_OPERATOR_VERSION})
  --help, -h              Show this help message

ENVIRONMENT:
  CNPG_OPERATOR_VERSION   Same as --version
  CNPG_NAMESPACE          Operator namespace (default: cnpg-system, fixed in manifest)
  CNPG_INSTALL_TIMEOUT    kubectl wait timeout (default: ${TIMEOUT})

EXAMPLES:
  $0
  CNPG_OPERATOR_VERSION=1.26.3 $0
EOF
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case $1 in
      --version)
        CNPG_OPERATOR_VERSION="${2:?'--version requires an argument'}"
        CNPG_RELEASE_BRANCH="release-${CNPG_OPERATOR_VERSION%.*}"
        MANIFEST_URL="https://raw.githubusercontent.com/cloudnative-pg/cloudnative-pg/${CNPG_RELEASE_BRANCH}/releases/cnpg-${CNPG_OPERATOR_VERSION}.yaml"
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
  if kubectl get deploy -n "${CNPG_NAMESPACE}" cnpg-controller-manager &>/dev/null; then
    log_info "CloudNativePG operator already installed (cnpg-controller-manager)"
    kubectl wait --namespace "${CNPG_NAMESPACE}" deploy/cnpg-controller-manager \
      --for=condition=available \
      --timeout="${TIMEOUT}"
    return
  fi

  rm -rf "${BUILD_DIR}"
  mkdir -p "${BUILD_DIR}"
  local manifest="${BUILD_DIR}/cnpg-${CNPG_OPERATOR_VERSION}.yaml"

  log_info "Downloading operator manifest v${CNPG_OPERATOR_VERSION}..."
  curl -sSfL -o "${manifest}" "${MANIFEST_URL}"

  log_info "Applying operator manifest (server-side)..."
  kubectl apply --server-side -f "${manifest}"

  log_info "Waiting for cnpg-controller-manager..."
  kubectl wait --namespace "${CNPG_NAMESPACE}" deploy/cnpg-controller-manager \
    --for=condition=available \
    --timeout="${TIMEOUT}"
}

main() {
  parse_args "$@"
  check_prerequisites

  log_info "CloudNativePG operator version : ${CNPG_OPERATOR_VERSION}"
  log_info "Namespace                    : ${CNPG_NAMESPACE}"
  log_info "Cluster                      : $(kubectl config current-context 2>/dev/null || echo '<unknown>')"

  install_cnpg

  log_info "CloudNativePG operator is ready. Create Cluster resources (e.g. porch-postgresql-cluster.yaml)."
}

main "$@"