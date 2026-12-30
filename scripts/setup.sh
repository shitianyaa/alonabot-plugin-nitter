#!/bin/sh
# 下载依赖，并安装与 go.mod 中 SDK 同版本的 alonabot 到 .tools/。
set -eu
cd "$(dirname "$0")/.."

go mod download
core=$(go list -m -f '{{.Dir}}' github.com/AlonaBot/AlonaBot)
mkdir -p .tools
go -C "$core" build -o "$PWD/.tools/" ./cmd/alonabot
echo "已安装 .tools/alonabot"
