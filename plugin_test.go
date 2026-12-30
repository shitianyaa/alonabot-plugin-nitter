package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AlonaBot/AlonaBot/plugintest"
	"github.com/AlonaBot/AlonaBot/sdk/ai/llm"
	"github.com/AlonaBot/AlonaBot/sdk/message"
)

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 255, G: 100, B: 50, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestPluginEndToEndCoreCommandsAndPreview(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("AlonaBot v0.8.0 Core internal/core/message/reply_store.go constructs an invalid file: URI for Windows drive-letter paths")
	}
	pngBytes := tinyPNG(t)

	var (
		mu       sync.Mutex
		nitterEP = map[string]string{}
	)

	nitterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pic/media/photo1.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
			return
		}
		mu.Lock()
		body, ok := nitterEP[r.URL.Path]
		mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(body))
	}))
	defer nitterSrv.Close()

	fxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nasa/status/90001" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{
				"code": 200,
				"tweet": {
					"id": "90001",
					"url": "https://x.com/nasa/status/90001",
					"text": "Artemis launch window confirmed for tomorrow.",
					"created_timestamp": 1735473600,
					"author": {"name": "NASA", "screen_name": "nasa"},
					"media": {"photos": [{"url": "%s/pic/media/photo1.png"}]}
				}
			}`, nitterSrv.URL)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer fxSrv.Close()

	prevFx, prevVx := fxBaseURLOverride, vxBaseURLOverride
	fxBaseURLOverride = fxSrv.URL
	vxBaseURLOverride = fxSrv.URL
	t.Cleanup(func() {
		fxBaseURLOverride = prevFx
		vxBaseURLOverride = prevVx
	})

	mu.Lock()
	nasaRSS := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:dc="http://purl.org/dc/elements/1.1/"><channel><title>NASA</title>
<item>
  <title><![CDATA[Hello Mars Rover Update]]></title>
  <dc:creator>@nasa</dc:creator>
  <description><![CDATA[Hello Mars Rover Update <img src="%s/pic/media/photo1.png" />]]></description>
  <pubDate>Mon, 29 Dec 2026 12:00:00 GMT</pubDate>
  <guid>https://nitter.local/nasa/status/80002</guid>
  <link>https://nitter.local/nasa/status/80002</link>
</item>
<item>
  <title><![CDATA[Text only mission briefing]]></title>
  <dc:creator>@nasa</dc:creator>
  <description><![CDATA[Text only mission briefing]]></description>
  <pubDate>Mon, 29 Dec 2026 11:00:00 GMT</pubDate>
  <guid>https://nitter.local/nasa/status/80001</guid>
  <link>https://nitter.local/nasa/status/80001</link>
</item>
</channel></rss>`, nitterSrv.URL)
	emptyRSS := `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Empty</title></channel></rss>`
	nitterEP["/nasa/rss"] = nasaRSS
	nitterEP["/nasa/media/rss"] = nasaRSS
	nitterEP["/spacex/rss"] = emptyRSS
	nitterEP["/esa/rss"] = emptyRSS
	mu.Unlock()

	groupChat := plugintest.Group("g1")
	groupSID := message.SID(plugintest.InstanceID, message.ChatGroup, "g1", "")

	row := map[string]any{
		"name":                   "科技组",
		"enabled":                true,
		"watch_users":            []string{"nasa"},
		"push_targets":           []string{groupSID},
		"check_interval_minutes": 30,
		"daily_check_times":      []string{"10:30", "10:31"},
		"notify_no_updates":      true,
		"filter_reposts":         true,
		"media_mode":             "full",
		"translate_enabled":      false,
	}
	rows := []any{map[string]any{"blogger": row}}
	cfg := map[string]any{
		"fetch": map[string]any{
			"backend":   "nitter",
			"instances": []string{nitterSrv.URL},
		},
		"query": map[string]any{
			"default_limit":    5,
			"filter_reposts":   true,
			"filter_sensitive": true,
		},
		"preview": map[string]any{"enabled": true},
		"content": map[string]any{
			"send_images":       true,
			"send_videos":       false,
			"translate_enabled": true,
			"translate_model":   "",
		},
		"push": map[string]any{"tweet_groups": rows},
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}

	p := New()
	admin := plugintest.User{ID: "admin1", Name: "Admin"}
	normal := plugintest.User{ID: "user1", Name: "Alice"}

	clock := plugintest.NewClock(time.Date(time.Now().Year()+1, 1, 1, 10, 23, 0, 0, time.FixedZone("CST", 8*3600)))
	h := plugintest.New(t).
		WithClock(clock).
		Plugin(p).
		Config(p, string(cfgBytes)).
		Admin(admin.ID).
		LLM(func(_ context.Context, req llm.Request) (llm.Response, error) {
			return llm.Response{Text: "【译文】测试中文翻译"}, nil
		}).
		Start()

	// 启动与热更新都应在同一次配置提交中补齐 ID，后续编辑保留该 ID。
	groupID := func() string {
		return p.Config().Object("push").TemplateList("tweet_groups")[0].String("id")
	}
	if groupID() == "" {
		t.Fatal("missing group ID after startup")
	}
	row["name"] = "新分组"
	if err := p.UpdateConfig().Set("push.tweet_groups", rows).Apply(); err != nil {
		t.Fatal(err)
	}
	id := groupID()
	if id == "" {
		t.Fatal("missing group ID after hot update")
	}
	row["id"], row["name"] = id, "科技组"
	if err := p.UpdateConfig().Set("push.tweet_groups", rows).Apply(); err != nil {
		t.Fatal(err)
	}
	if groupID() != id {
		t.Fatal("renaming a group changed its ID")
	}

	// 1. /推文帮助（无渲染服务时自动降级纯文本）
	res := h.Text(groupChat, normal, "/推文帮助")
	if len(res.Sends) == 0 || !strings.Contains(res.Sends[0].Text(), "/推文 <用户名或链接>") {
		t.Fatalf("expected help plain text reply, got %+v", res.Sends)
	}

	// 2. 确认 /推文 已接入 Core 的 LLM 服务。
	res = h.Text(groupChat, normal, "/推文 nasa 1")
	if !strings.Contains(joinSends(res.Sends), "【译文】测试中文翻译") {
		t.Fatalf("expected SDK translation in /推文 reply, got %+v", res.Sends)
	}

	// 3. /推图 通过 Core 投递图片附件。
	res = h.Text(groupChat, admin, "/推图 nasa 1 图片")
	if len(res.Sends) == 0 || countMedia(res.Sends) == 0 {
		t.Fatalf("expected /推图 reply with image media, sends=%+v", res.Sends)
	}

	// 4. 普通消息触发链接预览。
	res = h.Text(groupChat, normal, "快看这条 https://x.com/nasa/status/90001！")
	if len(res.Sends) == 0 || !strings.Contains(joinSends(res.Sends), "Artemis launch window") {
		t.Fatalf("expected passive link preview reply, got %+v", res.Sends)
	}

	// 5. 管理员权限校验：普通用户调用 /推文暂停 应被 Core 拒绝。
	resDenied := h.Text(groupChat, normal, "/推文暂停")
	if len(resDenied.Sends) != 0 || len(resDenied.Outcomes) != 0 {
		t.Fatalf("expected non-admin rejected for /推文暂停, got sends=%+v outcomes=%+v", resDenied.Sends, resDenied.Outcomes)
	}

	// 6. /博主导出 + /博主导入（验证 v0.8.0 UpdateConfig 热写回）
	res = h.Text(groupChat, admin, "/博主导出")
	if len(res.Sends) == 0 || !strings.Contains(res.Sends[0].Text(), "nasa") {
		t.Fatalf("expected nasa in /博主导出, got %+v", res.Sends)
	}
	res = h.Text(groupChat, admin, "/博主导入 spacex,esa 科技组")
	if len(res.Sends) == 0 || !strings.Contains(res.Sends[0].Text(), "导入 2 位博主") {
		t.Fatalf("expected successful blogger import, got %+v", res.Sends)
	}
	res = h.Text(groupChat, admin, "/博主导出 科技组")
	if len(res.Sends) == 0 || !strings.Contains(res.Sends[0].Text(), "nasa,spacex,esa") {
		t.Fatalf("expected hot-reloaded bloggers in export, got %+v", res.Sends)
	}

	// 7. /推文黑名单 查看 / 添加 / 删除
	res = h.Text(groupChat, admin, "/推文黑名单 添加 @SpamUser")
	if len(res.Sends) == 0 || !strings.Contains(res.Sends[0].Text(), "spamuser") {
		t.Fatalf("expected blacklist add reply, got %+v", res.Sends)
	}
	res = h.Text(groupChat, admin, "/推文黑名单 查看")
	if len(res.Sends) == 0 || !strings.Contains(res.Sends[0].Text(), "spamuser") {
		t.Fatalf("expected blacklist list reply, got %+v", res.Sends)
	}
	res = h.Text(groupChat, admin, "/推文黑名单 删除 spamuser")
	if len(res.Sends) == 0 || !strings.Contains(res.Sends[0].Text(), "移除 1 位作者") {
		t.Fatalf("expected blacklist remove reply, got %+v", res.Sends)
	}

	// 8. /推文检查（首轮建基线 -> 新增帖触发增量推送）
	mu.Lock()
	nitterEP["/nasa,spacex,esa/rss"] = nitterEP["/nasa/rss"]
	mu.Unlock()
	res = h.Text(groupChat, admin, "/推文检查 科技组")
	if len(res.Sends) == 0 || !strings.Contains(res.Sends[0].Text(), "首次建基线") {
		t.Fatalf("expected baseline summary on first /推文检查, got %+v", res.Sends)
	}
	mu.Lock()
	nitterEP["/nasa,spacex,esa/rss"] = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:dc="http://purl.org/dc/elements/1.1/"><channel><title>Merged</title>
