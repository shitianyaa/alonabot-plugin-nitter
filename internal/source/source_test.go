package source

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/network"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source/fxtwitter"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source/nitter"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source/vxtwitter"
)

func TestShitterBase64MediaAndSecretPrefixRSS(t *testing.T) {
	authorImgEnc := base64.RawURLEncoding.EncodeToString([]byte("media/GTestPhoto123.jpg"))
	cardImgEnc := base64.RawURLEncoding.EncodeToString([]byte("card_img/999/preview.jpg"))
	videoThumbEnc := base64.RawURLEncoding.EncodeToString([]byte("ext_tw_video_thumb/888/pu/img/thumb.jpg"))

	if !nitter.IsAuthorImageSrc("/my-key/pic/enc/" + authorImgEnc) {
		t.Fatalf("expected encoded author media to be detected")
	}
	if nitter.IsAuthorImageSrc("/my-key/pic/enc/" + cardImgEnc) {
		t.Fatalf("expected encoded card image NOT to be treated as author media")
	}
	if !nitter.IsAuthorImageSrc("/my-key/pic/enc/" + videoThumbEnc) {
		t.Fatalf("expected encoded video thumb to be detected")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/my-key/nasa/rss" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:dc="http://purl.org/dc/elements/1.1/">
<channel>
  <item>
    <title>Photo tweet</title>
    <dc:creator>@NASA</dc:creator>
    <link>https://shitter.local/my-key/NASA/status/2000000000000000002#m</link>
    <pubDate>Mon, 29 Dec 2026 10:00:00 GMT</pubDate>
    <description><![CDATA[<p>Hello space</p><img src="/my-key/pic/enc/%s" /><blockquote><img src="/my-key/pic/enc/%s" /><p>Quoted text</p></blockquote>]]></description>
  </item>
  <item>
    <title>Card only tweet</title>
    <dc:creator>@NASA</dc:creator>
    <link>https://shitter.local/my-key/NASA/status/2000000000000000001#m</link>
    <pubDate>Mon, 29 Dec 2026 09:00:00 GMT</pubDate>
    <description><![CDATA[<p>Only link card</p><img src="/my-key/pic/enc/%s" />]]></description>
  </item>
</channel>
</rss>`, authorImgEnc, authorImgEnc, cardImgEnc)
	}))
	defer srv.Close()

	inst := srv.URL + "/my-key"
	san := network.NewSanitizer([]string{inst}, "")
	client := nitter.NewClient([]string{inst}, srv.Client(), san)
	res := client.FetchUser(context.Background(), "nasa", nitter.Options{
		Count:         5,
		FilterReposts: true,
		SkipPlainText: false,
	})
	if res.Status != model.FetchSuccess || len(res.Tweets) != 2 {
		t.Fatalf("unexpected rss result: status=%s len=%d err=%v", res.Status, len(res.Tweets), res.Err)
	}
	if got := res.Tweets[0].PublishedAt.UTC().Format("2006-01-02 15:04"); got != "2026-12-29 10:00" {
		t.Fatalf("RSS time %s", got)
	}
	if !res.Tweets[0].HasMedia() || len(res.Tweets[0].Media) != 1 {
		t.Fatalf("expected first tweet to have 1 author media (excluding quote), got %+v", res.Tweets[0].Media)
	}
	if !strings.Contains(res.Tweets[0].Media[0].URL, "pbs.twimg.com/media/GTestPhoto123.jpg") {
		t.Fatalf("expected decoded pbs URL, got %q", res.Tweets[0].Media[0].URL)
	}
	if res.Tweets[1].HasMedia() {
		t.Fatalf("card-only tweet must be treated as plain text")
	}
	if res.InstanceLabel != "instance#1" {
		t.Fatalf("expected anonymized instance label, got %q", res.InstanceLabel)
	}
}

func TestListRSSFallbackToHTMLAndFxRepostGuard(t *testing.T) {
	var seenFxPaths []string
	fxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenFxPaths = append(seenFxPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"id":"3001","text":"hi","author":{"screen_name":"nasa","name":"NASA"},"media":{"all":[{"type":"photo","url":"https://pbs.twimg.com/media/A.jpg"}]}}]}`))
	}))
	defer fxSrv.Close()

	nitterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/i/lists/67890/rss":
			page := r.URL.Query().Get("cursor")
			if page == "" {
				page = "1"
			}
			if page > "5" {
				t.Errorf("read past fifth page %s", page)
			}
			if page != "5" {
				w.Header().Set("Min-Id", string(page[0]+1))
			}
			fmt.Fprintf(w, `<rss><channel><item><title>post</title><link>https://x.com/nasa/status/90%s</link></item></channel></rss>`, page)
		case "/i/lists/12345/rss":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/i/lists/12345":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body><div class="timeline">
				<div class="timeline-item"><div class="pinned"><span>Pinned</span></div><a class="tweet-link" href="/nasa/status/100"></a></div>
				<div class="timeline-item">
					<a class="tweet-link" href="/esa/status/9001#m"></a>
					<a class="fullname">ESA</a><a class="username">@esa</a>
					<div class="tweet-content">List post body</div>
					<div class="attachments"><a class="still-image" href="/pic/media%2FListPic.jpg"><img src="/pic/media%2FListPic.jpg" /></a></div>
				</div>
			</div></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer nitterSrv.Close()

	san := network.NewSanitizer([]string{nitterSrv.URL}, "")
	router := &Router{
		Backend:   "mix",
		Fx:        &fxtwitter.Client{BaseURL: fxSrv.URL, HTTP: fxSrv.Client()},
		Vx:        &vxtwitter.Client{HTTP: fxSrv.Client()},
		Nitter:    nitter.NewClient([]string{nitterSrv.URL}, nitterSrv.Client(), san),
		Sanitizer: san,
	}

	// 保留转推 + 过滤纯文本：必须走 /statuses，不能走 /media。
	_ = router.FetchBlogger(context.Background(), "nasa", FetchOptions{
		Count:         3,
		FilterReposts: false,
		SkipPlainText: true,
	})
	if len(seenFxPaths) != 1 || !strings.HasSuffix(seenFxPaths[0], "/statuses") {
		t.Fatalf("repost guard violated: paths=%v", seenFxPaths)
	}

	// List RSS 503 时自动回退 HTML，且跳过置顶帖。
	listRes := router.FetchList(context.Background(), "12345", FetchOptions{Count: 5})
	if listRes.Status != model.FetchSuccess || len(listRes.Tweets) != 1 || listRes.Tweets[0].ID != "9001" {
		t.Fatalf("unexpected list fallback result: %+v", listRes)
	}
	paged := router.FetchList(t.Context(), "67890", FetchOptions{MaxPages: ListPages, StopAtIDs: map[string]struct{}{"905": {}}})
	if !paged.Complete || len(paged.Tweets) != 4 || len(seenFxPaths) != 1 {
		t.Fatalf("mirror List pagination: %+v", paged)
	}
	media := listRes.Tweets[0].Media
	if len(media) != 1 || !media[0].FromInstance || media[0].URL != nitterSrv.URL+"/pic/media%2FListPic.jpg" || media[0].FallbackURL != "https://pbs.twimg.com/media/ListPic.jpg" {
		t.Fatalf("unexpected list image routes: %+v", media)
	}
}

