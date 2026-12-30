package query

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AlonaBot/AlonaBot/sdk/message"
	"github.com/AlonaBot/AlonaBot/sdk/send"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/config"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/delivery"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/media"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/network"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/runenv"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source"
)

type stubTranslator struct{}

func (stubTranslator) Generate(_ context.Context, _, _, _ string) (string, error) {
	return "测试中文译文", nil
}

func makeTinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 10, G: 200, B: 80, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestManualQueryCooldownAndLinkPreview(t *testing.T) {
	pngBytes := makeTinyPNG(t)
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pic/media/p1.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case "/nasa/rss":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:dc="http://purl.org/dc/elements/1.1/"><channel><title>NASA</title>
<item>
  <title><![CDATA[Hello Mars Mission]]></title>
  <dc:creator>@nasa</dc:creator>
  <description><![CDATA[Hello Mars Mission <img src="%s/pic/media/p1.png" />]]></description>
  <pubDate>Mon, 29 Dec 2026 12:00:00 GMT</pubDate>
  <guid>https://nitter.local/nasa/status/70002</guid>
  <link>https://nitter.local/nasa/status/70002</link>
</item>
<item>
  <title><![CDATA[Plain text update]]></title>
  <dc:creator>@nasa</dc:creator>
  <description><![CDATA[Plain text update]]></description>
  <pubDate>Mon, 29 Dec 2026 11:00:00 GMT</pubDate>
  <guid>https://nitter.local/nasa/status/70001</guid>
  <link>https://nitter.local/nasa/status/70001</link>
</item>
</channel></rss>`, srvURL)
		case "/vx/nasa/status/90001":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"tweetID": "90001",
				"tweetURL": "https://x.com/nasa/status/90001",
				"text": "Vx fallback status preview",
				"user_name": "NASA",
				"user_screen_name": "nasa",
				"date_epoch": 1735473600
			}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	clients, err := network.NewClients(5*time.Second, 5*time.Second, false, "all", "")
	if err != nil {
		t.Fatalf("new clients: %v", err)
	}
	defer clients.CloseIdleConnections()

	san := network.NewSanitizer([]string{srv.URL}, "")
	router := source.NewRouter("nitter", []string{srv.URL}, clients, san)
	router.Fx.BaseURL = srv.URL + "/fx-fail"
	router.Vx.BaseURL = srv.URL + "/vx"

	cfg := config.Snapshot{
		Fetch:       config.FetchConfig{Backend: "nitter", Instances: []string{srv.URL}},
		Query:       config.QueryConfig{DefaultLimit: 5, Cooldown: 30 * time.Second, FilterReposts: true, FilterSensitive: true},
		Preview:     config.PreviewConfig{Enabled: true, PreferredSource: "FxTwitter", GroupMode: "blacklist", Groups: []string{"blocked_chat"}},
		Media:       config.MediaConfig{SendImages: false, SendVideos: false, Quality: "high", MaxSizeBytes: 5 << 20},
		Translation: config.TranslationConfig{Enabled: true, ShowOriginal: true},
		Delivery:    config.DeliveryConfig{MergeTweetThreshold: 0},
	}

	rt := runenv.View{
		Snapshot:   cfg,
		Sanitizer:  san,
		Router:     router,
		Downloader: &media.Downloader{MediaHTTP: clients.Media, NitterHTTP: clients.Nitter, AllowPrivate: true},
		TempDir:    t.TempDir(),
	}
	svc := NewService(func() runenv.View { return rt }, delivery.NewService(), stubTranslator{})

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }

	var sent []string
	target := ReplyTarget{
		SendFn: func(content message.Content, _ ...send.Options) (*message.SendResult, error) {
			switch v := content.(type) {
			case message.TextSegment:
				sent = append(sent, v.Text)
			case message.Chain:
				sent = append(sent, v.Text())
			default:
				sent = append(sent, fmt.Sprint(v))
			}
			return &message.SendResult{Status: message.SendAccepted}, nil
		},
		MessageFormatsFn: func(_ string) (*message.OutboundDescription, error) {
			return &message.OutboundDescription{
				Formats: []message.Format{
					{Name: "text", Status: message.SupportSupported},
				},
			}, nil
		},
	}

	// 1. /推文 查询 + 翻译 + 冷却命中。
	reply, err := svc.FetchAndDeliver(context.Background(), target, QueryRequest{
		SessionID: "test:group:g1",
		UserID:    "u1",
		Username:  "@nasa",
		Limit:     1,
		Config:    rt,
	})
	if err != nil || reply != "" {
		t.Fatalf("expected direct delivery with empty error reply, got reply=%q err=%v", reply, err)
	}
	if len(sent) != 1 || !strings.Contains(sent[0], "测试中文译文") || !strings.Contains(sent[0], "Hello Mars Mission") {
		t.Fatalf("unexpected /推文 sent payload: %+v", sent)
	}
	replyCD, err := svc.FetchAndDeliver(context.Background(), target, QueryRequest{
		SessionID: "test:group:g1",
		UserID:    "u1",
		Username:  "nasa",
		Limit:     1,
		Config:    rt,
	})
	if err != nil || !strings.Contains(replyCD, "操作过于频繁") {
		t.Fatalf("expected cooldown warning, got reply=%q err=%v", replyCD, err)
	}
	// 管理员免冷却 + 支持直接传入博主主页链接与单推状态链接。
	sent = nil
	replyAdmin, err := svc.FetchAndDeliver(context.Background(), target, QueryRequest{
		SessionID:      "test:group:g1",
		UserID:         "u1",
		BypassCooldown: true,
		Username:       "https://x.com/nasa/status/90001",
		Config:         rt,
	})
	if err != nil || replyAdmin != "" {
		t.Fatalf("expected single status link manual query to succeed, got reply=%q err=%v", replyAdmin, err)
	}
	if len(sent) != 1 || !strings.Contains(sent[0], "Vx fallback status preview") {
		t.Fatalf("unexpected single status manual query payload: %+v", sent)
	}

	// 2. 链接自动预览：Fx 失败自动回退 Vx + 同会话防抖 + 黑名单群跳过。
	sent = nil
	links := model.ExtractStatusLinks("看看 https://x.com/nasa/status/90001。")
	if err := svc.PreviewLinks(context.Background(), target, "test:group:g1", message.ChatGroup, "g1", links, rt); err != nil {
		t.Fatalf("preview links failed: %v", err)
	}
	if len(sent) != 1 || !strings.Contains(sent[0], "Vx fallback status preview") {
		t.Fatalf("expected Vx fallback preview, got %+v", sent)
	}
	// 60 秒内重复同链接应防抖。
	sent = nil
	_ = svc.PreviewLinks(context.Background(), target, "test:group:g1", message.ChatGroup, "g1", links, rt)
	if len(sent) != 0 {
		t.Fatalf("expected duplicate link debounced, got %+v", sent)
	}
	// 黑名单群跳过。
	_ = svc.PreviewLinks(context.Background(), target, "test:group:blocked_chat", message.ChatGroup, "blocked_chat", links, rt)
	if len(sent) != 0 {
		t.Fatalf("expected blacklisted group skipped, got %+v", sent)
	}

	// 平台没有明确回执时，手动检查不能报成功，链接自动解析应记录未送达原因。
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)
	uncertain := target
	uncertain.SendFn = func(message.Content, ...send.Options) (*message.SendResult, error) {
		return &message.SendResult{Status: message.SendUnknown}, fmt.Errorf("timeout %s", srv.URL)
	}
	const sid = "test:group:unconfirmed"
	reply, err = svc.FetchAndDeliver(context.Background(), uncertain, QueryRequest{SessionID: sid, Username: "nasa", BypassCooldown: true, Limit: 1, Config: rt})
	if err != nil || !strings.Contains(reply, "未确认") {
		t.Fatalf("unknown manual receipt: %q %v", reply, err)
	}
	if err := svc.PreviewLinks(context.Background(), uncertain, sid, message.ChatGroup, "unconfirmed", links, rt); err != nil {
		t.Fatal(err)
	}
	manual, preview := false, false
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte{10}) {
		var rec struct {
			Msg, Level, Status string
			Delivered, Unknown int
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(rec.Msg, sid) || strings.Contains(rec.Msg, srv.URL) {
			t.Fatal("summary includes private endpoint or target")
		}
		if rec.Level != "WARN" {
			continue
		}
		if rec.Unknown == 1 && rec.Delivered == 0 && strings.Contains(rec.Msg, "@nasa") {
			manual = true
		}
		if rec.Status == "unknown" && strings.Contains(rec.Msg, "90001") && strings.Contains(rec.Msg, "超时") {
			preview = true
		}
	}
	if !manual || !preview {
		t.Fatalf("missing unknown receipt logs: %s", logs.String())
	}
}
