// Package config 读取并规范化插件全局配置、会话预设覆盖、自动分组 ID 分配与配置热写回。
package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/AlonaBot/AlonaBot/sdk"
	sdkconfig "github.com/AlonaBot/AlonaBot/sdk/config"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/network"
)

// 内置默认参数（不在 WebUI 暴露，保持配置面板简洁）。
const (
	defaultRequestTimeout         = 15 * time.Second
	defaultHTMLMaxPages           = 2
	defaultQueryCooldown          = 15 * time.Second
	defaultPreviewPreferredSource = "FxTwitter"
	defaultMediaQuality           = "high"
	defaultMaxVideoDurationSec    = 8 * 60.0
	defaultMaxMediaPerTweet       = 0
	defaultMediaTimeout           = 25 * time.Second
	defaultMaxMediaSizeBytes      = int64(25 << 20)
	defaultTranslationBatchSize   = 20
	defaultMergeTweetThreshold    = 2
	defaultSendTargetInterval     = 1500 * time.Millisecond
	defaultSendUserInterval       = 2 * time.Second
	defaultMaxTweetsPerCheck      = 20
)

// FetchConfig 描述抓取来源、自建实例与出站代理策略。
type FetchConfig struct {
	Backend          string
	Instances        []string
	RequestTimeout   time.Duration
	HTMLMaxPages     int
	HTTPProxyEnabled bool
	HTTPProxyScope   network.ProxyScope
	HTTPProxyURL     string
}

// QueryConfig 描述手动查询默认参数（支持会话预设覆盖）。
type QueryConfig struct {
	DefaultLimit    int
	Cooldown        time.Duration
	FilterReposts   bool
	FilterSensitive bool
}

// PreviewConfig 描述聊天推文链接自动解析策略。
type PreviewConfig struct {
	Enabled         bool
	PreferredSource string // "FxTwitter" | "VxTwitter"
	GroupMode       string // "all" | "blacklist" | "whitelist"
	Groups          []string
}

// MediaConfig 描述图片与视频下载限制。
type MediaConfig struct {
	SendImages             bool
	SendVideos             bool
	Quality                string // "high" | "medium" | "low"
	MaxVideoDurationSecond float64
	MaxMediaPerTweet       int
	Timeout                time.Duration
	MaxSizeBytes           int64
}

// TranslationConfig 描述 AI 翻译策略。
type TranslationConfig struct {
	Enabled      bool
	Model        string
	BatchEnabled bool
	BatchSize    int
	Prompt       string
	ShowOriginal bool
}

// DeliveryConfig 描述合并转发与发送节奏控制。
type DeliveryConfig struct {
	MergeTweetThreshold        int
	ForwardRejectPlainFallback bool
	SendTargetInterval         time.Duration
	SendUserInterval           time.Duration
	ManualSendInterval         time.Duration
}

// Snapshot 是不可变的完整配置视图，适合通过 atomic.Pointer 并发共享。
type Snapshot struct {
	Fetch            FetchConfig
	Query            QueryConfig
	Preview          PreviewConfig
	Media            MediaConfig
	Translation      TranslationConfig
	Delivery         DeliveryConfig
	Groups           []model.Group
	NeedsGroupIDSync bool // 存在新创建或重复 ID 的分组，需要回写自动分配的稳定 ID
}

