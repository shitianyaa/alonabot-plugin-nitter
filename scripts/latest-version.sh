#!/bin/sh
# 从标准输入读取首个二级标题。无有效正式版本时停止发布。
set -eu
awk '
  { sub(/\r$/, "") }
  /^## / {
    if ($0 ~ /^## v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$/) {
      print $2
      found=1
    }
    exit
  }
  END { if (!found) { print "CHANGELOG.md 首个二级标题应为 ## vX.Y.Z" > "/dev/stderr"; exit 1 } }
'
