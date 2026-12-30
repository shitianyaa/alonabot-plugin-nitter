package subscription

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/AlonaBot/AlonaBot/sdk/message"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/config"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/delivery"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/media"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/render"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/store"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/translate"
)

// CheckOptions 控制单次分组检查的触发模式。
type CheckOptions struct {
	Manual bool
	Reason string
}

// CheckReport 汇总一轮分组检查的统计结果，用于 /推文检查 反馈与日志观测。
type CheckReport struct {
	GroupName     string
	SkippedBusy   bool
	Initialized   int
	Rebuilt       int
	NewTweets     int
	Delivered     int // 仅统计平台完整接受的条次。
	Partial       int
	Failed        int
	Unknown       int
	Skipped       int
	FailedSources int
	NoUpdates     bool
}

// FormatSummary 生成适合在聊天中展示的检查摘要。
func (r CheckReport) FormatSummary() string {
	if r.SkippedBusy {
		return fmt.Sprintf("分组「%s」正在检查中，已跳过重复触发。", r.GroupName)
	}
	var parts []string
	if r.Initialized > 0 {
		parts = append(parts, fmt.Sprintf("首次建基线 %d 个来源（不推历史）", r.Initialized))
	}
	if r.Rebuilt > 0 {
		parts = append(parts, fmt.Sprintf("重建基线 %d 个来源", r.Rebuilt))
	}
	if r.NewTweets > 0 {
		parts = append(parts, fmt.Sprintf("发现新推文 %d 条，成功投递 %d 条次", r.NewTweets, r.Delivered))
		if r.Partial > 0 {
			parts = append(parts, fmt.Sprintf("部分成功 %d 条次", r.Partial))
		}
		if r.Failed > 0 {
			parts = append(parts, fmt.Sprintf("投递失败 %d 条次", r.Failed))
		}
		if r.Unknown > 0 {
			parts = append(parts, fmt.Sprintf("投递结果未知 %d 条次", r.Unknown))
		}
		if r.Skipped > 0 {
			parts = append(parts, fmt.Sprintf("跳过投递 %d 条次", r.Skipped))
		}
	} else if r.Initialized == 0 && r.Rebuilt == 0 {
		parts = append(parts, "暂无新推文")
	}
	if r.FailedSources > 0 {
		parts = append(parts, fmt.Sprintf("%d 个来源抓取失败", r.FailedSources))
	}
	return fmt.Sprintf("分组「%s」检查完成：%s。", r.GroupName, strings.Join(parts, "，"))
}

type selectedCandidate struct {
	tweet        model.Tweet
	ownerSource  string
	otherSources []string // 跨源命中但由 ownerSource 负责投递的副来源
}

