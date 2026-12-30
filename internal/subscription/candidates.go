package subscription

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/logtext"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/runenv"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/store"
)

type selectedCandidate struct {
	tweet        model.Tweet
	ownerSource  string
	otherSources []string // 跨源命中但由 ownerSource 负责投递的副来源
}

type sourceProgress struct {
	watermark store.Watermark
	recovery  bool
	seen      map[string]bool
}

func (r *checkRun) scan(ctx context.Context, progress map[string]sourceProgress) (map[string]model.ScanResult, error) {
	s, group, snap := r.service, r.group, r.view
	groupKey, sources := group.Key(), group.Sources()
	stopBySource := make(map[string]map[string]struct{}, len(sources))

	staleBefore := time.Now().Add(-recoveryThreshold(group)).Unix()
	for _, srcKey := range sources {
		wm, err := s.Store.GetWatermark(ctx, groupKey, srcKey)
		if err != nil {
			return nil, err
		}
		st, err := s.Store.GetSourceState(ctx, groupKey, srcKey)
		if err != nil {
			return nil, err
		}
		seen, err := s.Store.LoadSeenSet(ctx, groupKey, srcKey)
		if err != nil {
			return nil, err
		}

		if st.LastSuccess > 0 && st.LastSuccess < staleBefore {
			st.PendingRecovery = true
		}
		progress[srcKey] = sourceProgress{watermark: wm, recovery: st.PendingRecovery, seen: seen}
		if wm.Initialized && !st.PendingRecovery && len(wm.AnchorIDs) > 0 {
			set := make(map[string]struct{}, len(wm.AnchorIDs))
			for _, id := range wm.AnchorIDs {
				set[id] = struct{}{}
			}
			stopBySource[srcKey] = set
		}
	}

	fetchOpts := source.FetchOptions{
		Count:         20,
		MaxPages:      source.BloggerPages,
		FilterReposts: group.FilterReposts,
		SkipPlainText: group.FilterPlainText || r.mediaOnly(),
	}
	if group.Type == model.GroupList {
		fetchOpts.MaxPages = source.ListPages
	}
	scans := s.fetchGroupSources(ctx, snap, group, sources, stopBySource, fetchOpts)
	return scans, ctx.Err()
}