// Read 从 AlonaBot 配置对象读取并校验完整快照。
func Read(cfg sdkconfig.Config) (Snapshot, error) {
	fetchObj := cfg.Object("fetch")
	queryObj := cfg.Object("query")
	previewObj := cfg.Object("preview")
	contentObj := cfg.Object("content")
	pushObj := cfg.Object("push")

	proxyEnabled := fetchObj.Bool("http_proxy_enabled")
	proxyScope := network.ProxyScope(strings.ToLower(strings.TrimSpace(fetchObj.String("http_proxy_scope"))))
	proxyURL := strings.TrimSpace(fetchObj.String("http_proxy_url"))
	if proxyEnabled {
		if _, err := network.ParseProxyURL(proxyURL); err != nil {
			return Snapshot{}, err
		}
	}

	instances, err := normalizeInstances(fetchObj.Strings("instances"))
	if err != nil {
		return Snapshot{}, err
	}

	groups, needsSync, err := readGroups(pushObj.TemplateList("tweet_groups"))
	if err != nil {
		return Snapshot{}, err
	}

	snap := Snapshot{
		Fetch: FetchConfig{
			Backend:          normalizeBackend(fetchObj.String("backend")),
			Instances:        instances,
			RequestTimeout:   defaultRequestTimeout,
			HTMLMaxPages:     defaultHTMLMaxPages,
			HTTPProxyEnabled: proxyEnabled,
			HTTPProxyScope:   proxyScope,
			HTTPProxyURL:     proxyURL,
		},
		Query: QueryConfig{
			DefaultLimit:    clampInt(int(queryObj.Int("default_limit")), 1, 20, 5),
			Cooldown:        defaultQueryCooldown,
			FilterReposts:   queryObj.Bool("filter_reposts"),
			FilterSensitive: queryObj.Bool("filter_sensitive"),
		},
		Preview: PreviewConfig{
			Enabled:         previewObj.Bool("enabled"),
			PreferredSource: defaultPreviewPreferredSource,
			GroupMode:       normalizeGroupMode(previewObj.String("group_mode")),
			Groups:          dedupeNonEmpty(previewObj.Strings("groups")),
		},
		Media: MediaConfig{
			SendImages:             contentObj.Bool("send_images"),
			SendVideos:             contentObj.Bool("send_videos"),
			Quality:                defaultMediaQuality,
			MaxVideoDurationSecond: defaultMaxVideoDurationSec,
			MaxMediaPerTweet:       defaultMaxMediaPerTweet,
			Timeout:                defaultMediaTimeout,
			MaxSizeBytes:           defaultMaxMediaSizeBytes,
		},
		Translation: TranslationConfig{
			Enabled:      contentObj.Bool("translate_enabled"),
			Model:        strings.TrimSpace(contentObj.String("translate_model")),
			BatchEnabled: true,
			BatchSize:    defaultTranslationBatchSize,
			Prompt:       "",
			ShowOriginal: true,
		},
		Delivery: DeliveryConfig{
			MergeTweetThreshold:        defaultMergeTweetThreshold,
			ForwardRejectPlainFallback: false,
			SendTargetInterval:         defaultSendTargetInterval,
			SendUserInterval:           defaultSendUserInterval,
			ManualSendInterval:         0,
		},
		Groups:           groups,
		NeedsGroupIDSync: needsSync,
	}
	return snap, nil
}

// OverlaySession 将当前会话的 Preset 字段叠加到全局快照上（只读不改全局状态）。
func OverlaySession(base Snapshot, sessionCfg sdkconfig.Config) Snapshot {
	out := base
	q := sessionCfg.Object("query")
	out.Query = QueryConfig{
		DefaultLimit:    clampInt(int(q.Int("default_limit")), 1, 20, base.Query.DefaultLimit),
		Cooldown:        base.Query.Cooldown,
		FilterReposts:   q.Bool("filter_reposts"),
		FilterSensitive: q.Bool("filter_sensitive"),
	}
	p := sessionCfg.Object("preview")
	out.Preview.Enabled = p.Bool("enabled")

	c := sessionCfg.Object("content")
	out.Translation.Enabled = c.Bool("translate_enabled")
	return out
}

// EncodeGroupsForPatch 把分组列表编码为 AlonaBot template_list 写回载荷（{templateKey: {fields}}）。
func EncodeGroupsForPatch(groups []model.Group) []map[string]any {
	rows := make([]map[string]any, 0, len(groups))
	for _, g := range groups {
		key := string(model.GroupBlogger)
		if g.Type == model.GroupList {
			key = string(model.GroupList)
		}
		fields := map[string]any{
			"id":                     g.ID,
			"name":                   g.Name,
			"enabled":                g.Enabled,
			"push_targets":           nonNilStrings(g.PushTargets),
			"check_interval_minutes": g.CheckIntervalMinutes,
			"daily_check_times":      nonNilStrings(g.DailyCheckTimes),
			"filter_reposts":         g.FilterReposts,
			"media_mode":             string(normalizeMediaMode(string(g.MediaMode))),
			"translate_enabled":      g.TranslateEnabled,
		}
		if g.Type == model.GroupList {
			fields["watch_lists"] = nonNilStrings(g.WatchLists)
		} else {
			fields["watch_users"] = nonNilStrings(g.WatchUsers)
		}
		rows = append(rows, map[string]any{key: fields})
	}
	return rows
}

// SaveGroups 通过 AlonaBot v0.8.0 原生配置写回接口原子更新 push.tweet_groups。
// 调用方在执行 Apply 前不得持有 OnConfigChanged 需要的锁。
func SaveGroups(p *sdk.Plugin, groups []model.Group) error {
	if p == nil {
		return errors.New("插件实例未就绪")
	}
	return p.UpdateConfig().Set("push.tweet_groups", EncodeGroupsForPatch(groups)).Apply()
}