<item>
  <title><![CDATA[Breaking Lunar Discovery]]></title>
  <dc:creator>@nasa</dc:creator>
  <description><![CDATA[Breaking Lunar Discovery]]></description>
  <pubDate>Mon, 29 Dec 2026 13:00:00 GMT</pubDate>
  <guid>https://nitter.local/nasa/status/80099</guid>
  <link>https://nitter.local/nasa/status/80099</link>
</item>
<item>
  <title><![CDATA[Hello Mars Rover Update]]></title>
  <dc:creator>@nasa</dc:creator>
  <description><![CDATA[Hello Mars Rover Update]]></description>
  <pubDate>Mon, 29 Dec 2026 12:00:00 GMT</pubDate>
  <guid>https://nitter.local/nasa/status/80002</guid>
  <link>https://nitter.local/nasa/status/80002</link>
</item>
</channel></rss>`
	mu.Unlock()
	res = h.Text(groupChat, admin, "/推文检查 科技组")
	// 订阅推送是主动消息，检查摘要才是命令回复。
	joinedCheck := joinSends(res.Sends)
	pushed := joinSends(h.TakeBackgroundSends())
	if !strings.Contains(pushed, "Breaking Lunar Discovery") || !strings.Contains(joinedCheck, "发现新推文 1 条") {
		t.Fatalf("expected incremental push + summary, got push=%q summary=%q", pushed, joinedCheck)
	}

	// 10:23 启动，配置多次热更新后仍在 10:30 由 Core 自然触发主动发送。
	mu.Lock()
	nitterEP["/nasa,spacex,esa/rss"] = strings.NewReplacer("80099", "80100", "Breaking Lunar Discovery", "Scheduled Lunar Update").Replace(nitterEP["/nasa,spacex,esa/rss"])
	mu.Unlock()
	clock.Advance(7 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	sent, err := h.WaitBackgroundSends(ctx, 1)
	if err != nil || !strings.Contains(joinSends(sent), "Scheduled Lunar Update") {
		t.Fatalf("scheduled push: %v, sends=%v", err, sent)
	}
	// 手动检查与定时任务串行，复查同一批内容不能再次投递。
	res = h.Text(groupChat, admin, "/推文检查 科技组")
	if !strings.Contains(joinSends(res.Sends), "暂无新推文") || len(h.TakeBackgroundSends()) != 0 {
		t.Fatalf("unexpected repeat: %+v", res.Sends)
	}

	// 定点与间隔在 10:30 重合，不应额外通知。10:31 仅命中上海时区的定点检查。
	clock.Advance(time.Minute)
	sent, err = h.WaitBackgroundSends(ctx, 1)
	if err != nil || len(sent) != 1 || !strings.Contains(joinSends(sent), "本次检查无新推文") {
		t.Fatalf("daily notice: %v, sends=%v", err, sent)
	}

	// 9. /推文暂停 -> /推文恢复 -> /推文清理
	res = h.Text(groupChat, admin, "/推文暂停 科技组")
	if len(res.Sends) == 0 || !strings.Contains(res.Sends[0].Text(), "已暂停") {
		t.Fatalf("expected pause reply, got %+v", res.Sends)
	}
	res = h.Text(groupChat, admin, "/推文恢复 科技组")
	if len(res.Sends) == 0 || !strings.Contains(res.Sends[0].Text(), "已恢复") {
		t.Fatalf("expected resume reply, got %+v", res.Sends)
	}
	res = h.Text(groupChat, admin, "/推文清理 科技组")
	if len(res.Sends) == 0 || !strings.Contains(res.Sends[0].Text(), "已重置") {
		t.Fatalf("expected clear progress reply, got %+v", res.Sends)
	}
}

func joinSends(sends []plugintest.Sent) string {
	var parts []string
	for _, s := range sends {
		parts = append(parts, s.Text())
	}
	return strings.Join(parts, "\n---\n")
}

func countMedia(sends []plugintest.Sent) int {
	n := 0
	for _, s := range sends {
		n += len(s.Media)
	}
	return n
}
