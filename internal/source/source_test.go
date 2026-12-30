package source

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