// EnsureGroupIDs 为缺失或重复的分组 ID 自动分配稳定短 ID，返回是否发生变更。
func EnsureGroupIDs(groups []model.Group) ([]model.Group, bool) {
	seen := make(map[string]struct{}, len(groups))
	changed := false
	out := make([]model.Group, len(groups))
	copy(out, groups)

	for i := range out {
		id := strings.TrimSpace(out[i].ID)
		if id != "" {
			key := strings.ToLower(id)
			if _, dup := seen[key]; !dup {
				seen[key] = struct{}{}
				out[i].ID = id
				continue
			}
		}
		// 缺失或重复时自动生成唯一稳定短 ID（如 grp_a1b2c3d4）。
		for {
			cand := generateGroupID()
			key := strings.ToLower(cand)
			if _, dup := seen[key]; !dup {
				seen[key] = struct{}{}
				out[i].ID = cand
				changed = true
				break
			}
		}
	}
	return out, changed
}

func generateGroupID() string {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return "grp_" + hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("grp_%x", time.Now().UnixNano()&0xffffffff)
}

func readGroups(items []sdkconfig.Template) ([]model.Group, bool, error) {
	groups := make([]model.Group, 0, len(items))
	for i, item := range items {
		var gType model.GroupType
		switch item.Key() {
		case string(model.GroupBlogger):
			gType = model.GroupBlogger
		case string(model.GroupList):
			gType = model.GroupList
		default:
			return nil, false, fmt.Errorf("第 %d 个分组模板类型不支持: %q", i+1, item.Key())
		}
		name := strings.TrimSpace(item.String("name"))
		if name == "" {
			return nil, false, fmt.Errorf("第 %d 个分组缺少分组名称", i+1)
		}
		g := model.Group{
			ID:                         strings.TrimSpace(item.String("id")),
			Name:                       name,
			Type:                       gType,
			Enabled:                    item.Bool("enabled"),
			PushTargets:                dedupeNonEmpty(item.Strings("push_targets")),
			CheckIntervalMinutes:       clampInt(int(item.Int("check_interval_minutes")), 0, 1440, 30),
			DailyCheckTimes:            normalizeDailyTimes(item.Strings("daily_check_times")),
			NotifyNoUpdates:            false,
			FilterReposts:              item.Bool("filter_reposts"),
			FilterSensitive:            false,
			FilterPlainText:            false,
			MaxTweetsPerCheck:          defaultMaxTweetsPerCheck,
			MediaMode:                  normalizeMediaMode(item.String("media_mode")),
			OmitStatusURL:              true,
			TranslateEnabled:           item.Bool("translate_enabled"),
			HideOriginalWhenTranslated: false,
		}
		if gType == model.GroupList {
			g.WatchLists = normalizeListIDs(item.Strings("watch_lists"))
		} else {
			g.WatchUsers = normalizeUsers(item.Strings("watch_users"))
		}
		groups = append(groups, g)
	}
	assigned, needsSync := EnsureGroupIDs(groups)
	return assigned, needsSync, nil
}

func normalizeInstances(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		trimmed := strings.TrimRight(strings.TrimSpace(entry), "/")
		if trimmed == "" {
			continue
		}
		if _, err := network.ValidateHTTPURL(trimmed, true); err != nil {
			return nil, errors.New("自建实例地址格式无效，请检查 http/https 配置")
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out, nil
}

func normalizeUsers(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if u := model.NormalizeUsername(item); u != "" {
			if _, dup := seen[u]; !dup {
				seen[u] = struct{}{}
				out = append(out, u)
			}
		}
	}
	return out
}

func normalizeListIDs(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if id := model.NormalizeListID(item); id != "" {
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
	}
	return out
}

func normalizeDailyTimes(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if _, _, norm, ok := model.ParseDailyTime(item); ok {
			if _, dup := seen[norm]; !dup {
				seen[norm] = struct{}{}
				out = append(out, norm)
			}
		}
	}
	return out
}

func dedupeNonEmpty(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func normalizeBackend(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "nitter", "fx", "mix":
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return "mix"
	}
}

func normalizeGroupMode(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "blacklist", "whitelist", "all":
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return "all"
	}
}

func normalizeMediaMode(v string) model.MediaMode {
	switch model.MediaMode(strings.ToLower(strings.TrimSpace(v))) {
	case model.MediaModeAuthor:
		return model.MediaModeAuthor
	case model.MediaModeOnly:
		return model.MediaModeOnly
	default:
		return model.MediaModeFull
	}
}

func clampInt(v, minVal, maxVal, fallback int) int {
	if v < minVal || v > maxVal {
		return fallback
	}
	return v
}
