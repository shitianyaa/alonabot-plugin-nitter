// Package subscription 负责博主与 List 订阅分组的四阶段调度检查、任务同步与运维管理。
package subscription

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AlonaBot/AlonaBot/sdk"
	"github.com/AlonaBot/AlonaBot/sdk/message"
	"github.com/AlonaBot/AlonaBot/sdk/task"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/delivery"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/logtext"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/runenv"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/store"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/translate"
)

// CheckTaskArgs 是注册到 AlonaBot sdk/task 的持久化调度参数（必须包级命名结构体）。
type CheckTaskArgs struct {
	GroupKey string `json:"group_key"`
	Reason   string `json:"reason"`
	Minutes  int    `json:"minutes,omitempty"`
}

var checkGroupTask = task.New[CheckTaskArgs]("nitter_group_check")

// Service 协调分组检查、动态任务同步与订阅运维操作。
type Service struct {
	Plugin     *sdk.Plugin
	Runtime    func() runenv.View
	Store      store.DB
	Delivery   *delivery.Service
	Translator translate.Generator
	Transport  delivery.Transport

	progressMu sync.RWMutex
	syncMu     sync.Mutex
	lockMu     sync.Mutex
	groupLocks map[string]chan struct{}
}

// NewService 创建订阅调度服务实例。
func NewService(p *sdk.Plugin, rt func() runenv.View, st store.DB, del *delivery.Service, tr translate.Generator) *Service {
	return &Service{
		Plugin:     p,
		Runtime:    rt,
		Store:      st,
		Delivery:   del,
		Translator: tr,
		Transport:  delivery.SDKTransport{},
		groupLocks: make(map[string]chan struct{}),
	}
}

// RegisterTask 向插件注册动态分组定时检查任务处理器。
func (s *Service) RegisterTask(p *sdk.Plugin) {
	p.OnTask(checkGroupTask).Handle(func(c *sdk.TaskContext, args CheckTaskArgs) error {
		snap := s.Runtime()
		group, ok := findGroupByKey(snap.Groups, args.GroupKey)
		if !ok || !group.Enabled {
			slog.DebugContext(c, "分组不存在或已停用，跳过定时检查", "group_id", args.GroupKey, "reason", args.Reason)
			return nil
		}
		payload, ok := c.Event().Payload.(*message.ScheduledPayload)
		if !ok {
			return fmt.Errorf("订阅任务缺少调度时间")
		}
		if !dueAt(group, args, payload.ScheduledAt) {
			return nil
		}
		_, err := s.RunGroupCheck(c, snap, group, CheckOptions{
			Manual: false,
			Reason: args.Reason, ScheduledAt: payload.ScheduledAt,
		})
		return err
	})
}

// 原版按 Unix 分钟分槽。cron 先筛掉不可能命中的分钟，再按计划时间核对跨小时、跨日的非整除周期。
func intervalCron(minutes int) string {
	gcd := func(a, b int) int {
		for b != 0 {
			a, b = b, a%b
		}
		return a
	}
	if minutes%60 == 0 {
		if minutes == 1440 {
			return "0 0 * * *"
		}
		return fmt.Sprintf("0 */%d * * *", gcd(minutes/60, 24))
	}
	return fmt.Sprintf("*/%d * * * *", gcd(minutes, 60))
}

func dueAt(g model.Group, args CheckTaskArgs, at time.Time) bool {
	minutes := g.CheckIntervalMinutes
	intervalDue := minutes > 0 && at.Unix()/60%int64(minutes) == 0
	if args.Reason == "interval" {
		return intervalDue && args.Minutes == minutes
	}
	// 同一时间槽命中两个计划时由间隔任务负责，避免重复检查与无更新通知。
	daily := strings.TrimPrefix(args.Reason, "daily:")
	return !intervalDue && slices.Contains(g.DailyCheckTimes, daily)
}

