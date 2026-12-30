package nitter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/network"
)

const (
	maxRSSBytes          = 4 << 20
	maxHTMLBytes         = 6 << 20
	mergedPathCharBudget = 250
	defaultInstanceCool  = 60 * time.Second
)

// Options 控制单次 Nitter / Shitter 扫描。
type Options struct {
	Count         int
	MaxPages      int
	FilterReposts bool
	SkipPlainText bool
	MediaFilter   model.MediaKind
	StopAtIDs     map[string]struct{}
}

// Client 管理自建 Nitter / Shitter 实例轮换、失败冷却、RSS/HTML 与 List 抓取。
type Client struct {
	Instances []string
	HTTP      *http.Client
	Sanitizer *network.Sanitizer
	Cooldown  time.Duration

	mu        sync.Mutex
	coolUntil map[string]time.Time
}

// NewClient 创建实例客户端，保留配置顺序。
func NewClient(instances []string, httpClient *http.Client, sanitizer *network.Sanitizer) *Client {
	cleaned := make([]string, 0, len(instances))
	for _, raw := range instances {
		if s := strings.TrimRight(strings.TrimSpace(raw), "/"); s != "" {
			cleaned = append(cleaned, s)
		}
	}
	return &Client{
		Instances: cleaned,
		HTTP:      httpClient,
		Sanitizer: sanitizer,
		Cooldown:  defaultInstanceCool,
		coolUntil: make(map[string]time.Time),
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) label(inst string) string {
	if c.Sanitizer != nil {
		return c.Sanitizer.InstanceLabel(inst)
	}
	return "instance"
}

func (c *Client) orderedInstances() []string {
	if len(c.Instances) == 0 {
		return nil
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	ready := make([]string, 0, len(c.Instances))
	cooling := make([]string, 0, len(c.Instances))
	for _, inst := range c.Instances {
		if until, ok := c.coolUntil[inst]; ok && now.Before(until) {
			cooling = append(cooling, inst)
		} else {
			ready = append(ready, inst)
		}
	}
	// 所有实例都在冷却时仍按顺序兜底尝试一次，避免硬死锁。
	if len(ready) == 0 {
		return cooling
	}
	return ready
}

func (c *Client) markFailed(inst string) {
	if c.Cooldown <= 0 {
		return
	}
	c.mu.Lock()
	c.coolUntil[inst] = time.Now().Add(c.Cooldown)
	c.mu.Unlock()
}

func (c *Client) markHealthy(inst string) {
	c.mu.Lock()
	delete(c.coolUntil, inst)
	c.mu.Unlock()
}

// FetchUser 抓取单个博主：优先 RSS（支持 Min-Id 翻页），失败或未触达边界时回退 HTML。
func (c *Client) FetchUser(ctx context.Context, username string, opts Options) model.ScanResult {
	user := model.NormalizeUsername(username)
	if user == "" {
		return model.ScanResult{SourceKey: user, Status: model.FetchFailed, Err: errors.New("无效的用户名")}
	}
	if len(c.Instances) == 0 {
		return model.ScanResult{SourceKey: user, Status: model.FetchFailed, Err: errors.New("未配置自建 Nitter/Shitter 实例")}
	}

	// 转推守卫：保留转推时绝不走 /media/rss。
	skipPlain := opts.SkipPlainText || opts.MediaFilter != ""
	rssPath := "/" + url.PathEscape(user) + "/rss"
	htmlPath := "/" + url.PathEscape(user)
	if skipPlain && opts.FilterReposts {
		rssPath = "/" + url.PathEscape(user) + "/media/rss"
		htmlPath = "/" + url.PathEscape(user) + "/media"
	}

	rssRes := c.fetchRSSChain(ctx, user, rssPath, user, opts)
	if rssRes.Complete && rssRes.Status != model.FetchFailed {
		return rssRes
	}
	htmlRes := c.fetchHTMLChain(ctx, user, htmlPath, user, opts)
	if htmlRes.Status != model.FetchFailed {
		htmlRes.Attempts = append(rssRes.Attempts, htmlRes.Attempts...)
		return htmlRes
	}
	if rssRes.Status != model.FetchFailed {
		return rssRes
	}
	htmlRes.Attempts = append(rssRes.Attempts, htmlRes.Attempts...)
	return htmlRes
}

// FetchList 抓取公开 Twitter List（固定走自建 Nitter/Shitter）：优先 /i/lists/<id>/rss，失败或未完整时回退 HTML。
func (c *Client) FetchList(ctx context.Context, listID string, opts Options) model.ScanResult {
	id := model.NormalizeListID(listID)
	key := model.ListSourceKey(id)
	if id == "" {
		return model.ScanResult{SourceKey: key, Status: model.FetchFailed, Err: errors.New("无效的 List ID")}
	}
	if len(c.Instances) == 0 {
		return model.ScanResult{SourceKey: key, Status: model.FetchFailed, Err: errors.New("未配置自建 Nitter/Shitter 实例")}
	}

	rssPath := "/i/lists/" + id + "/rss"
	htmlPath := "/i/lists/" + id
	rssRes := c.fetchRSSChain(ctx, key, rssPath, "", opts)
	// List RSS 正常完整返回（哪怕为空或过滤后为空）即可结束，无需再走 HTML。
	if rssRes.Complete && rssRes.Status != model.FetchFailed {
		return rssRes
	}
	htmlRes := c.fetchHTMLChain(ctx, key, htmlPath, "", opts)
	if htmlRes.Status != model.FetchFailed {
		htmlRes.Attempts = append(rssRes.Attempts, htmlRes.Attempts...)
		return htmlRes
	}
	if rssRes.Status != model.FetchFailed {
		return rssRes
	}
	htmlRes.Attempts = append(rssRes.Attempts, htmlRes.Attempts...)
	return htmlRes
}

// FetchMergedUsers 在过滤转推且多博主场景下按 250 字符分批拉取合并 RSS，未确认的账号再单账号补查。
func (c *Client) FetchMergedUsers(ctx context.Context, users []string, stopByUser map[string]map[string]struct{}, opts Options) map[string]model.ScanResult {
	results := make(map[string]model.ScanResult, len(users))
	single := func(u string) model.ScanResult {
		userOpts := opts
		userOpts.StopAtIDs = stopByUser[u]
		if len(userOpts.StopAtIDs) == 0 {
			userOpts.MaxPages = 1
		}
		return c.FetchUser(ctx, u, userOpts)
	}
	if len(users) <= 1 || !opts.FilterReposts || len(c.Instances) == 0 {
		for _, u := range users {
			results[u] = single(u)
		}
		return results
	}

	batches := splitMergedBatches(users, mergedPathCharBudget)
	for _, batch := range batches {
		batchRes, ok := c.fetchMergedBatch(ctx, batch, stopByUser, opts)
		if !ok {
			// 整批失败时逐个单账号补查。
			for _, u := range batch {
				results[u] = single(u)
			}
			continue
		}
		for _, u := range batch {
			r := batchRes[u]
			if r.Complete && r.Status != model.FetchFailed {
				results[u] = r
				continue
			}
			// 合并页里未确认命中基准的账号走单账号补查。
			results[u] = single(u)
		}
	}
	return results
}

func splitMergedBatches(users []string, budget int) [][]string {
	var batches [][]string
	var cur []string
	curLen := 0
	for _, u := range users {
		add := len(u)
		if len(cur) > 0 {
			add++ // comma
		}
		if len(cur) > 0 && curLen+add > budget {
			batches = append(batches, cur)
			cur = []string{u}
			curLen = len(u)
			continue
		}
		cur = append(cur, u)
		curLen += add
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}
	return batches
}

func (c *Client) fetchMergedBatch(ctx context.Context, users []string, stopByUser map[string]map[string]struct{}, opts Options) (map[string]model.ScanResult, bool) {
	path := "/" + strings.Join(users, ",") + "/rss"
	if opts.SkipPlainText || opts.MediaFilter != "" {
		path = "/" + strings.Join(users, ",") + "/media/rss"
	}

	type acc struct {
		tweets     []model.Tweet
		scanned    []string
		topAnchors []string
		seen       map[string]struct{}
		hitStop    bool
		rawCount   int
	}
	accs := make(map[string]*acc, len(users))
	for _, u := range users {
		accs[u] = &acc{seen: make(map[string]struct{})}
	}

	var usedLabel string
	var cursor string

	fetchedAnyPage := false

	for page := 0; page < max(opts.MaxPages, 1); page++ {
		tweets, nextMinID, label, err := c.fetchSingleRSSPage(ctx, path, cursor, "")
		if err != nil {
			if !fetchedAnyPage {
				return nil, false
			}
			break
		}
		fetchedAnyPage = true
		usedLabel = label
		if len(tweets) == 0 {
			break
		}
		for _, tw := range tweets {
			owner := model.NormalizeUsername(tw.AuthorHandle)
			a, ok := accs[owner]
			if !ok || (page > 0 && len(stopByUser[owner]) == 0) {
				continue
			}
			if _, dup := a.seen[tw.ID]; dup {
				continue
			}
			a.seen[tw.ID] = struct{}{}
			a.rawCount++
			a.scanned = append(a.scanned, tw.ID)
			if len(a.topAnchors) < 20 {
				a.topAnchors = append(a.topAnchors, tw.ID)
			}
			if a.hitStop {
				continue
			}
			if _, stop := stopByUser[owner][tw.ID]; stop {
				a.hitStop = true
				continue
			}
			if opts.FilterReposts && tw.IsRepost {
				continue
			}
			if (opts.SkipPlainText || opts.MediaFilter != "") && tw.IsPlainText() {
				continue
			}
			if opts.MediaFilter != "" && !tw.HasMediaOfKind(opts.MediaFilter) {
				continue
			}
			tw.Username = owner
			a.tweets = append(a.tweets, tw)
		}
		allConfirmed := true
		for _, u := range users {
			if len(stopByUser[u]) > 0 && !accs[u].hitStop {
				allConfirmed = false
				break
			}
		}
		if allConfirmed {
			break
		}
		if nextMinID == "" || nextMinID == cursor {
			break
		}
		cursor = nextMinID
	}

	out := make(map[string]model.ScanResult, len(users))
	for _, u := range users {
		a := accs[u]
		stopSet := stopByUser[u]
		complete := (len(stopSet) > 0 && a.hitStop) || (len(stopSet) == 0 && a.rawCount > 0)
		status := model.FetchIncomplete
		if complete {
			switch {
			case len(a.tweets) > 0:
				status = model.FetchSuccess
			case a.rawCount == 0:
				status = model.FetchEmpty
			default:
				status = model.FetchFilteredEmpty
			}
		}
		out[u] = model.ScanResult{
			SourceKey:     u,
			Tweets:        a.tweets,
			ScannedIDs:    a.scanned,
			TopAnchorIDs:  model.NormalizeAnchorIDs(a.topAnchors, 20),
			Status:        status,
			Complete:      complete,
			InstanceLabel: usedLabel,
		}
	}
	return out, true
}

func (c *Client) fetchRSSChain(ctx context.Context, sourceKey, path, fallbackUser string, opts Options) model.ScanResult {
	res := model.ScanResult{SourceKey: sourceKey}
	maxPages := max(opts.MaxPages, 1)

	target := opts.Count
	if target <= 0 {
		target = 20
	}

	var (
		cursor       string
		seenInScan   = make(map[string]struct{})
		scannedIDs   []string
		topAnchorIDs []string
		matched      []model.Tweet
		rawTotal     int
		reachedStop  bool
		exhausted    bool
		lastErr      error
	)

	for page := 0; page < maxPages; page++ {
		tweets, nextMinID, label, err := c.fetchSingleRSSPage(ctx, path, cursor, fallbackUser)
		if err != nil {
			lastErr = err
			res.Attempts = append(res.Attempts, "rss:"+c.sanitizeErr(err))
			break
		}
		res.InstanceLabel = label
		res.Attempts = append(res.Attempts, "rss:"+label+":ok")
		if len(tweets) == 0 {
			exhausted = true
			break
		}
		rawTotal += len(tweets)
		for _, tw := range tweets {
			if _, dup := seenInScan[tw.ID]; dup {
				continue
			}
			seenInScan[tw.ID] = struct{}{}
			scannedIDs = append(scannedIDs, tw.ID)
			if page == 0 && len(topAnchorIDs) < 20 {
				topAnchorIDs = append(topAnchorIDs, tw.ID)
			}
			if _, hit := opts.StopAtIDs[tw.ID]; hit {
				reachedStop = true
				break
			}
			if opts.FilterReposts && tw.IsRepost {
				continue
			}
			if (opts.SkipPlainText || opts.MediaFilter != "") && tw.IsPlainText() {
				continue
			}
			if opts.MediaFilter != "" && !tw.HasMediaOfKind(opts.MediaFilter) {
				continue
			}
			matched = append(matched, tw)
		}
		if reachedStop {
			break
		}
		if len(opts.StopAtIDs) == 0 && len(matched) >= target {
			break
		}
		if nextMinID != "" && nextMinID == cursor {
			break
		}
		if nextMinID == "" {
			exhausted = true
			break
		}
		cursor = nextMinID
	}

	if lastErr != nil && (rawTotal == 0 || len(opts.StopAtIDs) > 0) {
		res.Status = model.FetchFailed
		res.Err = lastErr
		return res
	}
	res.ScannedIDs = scannedIDs
	res.TopAnchorIDs = model.NormalizeAnchorIDs(topAnchorIDs, 20)
	if len(opts.StopAtIDs) == 0 && len(matched) > target {
		matched = matched[:target]
	}
	res.Tweets = matched

	switch {
	case len(opts.StopAtIDs) > 0 && !reachedStop && !exhausted:
		res.Status = model.FetchIncomplete
		res.Complete = false
	case len(matched) > 0:
		res.Status = model.FetchSuccess
		res.Complete = true
	case rawTotal == 0:
		res.Status = model.FetchEmpty
		res.Complete = true
	default:
		res.Status = model.FetchFilteredEmpty
		res.Complete = true
	}
	return res
}

func (c *Client) fetchHTMLChain(ctx context.Context, sourceKey, path, fallbackUser string, opts Options) model.ScanResult {
	res := model.ScanResult{SourceKey: sourceKey}
	maxPages := max(opts.MaxPages, 1)
	target := opts.Count
	if target <= 0 {
		target = 20
	}

	var (
		cursor       string
		seenInScan   = make(map[string]struct{})
		scannedIDs   []string
		topAnchorIDs []string
		matched      []model.Tweet
		rawTotal     int
		reachedStop  bool
		exhausted    bool
		lastErr      error
	)

	for page := 0; page < maxPages; page++ {
		parsed, label, err := c.fetchSingleHTMLPage(ctx, path, cursor, fallbackUser)
		if err != nil {
			lastErr = err
			res.Attempts = append(res.Attempts, "html:"+c.sanitizeErr(err))
			break
		}
		res.InstanceLabel = label
		res.Attempts = append(res.Attempts, "html:"+label+":ok")
		if parsed.Kind == PageEmpty {
			exhausted = true
			break
		}
		rawTotal += parsed.RawItemCount
		for _, tw := range parsed.Tweets {
			if _, dup := seenInScan[tw.ID]; dup {
				continue
			}
			seenInScan[tw.ID] = struct{}{}
			scannedIDs = append(scannedIDs, tw.ID)
			if page == 0 && len(topAnchorIDs) < 20 {
				topAnchorIDs = append(topAnchorIDs, tw.ID)
			}
			if _, hit := opts.StopAtIDs[tw.ID]; hit {
				reachedStop = true
				break
			}
			if opts.FilterReposts && tw.IsRepost {
				continue
			}
			if (opts.SkipPlainText || opts.MediaFilter != "") && tw.IsPlainText() {
				continue
			}
			if opts.MediaFilter != "" && !tw.HasMediaOfKind(opts.MediaFilter) {
				continue
			}
			matched = append(matched, tw)
		}
		if reachedStop {
			break
		}
		if len(opts.StopAtIDs) == 0 && len(matched) >= target {
			break
		}
		if parsed.NextCursor != "" && parsed.NextCursor == cursor {
			break
		}
		if parsed.NextCursor == "" {
			exhausted = true
			break
		}
		cursor = parsed.NextCursor
	}

	if lastErr != nil && (rawTotal == 0 || len(opts.StopAtIDs) > 0) {
		res.Status = model.FetchFailed
		res.Err = lastErr
		return res
	}
	res.ScannedIDs = scannedIDs
	res.TopAnchorIDs = model.NormalizeAnchorIDs(topAnchorIDs, 20)
	if len(opts.StopAtIDs) == 0 && len(matched) > target {
		matched = matched[:target]
	}
	res.Tweets = matched

	switch {
	case len(opts.StopAtIDs) > 0 && !reachedStop && !exhausted:
		res.Status = model.FetchIncomplete
		res.Complete = false
	case len(matched) > 0:
		res.Status = model.FetchSuccess
		res.Complete = true
	case rawTotal == 0:
		res.Status = model.FetchEmpty
		res.Complete = true
	default:
		res.Status = model.FetchFilteredEmpty
		res.Complete = true
	}
	return res
}

func (c *Client) fetchSingleRSSPage(ctx context.Context, path, minID, fallbackUser string) ([]model.Tweet, string, string, error) {
	var lastErr error
	for _, inst := range c.orderedInstances() {
		endpoint := inst + path
		if minID != "" {
			endpoint += "?cursor=" + url.QueryEscape(minID)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", network.DefaultUserAgent)
		req.Header.Set("Accept", "application/rss+xml,application/xml,text/xml,*/*")

		resp, err := c.httpClient().Do(req)
		if err != nil {
			c.markFailed(inst)
			lastErr = fmt.Errorf("%s 请求失败: %w", c.label(inst), err)
			continue
		}
		body, readErr := network.ReadBodyLimited(resp.Body, maxRSSBytes)
		resp.Body.Close()
		if readErr != nil || resp.StatusCode >= 400 {
			c.markFailed(inst)
			if readErr != nil {
				lastErr = fmt.Errorf("%s 读取失败: %w", c.label(inst), readErr)
			} else {
				lastErr = fmt.Errorf("%s HTTP %d", c.label(inst), resp.StatusCode)
			}
			continue
		}
		tweets, parseErr := ParseRSS(bytes.NewReader(body), inst, fallbackUser)
		if parseErr != nil {
			c.markFailed(inst)
			lastErr = fmt.Errorf("%s RSS 解析失败: %w", c.label(inst), parseErr)
			continue
		}
		c.markHealthy(inst)
		nextMinID := strings.TrimSpace(resp.Header.Get("Min-Id"))
		return tweets, nextMinID, c.label(inst), nil
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的自建实例")
	}
	return nil, "", "", lastErr
}

func (c *Client) fetchSingleHTMLPage(ctx context.Context, path, cursor, fallbackUser string) (HTMLPage, string, error) {
	var lastErr error
	for _, inst := range c.orderedInstances() {
		endpoint := inst + path
		if cursor != "" {
			endpoint += "?cursor=" + url.QueryEscape(cursor)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", network.DefaultUserAgent)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,*/*")

		resp, err := c.httpClient().Do(req)
		if err != nil {
			c.markFailed(inst)
			lastErr = fmt.Errorf("%s 请求失败: %w", c.label(inst), err)
			continue
		}
		body, readErr := network.ReadBodyLimited(resp.Body, maxHTMLBytes)
		resp.Body.Close()
		if readErr != nil || resp.StatusCode >= 400 {
			c.markFailed(inst)
			if readErr != nil {
				lastErr = fmt.Errorf("%s 读取失败: %w", c.label(inst), readErr)
			} else {
				lastErr = fmt.Errorf("%s HTTP %d", c.label(inst), resp.StatusCode)
			}
			continue
		}
		parsed, parseErr := ParseTimelineHTML(bytes.NewReader(body), inst, fallbackUser)
		if parseErr != nil {
			c.markFailed(inst)
			lastErr = fmt.Errorf("%s HTML 解析失败: %w", c.label(inst), parseErr)
			continue
		}
		if parsed.Kind == PageChallenge {
			c.markFailed(inst)
			lastErr = fmt.Errorf("%s 返回登录/维护/异常页", c.label(inst))
			continue
		}
		c.markHealthy(inst)
		return parsed, c.label(inst), nil
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的自建实例")
	}
	return HTMLPage{}, "", lastErr
}

func (c *Client) sanitizeErr(err error) string {
	if c.Sanitizer != nil {
		return c.Sanitizer.Error(err)
	}
	if err == nil {
		return ""
	}
	return err.Error()
}
