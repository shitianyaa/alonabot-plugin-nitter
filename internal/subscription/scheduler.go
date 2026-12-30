// Package subscription 负责博主与 List 订阅分组的四阶段调度检查、任务同步与运维管理。
package subscription

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/AlonaBot/AlonaBot/sdk"
	"github.com/AlonaBot/AlonaBot/sdk/task"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/config"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/delivery"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/media"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/store"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/translate"
)

// CheckTaskArgs 是注册到 AlonaBot sdk/task 的持久化调度参数（必须包级命名结构体）。
type CheckTaskArgs struct {
	GroupKey string `json:"group_key"`
	Reason   string `json:"reason"`
}

var checkGroupTask = task.New[CheckTaskArgs]("nitter_group_check")

// RuntimeProvider 提供当前最新的只读运行态依赖。
type RuntimeProvider interface {
	Snapshot() config.Snapshot
	Router() *source.Router
	Downloader() *media.Downloader
	TempDir() string
	SanitizeErr(err error) string
}

// Service 协调分组检查、动态任务同步与订阅运维操作。
type Service struct {
	Plugin     *sdk.Plugin
	Runtime    RuntimeProvider
	Store      store.DB
	Delivery   *delivery.Service
	Translator translate.Generator
	Transport  delivery.Transport

	lockMu     sync.Mutex
	groupLocks map[string]*sync.Mutex
}

// NewService 创建订阅调度服务实例。
func NewService(p *sdk.Plugin, rt RuntimeProvider, st store.DB, del *delivery.Service, tr translate.Generator) *Service {
	return &Service{
		Plugin:     p,
		Runtime:    rt,
		Store:      st,
		Delivery:   del,
		Translator: tr,
		Transport:  delivery.SDKTransport{},
		groupLocks: make(map[string]*sync.Mutex),
	}
}

// RegisterTask 向插件注册动态分组定时检查任务处理器。
func (s *Service) RegisterTask(p *sdk.Plugin) {
	p.OnTask(checkGroupTask).Handle(func(c *sdk.TaskContext, args CheckTaskArgs) error {
		snap := s.Runtime.Snapshot()
		group, ok := findGroupByKey(snap.Groups, args.GroupKey)
		if !ok || !group.Enabled {
			slog.DebugContext(c, "分组不存在或已停用，跳过定时检查", "group_id", args.GroupKey, "reason", args.Reason)
			return nil
		}
		paused, err := s.Store.IsPaused(c, group.Key())
		if err != nil {
			slog.WarnContext(c, "读取分组暂停状态失败", "group", group.DisplayName(), "group_id", args.GroupKey, "error", s.Runtime.SanitizeErr(err))
			return err
		}
		if paused {
			slog.DebugContext(c, "定时分组检查已跳过（当前处于暂停状态）", "group", group.DisplayName(), "group_id", args.GroupKey, "reason", args.Reason)
			return nil
		}
		_, err = s.RunGroupCheck(c, snap, group, CheckOptions{
			Manual: false,
			Reason: args.Reason,
		})
		return err
	})
}

// SyncTasks 将当前配置中的启用分组同步到 AlonaBot sdk/task（间隔 + 每日定点），并清理失效任务。
func (s *Service) SyncTasks(ctx context.Context, groups []model.Group) error {
	desired := make(map[string]func() error)
	enabledGroups := 0
	for _, g := range groups {
		if !g.Enabled {
			continue
		}
		enabledGroups++
		if len(g.Sources()) == 0 || len(g.PushTargets) == 0 {
			slog.WarnContext(ctx, "已启用的订阅分组缺少订阅源或推送目标，已跳过定时调度",
				"group", g.DisplayName(), "sources", len(g.Sources()), "targets", len(g.PushTargets))
			continue
		}
		scheduledForGroup := 0
		gKey := g.Key()
		if g.CheckIntervalMinutes > 0 {
			key := taskKey(gKey, "interval")
			interval := time.Duration(g.CheckIntervalMinutes) * time.Minute
			desired[key] = func() error {
				_, err := checkGroupTask.Every(ctx, interval, CheckTaskArgs{GroupKey: gKey, Reason: "interval"}, task.Key(key))
				return err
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
			desired[key] = func() error {
				_, err := checkGroupTask.Cron(ctx, expr, CheckTaskArgs{GroupKey: gKey, Reason: "daily:" + norm}, task.Key(key), task.Timezone("Asia/Shanghai"))
				return err
			}
			scheduledForGroup++
		}
		if scheduledForGroup == 0 {
			slog.WarnContext(ctx, "已启用的订阅分组未配置检查间隔或每日定点时间，仅支持手动 /推文检查",
				"group", g.DisplayName())
		}
	}

	existing, err := checkGroupTask.List(ctx)
	if err != nil {
		return err
	}
	cancelled := 0
	for _, inst := range existing {
		if _, keep := desired[inst.Key]; !keep {
			if cancelErr := checkGroupTask.Cancel(ctx, inst.Key); cancelErr != nil {
				slog.WarnContext(ctx, "清理过期订阅定时任务失败", "key", inst.Key, "error", cancelErr)
			} else {
				cancelled++
			}
		}
	}
	scheduled := 0
	for key, registerFn := range desired {
		if err := registerFn(); err != nil {
			slog.WarnContext(ctx, "注册订阅定时任务失败", "key", key, "error", err)
		} else {
			scheduled++
		}
	}
	slog.InfoContext(ctx, "定时订阅任务同步完成",
		"enabled_groups", enabledGroups, "scheduled_tasks", scheduled, "cancelled_tasks", cancelled,
		"registration_failures", len(desired)-scheduled)
	if scheduled > 0 {
		s.logSchedule(ctx, groups)
	}
	return nil
}

// 仅在任务同步后查询一次，以 Core 返回的调度时间为准。
func (s *Service) logSchedule(ctx context.Context, groups []model.Group) {
	instances, err := checkGroupTask.List(ctx)
	if err != nil {
		slog.WarnContext(ctx, "读取订阅任务下次执行时间失败", "error", s.Runtime.SanitizeErr(err))
		return
	}
	for _, inst := range instances {
		group, ok := findGroupByKey(groups, inst.Args.GroupKey)
		if !ok || !group.Enabled {
			continue
		}
		log := slog.With("group", group.DisplayName(), "group_id", group.Key(), "reason", inst.Args.Reason, "key", inst.Key)
		if inst.NextAt == nil {
			log.InfoContext(ctx, "订阅任务已注册，Core 暂未提供下次触发时间")
			continue
		}
		log.InfoContext(ctx, "订阅任务下次触发时间", "next_at", inst.NextAt.In(time.FixedZone("CST", 8*60*60)).Format(time.RFC3339))
	}
}

func (s *Service) lockForGroup(groupKey string) *sync.Mutex {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	if mu, ok := s.groupLocks[groupKey]; ok {
		return mu
	}
	mu := &sync.Mutex{}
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
