package subscription

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/config"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/logtext"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/store"
)

// ResolveGroupForCheck 在目标会话内定位要手动检查的分组。
func ResolveGroupForCheck(groups []model.Group, sessionSID, groupQuery string) (model.Group, string) {
	if strings.TrimSpace(groupQuery) != "" {
		for _, g := range groups {
			if g.MatchesQuery(groupQuery) {
				if !g.Enabled {
					return model.Group{}, fmt.Sprintf("分组「%s」已停用。", g.DisplayName())
				}
				if !g.HasTarget(sessionSID) {
					return model.Group{}, fmt.Sprintf("分组「%s」的推送目标不包含当前会话，请在对应目标会话执行检查。", g.DisplayName())
				}
				g.PushTargets = []string{sessionSID}
				return g, ""
			}
		}
		return model.Group{}, fmt.Sprintf("未找到分组「%s」。", strings.TrimSpace(groupQuery))
	}

	var matched []model.Group
	for _, g := range groups {
		if g.Enabled && g.HasTarget(sessionSID) {
			g.PushTargets = []string{sessionSID}
			matched = append(matched, g)
		}
	}
	switch len(matched) {
	case 0:
		return model.Group{}, "当前会话尚未配置为任何订阅分组的推送目标。"
	case 1:
		return matched[0], ""
	default:
		names := make([]string, len(matched))
		for i, g := range matched {
			names[i] = g.DisplayName()
		}
		return model.Group{}, fmt.Sprintf("当前会话关联了多个分组（%s），请指定分组名：/推文检查 <分组名>", strings.Join(names, "、"))
	}
}

// Pause 暂停指定分组或全部推送。
func (s *Service) Pause(ctx context.Context, snap config.Snapshot, groupQuery string) (string, error) {
	q := strings.TrimSpace(groupQuery)
	if q == "" {
		if err := s.Store.Pause(ctx, store.PauseScopeAll); err != nil {
			return "", err
		}
		slog.InfoContext(ctx, "全部订阅分组已暂停", "scope", "all")
		return "已暂停全部推文订阅推送。", nil
	}
	g, ok := findGroupByQuery(snap.Groups, q)
	if !ok {
		return fmt.Sprintf("未找到分组「%s」。", q), nil
	}
	if err := s.Store.Pause(ctx, g.Key()); err != nil {
		return "", err
	}
	slog.InfoContext(ctx, logtext.Group(g.DisplayName())+"已暂停", "group", g.DisplayName(), "group_id", g.Key())
	return fmt.Sprintf("已暂停分组「%s」的订阅推送。", g.DisplayName()), nil
}

// Resume 解除暂停并标记对应分组下次检查重建基线，防止补发停机期间历史积压。
func (s *Service) Resume(ctx context.Context, snap config.Snapshot, groupQuery string) (string, error) {
	s.progressMu.Lock()
	defer s.progressMu.Unlock()
	q := strings.TrimSpace(groupQuery)
	if q == "" {
		if err := s.Store.Resume(ctx, store.PauseScopeAll); err != nil {
			return "", err
		}
		slog.InfoContext(ctx, "全部订阅分组已恢复", "scope", "all")
		return "已恢复全部推文订阅推送，原先暂停的分组下次检查将自动重建基线（不补发积压历史）。", nil
	}
	g, ok := findGroupByQuery(snap.Groups, q)
	if !ok {
		return fmt.Sprintf("未找到分组「%s」。", q), nil
	}
	if all, err := s.Store.IsPaused(ctx, store.PauseScopeAll); err != nil {
		return "", err
	} else if all {
		return "当前已全局暂停，请使用 /推文恢复 恢复全部分组。", nil
	}
	if paused, err := s.Store.IsPaused(ctx, g.Key()); err != nil {
		return "", err
	} else if !paused {
		return fmt.Sprintf("分组「%s」未暂停。", g.DisplayName()), nil
	}
	if err := s.Store.Resume(ctx, g.Key()); err != nil {
		return "", err
	}
	slog.InfoContext(ctx, logtext.Group(g.DisplayName())+"已恢复", "group", g.DisplayName(), "group_id", g.Key())
	return fmt.Sprintf("已恢复分组「%s」的订阅推送，下次检查将自动重建基线。", g.DisplayName()), nil
}

