// Package plugin 装配推文订阅插件：管理热更新运行态、SQLite 迁移、动态调度与聊天入口。
package plugin

import (
	"context"
	"embed"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/AlonaBot/AlonaBot/sdk"
	"github.com/AlonaBot/AlonaBot/sdk/component"
	sdkconfig "github.com/AlonaBot/AlonaBot/sdk/config"
	"github.com/AlonaBot/AlonaBot/sdk/sqlitedb"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/command"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/config"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/delivery"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/logtext"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/media"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/network"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/preview"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/query"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/runenv"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/store"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/subscription"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/translate"
)

//go:embed plugin.yaml plugin_config_schema.json i18n
var projectFiles embed.FS

// 测试覆盖公开 API 基址（生产代码不设置）。
var (
	fxBaseURLOverride string
	vxBaseURLOverride string
)

type runtimeBundle struct {
	view    runenv.View
	clients *network.Clients
}

type runtimeHolder struct {
	bundle    atomic.Pointer[runtimeBundle]
	tempDir   atomic.Pointer[string]
	activated atomic.Bool
}

func (h *runtimeHolder) current() runenv.View {
	var v runenv.View
	if b := h.bundle.Load(); b != nil {
		v = b.view
	}
	if dir := h.tempDir.Load(); dir != nil {
		v.TempDir = *dir
	}
	return v
}

func (h *runtimeHolder) apply(cfg sdkconfig.Config) error {
	snap, err := config.Read(cfg)
	if err != nil {
		return err
	}
	clients, err := network.NewClients(
		snap.Fetch.RequestTimeout,
		snap.Media.Timeout,
		snap.Fetch.HTTPProxyEnabled,
		snap.Fetch.HTTPProxyScope,
		snap.Fetch.HTTPProxyURL,
	)
	if err != nil {
		return err
	}
	san := network.NewSanitizer(snap.Fetch.Instances, snap.Fetch.HTTPProxyURL)
	router := source.NewRouter(snap.Fetch.Backend, snap.Fetch.Instances, clients, san)
	if fxBaseURLOverride != "" && router.Fx != nil {
		router.Fx.BaseURL = fxBaseURLOverride
	}
	if vxBaseURLOverride != "" && router.Vx != nil {
		router.Vx.BaseURL = vxBaseURLOverride
	}
	next := &runtimeBundle{clients: clients, view: runenv.View{
		Snapshot: snap, Router: router, Sanitizer: san,
		Downloader: &media.Downloader{MediaHTTP: clients.Media, NitterHTTP: clients.Nitter},
	}}
	prev := h.bundle.Swap(next)
	if prev != nil && prev.clients != nil {
		prev.clients.CloseIdleConnections()
	}
	return nil
}

func (h *runtimeHolder) close() {
	if prev := h.bundle.Swap(nil); prev != nil && prev.clients != nil {
		prev.clients.CloseIdleConnections()
	}
}

func logConfig(ctx context.Context, action string, snap config.Snapshot) {
	preview := "关闭"
	if snap.Preview.Enabled {
		preview = "开启"
	}
	mode := "仅 Fx"
	switch snap.Fetch.Backend {
	case "nitter":
		mode = "仅自建镜像"
	case "mix":
		mode = "Fx 优先，失败后切换自建镜像"
		if len(snap.Fetch.Instances) == 0 {
			mode = "Fx 优先，未配置备用镜像"
		}
	}
	slog.InfoContext(ctx, fmt.Sprintf("%s，博主抓取%s，%d 个自建实例，%d 个分组，自动解析链接%s", action, mode, len(snap.Fetch.Instances), len(snap.Groups), preview),
		"backend", snap.Fetch.Backend, "instances", len(snap.Fetch.Instances), "groups", len(snap.Groups), "preview_enabled", snap.Preview.Enabled)
}

// New 创建独立的推文订阅插件实例。
func New() *sdk.Plugin {
	p := sdk.NewPlugin(component.FromFS(projectFiles))
	sqlitedb.Migrations(p, store.Migrations())

	rt := &runtimeHolder{}
	delSvc := delivery.NewService()
	transGen := translate.SDKGenerator{}
	st := store.DB{}

	qSvc := query.NewService(rt.current, delSvc, transGen)
	subSvc := subscription.NewService(p, rt.current, st, delSvc, transGen)

	p.OnConfigLoad(config.PrepareGroupIDs)

	p.OnStart(func(ctx context.Context) error {
		if err := rt.apply(p.Config()); err != nil {
			slog.ErrorContext(ctx, "推文订阅插件配置校验失败"+logtext.Cause(err), "error", err)
			return err
		}
		logConfig(ctx, "推文订阅插件已启动", rt.current().Snapshot)
		return nil
	})

	p.OnConfigChanged(func(ctx context.Context, change sdkconfig.Change) error {
		if err := rt.apply(change.New); err != nil {
			slog.WarnContext(ctx, "推文订阅配置热重载校验失败，保持旧配置"+logtext.Cause(err), "error", err)
			return err
		}
		logConfig(ctx, "推文订阅配置热重载完成", rt.current().Snapshot)
		if rt.activated.Load() {
			if err := subSvc.SyncTasks(ctx); err != nil {
				slog.WarnContext(ctx, "配置热重载后同步定时任务失败"+logtext.Cause(err), "error", err)
			}
		}
		return nil
	})

	p.OnActivated(func(ctx context.Context) {
		rt.activated.Store(true)
		dir := filepath.Join(component.DataDir(ctx), "tmp")
		if err := os.MkdirAll(dir, 0o700); err == nil {
			cleanTempDir(dir)
			rt.tempDir.Store(&dir)
		}
		if err := st.RecoverInterrupted(ctx); err != nil {
			slog.WarnContext(ctx, "启动恢复中断投递状态失败"+logtext.Cause(err), "error", err)
		}
		if err := subSvc.SyncTasks(ctx); err != nil {
			slog.WarnContext(ctx, "插件激活时同步定时任务失败"+logtext.Cause(err), "error", err)
		}
	})

	p.OnStop(func(context.Context) error {
		rt.activated.Store(false)
		rt.close()
		return nil
	})

	subSvc.RegisterTask(p)
	command.Register(p, qSvc, subSvc)
	preview.Register(p, qSvc)
	return p
}

func cleanTempDir(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "nitter-media-") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
