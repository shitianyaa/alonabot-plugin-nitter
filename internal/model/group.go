package model

import (
	"fmt"
	"strings"
)

// Group 表示配置中声明的一组订阅规则。
type Group struct {
	ID                         string
	Name                       string
	Type                       GroupType
	Enabled                    bool
	WatchUsers                 []string
	WatchLists                 []string
	PushTargets                []string
	CheckIntervalMinutes       int
	DailyCheckTimes            []string
	NotifyNoUpdates            bool
	FilterReposts              bool
	FilterSensitive            bool
	FilterPlainText            bool
	MaxTweetsPerCheck          int
	MediaMode                  MediaMode
	OmitStatusURL              bool
	TranslateEnabled           bool
	HideOriginalWhenTranslated bool
}

// Key 返回稳定的 SQLite 进度存储键：显式配置了 ID 时优先用 ID，否则回退为 Name。
func (g Group) Key() string {
	if id := strings.TrimSpace(g.ID); id != "" {
		return id
	}
	return strings.TrimSpace(g.Name)
}

// DisplayName 返回对外展示的分组名称。
func (g Group) DisplayName() string {
	if name := strings.TrimSpace(g.Name); name != "" {
		return name
	}
	return g.Key()
}

// Sources 返回本分组所有规范化后的订阅源键。
func (g Group) Sources() []string {
	switch g.Type {
	case GroupList:
		out := make([]string, 0, len(g.WatchLists))
		for _, raw := range g.WatchLists {
			if key := ListSourceKey(raw); key != "" {
				out = append(out, key)
			}
		}
		return out
	default:
		out := make([]string, 0, len(g.WatchUsers))
		for _, raw := range g.WatchUsers {
			if key := BloggerSourceKey(raw); key != "" {
				out = append(out, key)
			}
		}
		return out
	}
}

// MatchesQuery 判断用户输入的分组名或 ID 是否命中当前分组（忽略大小写）。
func (g Group) MatchesQuery(query string) bool {
	q := strings.TrimSpace(query)
	if q == "" {
		return false
	}
	return strings.EqualFold(g.Name, q) || (g.ID != "" && strings.EqualFold(g.ID, q))
}

// HasTarget 判断目标会话 SID 是否在本分组的推送目标中。
func (g Group) HasTarget(sid string) bool {
	target := strings.TrimSpace(sid)
	for _, t := range g.PushTargets {
		if strings.TrimSpace(t) == target {
			return true
		}
	}
	return false
}

// ParseDailyTime 校验并规范化 "HH:MM" 格式的每日定点时间。
func ParseDailyTime(raw string) (hour, minute int, normalized string, ok bool) {
	s := strings.TrimSpace(raw)
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, 0, "", false
	}
	var h, m int
	if _, err := fmt.Sscanf(parts[0], "%d", &h); err != nil {
		return 0, 0, "", false
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &m); err != nil {
		return 0, 0, "", false
	}
	if h < 0 || h > 23 || m < 0 || m > 59 || len(parts[0]) > 2 || len(parts[1]) != 2 {
		return 0, 0, "", false
	}
	return h, m, fmt.Sprintf("%02d:%02d", h, m), true
}