// SyncTasks 将当前配置中的启用分组同步到 AlonaBot sdk/task（间隔 + 每日定点），并清理失效任务。
func (s *Service) SyncTasks(ctx context.Context) error {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	groups := s.Runtime().Groups
	desired := make(map[string]task.Instance[CheckTaskArgs])
	enabledGroups := 0
	for _, g := range groups {
		if !g.Enabled {
			continue
		}
		enabledGroups++
		if len(g.Sources()) == 0 || len(g.PushTargets) == 0 {
			slog.WarnContext(ctx, fmt.Sprintf("%s有 %d 个来源、%d 个目标，无法启用定时检查", logtext.Group(g.DisplayName()), len(g.Sources()), len(g.PushTargets)),
				"group", g.DisplayName(), "sources", len(g.Sources()), "targets", len(g.PushTargets))
			continue
		}
		scheduledForGroup := 0
		gKey := g.Key()
		if g.CheckIntervalMinutes > 0 {
			key := taskKey(gKey, "interval")
			desired[key] = task.Instance[CheckTaskArgs]{
				Args: CheckTaskArgs{GroupKey: gKey, Reason: "interval", Minutes: g.CheckIntervalMinutes},
				Cron: intervalCron(g.CheckIntervalMinutes), Timezone: "UTC",
			}
			scheduledForGroup++
		}
		for _, dt := range g.DailyCheckTimes {
			hour, minute, norm, ok := model.ParseDailyTime(dt)
			if !ok {
				continue
			}
			key := taskKey(gKey, "daily_"+strings.ReplaceAll(norm, ":", ""))
			expr := fmt.Sprintf("%d %d * * *", minute, hour)
			desired[key] = task.Instance[CheckTaskArgs]{
				Args: CheckTaskArgs{GroupKey: gKey, Reason: "daily:" + norm},
				Cron: expr, Timezone: "Asia/Shanghai",
			}
			scheduledForGroup++
		}
		if scheduledForGroup == 0 {
			slog.WarnContext(ctx, logtext.Group(g.DisplayName())+"未配置定时计划，仅支持手动检查",
				"group", g.DisplayName())
		}
	}

	existing, err := checkGroupTask.List(ctx)
	if err != nil {
		return err
	}
	var syncErrors []error
	changed := make(map[string]bool)
	added, updated, unchanged := 0, 0, 0
	cancelled, scheduled, total := 0, 0, len(desired)
	for _, inst := range existing {
		if want, keep := desired[inst.Key]; keep {
			if inst.Args == want.Args && inst.Cron == want.Cron && inst.Timezone == want.Timezone {
				delete(desired, inst.Key)
				scheduled++
				unchanged++
			} else {
				changed[inst.Key] = true
			}
		} else {
			if cancelErr := checkGroupTask.Cancel(ctx, inst.Key); cancelErr != nil {
				syncErrors = append(syncErrors, fmt.Errorf("取消任务 %s: %w", inst.Key, cancelErr))
			} else {
				cancelled++
			}
		}
	}
	for key, plan := range desired {
		if _, err := checkGroupTask.Cron(ctx, plan.Cron, plan.Args, task.Key(key), task.Timezone(plan.Timezone)); err != nil {
			syncErrors = append(syncErrors, fmt.Errorf("注册任务 %s: %w", key, err))
		} else {
			scheduled++
			if changed[key] {
				updated++
			} else {
				added++
			}
		}
	}
	summary := fmt.Sprintf("定时任务同步完成，启用 %d 个分组，生效 %d 个任务", enabledGroups, scheduled)
	if added+updated+cancelled > 0 {
		summary += fmt.Sprintf("（新增 %d，修改 %d，取消 %d）", added, updated, cancelled)
	}
	write := slog.InfoContext
	if len(syncErrors) > 0 {
		write = slog.WarnContext
		summary += fmt.Sprintf("，%d 项同步失败", len(syncErrors))
	}
	write(ctx, summary, "added", added, "updated", updated, "unchanged", unchanged, "sync_failures", len(syncErrors),
		"enabled_groups", enabledGroups, "scheduled_tasks", scheduled, "cancelled_tasks", cancelled,
		"registration_failures", total-scheduled)
	if scheduled > 0 {
		s.logSchedule(ctx, groups)
	}
	return errors.Join(syncErrors...)
}

// 仅在任务同步后查询一次，以 Core 返回的调度时间为准。
func (s *Service) logSchedule(ctx context.Context, groups []model.Group) {
	instances, err := checkGroupTask.List(ctx)
	if err != nil {
		slog.WarnContext(ctx, "读取订阅任务下次执行时间失败", "error", s.Runtime().SanitizeErr(err))
		return
	}
	for _, inst := range instances {
		group, ok := findGroupByKey(groups, inst.Args.GroupKey)
		if !ok || !group.Enabled {
			continue
		}
		label := logtext.Group(group.DisplayName()) + "每日定点检查"
		if inst.Args.Minutes > 0 {
			label = fmt.Sprintf("%s每 %d 分钟检查", logtext.Group(group.DisplayName()), inst.Args.Minutes)
		}
		log := slog.With("group", group.DisplayName(), "group_id", group.Key(), "reason", inst.Args.Reason, "key", inst.Key)
		if inst.NextAt == nil {
			log.InfoContext(ctx, label+"，Core 暂未提供下次时间")
			continue
		}
		next := *inst.NextAt
		if n := int64(inst.Args.Minutes); n > 0 {
			m := next.Unix() / 60
			next = time.Unix(((m+n-1)/n)*n*60, 0)
		}
		next = next.In(beijing)
		log.InfoContext(ctx, label+"，下次 "+scheduleText(next), "next_at", next.Format(time.RFC3339), "interval_minutes", inst.Args.Minutes)
	}
}

func (s *Service) lockForGroup(groupKey string) chan struct{} {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	if mu, ok := s.groupLocks[groupKey]; ok {
		return mu
	}
	mu := make(chan struct{}, 1)
	s.groupLocks[groupKey] = mu
	return mu
}

func taskKey(groupKey, suffix string) string {
	sum := sha256.Sum256([]byte(groupKey))
	return "nitter_" + hex.EncodeToString(sum[:8]) + "_" + suffix
}

func findGroupByKey(groups []model.Group, key string) (model.Group, bool) {
	for _, g := range groups {
		if g.Key() == key {
			return g, true
		}
	}
	return model.Group{}, false
}

var beijing = time.FixedZone("UTC+8", 8*60*60)

func scheduleText(t time.Time) string {
	return t.In(beijing).Format("01-02 15:04") + "（北京时间）"
}

// nextCheck 根据本轮计划估算下次检查，不为日志额外查询 Core。
func nextCheck(g model.Group, after time.Time) time.Time {
	var next time.Time
	if n := int64(g.CheckIntervalMinutes) * 60; n > 0 {
		next = time.Unix((after.Unix()/n+1)*n, 0)
	}
	local := after.In(beijing)
	for _, raw := range g.DailyCheckTimes {
		h, m, _, ok := model.ParseDailyTime(raw)
		if !ok {
			continue
		}
		t := time.Date(local.Year(), local.Month(), local.Day(), h, m, 0, 0, beijing)
		if !t.After(local) {
			t = t.AddDate(0, 0, 1)
		}
		if next.IsZero() || t.Before(next) {
			next = t
		}
	}
	return next.In(beijing)
}
