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
# check-api-changes.sh
#
# Checks a PR's changes to the api/ Go module:
#   - Incompatible Go API changes (reported by apidiff) need "Breaking change"
#     ticked in the PR's Release Notes section.
#   - CRD validation changes (pattern, enum, min/max, format, required,
#     default, CEL rules) on existing properties need "Breaking change" or
#     "Behavioral change". Validation on new properties is not reported.
#   - Compatible (additive) API changes must be in their own PR: no changes
#     outside api/ and docs/. API_CHECK_OVERRIDE=true skips this rule only.
# Go files and CRDs under api/ count as API. api/sql/, api/go.mod, api/go.sum
# and tests do not.
#
# Usage:
#   ./scripts/util/check-api-changes.sh <base-ref> <head-ref>
#
# Environment:
#   PR_BODY              PR description, read for the Release Notes section
#   API_CHECK_OVERRIDE   "true" when the PR has the api-check-override label
#   GITHUB_STEP_SUMMARY  If set, the report is appended to it
#
# Requirements:
#   - git, go
#   - apidiff on PATH: go install golang.org/x/exp/cmd/apidiff@v0.0.0-20261217223541-e6460879a3b2

set -euo pipefail

# shellcheck source=scripts/lib/release-notes.sh
source "$(dirname "$0")/../lib/release-notes.sh"

