// Package runenv 绑定同一代配置、抓取客户端和错误脱敏器。
package runenv

import (
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/config"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/media"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/network"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source"
)

// View 按值传递，每次请求只读取一次。会话覆盖只修改本次快照。
type View struct {
	config.Snapshot
	Router     *source.Router
	Downloader *media.Downloader
	Sanitizer  *network.Sanitizer
	TempDir    string
}

func (v View) SanitizeErr(err error) string {
	if err == nil {
		return ""
	}
	if v.Sanitizer == nil {
		return "运行态不可用"
	}
	return v.Sanitizer.Error(err)
}
