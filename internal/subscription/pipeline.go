package subscription

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/AlonaBot/AlonaBot/sdk/message"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/runenv"
)

// RunGroupCheck 按四阶段流水线执行单组检查：抓取 -> 候选与基线 -> 准备 -> 逐目标投递与水位推进。
func (s *Service) RunGroupCheck(ctx context.Context, snap runenv.View, group model.Group, opts CheckOptions) (report CheckReport, err error) {
	report = CheckReport{GroupName: group.DisplayName()}
	groupKey := group.Key()
	log := slog.With("group", report.GroupName, "group_id", groupKey, "reason", opts.Reason)
	sources := group.Sources()
	if len(sources) == 0 || len(group.PushTargets) == 0 {
		log.WarnContext(ctx, "缺少订阅源或推送目标，跳过分组检查", "sources", len(sources), "targets", len(group.PushTargets))
		report.NoUpdates = true
		return report, nil
	}

	// 同组任务串行执行，等待期间尊重 Core 取消及超时，进入后再核对暂停状态。
	gate := s.lockForGroup(groupKey)
	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
	case <-ctx.Done():
		return report, ctx.Err()
	}
	s.progressMu.RLock()
	defer s.progressMu.RUnlock()
	if err := ctx.Err(); err != nil {
		return report, err
	}
	// 排队期间配置可能已替换，避免向旧目标投递。
	if current := s.Runtime(); current.Router != snap.Router {
		return report, errors.New("检查排队期间配置已更新，请按最新配置重新检查")
	}
	paused, err := s.Store.IsPaused(ctx, groupKey)
	if err != nil {
		log.WarnContext(ctx, "读取分组暂停状态失败", "error", snap.SanitizeErr(err))
		return report, err
	}
	if paused {
		report.Paused = true
		log.DebugContext(ctx, "分组检查已跳过（当前处于暂停状态）")
		return report, nil
	}

	start := time.Now()
	log.InfoContext(ctx, "分组订阅检查开始", "sources", len(sources), "targets", len(group.PushTargets))
	defer func() {
		if cause := errors.Join(err, ctx.Err()); cause != nil {
			log.WarnContext(ctx, "分组订阅检查异常终止",
				"elapsed_ms", time.Since(start).Milliseconds(), "error", snap.SanitizeErr(cause))
			return
		}
		log.InfoContext(ctx, "分组订阅检查完成", "sources", len(sources),
			"initialized", report.Initialized, "rebuilt", report.Rebuilt,
			"new_tweets", report.NewTweets, "delivered", report.Delivered, "partial", report.Partial,
			"failed", report.Failed, "unknown", report.Unknown, "skipped", report.Skipped, "pending", report.Pending,
			"failed_sources", report.FailedSources, "elapsed_ms", time.Since(start).Milliseconds())
	}()

	if group.MediaMode == model.MediaModeAuthor && !snap.Media.SendImages && !snap.Media.SendVideos {
		group.MediaMode = model.MediaModeFull
		log.InfoContext(ctx, "图片与视频均关闭，保留作者的媒体模式回退到完整推文")
	}
	r := checkRun{service: s, view: snap, group: group, log: log, report: &report, scans: make(map[string]model.ScanResult)}
	if err := r.collect(ctx); err != nil {
		return report, err
	}
	if len(r.candidates) == 0 {
		report.NoUpdates = report.FailedSources == 0 && report.Rebuilt == 0
		if !opts.Manual && group.NotifyNoUpdates && report.NoUpdates {
			for _, target := range group.PushTargets {
				receipt, sendErr := s.Transport.Send(ctx, target, message.Text(fmt.Sprintf("分组「%s」本次检查无新推文。", group.DisplayName())))
				if sendErr != nil || receipt == nil || receipt.Status != message.SendAccepted {
					log.WarnContext(ctx, "无更新通知未确认送达", "target", target, "error", snap.SanitizeErr(sendErr))
				}
			}
		}
		return report, nil
	}

	report.NewTweets = len(r.candidates)

	defer r.cleanup()
	if err := r.prepare(ctx); err != nil {
		return report, err
	}
	if err := r.dispatch(ctx); err != nil {
		return report, err
	}
	if report.Paused {
		return report, nil
	}
	if err := r.advance(ctx); err != nil {
		return report, err
	}
	return report, nil
}

// checkRun 仅在一轮检查内使用，同一轮始终持有同一代配置和网络依赖。
type checkRun struct {
	service    *Service
	view       runenv.View
	group      model.Group
	log        *slog.Logger
	report     *CheckReport
	scans      map[string]model.ScanResult
	candidates []selectedCandidate
	prepared   []preparedItem
}

func (r *checkRun) skip(ctx context.Context, source, id, reason string) {
	r.log.DebugContext(ctx, "订阅推文已过滤", "source", source, "status_id", id, "filter", reason)
}

func (r *checkRun) mediaOnly() bool {
	return r.group.MediaMode == model.MediaModeAuthor || r.group.MediaMode == model.MediaModeOnly
}
