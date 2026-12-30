// Package source 统一协调 FxTwitter、VxTwitter 与自建 Nitter/Shitter 抓取策略。
package source

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/logtext"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/network"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source/fxtwitter"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source/nitter"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source/vxtwitter"
)

// 各场景的抓取上限，满足数量或命中旧记录时提前结束。
const (
	BaselinePages   = 1
	QueryPages      = 2
	MediaQueryPages = 3
	BloggerPages    = 3
	ListPages       = 5
)

// FetchOptions 控制一次博主或 List 的统一抓取参数。
type FetchOptions struct {
	Count         int
	MaxPages      int
	FilterReposts bool
	SkipPlainText bool
	MediaFilter   model.MediaKind
	StopAtIDs     map[string]struct{}
}

// Router 按配置策略在 FxTwitter、VxTwitter 与 Nitter/Shitter 之间路由与回退。
type Router struct {
	Backend   string // "mix" | "nitter" | "fx"
	Fx        *fxtwitter.Client
	Vx        *vxtwitter.Client
	Nitter    *nitter.Client
	Sanitizer *network.Sanitizer
}

// NewRouter 基于共享 HTTP 客户端和脱敏器组装抓取路由器。
func NewRouter(backend string, instances []string, clients *network.Clients, sanitizer *network.Sanitizer) *Router {
	return &Router{
		Backend:   normalizeBackend(backend),
		Fx:        &fxtwitter.Client{HTTP: clients.API},
		Vx:        &vxtwitter.Client{HTTP: clients.API},
		Nitter:    nitter.NewClient(instances, clients.Nitter, sanitizer),
		Sanitizer: sanitizer,
	}
}

func normalizeBackend(b string) string {
	switch strings.ToLower(strings.TrimSpace(b)) {
	case "nitter", "fx", "mix":
		return strings.ToLower(strings.TrimSpace(b))
	default:
		return "mix"
	}
}

// FetchBlogger 按 backend 策略抓取单个博主时间线。
func (r *Router) FetchBlogger(ctx context.Context, username string, opts FetchOptions) model.ScanResult {
	switch r.Backend {
	case "fx":
		return r.fxFetch(ctx, username, opts)
	case "nitter":
		return r.nitterFetchUser(ctx, username, opts)
	default: // mix
		fxRes := r.fxFetch(ctx, username, opts)
		if fxRes.Status != model.FetchFailed && fxRes.Complete {
			return fxRes
		}
		if ctx.Err() != nil || r.Nitter == nil || len(r.Nitter.Instances) == 0 {
			return fxRes
		}
		nRes := r.nitterFetchUser(ctx, username, opts)
		nRes.Attempts = fallbackAttempts(ctx, username, fxRes, nRes)
		if nRes.Status == model.FetchFailed && fxRes.Status != model.FetchFailed {
			fxRes.Attempts = nRes.Attempts
			return fxRes
		}
		return nRes
	}
}

func fallbackAttempts(ctx context.Context, user string, fx, mirror model.ScanResult) []string {
	attempts := append(append(fx.Attempts, "fx:fallback"), mirror.Attempts...)
	if mirror.Complete && mirror.Status != model.FetchFailed {
		reason := "Fx 扫描不完整"
		if fx.Status == model.FetchFailed {
			reason = "Fx 抓取失败" + logtext.Cause(fx.Err)
		}
		slog.InfoContext(ctx, logtext.Prefix(ctx)+"@"+model.NormalizeUsername(user)+" "+reason+"，已通过自建镜像补查", "attempts", attempts, "fx_requests", len(fx.Attempts))
	}
	return attempts
}

// FetchBloggersBatch 批量抓取多个博主：mix 模式下 FxTwitter 限 3 并发并仅对失败项回退 Nitter；
// nitter 模式下且过滤转推时走合并 RSS。
func (r *Router) FetchBloggersBatch(ctx context.Context, users []string, stopByUser map[string]map[string]struct{}, opts FetchOptions) map[string]model.ScanResult {
	out := make(map[string]model.ScanResult, len(users))
	if len(users) == 0 {
		return out
	}

	if r.Backend == "nitter" {
		if r.Nitter == nil {
			for _, u := range users {
				out[u] = model.ScanResult{SourceKey: u, Status: model.FetchFailed, Err: errors.New("未配置自建 Nitter/Shitter 实例")}
			}
			return out
		}
		return r.Nitter.FetchMergedUsers(ctx, users, stopByUser, toNitterOpts(opts))
	}

	// 并发和请求间隔由 Fx 客户端全局控制。
	var mu sync.Mutex
	var wg sync.WaitGroup
	var failedUsers []string

	for _, u := range users {
		wg.Go(func() {
			uOpts := opts
			uOpts.StopAtIDs = stopByUser[u]
			if len(uOpts.StopAtIDs) == 0 {
				uOpts.MaxPages = BaselinePages
			}
			res := r.fxFetch(ctx, u, uOpts)
			mu.Lock()
			out[u] = res
			if r.Backend == "mix" && (res.Status == model.FetchFailed || !res.Complete) {
				failedUsers = append(failedUsers, u)
			}
			mu.Unlock()
		})
	}
	wg.Wait()

	if ctx.Err() == nil && r.Backend == "mix" && len(failedUsers) > 0 && r.Nitter != nil && len(r.Nitter.Instances) > 0 {
		fallback := r.Nitter.FetchMergedUsers(ctx, failedUsers, stopByUser, toNitterOpts(opts))
		for _, u := range failedUsers {
			fb := fallback[u]
			attempts := fallbackAttempts(ctx, u, out[u], fb)
			if fb.Status == model.FetchFailed {
				fb = out[u]
			}
			fb.Attempts = attempts
			out[u] = fb
		}
	}
	return out
}

