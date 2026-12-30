#!/bin/sh
set -eu
awk -v tag="$1" '
  { sub(/\r$/, "") }
  /^## / { selected = ($0 == "## " tag); next }
  selected { print }
' CHANGELOG.md