// RunGroupCheck 按四阶段流水线执行单组检查：抓取 -> 候选与基线 -> 准备 -> 逐目标投递与水位推进。
func (s *Service) RunGroupCheck(ctx context.Context, snap config.Snapshot, group model.Group, opts CheckOptions) (report CheckReport, err error) {
	report = CheckReport{GroupName: group.DisplayName()}
	groupKey := group.Key()
	log := slog.With("group", report.GroupName, "group_id", groupKey, "reason", opts.Reason)
	sources := group.Sources()
	if len(sources) == 0 || len(group.PushTargets) == 0 {
		log.WarnContext(ctx, "缺少订阅源或推送目标，跳过分组检查", "sources", len(sources), "targets", len(group.PushTargets))
		report.NoUpdates = true
		return report, nil
	}

	mu := s.lockForGroup(groupKey)
	if opts.Manual {
		mu.Lock()
	} else if !mu.TryLock() {
		log.DebugContext(ctx, "分组正在检查中，已跳过重复触发")
		report.SkippedBusy = true
		return report, nil
	}
	defer mu.Unlock()

	start := time.Now()
	log.InfoContext(ctx, "分组订阅检查开始", "sources", len(sources), "targets", len(group.PushTargets))
	defer func() {
		if cause := errors.Join(err, ctx.Err()); cause != nil {
			log.WarnContext(ctx, "分组订阅检查异常终止",
				"elapsed_ms", time.Since(start).Milliseconds(), "error", s.Runtime.SanitizeErr(cause))
			return
		}
		log.InfoContext(ctx, "分组订阅检查完成", "sources", len(sources),
			"initialized", report.Initialized, "rebuilt", report.Rebuilt,
			"new_tweets", report.NewTweets, "delivered", report.Delivered, "partial", report.Partial,
			"failed", report.Failed, "unknown", report.Unknown, "skipped", report.Skipped,
			"failed_sources", report.FailedSources, "elapsed_ms", time.Since(start).Milliseconds())
	}()

	skipTweet := func(source, id, reason string) {
		log.DebugContext(ctx, "订阅推文已过滤", "source", source, "status_id", id, "filter", reason)
	}

	// Stage 0: 读取各来源当前水位、seen 与恢复标记。
	watermarks := make(map[string]store.Watermark, len(sources))
	sourceStates := make(map[string]store.SourceState, len(sources))
	seenBySource := make(map[string]map[string]bool, len(sources))
	stopBySource := make(map[string]map[string]struct{}, len(sources))

	for _, srcKey := range sources {
		wm, err := s.Store.GetWatermark(ctx, groupKey, srcKey)
		if err != nil {
			return report, err
		}
		st, err := s.Store.GetSourceState(ctx, groupKey, srcKey)
		if err != nil {
			return report, err
		}
		seen, err := s.Store.LoadSeenSet(ctx, groupKey, srcKey)
		if err != nil {
			return report, err
		}
		watermarks[srcKey] = wm
		sourceStates[srcKey] = st
		seenBySource[srcKey] = seen
		if wm.Initialized && !st.PendingRecovery && len(wm.AnchorIDs) > 0 {
			set := make(map[string]struct{}, len(wm.AnchorIDs))
			for _, id := range wm.AnchorIDs {
				set[id] = struct{}{}
			}
			stopBySource[srcKey] = set
		}
	}

	// Stage 1: 抓取。
	fetchOpts := source.FetchOptions{
		Count:         max(group.MaxTweetsPerCheck, 20),
		MaxPages:      max(snap.Fetch.HTMLMaxPages, 2),
		FilterReposts: group.FilterReposts,
		SkipPlainText: group.FilterPlainText,
	}
	scans := s.fetchGroupSources(ctx, snap, group, sources, stopBySource, fetchOpts)

	// Stage 2: 基线建立 / 恢复 / 候选筛选 / 跨源唯一归属与每轮限额。
	var (
		allCandidates    []selectedCandidate
		byStatusID       = make(map[string]int)
		selectedBySource = make(map[string][]string)
		blockedWatermark = make(map[string]bool)
		pendingScans     = make(map[string]model.ScanResult)
	)

	for _, srcKey := range sources {
		scan := scans[srcKey]
		if scan.Status == model.FetchFailed {
			report.FailedSources++
			log.WarnContext(ctx, "订阅来源抓取失败", "source", srcKey, "attempts", scan.Attempts,
				"error", s.Runtime.SanitizeErr(scan.Err))
			continue
		}
		log.DebugContext(ctx, "订阅来源抓取完成", "source", srcKey, "status", scan.Status,
			"tweets", len(scan.Tweets), "scanned", len(scan.ScannedIDs), "attempts", scan.Attempts)
		wm := watermarks[srcKey]
		st := sourceStates[srcKey]

		// 首次建基线或恢复基线：只记水位与 seen(handled=0)，绝不推历史。
		if !wm.Initialized || st.PendingRecovery {
			if scan.Status == model.FetchEmpty && group.Type == model.GroupList && !wm.Initialized {
				// List 首轮真空时维持未初始化，待实际有帖后再建基线。
				continue
			}
			if err := s.Store.MarkSeen(ctx, groupKey, srcKey, scan.ScannedIDs, false); err != nil {
				return report, err
			}
			if err := s.Store.SaveWatermark(ctx, groupKey, srcKey, true, scan.TopAnchorIDs); err != nil {
				return report, err
			}
			log.DebugContext(ctx, "订阅来源已建立基线", "source", srcKey, "recovery", st.PendingRecovery, "scanned", len(scan.ScannedIDs))
			if st.PendingRecovery {
				report.Rebuilt++
			} else {
				report.Initialized++
			}
			continue
		}

		// 已有水位：过滤已见、已处理、敏感标记。
		seen := seenBySource[srcKey]
		var fresh []model.Tweet
		for _, tw := range scan.Tweets {
			if _, ok := seen[tw.ID]; ok {
				skipTweet(srcKey, tw.ID, "seen")
				continue
			}
			handled, err := s.Store.IsHandledInGroup(ctx, groupKey, tw.ID)
			if err != nil {
				return report, err
			}
			if handled {
				skipTweet(srcKey, tw.ID, "handled")
				_ = s.Store.MarkSeen(ctx, groupKey, srcKey, []string{tw.ID}, true)
				continue
			}
			if group.Type == model.GroupBlogger && group.FilterSensitive && tw.Sensitive {
				skipTweet(srcKey, tw.ID, "sensitive")
				_ = s.Store.MarkTweetState(ctx, groupKey, srcKey, tw.ID, "sensitive_filtered")
				_ = s.Store.MarkSeen(ctx, groupKey, srcKey, []string{tw.ID}, true)
				continue
			}
			fresh = append(fresh, tw)
		}

		pendingScans[srcKey] = scan
		if len(fresh) == 0 {
			// 无候选且扫描完整时直接推进水位。
			if scan.Complete && len(scan.TopAnchorIDs) > 0 {
				_ = s.Store.MarkSeen(ctx, groupKey, srcKey, scan.ScannedIDs, false)
				_ = s.Store.SaveWatermark(ctx, groupKey, srcKey, true, scan.TopAnchorIDs)
			}
			continue
		}

		model.SortTweetsNewestFirst(fresh)
		for _, tw := range fresh {
			if idx, dup := byStatusID[tw.ID]; dup {
				skipTweet(srcKey, tw.ID, "cross_source")
				allCandidates[idx].otherSources = append(allCandidates[idx].otherSources, srcKey)
				continue
			}
			cand := selectedCandidate{tweet: tw, ownerSource: srcKey}
			byStatusID[tw.ID] = len(allCandidates)
			allCandidates = append(allCandidates, cand)
		}
	}

	// 按组级每轮上限截断（超出名额的旧帖记 limit_skipped + handled=1，不留到下轮补发）。
	if group.MaxTweetsPerCheck > 0 && len(allCandidates) > group.MaxTweetsPerCheck {
		overflow := allCandidates[group.MaxTweetsPerCheck:]
		allCandidates = allCandidates[:group.MaxTweetsPerCheck]
		for _, c := range overflow {
			skipTweet(c.ownerSource, c.tweet.ID, "limit")
			_ = s.Store.MarkTweetState(ctx, groupKey, c.ownerSource, c.tweet.ID, "limit_skipped")
			_ = s.Store.MarkSeen(ctx, groupKey, c.ownerSource, []string{c.tweet.ID}, true)
			for _, other := range c.otherSources {
				_ = s.Store.MarkSeen(ctx, groupKey, other, []string{c.tweet.ID}, true)
			}
		}
	}

	if len(allCandidates) == 0 {
		report.NoUpdates = true
		if group.NotifyNoUpdates && report.Initialized == 0 && report.Rebuilt == 0 {
			for _, target := range group.PushTargets {
				_, _ = s.Transport.Send(ctx, target, message.Text(fmt.Sprintf("分组「%s」本次检查无新推文。", group.DisplayName())))
			}
		}
		return report, nil
	}

	report.NewTweets = len(allCandidates)
	for _, c := range allCandidates {
		selectedBySource[c.ownerSource] = append(selectedBySource[c.ownerSource], c.tweet.ID)
	}

	// Stage 3: 准备（翻译 + 媒体下载，单轮临时文件统一 defer 清理）。
	if group.TranslateEnabled && group.MediaMode == model.MediaModeFull {
		tweets := make([]model.Tweet, len(allCandidates))
		for i := range allCandidates {
			tweets[i] = allCandidates[i].tweet
		}
		translate.Enrich(ctx, s.Translator, tweets, translate.Options{
			Model:        snap.Translation.Model,
			Prompt:       snap.Translation.Prompt,
			BatchEnabled: snap.Translation.BatchEnabled,
			BatchSize:    snap.Translation.BatchSize,
		})
		for i := range allCandidates {
			allCandidates[i].tweet = tweets[i]
		}
	}

	type preparedItem struct {
		cand     selectedCandidate
		item     delivery.Item
		cleanup  func()
		ready    bool
		skipOnly bool
	}

	dl := s.Runtime.Downloader()
	prepared := make([]preparedItem, 0, len(allCandidates))
	defer func() {
		for _, p := range prepared {
			if p.cleanup != nil {
				p.cleanup()
			}
		}
	}()

	for _, cand := range allCandidates {
		if ctx.Err() != nil {
			blockedWatermark[cand.ownerSource] = true
			break
		}
		var files []delivery.MediaFile
		var cleanup func()
		var dlErr error
		if snap.Media.SendImages || snap.Media.SendVideos {
			var downloaded []media.Downloaded
			downloaded, cleanup, dlErr = dl.PrepareTweet(ctx, cand.tweet, media.PrepareOptions{
				SendImages:       snap.Media.SendImages,
				SendVideos:       snap.Media.SendVideos,
				Quality:          snap.Media.Quality,
				MaxDurationSec:   snap.Media.MaxVideoDurationSecond,
				MaxSizeBytes:     snap.Media.MaxSizeBytes,
				MaxMediaPerTweet: snap.Media.MaxMediaPerTweet,
				TempDir:          s.Runtime.TempDir(),
			})
			for _, f := range downloaded {
				files = append(files, delivery.MediaFile{Kind: f.Kind, Path: f.Path, MIME: f.MIME})
			}
		}

		// 仅媒体模式且未能获得任何媒体：区分策略跳过与可重试失败（3 次耗尽进 prepare_exhausted）。
		if group.MediaMode == model.MediaModeOnly && len(files) == 0 {
			if cleanup != nil {
				cleanup()
			}
			if dlErr != nil {
				attempts, _ := s.Store.IncrementPrepareAttempt(ctx, groupKey, cand.ownerSource, cand.tweet.ID)
				if attempts >= store.MaxPrepareAttempt {
					log.WarnContext(ctx, "纯媒体推文准备连续失败已耗尽重试次数", "source", cand.ownerSource, "status_id", cand.tweet.ID,
						"attempts", attempts, "error", s.Runtime.SanitizeErr(dlErr))
					for _, target := range group.PushTargets {
						_ = s.Store.RecordPushHistory(ctx, store.DeliveryRecord{
							GroupKey:       groupKey,
							SourceKey:      cand.ownerSource,
							StatusID:       cand.tweet.ID,
							StatusURL:      cand.tweet.URL,
							TargetSID:      target,
							DeliveryStatus: model.DeliveryFailed,
							DeliveryError:  "prepare_exhausted: " + s.Runtime.SanitizeErr(dlErr),
						})
					}
					_ = s.Store.MarkSeen(ctx, groupKey, cand.ownerSource, []string{cand.tweet.ID}, true)
				} else {
					log.WarnContext(ctx, "订阅媒体准备失败，下轮重试", "source", cand.ownerSource,
						"status_id", cand.tweet.ID, "attempts", attempts, "error", s.Runtime.SanitizeErr(dlErr))
					// 第 1、2 次准备失败不写 handled seen，并阻止推进该来源水位以便下轮重试。
					blockedWatermark[cand.ownerSource] = true
				}
				continue
			}
			skipTweet(cand.ownerSource, cand.tweet.ID, "media_policy")
			_ = s.Store.MarkTweetState(ctx, groupKey, cand.ownerSource, cand.tweet.ID, "media_policy_skipped")
			_ = s.Store.MarkSeen(ctx, groupKey, cand.ownerSource, []string{cand.tweet.ID}, true)
			continue
		}

		if dlErr != nil {
			log.WarnContext(ctx, "订阅媒体下载失败，继续投递文本", "status_id", cand.tweet.ID, "error", s.Runtime.SanitizeErr(dlErr))
		}
		rendered := render.FormatTweet(cand.tweet, render.Options{
			MediaMode:                  group.MediaMode,
			OmitStatusURL:              group.OmitStatusURL,
			HideOriginalWhenTranslated: group.HideOriginalWhenTranslated,
			HideSensitiveQuote:         group.FilterSensitive,
		})
		prepared = append(prepared, preparedItem{
			cand:    cand,
			item:    delivery.Item{Rendered: rendered, Files: files},
			cleanup: cleanup,
			ready:   true,
		})
	}

	// Stage 4: 多目标共用媒体先预上传一次复用 MediaRef，再逐目标投递（prepared -> sending -> terminal）+ 跨源补写 + 水位推进。
	if len(group.PushTargets) > 1 && len(prepared) > 0 {
		batch := make([]delivery.Item, len(prepared))
		for i, p := range prepared {
			batch[i] = p.item
		}
		batch = delivery.PreuploadItems(ctx, s.Transport, batch)
		for i := range prepared {
			prepared[i].item = batch[i]
		}
	}

	// 预先加载本组全部目标的黑名单。
	blacklists := make(map[string]map[string]struct{}, len(group.PushTargets))
	for _, target := range group.PushTargets {
		bl, err := s.Store.BlacklistSet(ctx, target)
		if err == nil {
			blacklists[target] = bl
		}
	}

	// 逐目标按推文顺序投递（同一目标可享受 OneBot 合并转发或 Telegram 相册）。
	completedTargets := make(map[string]map[string]bool, len(prepared))
	for _, p := range prepared {
		term, _ := s.Store.LoadTerminalTargets(ctx, groupKey, p.cand.tweet.ID)
		m := make(map[string]bool, len(group.PushTargets))
		for sid := range term {
			m[sid] = true
		}
		completedTargets[p.cand.tweet.ID] = m
	}

	for ti, target := range group.PushTargets {
		if ctx.Err() != nil {
			break
		}
		if ti > 0 && snap.Delivery.SendTargetInterval > 0 {
			select {
			case <-time.After(snap.Delivery.SendTargetInterval):
			case <-ctx.Done():
				break
			}
		}

		bl := blacklists[target]
		var toSend []delivery.Item
		var toSendIdx []int

		for pi, p := range prepared {
			id := p.cand.tweet.ID
			if completedTargets[id][target] {
				log.DebugContext(ctx, "目标已有投递终态，跳过重复发送", "target", target, "status_id", id)
				continue
			}
			// 目标作者黑名单命中：仅标记该目标为 skipped，不影响其他目标。
			if _, blocked := bl[p.cand.tweet.EffectiveAuthor()]; blocked {
				report.Skipped++
				log.DebugContext(ctx, "命中目标作者黑名单，跳过投递", "target", target, "status_id", id)
				_ = s.Store.SetDeliveryState(ctx, groupKey, id, target, string(model.DeliverySkipped), "", "target_blacklist")
				completedTargets[id][target] = true
				continue
			}
			_ = s.Store.SetDeliveryState(ctx, groupKey, id, target, "prepared", "", "")
			toSend = append(toSend, p.item)
			toSendIdx = append(toSendIdx, pi)
		}
		if len(toSend) == 0 {
			continue
		}

		// 实际提交前把本目标批次置为 sending。
		for _, pi := range toSendIdx {
			id := prepared[pi].cand.tweet.ID
			_ = s.Store.SetDeliveryState(ctx, groupKey, id, target, "sending", "", "")
		}

		outcomes := s.Delivery.Deliver(ctx, s.Transport, target, toSend, delivery.Options{
			MergeThreshold:             snap.Delivery.MergeTweetThreshold,
			ForwardRejectPlainFallback: snap.Delivery.ForwardRejectPlainFallback,
			AllowForwardDirectFallback: false,
		})

		for k, out := range outcomes {
			p := prepared[toSendIdx[k]]
			id := p.cand.tweet.ID
			errText := s.Runtime.SanitizeErr(out.Err)
			_ = s.Store.SetDeliveryState(ctx, groupKey, id, target, string(out.Status), out.MessageRef, errText)
			_ = s.Store.RecordPushHistory(ctx, store.DeliveryRecord{
				GroupKey:       groupKey,
				SourceKey:      p.cand.ownerSource,
				StatusID:       id,
				StatusURL:      p.cand.tweet.URL,
				TargetSID:      target,
				DeliveryStatus: out.Status,
				DeliveryError:  errText,
			})
			switch out.Status {
			case model.DeliveryAccepted:
				report.Delivered++
			case model.DeliveryPartial:
				report.Partial++
			case model.DeliveryRejected, model.DeliveryFailed:
				report.Failed++
			case model.DeliveryUnknown:
				report.Unknown++
			case model.DeliverySkipped:
				report.Skipped++
			default:
				continue
			}
			// 结果未知也属于自动投递终态，避免重复发送。
			completedTargets[id][target] = true
			if out.Status == model.DeliveryAccepted || out.Status == model.DeliverySkipped {
				log.DebugContext(ctx, "订阅推文投递结果", "target", target, "status_id", id, "status", out.Status)
			} else {
				log.WarnContext(ctx, "订阅推文未完整送达", "target", target, "status_id", id, "status", out.Status, "error", errText)
			}
		}
	}

	// 检查每条推文是否全部目标均已终态，若是则写 handled seen 并跨源补写。
	for _, p := range prepared {
		id := p.cand.tweet.ID
		allDone := true
		for _, target := range group.PushTargets {
			if !completedTargets[id][target] {
				allDone = false
				break
			}
		}
		if !allDone {
			blockedWatermark[p.cand.ownerSource] = true
			continue
		}
		_ = s.Store.MarkTweetState(ctx, groupKey, p.cand.ownerSource, id, "handled")
		_ = s.Store.MarkSeen(ctx, groupKey, p.cand.ownerSource, []string{id}, true)
		for _, other := range p.cand.otherSources {
			_ = s.Store.MarkSeen(ctx, groupKey, other, []string{id}, true)
		}
	}

	// 水位推进前核对入选 ID 全部已落盘 seen 且无阻塞项。
	for srcKey, scan := range pendingScans {
		if blockedWatermark[srcKey] || len(scan.TopAnchorIDs) == 0 {
			continue
		}
		if !scan.Complete && group.Type != model.GroupList {
			continue
		}
		seenNow, err := s.Store.LoadSeenSet(ctx, groupKey, srcKey)
		if err != nil {
			continue
		}
		allConfirmed := true
		for _, id := range selectedBySource[srcKey] {
			if _, ok := seenNow[id]; !ok {
				allConfirmed = false
				break
			}
		}
		if allConfirmed {
			_ = s.Store.MarkSeen(ctx, groupKey, srcKey, scan.ScannedIDs, false)
			_ = s.Store.SaveWatermark(ctx, groupKey, srcKey, true, scan.TopAnchorIDs)
		}
	}

	return report, nil
}