// FetchList 抓取公开 Twitter List（固定走自建 Nitter/Shitter）。
func (r *Router) FetchList(ctx context.Context, listID string, opts FetchOptions) model.ScanResult {
	if r.Nitter == nil || len(r.Nitter.Instances) == 0 {
		return model.ScanResult{
			SourceKey: model.ListSourceKey(listID),
			Status:    model.FetchFailed,
			Err:       errors.New("List 订阅需要配置至少一个自建 Nitter/Shitter 实例"),
		}
	}
	return r.Nitter.FetchList(ctx, listID, toNitterOpts(opts))
}

// ResolveStatus 解析单条推文链接，按首选顺序在 FxTwitter 与 VxTwitter 之间回退。
func (r *Router) ResolveStatus(ctx context.Context, link model.StatusLink, preferred string) (model.Tweet, string, error) {
	first := "FxTwitter"
	second := "VxTwitter"
	if strings.EqualFold(strings.TrimSpace(preferred), "VxTwitter") {
		first, second = second, first
	}
	var errs []string
	var firstCause string
	for _, provider := range []string{first, second} {
		var (
			tw  model.Tweet
			err error
		)
		if provider == "VxTwitter" {
			if r.Vx == nil {
				continue
			}
			tw, err = r.Vx.ResolveStatus(ctx, link)
		} else {
			if r.Fx == nil {
				continue
			}
			tw, err = r.Fx.ResolveStatus(ctx, link)
		}
		if err == nil {
			if len(errs) > 0 {
				slog.InfoContext(ctx, fmt.Sprintf("推文 %s 使用 %s 解析失败%s，已改用 %s", link.StatusID, first, firstCause, provider), "status_id", link.StatusID, "provider", provider, "attempts", errs)
			}
			return tw, provider, nil
		}
		firstCause = logtext.Cause(err)
		errs = append(errs, fmt.Sprintf("%s: %s", provider, r.sanitize(err)))
	}
	return model.Tweet{}, "", fmt.Errorf("无法解析推文链接（%s）", strings.Join(errs, "；"))
}

func (r *Router) fxFetch(ctx context.Context, username string, opts FetchOptions) model.ScanResult {
	if r.Fx == nil {
		return model.ScanResult{SourceKey: model.NormalizeUsername(username), Status: model.FetchFailed, Err: errors.New("FxTwitter 客户端未初始化")}
	}
	return r.Fx.FetchTimeline(ctx, username, fxtwitter.TimelineOptions{
		Count:         opts.Count,
		MaxPages:      opts.MaxPages,
		FilterReposts: opts.FilterReposts,
		SkipPlainText: opts.SkipPlainText,
		MediaFilter:   opts.MediaFilter,
		StopAtIDs:     opts.StopAtIDs,
	})
}

func (r *Router) nitterFetchUser(ctx context.Context, username string, opts FetchOptions) model.ScanResult {
	if r.Nitter == nil {
		return model.ScanResult{SourceKey: model.NormalizeUsername(username), Status: model.FetchFailed, Err: errors.New("未配置自建 Nitter/Shitter 实例")}
	}
	return r.Nitter.FetchUser(ctx, username, toNitterOpts(opts))
}

func toNitterOpts(opts FetchOptions) nitter.Options {
	return nitter.Options{
		Count:         opts.Count,
		MaxPages:      opts.MaxPages,
		FilterReposts: opts.FilterReposts,
		SkipPlainText: opts.SkipPlainText,
		MediaFilter:   opts.MediaFilter,
		StopAtIDs:     opts.StopAtIDs,
	}
}

func (r *Router) sanitize(err error) string {
	if r.Sanitizer != nil {
		return r.Sanitizer.Error(err)
	}
	if err == nil {
		return ""
	}
	return err.Error()
}
