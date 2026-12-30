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
	blockedChat := plugintest.Group("g_blocked")
	groupSID := message.SID(plugintest.InstanceID, message.ChatGroup, "g1", "")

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
		"preview": map[string]any{
			"enabled":    true,
			"group_mode": "blacklist",
			"groups":     []string{"g_blocked"},
		},
		"content": map[string]any{
			"send_images":       true,
			"send_videos":       false,
			"translate_enabled": true,
			"translate_model":   "",
		},
		"push": map[string]any{
			"tweet_groups": []any{
				map[string]any{
					"blogger": map[string]any{
						"id":                     "tech",
						"name":                   "科技组",
						"enabled":                true,
						"watch_users":            []string{"nasa"},
						"push_targets":           []string{groupSID},
						"check_interval_minutes": 0,
						"filter_reposts":         true,
						"media_mode":             "full",
						"translate_enabled":      false,
					},
				},
			},
		},
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}

	p := New()
	admin := plugintest.User{ID: "admin1", Name: "Admin"}
	normal := plugintest.User{ID: "user1", Name: "Alice"}

	h := plugintest.New(t).
		Plugin(p).
		Config(p, string(cfgBytes)).
		Admin(admin.ID).
		LLM(func(_ context.Context, req llm.Request) (llm.Response, error) {
			return llm.Response{Text: "【译文】测试中文翻译"}, nil
		}).
		Start()

	// 1. /推文帮助（无渲染服务时自动降级纯文本）
	res := h.Text(groupChat, normal, "/推文帮助")
	if len(res.Sends) == 0 || !strings.Contains(res.Sends[0].Text(), "/推文 <用户名或链接>") {
		t.Fatalf("expected help plain text reply, got %+v", res.Sends)
	}

	// 2. /推文 nasa 1（含 AI 翻译 + 原文展示）
	res = h.Text(groupChat, normal, "/推文 nasa 1")
	if len(res.Sends) == 0 {
		t.Fatalf("expected /推文 reply, got none; outcomes=%+v", res.Outcomes)
	}
	joined := joinSends(res.Sends)
	if !strings.Contains(joined, "Hello Mars Rover Update") || !strings.Contains(joined, "【译文】测试中文翻译") {
		t.Fatalf("expected tweet text and translation in /推文 reply, got %q", joined)
	}

	// 2b. 普通用户立即重复查询触发内置 15 秒冷却
	resCool := h.Text(groupChat, normal, "/推文 nasa 1")
	if len(resCool.Sends) == 0 || !strings.Contains(resCool.Sends[0].Text(), "操作过于频繁") {
		t.Fatalf("expected cooldown notice for repeat manual query, got %+v", resCool.Sends)
	}

	// 3. /推图 nasa 1 图片（使用管理员验证免冷却 + 仅带图推文且携带图片附件）
	res = h.Text(groupChat, admin, "/推图 nasa 1 图片")
	if len(res.Sends) == 0 || countMedia(res.Sends) == 0 {
		t.Fatalf("expected /推图 reply with image media, sends=%+v", res.Sends)
	}

	// 4. 被动链接自动预览（启用群生效 + 同会话防抖 + 黑名单群跳过）
	res = h.Text(groupChat, normal, "快看这条 https://x.com/nasa/status/90001！")
	if len(res.Sends) == 0 || !strings.Contains(joinSends(res.Sends), "Artemis launch window") {
		t.Fatalf("expected passive link preview reply, got %+v", res.Sends)
	}
	resDup := h.Text(groupChat, normal, "再发一遍 https://x.com/nasa/status/90001")
	if len(resDup.Sends) != 0 {
		t.Fatalf("expected duplicate link preview debounced, got %+v", resDup.Sends)
	}
	resBlocked := h.Text(blockedChat, normal, "黑名单群 https://x.com/nasa/status/90001")
	if len(resBlocked.Sends) != 0 {
		t.Fatalf("expected blacklisted group skipped, got %+v", resBlocked.Sends)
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