func (s *Service) fetchGroupSources(
	ctx context.Context,
	snap config.Snapshot,
	group model.Group,
	sources []string,
	stopBySource map[string]map[string]struct{},
	opts source.FetchOptions,
) map[string]model.ScanResult {
	router := s.Runtime.Router()
	if group.Type == model.GroupBlogger {
		return router.FetchBloggersBatch(ctx, sources, stopBySource, opts)
	}
	// List 分组按来源串行检查。
	results := make(map[string]model.ScanResult, len(sources))
	for i, srcKey := range sources {
		if ctx.Err() != nil {
			results[srcKey] = model.ScanResult{SourceKey: srcKey, Status: model.FetchFailed, Err: ctx.Err()}
			continue
		}
		if i > 0 && snap.Delivery.SendUserInterval > 0 {
			select {
			case <-time.After(snap.Delivery.SendUserInterval):
			case <-ctx.Done():
				results[srcKey] = model.ScanResult{SourceKey: srcKey, Status: model.FetchFailed, Err: ctx.Err()}
				continue
			}
		}
		listID := strings.TrimPrefix(srcKey, "list:")
		srcOpts := opts
		srcOpts.StopAtIDs = stopBySource[srcKey]
		results[srcKey] = router.FetchList(ctx, listID, srcOpts)
	}
	return results
}
