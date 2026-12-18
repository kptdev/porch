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
# release-notes.sh
#
# Parses the "Release Notes" section of a PR description, as defined in
# .github/PULL_REQUEST_TEMPLATE.md. The rules match
# .github/workflows/pr-release-notes-check.yaml.
#
# Source this file; it defines functions only.

# release_notes_parse prints "<ticked-count> <first-ticked-box> <release note>",
# separated by the ASCII unit separator, for a PR body on stdin. HTML comments
# must already be removed. A non-whitespace separator keeps empty fields.
release_notes_parse() {
  awk '
    # Same heading match as the workflow: case-insensitive, surrounding whitespace allowed.
    tolower($0) ~ /^[[:space:]]*##[[:space:]]*release notes[[:space:]]*$/ { sec = 1; next }
    sec && (/^##[[:space:]]/ || /^---[[:space:]]*$/) { sec = 0 }
    sec && /^[[:space:]]*-[[:space:]]*\[[xX]\]/ {
      line = $0
      sub(/^[[:space:]]*-[[:space:]]*\[[xX]\][[:space:]]*/, "", line)
      n++
      if (n == 1) first = line
    }
    sec && tolower($0) ~ /^[[:space:]]*release note:/ {
      line = $0
      sub(/^[^:]*:[[:space:]]*/, "", line)
      note = line
    }
    END { printf "%d\037%s\037%s\n", n, first, note }
  '
}

# release_notes_category maps a ticked box label to a category key:
# breaking, behavioral, feature, fix, dependency, internal or unclassified.
release_notes_category() {
  local box
  box=$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')
  case "${box}" in
    "breaking change"*)   echo breaking ;;
    "behavioral change"*) echo behavioral ;;
    feature*)             echo feature ;;
    fix*)                 echo fix ;;
    dependency*)          echo dependency ;;
    internal*)            echo internal ;;
    *)                    echo unclassified ;;
  esac
}

# release_notes_strip removes carriage returns and closed HTML comments
# (including multi-line ones) from a PR body on stdin. An unclosed "<!--" and
# the text after it are kept, as in the workflow check and gh --jq.
release_notes_strip() {
  tr -d '\r' | awk '
    { body = body $0 "\n" }
    END {
      out = ""
      while ((i = index(body, "<!--")) > 0) {
        rest = substr(body, i + 4)
        j = index(rest, "-->")
        if (j == 0) break
        out = out substr(body, 1, i - 1)
        body = substr(rest, j + 3)
      }
      printf "%s", out body
    }
  '
}
