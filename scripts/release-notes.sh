#!/bin/sh
set -eu
awk -v tag="$1" '
  /^## / { selected = ($0 == "## " tag); next }
  selected { print }
' CHANGELOG.md
