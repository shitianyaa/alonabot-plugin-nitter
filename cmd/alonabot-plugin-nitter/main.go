// alonabot-plugin-nitter 命令运行推文查询与订阅插件。
package main

import (
	"log/slog"
	"os"

	"github.com/AlonaBot/AlonaBot/sdk"
	plugin "github.com/shitianyaa/alonabot-plugin-nitter"
)

func main() {
	if err := sdk.Run(plugin.New()); err != nil {
		slog.Error("Nitter tweets plugin stopped", "error", err)
		os.Exit(1)
	}
}