func TestResolveStatusFallbackFxToVx(t *testing.T) {
	fxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer fxSrv.Close()

	vxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tweetID":"4242","user_screen_name":"nasa","user_name":"NASA","text":"from vx","tweetURL":"https://x.com/nasa/status/4242"}`))
	}))
	defer vxSrv.Close()

	router := &Router{
		Backend: "mix",
		Fx:      &fxtwitter.Client{BaseURL: fxSrv.URL, HTTP: fxSrv.Client()},
		Vx:      &vxtwitter.Client{BaseURL: vxSrv.URL, HTTP: vxSrv.Client()},
	}
	link, _ := model.ParseStatusLink("https://x.com/nasa/status/4242")
	tw, prov, err := router.ResolveStatus(context.Background(), link, "FxTwitter")
	if err != nil {
		t.Fatalf("expected VxTwitter fallback to succeed, got %v", err)
	}
	if prov != "VxTwitter" || tw.Text != "from vx" {
		t.Fatalf("unexpected resolved tweet: prov=%s tweet=%+v", prov, tw)
	}
}

// 第二页的临时错误不应重拉第一页，混合模式在 Fx 最终失败后才使用镜像。
func TestTimelinePageRetryAndMirrorFallback(t *testing.T) {
	var first, second, mirror atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2/profile/test/statuses":
			switch r.URL.Query().Get("cursor") {
			case "":
				first.Add(1)
				fmt.Fprint(w, `{"results":[{"id":"3","text":"first"}],"cursor":{"bottom":"next"}}`)
			case "next":
				switch second.Add(1) {
				case 1:
					w.WriteHeader(404)
				case 2:
					fmt.Fprint(w, `{"code":500}`)
				default:
					fmt.Fprint(w, `{"results":[{"id":"2","text":"second"}]}`)
				}
			default:
				t.Errorf("bad cursor")
			}
		case "/2/profile/other/statuses":
			w.WriteHeader(403)
		case "/other/rss":
			mirror.Add(1)
			fmt.Fprint(w, `<rss><channel><item><title>fallback</title><link>https://x.com/other/status/42</link></item></channel></rss>`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer srv.Close()
	router := &Router{Backend: "mix", Fx: &fxtwitter.Client{HTTP: srv.Client(), BaseURL: srv.URL}, Nitter: nitter.NewClient([]string{srv.URL}, srv.Client(), network.NewSanitizer([]string{srv.URL}, ""))}
	res := router.FetchBlogger(t.Context(), "test", FetchOptions{Count: 2, MaxPages: 2})
	if !res.Complete || len(res.Tweets) != 2 || res.Tweets[1].ID != "2" || first.Load() != 1 || second.Load() != 3 || mirror.Load() != 0 || len(res.Attempts) != 4 {
		t.Fatalf("page retry %+v", res)
	}
	other := router.FetchBlogger(t.Context(), "other", FetchOptions{Count: 1})
	if !other.Complete || len(other.Tweets) != 1 || mirror.Load() != 1 || len(other.Attempts) != 3 {
		t.Fatalf("fallback %+v", other)
	}
}