// ClearProgress 重置指定分组或全部分组的已读记录与水位。
func (s *Service) ClearProgress(ctx context.Context, snap config.Snapshot, groupQuery string) (string, error) {
	s.progressMu.Lock()
	defer s.progressMu.Unlock()
	q := strings.TrimSpace(groupQuery)
	if q == "" {
		if err := s.Store.ClearProgress(ctx, ""); err != nil {
			return "", err
		}
		slog.InfoContext(ctx, "全部订阅分组已重置进度", "scope", "all")
		return "已重置全部分组的推送进度与水位，下次检查将重新建立基线。", nil
	}
	g, ok := findGroupByQuery(snap.Groups, q)
	if !ok {
		return fmt.Sprintf("未找到分组「%s」。", q), nil
	}
	if err := s.Store.ClearProgress(ctx, g.Key()); err != nil {
		return "", err
	}
	slog.InfoContext(ctx, logtext.Group(g.DisplayName())+"已重置进度", "group", g.DisplayName(), "group_id", g.Key())
	return fmt.Sprintf("已重置分组「%s」的推送进度与水位，下次检查将重新建立基线。", g.DisplayName()), nil
}

// ImportBloggers 批量导入博主到指定博主分组，并通过 AlonaBot v0.8.0 UpdateConfig 热写回配置。
func (s *Service) ImportBloggers(ctx context.Context, snap config.Snapshot, rawUsers []string, groupQuery string) (string, error) {
	var parsed []string
	var invalid []string
	seen := make(map[string]struct{})
	for _, raw := range rawUsers {
		for _, piece := range strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == '，' || r == ';' || r == '；' || r == ' ' || r == '\n' || r == '\t'
		}) {
			if piece == "" {
				continue
			}
			u := model.NormalizeUsername(piece)
			if u == "" {
				invalid = append(invalid, piece)
				continue
			}
			if _, dup := seen[u]; !dup {
				seen[u] = struct{}{}
				parsed = append(parsed, u)
			}
		}
	}
	if len(parsed) == 0 {
		return "未解析到有效的博主用户名。用法：/博主导入 nasa,BBCWorld [分组名]", nil
	}

	idx, errMsg := resolveBloggerGroupIndex(snap.Groups, groupQuery)
	if errMsg != "" {
		return errMsg, nil
	}

	updated := slices.Clone(snap.Groups)
	target := updated[idx]
	target.WatchUsers = slices.Clone(target.WatchUsers)

	existing := make(map[string]struct{}, len(target.WatchUsers))
	for _, u := range target.WatchUsers {
		existing[u] = struct{}{}
	}
	var added, existed []string
	for _, u := range parsed {
		if _, ok := existing[u]; ok {
			existed = append(existed, u)
			continue
		}
		existing[u] = struct{}{}
		target.WatchUsers = append(target.WatchUsers, u)
		added = append(added, u)
	}
	if len(added) == 0 {
		return fmt.Sprintf("分组「%s」中这些博主均已存在（%s）。", target.DisplayName(), strings.Join(existed, ", ")), nil
	}

	updated[idx] = target
	if err := config.SaveGroups(s.Plugin, updated); err != nil {
		return "", fmt.Errorf("写回配置失败: %w", err)
	}

	slog.InfoContext(ctx, fmt.Sprintf("%s导入 %d 位博主，重复 %d 位，无效 %d 项", logtext.Group(target.DisplayName()), len(added), len(existed), len(invalid)), "group_id", target.Key(), "added", len(added), "duplicates", len(existed), "invalid", len(invalid))
	msg := fmt.Sprintf("已向博主分组「%s」导入 %d 位博主：%s", target.DisplayName(), len(added), strings.Join(added, ", "))
	if len(existed) > 0 {
		msg += fmt.Sprintf("\n已跳过重复：%s", strings.Join(existed, ", "))
	}
	if len(invalid) > 0 {
		msg += fmt.Sprintf("\n已忽略无效项：%s", strings.Join(invalid, ", "))
	}
	return msg, nil
}

