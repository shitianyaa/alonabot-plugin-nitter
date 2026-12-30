package subscription

import (
	"context"
	"slices"
	"time"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
)

// 超过两轮且至少中断一天才重建基线。每日定点按最长间隔（含跨日）计算。
func recoveryThreshold(group model.Group) time.Duration {
	period := group.CheckIntervalMinutes
	var slots []int
	for _, raw := range group.DailyCheckTimes {
		if h, m, _, ok := model.ParseDailyTime(raw); ok {
			slots = append(slots, h*60+m)
		}
	}
	if len(slots) > 0 {
		slices.Sort(slots)
		gap := 1440 + slots[0] - slots[len(slots)-1]
		for i := 1; i < len(slots); i++ {
			gap = max(gap, slots[i]-slots[i-1])
		}
		if period == 0 || gap < period {
			period = gap
		}
	}
	return max(24*time.Hour, 2*time.Duration(period)*time.Minute)
}

// advance 要求同一条推文的每个来源均有处理记录，准备失败或未尝试时保留旧水位。
func (r *checkRun) advance(ctx context.Context) error {
	s, groupKey, report := r.service, r.group.Key(), r.report
	selectedBySource := make(map[string][]string)
	for _, c := range r.candidates {
		selectedBySource[c.ownerSource] = append(selectedBySource[c.ownerSource], c.tweet.ID)
		for _, other := range c.otherSources {
			selectedBySource[other] = append(selectedBySource[other], c.tweet.ID)
		}
	}
	// 水位推进前核对入选 ID 全部已落盘 seen 且无阻塞项。
	for srcKey, scan := range r.scans {
		if len(scan.TopAnchorIDs) == 0 {
			continue
		}
		seenNow, err := s.Store.LoadSeenSet(ctx, groupKey, srcKey)
		if err != nil {
			return err
		}
		allConfirmed := true
		for _, id := range selectedBySource[srcKey] {
			if !seenNow[id] {
				allConfirmed = false
				break
			}
		}
		if allConfirmed {
			if err := s.Store.MarkSeen(ctx, groupKey, srcKey, scan.ScannedIDs, false); err != nil {
				return err
			}
			if err := s.Store.SaveWatermark(ctx, groupKey, srcKey, true, scan.TopAnchorIDs); err != nil {
				return err
			}
			if !scan.Complete {
				report.Rebuilt++
			}
		}
	}

	return nil
}

// finish 统一登记每条推文的处理结果，包括该推文出现过的所有来源。
func (r *checkRun) finish(ctx context.Context, c selectedCandidate, state string) error {
	st, key, id := r.service.Store, r.group.Key(), c.tweet.ID
	if err := st.MarkTweetState(ctx, key, c.ownerSource, id, state); err != nil {
		return err
	}
	for _, source := range append([]string{c.ownerSource}, c.otherSources...) {
		if err := st.MarkSeen(ctx, key, source, []string{id}, true); err != nil {
			return err
		}
	}
	return nil
}
