package subscription

import (
	"fmt"
	"strings"
	"time"
)

// CheckOptions 控制单次分组检查的触发模式。
type CheckOptions struct {
	ScheduledAt time.Time
	Manual      bool
	Reason      string
}

// CheckReport 汇总一轮分组检查的统计结果，用于 /推文检查 反馈与日志观测。
type CheckReport struct {
	GroupName       string
	Paused          bool
	Initialized     int
	Rebuilt         int
	WaitingBaseline int
	LimitSkipped    int
	NewTweets       int
	Delivered       int // 仅统计平台完整接受的条次。
	Partial         int
	Failed          int
	Unknown         int
	Pending         int
	Skipped         int
	FailedSources   int
	NoUpdates       bool
}

// FormatSummary 生成适合在聊天中展示的检查摘要。
func (r CheckReport) FormatSummary() string {
	if r.Paused {
		return fmt.Sprintf("分组「%s」已暂停，请先恢复推送。", r.GroupName)
	}
	return fmt.Sprintf("分组「%s」检查完成：%s。", r.GroupName, r.summary())
}

func (r CheckReport) summary() string {
	var parts []string
	if r.Initialized > 0 {
		parts = append(parts, fmt.Sprintf("首次建基线 %d 个来源（不推历史）", r.Initialized))
	}
	if r.Rebuilt > 0 {
		parts = append(parts, fmt.Sprintf("重建基线 %d 个来源", r.Rebuilt))
	}
	if r.WaitingBaseline > 0 {
		parts = append(parts, fmt.Sprintf("%d 个空列表等待首帖建立基线", r.WaitingBaseline))
	}

	if r.NewTweets > 0 {
		parts = append(parts, fmt.Sprintf("发现新推文 %d 条，成功投递 %d 条次", r.NewTweets+r.LimitSkipped, r.Delivered))
		if r.LimitSkipped > 0 {
			parts = append(parts, fmt.Sprintf("超过上限跳过 %d 条（不补发）", r.LimitSkipped))
		}
		if r.Partial > 0 {
			parts = append(parts, fmt.Sprintf("部分成功 %d 条次", r.Partial))
		}
		if r.Failed > 0 {
			parts = append(parts, fmt.Sprintf("投递失败 %d 条次", r.Failed))
		}
		if r.Unknown > 0 {
			parts = append(parts, fmt.Sprintf("投递结果未知 %d 条次", r.Unknown))
		}
		if r.Pending > 0 {
			parts = append(parts, fmt.Sprintf("待重试 %d 条次", r.Pending))
		}
		if r.Skipped > 0 {
			parts = append(parts, fmt.Sprintf("跳过投递 %d 条次", r.Skipped))
		}
	} else if len(parts) == 0 && r.FailedSources == 0 {
		parts = append(parts, "暂无新推文")
	}
	if r.FailedSources > 0 {
		parts = append(parts, fmt.Sprintf("%d 个来源抓取失败", r.FailedSources))
	}
	return strings.Join(parts, "，")
}