// ExportBloggers 导出指定或全部博主分组的用户名列表。
func (s *Service) ExportBloggers(snap config.Snapshot, groupQuery string) string {
	q := strings.TrimSpace(groupQuery)
	var groups []model.Group
	for _, g := range snap.Groups {
		if g.Type != model.GroupBlogger {
			continue
		}
		if q == "" || g.MatchesQuery(q) {
			groups = append(groups, g)
		}
	}
	if len(groups) == 0 {
		if q != "" {
			return fmt.Sprintf("未找到博主分组「%s」。", q)
		}
		return "当前尚未配置任何博主分组。"
	}

	var lines []string
	for _, g := range groups {
		state := "停用"
		if g.Enabled {
			state = "启用"
		}
		lines = append(lines, fmt.Sprintf("【%s】（%s，%d 位博主）", g.DisplayName(), state, len(g.WatchUsers)))
		if len(g.WatchUsers) == 0 {
			lines = append(lines, "（空）")
		} else {
			lines = append(lines, strings.Join(g.WatchUsers, ","))
		}
	}
	return strings.Join(lines, "\n")
}

// BlacklistAdd 将作者添加到目标会话黑名单。
func (s *Service) BlacklistAdd(ctx context.Context, targetSID string, rawAuthors []string) (string, error) {
	added, err := s.Store.BlacklistAdd(ctx, targetSID, rawAuthors)
	if err != nil {
		return "", err
	}
	if len(added) == 0 {
		return "未新增黑名单作者（可能格式无效或已在名单中）。", nil
	}
	slog.InfoContext(ctx, fmt.Sprintf("目标会话黑名单新增 %d 位作者", len(added)), "count", len(added))
	return fmt.Sprintf("已将 %d 位作者加入黑名单：%s", len(added), strings.Join(added, ", ")), nil
}

// BlacklistRemove 从目标会话黑名单移除作者。
func (s *Service) BlacklistRemove(ctx context.Context, targetSID string, rawAuthors []string) (string, error) {
	removed, err := s.Store.BlacklistRemove(ctx, targetSID, rawAuthors)
	if err != nil {
		return "", err
	}
	if len(removed) == 0 {
		return "未找到需要移除的黑名单作者。", nil
	}
	slog.InfoContext(ctx, fmt.Sprintf("目标会话黑名单移除 %d 位作者", len(removed)), "count", len(removed))
	return fmt.Sprintf("已从黑名单移除 %d 位作者：%s", len(removed), strings.Join(removed, ", ")), nil
}

// BlacklistList 列出目标会话的黑名单作者。
func (s *Service) BlacklistList(ctx context.Context, targetSID string) (string, error) {
	list, err := s.Store.BlacklistList(ctx, targetSID)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "当前目标会话的推文作者黑名单为空。", nil
	}
	return fmt.Sprintf("当前目标会话推文作者黑名单（共 %d 位）：\n%s", len(list), strings.Join(list, ", ")), nil
}

func findGroupByQuery(groups []model.Group, query string) (model.Group, bool) {
	for _, g := range groups {
		if g.MatchesQuery(query) {
			return g, true
		}
	}
	return model.Group{}, false
}

func resolveBloggerGroupIndex(groups []model.Group, query string) (int, string) {
	q := strings.TrimSpace(query)
	if q != "" {
		for i, g := range groups {
			if g.MatchesQuery(q) {
				if g.Type != model.GroupBlogger {
					return -1, fmt.Sprintf("分组「%s」是 List 分组，不能导入博主。", g.DisplayName())
				}
				return i, ""
			}
		}
		return -1, fmt.Sprintf("未找到博主分组「%s」。请先在 WebUI 配置中创建该分组。", q)
	}

	var indices []int
	for i, g := range groups {
		if g.Type == model.GroupBlogger {
			indices = append(indices, i)
		}
	}
	switch len(indices) {
	case 0:
		return -1, "当前尚未配置任何博主分组，请先在 WebUI 插件配置中新建一个博主分组。"
	case 1:
		return indices[0], ""
	default:
		names := make([]string, len(indices))
		for k, idx := range indices {
			names[k] = groups[idx].DisplayName()
		}
		return -1, fmt.Sprintf("存在多个博主分组（%s），请指定目标分组名：/博主导入 用户名1,用户名2 <分组名>", strings.Join(names, "、"))
	}
}
