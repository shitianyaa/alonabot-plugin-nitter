// Package plugin 装配推文订阅插件：管理热更新运行态、SQLite 迁移、动态调度与聊天入口。
package plugin

import (
	"context"
	"embed"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/AlonaBot/AlonaBot/sdk"
	"github.com/AlonaBot/AlonaBot/sdk/component"
	sdkconfig "github.com/AlonaBot/AlonaBot/sdk/config"
	"github.com/AlonaBot/AlonaBot/sdk/sqlitedb"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/command"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/config"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/delivery"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/media"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/network"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/preview"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/query"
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
	snapshot   config.Snapshot
	clients    *network.Clients
	router     *source.Router
	downloader *media.Downloader
	sanitizer  *network.Sanitizer
}

type runtimeHolder struct {
	bundle    atomic.Pointer[runtimeBundle]
	tempDir   atomic.Pointer[string]
	activated atomic.Bool
}

func (h *runtimeHolder) Snapshot() config.Snapshot {
	if b := h.bundle.Load(); b != nil {
		return b.snapshot
	}
	return config.Snapshot{}
}

func (h *runtimeHolder) Router() *source.Router {
	if b := h.bundle.Load(); b != nil {
		return b.router
	}
	return nil
}

func (h *runtimeHolder) Downloader() *media.Downloader {
	if b := h.bundle.Load(); b != nil {
		return b.downloader
	}
	return nil
}

func (h *runtimeHolder) TempDir() string {
	if p := h.tempDir.Load(); p != nil {
		return *p
	}
	return ""
}

func (h *runtimeHolder) SanitizeErr(err error) string {
	if err == nil {
		return ""
	}
	if b := h.bundle.Load(); b != nil && b.sanitizer != nil {
		return b.sanitizer.Error(err)
	}
	return err.Error()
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
	next := &runtimeBundle{
		snapshot:   snap,
		clients:    clients,
		router:     router,
		downloader: &media.Downloader{MediaHTTP: clients.Media, NitterHTTP: clients.Nitter},
		sanitizer:  san,
	}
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

// New 创建独立的推文订阅插件实例。
func New() *sdk.Plugin {
	p := sdk.NewPlugin(component.FromFS(projectFiles))
	sqlitedb.Migrations(p, store.Migrations())

	rt := &runtimeHolder{}
	delSvc := delivery.NewService()
	transGen := translate.SDKGenerator{}
	st := store.DB{}

	qSvc := query.NewService(rt, delSvc, transGen)
	subSvc := subscription.NewService(p, rt, st, delSvc, transGen)

	var idSyncMu sync.Mutex
	persistAutoGroupIDs := func(ctx context.Context, snap config.Snapshot) {
		if !snap.NeedsGroupIDSync || len(snap.Groups) == 0 {
			return
		}
		groups := slices.Clone(snap.Groups)
		go func() {
			idSyncMu.Lock()
			defer idSyncMu.Unlock()
			if err := config.SaveGroups(p, groups); err != nil {
				slog.WarnContext(ctx, "回写自动分配的分组 ID 失败", "error", err)
			} else {
				slog.InfoContext(ctx, "已自动分配并保存订阅分组稳定 ID", "groups", len(groups))
			}
		}()
	}

	p.OnStart(func(ctx context.Context) error {
		if err := rt.apply(p.Config()); err != nil {
			slog.ErrorContext(ctx, "推文订阅插件配置校验失败", "error", err)
			return err
		}
		snap := rt.Snapshot()
		slog.InfoContext(ctx, "推文订阅插件已启动",
			"backend", snap.Fetch.Backend,
			"instances", len(snap.Fetch.Instances),
			"groups", len(snap.Groups),
			"preview_enabled", snap.Preview.Enabled,
		)
		return nil
	})

	p.OnConfigChanged(func(ctx context.Context, change sdkconfig.Change) error {
		if err := rt.apply(change.New); err != nil {
			slog.WarnContext(ctx, "推文订阅配置热重载校验失败，保持旧配置", "error", err)
			return err
		}
		snap := rt.Snapshot()
		slog.InfoContext(ctx, "推文订阅配置热重载完成",
			"backend", snap.Fetch.Backend,
			"instances", len(snap.Fetch.Instances),
			"groups", len(snap.Groups),
			"preview_enabled", snap.Preview.Enabled,
		)
		if rt.activated.Load() {
			persistAutoGroupIDs(ctx, snap)
			if err := subSvc.SyncTasks(ctx, snap.Groups); err != nil {
				slog.WarnContext(ctx, "配置热重载后同步定时任务失败", "error", err)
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
			slog.WarnContext(ctx, "启动恢复中断投递状态失败", "error", err)
		}
		snap := rt.Snapshot()
		persistAutoGroupIDs(ctx, snap)
		if err := subSvc.SyncTasks(ctx, snap.Groups); err != nil {
			slog.WarnContext(ctx, "插件激活时同步定时任务失败", "error", err)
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