func (r *checkRun) collect(ctx context.Context) error {
	s, group, snap, report, log := r.service, r.group, r.view, r.report, r.log
	groupKey, sources := group.Key(), group.Sources()
	progress := make(map[string]sourceProgress, len(sources))
	scans, err := r.scan(ctx, progress)
	if err != nil {
		return err
	}
	// Stage 2: 基线建立 / 恢复 / 候选筛选 / 跨源唯一归属与每轮限额。
	var (
		allCandidates []selectedCandidate
		byStatusID    = make(map[string]int)
	)

	for _, srcKey := range sources {
		scan := scans[srcKey]
		if scan.Status == model.FetchFailed {
			report.FailedSources++
			log.WarnContext(ctx, logtext.Prefix(ctx)+"来源 "+srcKey+" 抓取失败"+logtext.Cause(scan.Err), "source", srcKey, "attempts", scan.Attempts,
				"error", snap.SanitizeErr(scan.Err))
			continue
		}
		log.DebugContext(ctx, logtext.Prefix(ctx)+"来源 "+srcKey+" 抓取完成", "source", srcKey, "status", scan.Status,
			"tweets", len(scan.Tweets), "scanned", len(scan.ScannedIDs), "attempts", scan.Attempts)
		state := progress[srcKey]
		wm := state.watermark

		// 首次建基线或恢复基线：只记水位与 seen(handled=0)，绝不推历史。
		if !wm.Initialized || state.recovery {
			if scan.Status == model.FetchEmpty && group.Type == model.GroupList && !wm.Initialized {
				// List 首轮真空时维持未初始化，待实际有帖后再建基线。
				report.WaitingBaseline++
				continue
			}
			if err := s.Store.MarkSeen(ctx, groupKey, srcKey, scan.ScannedIDs, false); err != nil {
				return err
			}
			if err := s.Store.SaveWatermark(ctx, groupKey, srcKey, true, scan.TopAnchorIDs); err != nil {
				return err
			}
			log.DebugContext(ctx, logtext.Prefix(ctx)+"来源 "+srcKey+" 已建立基线", "source", srcKey, "recovery", state.recovery, "scanned", len(scan.ScannedIDs))
			if state.recovery {
				report.Rebuilt++
			} else {
				report.Initialized++
			}
			continue
		}

		if !scan.Complete {
			if group.Type != model.GroupList || len(wm.AnchorIDs) == 0 || len(scan.TopAnchorIDs) == 0 {
				report.FailedSources++
				log.WarnContext(ctx, logtext.Prefix(ctx)+"来源 "+srcKey+" 扫描不完整，保留旧水位", "source", srcKey)
				continue
			}
			if group.MaxTweetsPerCheck > 0 {
				log.WarnContext(ctx, logtext.Prefix(ctx)+"来源 "+srcKey+" 扫描不完整，按每轮上限处理后重建基线", "source", srcKey)
			}
			if group.MaxTweetsPerCheck == 0 {
				if err := s.Store.MarkSeen(ctx, groupKey, srcKey, scan.TopAnchorIDs, false); err != nil {
					return err
				}
				if err := s.Store.SaveWatermark(ctx, groupKey, srcKey, true, scan.TopAnchorIDs); err != nil {
					return err
				}
				report.Rebuilt++
				log.WarnContext(ctx, logtext.Prefix(ctx)+"来源 "+srcKey+" 扫描不完整，已重建基线并跳过积压", "source", srcKey)
				continue
			}
		}

		// 已有水位：过滤已见、已处理、敏感标记。
		seen := state.seen
		var fresh []model.Tweet
		for _, tw := range scan.Tweets {
			if _, ok := seen[tw.ID]; ok {
				r.skip(ctx, srcKey, tw.ID, "seen")
				continue
			}
			handled, err := s.Store.IsHandledInGroup(ctx, groupKey, tw.ID)
			if err != nil {
				return err
			}
			if handled {
				r.skip(ctx, srcKey, tw.ID, "handled")
				if err := s.Store.MarkSeen(ctx, groupKey, srcKey, []string{tw.ID}, true); err != nil {
					return err
				}
				continue
			}
			if group.Type == model.GroupBlogger && group.FilterSensitive && tw.Sensitive {
				r.skip(ctx, srcKey, tw.ID, "sensitive")
				if err := s.Store.MarkTweetState(ctx, groupKey, srcKey, tw.ID, "sensitive_filtered"); err != nil {
					return err
				}
				if err := s.Store.MarkSeen(ctx, groupKey, srcKey, []string{tw.ID}, true); err != nil {
					return err
				}
				continue
			}
			fresh = append(fresh, tw)
		}

		if len(fresh) == 0 {
			// 无候选时直接推进水位，避免后续重复写入。
			anchors := scan.TopAnchorIDs
			if len(anchors) == 0 {
				anchors = wm.AnchorIDs
			}
			if err := s.Store.MarkSeen(ctx, groupKey, srcKey, scan.ScannedIDs, false); err != nil {
				return err
			}
			if err := s.Store.SaveWatermark(ctx, groupKey, srcKey, true, anchors); err != nil {
				return err
			}
			if !scan.Complete {
				report.Rebuilt++
			}
			continue
		}

		r.scans[srcKey] = scan
		for _, tw := range fresh {
			if idx, dup := byStatusID[tw.ID]; dup {
				r.skip(ctx, srcKey, tw.ID, "cross_source")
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
		slices.SortStableFunc(allCandidates, func(a, b selectedCandidate) int {
			return model.CompareStatusID(b.tweet.ID, a.tweet.ID)
		})
		overflow := allCandidates[group.MaxTweetsPerCheck:]
		report.LimitSkipped = len(overflow)
		allCandidates = allCandidates[:group.MaxTweetsPerCheck]
		for _, c := range overflow {
			r.skip(ctx, c.ownerSource, c.tweet.ID, "limit")
			if err := r.finish(ctx, c, "limit_skipped"); err != nil {
				return err
			}
		}
	}
	r.candidates = allCandidates
	return nil
}
func (s *Service) fetchGroupSources(
	ctx context.Context,
	snap runenv.View,
	group model.Group,
	sources []string,
	stopBySource map[string]map[string]struct{},
	opts source.FetchOptions,
) map[string]model.ScanResult {
	router := snap.Router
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
		if len(srcOpts.StopAtIDs) == 0 {
			srcOpts.MaxPages = source.BaselinePages
		}
		results[srcKey] = router.FetchList(ctx, listID, srcOpts)
	}
	return results
}