if [[ $# -ne 2 ]]; then
  sed -n '/^# Usage:/,/^# Requirements:/p' "$0" | sed 's/^# \{0,1\}//' >&2
  exit 2
fi

BASE="$1"
HEAD="$2"
MODULE="github.com/kptdev/porch/api"
CRD_DIR="api/generated/crds"
ROOT=$(git rev-parse --show-toplevel)

# crd_flatten prints the CRDs under CRD_DIR at a ref as tab-separated lines:
#   N <file> <path>          a schema node (a key whose value is a map or list)
#   V <file> <path> <value>  a validation keyword and its value
# Paths join keys with "/". CRD versions are "[name=<version>]" whatever the key
# order; other list items are "[name=<name>]" when the item starts with a name
# key, otherwise "[]". Every value inside a "default" counts, so structured
# defaults are compared in full. Block scalars are skipped (descriptions) unless
# they hold a validation value (for example a "rule: |-" CEL expression). Plain
# and quoted scalars wrapped over several lines are joined. Assumes
# controller-gen's YAML layout.
crd_flatten() {
  local ref="$1" file
  git ls-tree -r --name-only "${ref}" -- "${CRD_DIR}/" | grep -E '\.ya?ml$' | while IFS= read -r file; do
    git show "${ref}:${file}" | awk -v file="${file}" '
      BEGIN {
        split("pattern enum minLength maxLength minimum maximum exclusiveMinimum exclusiveMaximum " \
              "multipleOf minItems maxItems uniqueItems minProperties maxProperties format required " \
              "default rule", k, " ")
        for (i in k) validation[k[i]] = 1
        depth = 0; pending = ""; inblock = 0; vdepth = 0; nbuf = 0
      }
      function path(   p, i) { p = ""; for (i = 1; i <= depth; i++) p = p (i > 1 ? "/" : "") name[i]; return p }
      function child(kk) { return path() (depth ? "/" : "") kk }
      # in_default is true inside a "default" keyword (not a property named "default").
      function in_default(   i) {
        for (i = 1; i <= depth; i++) if (name[i] == "default" && (i == 1 || name[i - 1] != "properties")) return 1
        return 0
      }
      # Lines inside a CRD version are held until the version name is known.
      function emit(line) { if (vdepth) buf[++nbuf] = line; else print line }
      function vflush(   i, line) {
        for (i = 1; i <= nbuf; i++) {
          line = buf[i]
          if (vname != "") sub(/spec\/versions\/\[\]/, "spec/versions/[name=" vname "]", line)
          print line
        }
        nbuf = 0; vdepth = 0; vname = ""
      }
      function popped() { if (vdepth && depth < vdepth) vflush() }
      function flush() { if (pending != "") { emit("V\t" file "\t" pending "\t" pvalue); pending = "" } }
      function key(text, ind,   kk, v) {
        kk = text; sub(/:.*/, "", kk)
        v = text; sub(/^[^:]*:[ ]?/, "", v)
        if (vdepth && depth == vdepth && kk == "name") vname = v
        if (v == "") { emit("N\t" file "\t" child(kk)); depth++; indent[depth] = ind; name[depth] = kk; return }
        if (v ~ /^[|>][-+]?$/) {
          inblock = 1; blockindent = ind
          if ((kk in validation) || in_default()) { pending = child(kk); pvalue = ""; pindent = ind; pblock = 1 }
          return
        }
        if ((kk in validation) || in_default()) { pending = child(kk); pvalue = v; pindent = ind; pblock = 0 }
      }
      /^[[:space:]]*(#|$)/ || /^---/ { next }
      {
        match($0, /^ */); ind = RLENGTH; text = substr($0, ind + 1)
        if (inblock) {
          if (ind > blockindent) { if (pblock) pvalue = pvalue (pvalue == "" ? "" : " ") text; next }
          inblock = 0; pblock = 0
        }
        iskey = text ~ /^[A-Za-z0-9_.$-]+:( |$)/
        isitem = text ~ /^- /
        if (!iskey && !isitem) {
          if (pending != "" && ind > pindent) pvalue = pvalue " " text
          next
        }
        flush()
        if (isitem) {
          # Items may sit at the same indent as their list key ("enum:" then "- a").
          while (depth > 0 && indent[depth] > ind) depth--
          if (depth > 0 && indent[depth] == ind && name[depth] ~ /^\[/) depth--
        } else {
          while (depth > 0 && indent[depth] >= ind) depth--
        }
        popped()
        if (isitem) {
          item = substr(text, 3)
          if (item ~ /^[A-Za-z0-9_.$-]+:( |$)/) {
            v = item; sub(/^[^:]*:[ ]?/, "", v)
            isversion = (path() == "spec/versions")
            comp = (!isversion && item ~ /^name:/) ? "[name=" v "]" : "[]"
            depth++; indent[depth] = ind; name[depth] = comp
            if (isversion) { vdepth = depth; vname = "" }
            key(item, ind + 2)
          } else if (depth > 0 && ((name[depth] in validation) || in_default())) {
            emit("V\t" file "\t" path() "[]\t" item)
          }
          next
        }
        key(text, ind)
      }
      END { flush(); if (vdepth) vflush() }
    '
  done | sort -u
}

# crd_validation_changes prints validation keywords added, removed or changed
# between two refs, as "+ file: path = value" or "- file: path = value". A
# keyword is reported only if the property it belongs to exists at both refs, so
# new and removed properties are left to apidiff.
crd_validation_changes() {
  local base="$1" head="$2"
  crd_flatten "${base}" > "${WORK_DIR}/crd-base.txt"
  crd_flatten "${head}" > "${WORK_DIR}/crd-head.txt"
  awk -F'\t' '
    # property strips the keyword, list markers and x-kubernetes-validations from
    # a path. Inside a structured default it is the property that owns the default.
    function property(p,   n, parts, i, out) {
      n = split(p, parts, "/")
      for (i = 1; i <= n; i++) if (parts[i] == "default" && (i == 1 || parts[i - 1] != "properties")) { n = i; break }
      sub(/\[\]$/, "", parts[n]); n--
      while (n > 0 && (parts[n] ~ /^\[/ || parts[n] == "x-kubernetes-validations")) n--
      out = ""; for (i = 1; i <= n; i++) out = out (i > 1 ? "/" : "") parts[i]
      return out
    }
    FNR == NR { if ($1 == "N") base_node[$2 "\t" $3] = 1; else base_val[$2 "\t" $3 "\t" $4] = 1; next }
    { if ($1 == "N") head_node[$2 "\t" $3] = 1; else head_val[$2 "\t" $3 "\t" $4] = 1 }
    END {
      for (v in head_val) if (!(v in base_val)) { split(v, f, "\t"); if ((f[1] "\t" property(f[2])) in base_node) print "+ " f[1] ": " f[2] " = " f[3] }
      for (v in base_val) if (!(v in head_val)) { split(v, f, "\t"); if ((f[1] "\t" property(f[2])) in head_node) print "- " f[1] ": " f[2] " = " f[3] }
    }
  ' "${WORK_DIR}/crd-base.txt" "${WORK_DIR}/crd-head.txt" |
    sed -E 's#: spec/versions/(\[[^]]*\])/schema/openAPIV3Schema/?#: \1 #' | sort
}

# --no-renames lists both paths of a rename, so moving a file out of api/ counts.
changed=$(git diff --no-renames --name-only "${BASE}" "${HEAD}")
api_files=$(grep -E '^api/' <<< "${changed}" |
  grep -vE '^api/(sql/|go\.(mod|sum)$)|_test\.go$|/testdata/' |
  grep -E '\.go$|^api/generated/crds/' || true)
if [[ -z "${api_files}" ]]; then
  echo "No API changes."
  exit 0
fi
other_files=$(grep -vE '^(api|docs)/' <<< "${changed}" || true)

IFS=$'\037' read -r ticked box _ < <(printf '%s\n' "${PR_BODY:-}" | release_notes_strip | release_notes_parse)
category=unclassified
if [[ "${ticked}" -eq 1 ]]; then
  category=$(release_notes_category "${box}")
fi

command -v apidiff > /dev/null || { echo "ERROR: apidiff is required (see Requirements in $0)" >&2; exit 1; }
WORK_DIR=$(mktemp -d)
cleanup() {
  git -C "${ROOT}" worktree remove --force "${WORK_DIR}/base" > /dev/null 2>&1 || true
  git -C "${ROOT}" worktree remove --force "${WORK_DIR}/head" > /dev/null 2>&1 || true
  rm -rf "${WORK_DIR}"
}
trap cleanup EXIT

git -C "${ROOT}" worktree add -q --detach "${WORK_DIR}/base" "${BASE}"
git -C "${ROOT}" worktree add -q --detach "${WORK_DIR}/head" "${HEAD}"
# apidiff_failed reports that apidiff could not load the API module at a ref.
apidiff_failed() {
  {
    echo "## API change check"
    echo
    echo "apidiff could not load the ${MODULE} module at the $1 commit. Fix the build error below and push again."
    echo
    echo '```'
    tail -n 30 "$2"
    echo '```'
  } | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
  exit 1
}

(cd "${WORK_DIR}/base/api" && apidiff -m -w "${WORK_DIR}/base.exp" "${MODULE}") > "${WORK_DIR}/apidiff-base.log" 2>&1 ||
  apidiff_failed base "${WORK_DIR}/apidiff-base.log"
(cd "${WORK_DIR}/head/api" && apidiff -m "${WORK_DIR}/base.exp" "${MODULE}") > "${WORK_DIR}/apidiff.txt" 2> "${WORK_DIR}/apidiff-head.log" ||
  apidiff_failed head "${WORK_DIR}/apidiff-head.log"
incompatible=$(awk '/^Incompatible changes:/ { f = 1; next } /^Compatible changes:/ { f = 0 } f && /^- /' "${WORK_DIR}/apidiff.txt")
compatible=$(awk '/^Compatible changes:/ { f = 1; next } /^Incompatible changes:/ { f = 0 } f && /^- /' "${WORK_DIR}/apidiff.txt")

crd_rules=$(crd_validation_changes "${BASE}" "${HEAD}")

problems=()
if [[ -n "${incompatible}" && "${category}" != breaking ]]; then
  problems+=("Incompatible API changes found: tick \"Breaking change\" in the Release Notes section.")
fi
if [[ -n "${crd_rules}" && "${category}" != breaking && "${category}" != behavioral ]]; then
  problems+=("CRD validation rules or defaults changed: tick \"Breaking change\" or \"Behavioral change\" in the Release Notes section.")
fi
# Additions only: they can land on their own first. A maintainer can override.
mixed_additions=false
if [[ -z "${incompatible}" && -n "${compatible}" && -n "${other_files}" ]]; then
  mixed_additions=true
fi
if [[ "${mixed_additions}" == true && "${API_CHECK_OVERRIDE:-false}" != true ]]; then
  problems+=("API additions must be in their own PR. Move the changes outside api/ and docs/ to a separate PR, or ask a maintainer to add the api-check-override label.")
fi

{
  echo "## API change check"
  echo
  echo "Release Notes category: ${category}"
  echo
  echo "### Incompatible API changes"
  if [[ -n "${incompatible}" ]]; then echo "${incompatible}"; else echo "None."; fi
  echo
  echo "### CRD validation rule and default changes"
  # shellcheck disable=SC2016 # Literal backticks for a Markdown code block.
  if [[ -n "${crd_rules}" ]]; then printf '```diff\n%s\n```\n' "${crd_rules}"; else echo "None."; fi
  echo
  echo "### Compatible API changes"
  if [[ -n "${compatible}" ]]; then echo "${compatible}"; else echo "None."; fi
  if [[ "${mixed_additions}" == true ]]; then
    echo
    echo "### Changes outside api/ and docs/"
    if [[ "${API_CHECK_OVERRIDE:-false}" == true ]]; then
      echo "Allowed by the api-check-override label."
    fi
    awk '{ print "- " $0 }' <<< "${other_files}"
  fi
  if [[ ${#problems[@]} -gt 0 ]]; then
    echo
    echo "### Problems"
    printf -- '- %s\n' "${problems[@]}"
  fi
} | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"

if [[ ${#problems[@]} -gt 0 ]]; then
  exit 1
fi
