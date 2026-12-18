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
# generate-release-notes.sh
#
# Drafts release notes from the "Release Notes" section of each PR merged
# between two refs. The PR template defines the section,
# .github/workflows/pr-release-notes-check.yaml checks it and
# scripts/lib/release-notes.sh parses it.
#
# Usage:
#   ./scripts/util/generate-release-notes.sh <previous-tag> [ref] [new-tag]
#
#   previous-tag  Last release tag, e.g. v1.6.4 or api/v1.6.4
#   ref           Commit to release (default: HEAD)
#   new-tag       Tag name for the Full Changelog link (default: ref)
#
# A tag with a directory prefix (api/v1.6.4) is a nested Go module release.
# Only PRs that changed that directory are listed.
#
# Environment:
#   REPO          GitHub repository (default: kptdev/porch)
#
# Requirements:
#   - gh CLI installed and authenticated (gh auth login)
#   - git history containing both refs

set -euo pipefail

# shellcheck source=scripts/lib/release-notes.sh
source "$(dirname "$0")/../lib/release-notes.sh"

if [[ $# -lt 1 || $# -gt 3 ]]; then
  sed -n '/^# Usage:/,/^# Requirements:/p' "$0" | sed 's/^# \{0,1\}//' >&2
  exit 2
fi

PREV_TAG="$1"
REF="${2:-HEAD}"
NEW_TAG="${3:-${REF}}"
REPO="${REPO:-kptdev/porch}"

for cmd in gh git awk; do
  command -v "${cmd}" > /dev/null || { echo "ERROR: ${cmd} is required" >&2; exit 1; }
done

WORK_DIR=$(mktemp -d)
trap 'rm -rf "${WORK_DIR}"' EXIT

# Nested module tags (api/v1.6.4) limit the PRs to that module's directory.
PATHSPEC=()
if [[ "${PREV_TAG}" =~ ^(.+)/v[0-9] ]]; then
  MODULE_DIR="${BASH_REMATCH[1]}"
  if [[ ! -d "$(git rev-parse --show-toplevel)/${MODULE_DIR}" ]]; then
    echo "ERROR: tag prefix ${MODULE_DIR}/ is not a directory in this repository" >&2
    exit 1
  fi
  PATHSPEC=(-- "${MODULE_DIR}/")
  echo "Module release: listing only PRs that changed ${MODULE_DIR}/" >&2
fi

# PR numbers of first-parent (merged) commits, oldest first. Written for bash 3.2
# (macOS): no mapfile, and empty arrays are expanded with ${a[@]+...} under set -u.
PRS=()
while IFS= read -r pr; do
  PRS+=("${pr}")
done < <(git log --first-parent --reverse --format='%s' "${PREV_TAG}..${REF}" ${PATHSPEC[@]+"${PATHSPEC[@]}"} |
  grep -oE '\(#[0-9]+\)$' | tr -d '(#)')
if [[ ${#PRS[@]} -eq 0 ]]; then
  echo "ERROR: no PR merge commits found in ${PREV_TAG}..${REF} ${PATHSPEC[*]-}" >&2
  exit 1
fi
echo "Reading ${#PRS[@]} PRs from ${REPO}..." >&2

for pr in "${PRS[@]}"; do
  # First line: author, author type and title. Remaining lines: body without
  # carriage returns and HTML comments.
  if ! gh api "repos/${REPO}/pulls/${pr}" --jq \
    '"\(.user.login)\t\(.user.type)\t\(.title)\n" + ((.body // "") | gsub("\r"; "") | gsub("(?s)<!--.*?-->"; ""))' \
    > "${WORK_DIR}/body"; then
    echo "WARNING: could not read PR #${pr}, listing it as unclassified" >&2
    printf '* PR #%s could not be read (#%s)\n' "${pr}" "${pr}" >> "${WORK_DIR}/unclassified"
    continue
  fi
  IFS=$'\t' read -r author author_type title < "${WORK_DIR}/body"

  if [[ "${author_type}" == "Bot" ]]; then
    echo "${pr}" >> "${WORK_DIR}/bots"
    continue
  fi

  IFS=$'\037' read -r ticked box note < <(tail -n +2 "${WORK_DIR}/body" | release_notes_parse)
  key=unclassified
  if [[ "${ticked}" -eq 1 ]]; then
    key=$(release_notes_category "${box}")
  fi
  # Internal PRs are listed by number only. A missing note falls back to the title.
  if [[ "${key}" == "internal" ]]; then
    echo "${pr}" >> "${WORK_DIR}/internal"
    continue
  fi
  if [[ "${key}" == "unclassified" || -z "${note}" ]]; then
    note="${title}"
  fi
  printf '* %s (#%s, @%s)\n' "${note}" "${pr}" "${author}" >> "${WORK_DIR}/${key}"
done

# pr_list prints a comma-separated list of #numbers from a file.
pr_list() {
  sed 's/^/#/' "$1" | paste -sd, - | sed 's/,/, /g'
}

print_section() {
  local key="$1" title="$2"
  [[ -s "${WORK_DIR}/${key}" ]] || return 0
  printf '\n### %s\n' "${title}"
  cat "${WORK_DIR}/${key}"
}

cat <<EOF
<!-- Summary: 2-3 lines on the main changes. Point to Upgrade notes if there are any. -->

## What's Changed
EOF
print_section breaking "⚠ Breaking changes"
cat <<'EOF'

### Upgrade notes
<!-- Actions users must take: migrations, moved or removed flags and config. Delete if none. -->
EOF
print_section feature "Features"
print_section behavioral "Behavioral changes"
print_section fix "Fixes"
print_section dependency "Dependencies"
if [[ -s "${WORK_DIR}/bots" ]]; then
  [[ -s "${WORK_DIR}/dependency" ]] || printf '\n### Dependencies\n'
  printf '* Dependabot updates: %s\n' "$(pr_list "${WORK_DIR}/bots")"
fi
if [[ -s "${WORK_DIR}/internal" ]]; then
  printf '\n### Docs & internal\n%s\n' "$(pr_list "${WORK_DIR}/internal")"
fi
if [[ -s "${WORK_DIR}/unclassified" ]]; then
  printf '\n### Unclassified\n<!-- No valid Release Notes section. Move each into a section above, then delete this one. -->\n'
  cat "${WORK_DIR}/unclassified"
fi
printf '\n**Full Changelog**: https://github.com/%s/compare/%s...%s\n' "${REPO}" "${PREV_TAG}" "${NEW_TAG}"
