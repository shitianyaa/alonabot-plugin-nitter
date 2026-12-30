//go:build live

package plugin

import (
	"bufio"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/media"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/network"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/render"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source"
)

func loadDotEnv(path string) map[string]string {
	out := make(map[string]string)
	if strings.TrimSpace(path) == "" {
		return out
	}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		out[k] = v
	}
	return out
}

func envOrMap(key string, m map[string]string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return strings.TrimSpace(m[key])
}

// TestLiveMirrorAndPublicResolvers 验证真实自建 Nitter/Shitter 实例、List 抓取、媒体下载与 Fx/Vx 链接解析。
// 运行方式：设置 NITTER_TEST_ENV_FILE=<.env路径> 或 NITTER_PROBE_INSTANCE，再执行 go test -tags=live -v -run TestLive .
// 所有输出与错误信息均经脱敏，不泄露自建实例地址或凭据。
func TestLiveMirrorAndPublicResolvers(t *testing.T) {
	dotenv := loadDotEnv(os.Getenv("NITTER_TEST_ENV_FILE"))
	instance := envOrMap("NITTER_PROBE_INSTANCE", dotenv)
	listID := envOrMap("NITTER_PROBE_LIST_ID", dotenv)
	if instance == "" {
		t.Skip("NITTER_PROBE_INSTANCE not configured; set NITTER_TEST_ENV_FILE or NITTER_PROBE_INSTANCE to run live smoke tests")
	}

	proxyURL := strings.TrimSpace(os.Getenv("NITTER_LIVE_API_PROXY"))
	if proxyURL == "" {
		proxyURL = strings.TrimSpace(os.Getenv("HTTPS_PROXY"))
	}
	if proxyURL == "" {
		proxyURL = strings.TrimSpace(os.Getenv("HTTP_PROXY"))
	}
	proxyEnabled := proxyURL != ""

	clients, err := network.NewClients(20*time.Second, 25*time.Second, proxyEnabled, "api", proxyURL)
	if err != nil {
		t.Fatalf("new clients: %v", err)
	}
	defer clients.CloseIdleConnections()

	san := network.NewSanitizer([]string{instance}, proxyURL)
	router := source.NewRouter("nitter", []string{instance}, clients, san)
	dl := &media.Downloader{MediaHTTP: clients.Media, NitterHTTP: clients.Nitter}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var sampleTweet model.Tweet

	t.Run("SelfHostedBloggerFetchAndMedia", func(t *testing.T) {
		user := envOrMap("NITTER_PROBE_USER", dotenv)
		if user == "" {
			user = "nasa"
		}
		start := time.Now()
		res := router.FetchBlogger(ctx, user, source.FetchOptions{
			Count:         5,
			MaxPages:      1,
			FilterReposts: true,
		})
		t.Logf("blogger=%s status=%s tweets=%d complete=%v elapsed=%s attempts=%v err=%q",
			user, res.Status, len(res.Tweets), res.Complete, time.Since(start).Round(time.Millisecond), res.Attempts, san.Error(res.Err))
		if res.Status == model.FetchFailed || len(res.Tweets) == 0 {
			t.Fatalf("self-hosted blogger fetch failed or empty: status=%s err=%s", res.Status, san.Error(res.Err))
		}
		sampleTweet = res.Tweets[0]
		rendered := render.FormatTweet(sampleTweet, render.Options{MediaMode: model.MediaModeFull})
		if strings.TrimSpace(rendered.PlainText) == "" {
			t.Fatalf("rendered plain text is empty for tweet %s", sampleTweet.ID)
		}

		// 找到第一条带图推文做真实下载与临时文件清理验证。
		for _, tw := range res.Tweets {
			if len(tw.Media) == 0 {
				continue
			}
			files, cleanup, dlErr := dl.PrepareTweet(ctx, tw, media.PrepareOptions{
				SendImages:   true,
				SendVideos:   false,
				Quality:      "medium",
				MaxSizeBytes: 15 << 20,
				TempDir:      t.TempDir(),
			})
			t.Logf("media test tweet=%s candidates=%d downloaded=%d err=%q",
				tw.ID, len(tw.Media), len(files), san.Error(dlErr))
			if len(files) > 0 {
				t.Logf("downloaded file mime=%s bytes=%d", files[0].MIME, files[0].Bytes)
				path := files[0].Path
				cleanup()
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Fatalf("expected temp media file cleaned up after cleanup()")
				}
				break
			}
			cleanup()
		}
	})

	if listID != "" {
		t.Run("SelfHostedListFetch", func(t *testing.T) {
			start := time.Now()
			res := router.FetchList(ctx, listID, source.FetchOptions{
				Count:         5,
				MaxPages:      1,
				FilterReposts: true,
			})
			t.Logf("list_id=%s status=%s tweets=%d complete=%v elapsed=%s attempts=%v err=%q",
				listID, res.Status, len(res.Tweets), res.Complete, time.Since(start).Round(time.Millisecond), res.Attempts, san.Error(res.Err))
			if res.Status == model.FetchFailed || len(res.Tweets) == 0 {
				t.Fatalf("self-hosted list fetch failed or empty: status=%s err=%s", res.Status, san.Error(res.Err))
			}
			if sampleTweet.ID == "" {
				sampleTweet = res.Tweets[0]
			}
		})
	}

	if sampleTweet.ID != "" {
		t.Run("PublicLinkResolveFxAndVx", func(t *testing.T) {
			link, ok := model.ParseStatusLink(sampleTweet.URL)
			if !ok {
				t.Fatalf("invalid sample status url: %s", sampleTweet.URL)
			}
			twFx, provFx, errFx := router.ResolveStatus(ctx, link, "FxTwitter")
			t.Logf("resolve(pref=FxTwitter): provider=%s id=%s author=@%s media=%d err=%q",
				provFx, twFx.ID, twFx.AuthorHandle, len(twFx.Media), san.Error(errFx))
			if errFx != nil {
				t.Fatalf("ResolveStatus(FxTwitter) failed: %s", san.Error(errFx))
			}
			twVx, provVx, errVx := router.ResolveStatus(ctx, link, "VxTwitter")
			t.Logf("resolve(pref=VxTwitter): provider=%s id=%s author=@%s media=%d err=%q",
				provVx, twVx.ID, twVx.AuthorHandle, len(twVx.Media), san.Error(errVx))
			if errVx != nil {
				t.Logf("VxTwitter preferred returned error (may be rate-limited/unavailable): %s", san.Error(errVx))
			}
		})
	}
}
