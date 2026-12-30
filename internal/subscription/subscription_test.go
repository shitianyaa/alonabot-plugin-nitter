package subscription

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AlonaBot/AlonaBot/sdk/message"
	"github.com/AlonaBot/AlonaBot/sdk/send"
	"github.com/AlonaBot/AlonaBot/sdk/sqlitedb"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/config"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/delivery"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/media"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/network"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/runenv"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/source"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/store"
)

type recordTransport struct {
	failUpload     bool
	partialTarget  string
	forwardUnknown bool
	mu             sync.Mutex
	sends          map[string][]string // targetSID -> rendered texts
}

func newRecordTransport() *recordTransport {
	return &recordTransport{sends: make(map[string][]string)}
}

func (r *recordTransport) Send(_ context.Context, sid string, content message.Content, _ ...send.Options) (*message.SendResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	text := ""
	switch v := content.(type) {
	case message.TextSegment:
		text = v.Text
	case message.Chain:
		text = v.Text()
	default:
		text = fmt.Sprint(v)
	}
	r.sends[sid] = append(r.sends[sid], text)
	if r.forwardUnknown {
		return &message.SendResult{Status: message.SendUnknown}, nil
	}
	if sid == r.partialTarget {
		return &message.SendResult{Status: message.SendPartial, PartResults: []message.PartResult{
			{Status: message.PartAccepted}, {Status: message.PartRejected},
		}}, nil
	}
	return &message.SendResult{Status: message.SendAccepted}, nil
}

func (r *recordTransport) MessageFormats(_ context.Context, _ string) (*message.OutboundDescription, error) {
	forward := message.SupportUnsupported
	if r.forwardUnknown {
		forward = message.SupportSupported
	}
	return &message.OutboundDescription{
		Formats: []message.Format{
			{Name: "forward", Status: forward},
			{Name: "text", Status: message.SupportSupported},
			{Name: "image", Status: message.SupportSupported},
		},
	}, nil
}

func (r *recordTransport) Upload(_ context.Context, path, _ string) (*message.MediaRef, error) {
	if r.failUpload {
		return nil, fmt.Errorf("upload interrupted")
	}
	return &message.MediaRef{Token: filepath.Base(path)}, nil
}

func (r *recordTransport) count(sid string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sends[sid])
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func openTestStore(t *testing.T) (store.DB, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "runtime.sqlite")
	raw, err := sqlitedb.OpenFile(ctx, dbPath)
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	for _, mig := range store.Migrations() {
		tx, err := raw.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin migration tx: %v", err)
		}
		if err := mig.Up(ctx, tx); err != nil {
			_ = tx.Rollback()
			t.Fatalf("run migration %d: %v", mig.ID, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit migration %d: %v", mig.ID, err)
		}
	}
	return store.DB{Override: raw}, raw
}

func buildRSS(items []struct {
	creator, id, title, imgURL string
}) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0" xmlns:dc="http://purl.org/dc/elements/1.1/"><channel><title>Feed</title>`)
	for _, it := range items {
		desc := it.title
		if it.imgURL != "" {
			desc += fmt.Sprintf(`<img src="%s" />`, it.imgURL)
		}
		fmt.Fprintf(&b, `<item><title><![CDATA[%s]]></title><dc:creator>@%s</dc:creator><description><![CDATA[%s]]></description><pubDate>Mon, 29 Dec 2026 12:00:00 GMT</pubDate><guid>https://nitter.local/%s/status/%s</guid><link>https://nitter.local/%s/status/%s</link></item>`,
			it.title, it.creator, desc, it.creator, it.id, it.creator, it.id)
	}
	b.WriteString(`</channel></rss>`)
	return b.String()
}

func TestSubscriptionPipelineInvariants(t *testing.T) {
	ctx := context.Background()
	st, rawDB := openTestStore(t)

	var (
		mu      sync.Mutex
		rssByEP = map[string]string{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pic/media/good.jpg" {
			_, _ = w.Write([]byte{0xff, 0xd8, 0xff, 0xe0, 0, 0})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/pic/media/fail") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		body, ok := rssByEP[r.URL.Path]
		mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	clients, err := network.NewClients(5*time.Second, 5*time.Second, false, "all", "")
	if err != nil {
		t.Fatalf("new clients: %v", err)
	}
	defer clients.CloseIdleConnections()

	san := network.NewSanitizer([]string{srv.URL}, "")
	// 屏蔽外网 pbs.twimg.com 回退，保证离线单测快速确定失败。
	offlineMedia := &http.Client{
		Timeout: 2 * time.Second,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasPrefix(req.URL.String(), srv.URL) {
				return http.DefaultTransport.RoundTrip(req)
			}
			return &http.Response{
				StatusCode: http.StatusBadGateway,
				Body:       http.NoBody,
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}),
	}
	rt := runenv.View{
		Snapshot: config.Snapshot{
			Fetch: config.FetchConfig{Backend: "nitter", Instances: []string{srv.URL}},
			Media: config.MediaConfig{SendImages: true, SendVideos: false, Quality: "high", MaxSizeBytes: 5 << 20},
		},
		Sanitizer:  san,
		Router:     source.NewRouter("nitter", []string{srv.URL}, clients, san),
		Downloader: &media.Downloader{MediaHTTP: offlineMedia, NitterHTTP: clients.Nitter},
		TempDir:    t.TempDir(),
	}

	tr := newRecordTransport()
	svc := NewService(nil, func() runenv.View { return rt }, st, delivery.NewService(), nil)
	svc.Transport = tr

	group := model.Group{
		ID:                "grp_main",
		Name:              "主订阅",
		Type:              model.GroupBlogger,
		Enabled:           true,
		WatchUsers:        []string{"alice", "bob"},
		PushTargets:       []string{"onebot:inst:group:100", "telegram:inst:group:200"},
		FilterReposts:     true,
		MaxTweetsPerCheck: 2,
		MediaMode:         model.MediaModeFull,
		OmitStatusURL:     true,
	}

	// 1) 首轮检查建立基线，绝不推送历史。
	mu.Lock()
	rssByEP["/alice,bob/rss"] = buildRSS([]struct{ creator, id, title, imgURL string }{
		{"alice", "1001", "old alice post", ""},
		{"bob", "1002", "old bob post", ""},
	})
	mu.Unlock()

	manual, msg := ResolveGroupForCheck([]model.Group{group}, group.PushTargets[1], "主订阅")
	if msg != "" || len(manual.PushTargets) != 1 || manual.PushTargets[0] != group.PushTargets[1] {
		t.Fatalf("manual targets: %v %s", manual.PushTargets, msg)
	}
	group.NotifyNoUpdates = true
	rep1, err := svc.RunGroupCheck(ctx, rt, group, CheckOptions{Reason: "interval"})
	if err != nil {
		t.Fatalf("baseline check failed: %v", err)
	}
	if rep1.Initialized != 2 || rep1.Delivered != 0 || rep1.NoUpdates {
		t.Fatalf("expected 2 initialized and 0 delivered, got %+v", rep1)
	}
	if tr.count("onebot:inst:group:100") != 0 || tr.count("telegram:inst:group:200") != 0 {
		t.Fatalf("baseline must not deliver any message")
	}

	// 2) 目标 A 拉黑 alice；新增 1 条 alice 新帖，应仅投递给目标 B，不影响目标 B。
	if _, err := svc.BlacklistAdd(ctx, "onebot:inst:group:100", []string{"@Alice"}); err != nil {
		t.Fatalf("blacklist add: %v", err)
	}
	mu.Lock()
	rssByEP["/alice,bob/rss"] = buildRSS([]struct{ creator, id, title, imgURL string }{
		{"alice", "1010", "new alice post", ""},
		{"alice", "1001", "old alice post", ""},
		{"bob", "1002", "old bob post", ""},
	})
	mu.Unlock()

	rep2, err := svc.RunGroupCheck(ctx, rt, group, CheckOptions{Manual: true, Reason: "incremental"})
	if err != nil {
		t.Fatalf("incremental check failed: %v", err)
	}
	if rep2.NewTweets != 1 || rep2.Delivered != 1 || rep2.Skipped != 1 {
		t.Fatalf("expected 1 new tweet delivered to 1 target, got %+v", rep2)
	}
	if tr.count("onebot:inst:group:100") != 0 || tr.count("telegram:inst:group:200") != 1 {
		t.Fatalf("blacklist isolation violated: targetA=%d targetB=%d",
			tr.count("onebot:inst:group:100"), tr.count("telegram:inst:group:200"))
	}

	// 3) 再次检查同一批内容，不应重复投递。
	rep3, err := svc.RunGroupCheck(ctx, rt, group, CheckOptions{Manual: true, Reason: "repeat"})
	if err != nil {
		t.Fatalf("repeat check failed: %v", err)
	}
	if !rep3.NoUpdates || rep3.Delivered != 0 || tr.count(group.PushTargets[0]) != 0 {
		t.Fatalf("expected no updates on repeat check, got %+v", rep3)
	}

	if _, err := svc.RunGroupCheck(ctx, rt, group, CheckOptions{Reason: "interval"}); err != nil || tr.count(group.PushTargets[0]) != 1 {
		t.Fatalf("scheduled no-update notice: %v", err)
	}
	// 4) MaxTweetsPerCheck 溢出：alice 在配置中靠前但推文更旧，两位博主共出现 3 条新帖，仅推送 2 条，第 3 条记 limit_skipped 且下轮不补发。
	mu.Lock()
	rssByEP["/alice,bob/rss"] = buildRSS([]struct{ creator, id, title, imgURL string }{
		{"bob", "2003", "bob newest 3", ""},
		{"bob", "2002", "bob mid 2", ""},
		{"alice", "2001", "alice older 1", ""},
		{"bob", "1002", "old bob post", ""},
		{"alice", "1010", "new alice post", ""},
	})
	mu.Unlock()

	tr.partialTarget = group.PushTargets[0]
	rep4, err := svc.RunGroupCheck(ctx, rt, group, CheckOptions{Manual: true, Reason: "overflow"})
	if err != nil {
		t.Fatalf("overflow check failed: %v", err)
	}
	if rep4.NewTweets != 2 {
		t.Fatalf("expected max_tweets_per_check=2 to cap at 2, got %+v", rep4)
	}
	tr.partialTarget = ""
	if rep4.Delivered != 2 || rep4.LimitSkipped != 1 || rep4.Partial != 2 || !strings.Contains(rep4.FormatSummary(), "部分成功 2 条次") {
		t.Fatalf("expected separate complete and partial deliveries: %+v", rep4)
	}
	var overflowState string
	if err := rawDB.QueryRow(`SELECT state FROM schedule_tweets WHERE group_key = ? AND status_id = '2001'`, group.Key()).Scan(&overflowState); err != nil {
		t.Fatalf("query overflow tweet state: %v", err)
	}
	if overflowState != "limit_skipped" {
		t.Fatalf("expected overflow tweet 2001 state=limit_skipped, got %q", overflowState)
	}
	rep4Next, err := svc.RunGroupCheck(ctx, rt, group, CheckOptions{Manual: true, Reason: "after-overflow"})
	if err != nil {
		t.Fatalf("after-overflow check failed: %v", err)
	}
	if !rep4Next.NoUpdates {
		t.Fatalf("limit_skipped tweet must not be re-pushed on next check, got %+v", rep4Next)
	}

	// 5) 暂停并恢复后重建基线：停机期间的新帖只更新水位不补发。
	rt.Snapshot.Groups = []model.Group{group}
	if _, err := svc.Pause(ctx, rt.Snapshot, "主订阅"); err != nil {
		t.Fatalf("pause: %v", err)
	}
	paused, err := st.IsPaused(ctx, group.Key())
	if err != nil || !paused {
		t.Fatalf("expected group paused=true, got %v err=%v", paused, err)
	}
	if report, err := svc.RunGroupCheck(ctx, rt, group, CheckOptions{Manual: true}); err != nil || !report.Paused {
		t.Fatalf("manual check bypassed pause: %+v %v", report, err)
	}
	if _, err := svc.Resume(ctx, rt.Snapshot, "主订阅"); err != nil {
		t.Fatalf("resume: %v", err)
	}
	mu.Lock()
	rssByEP["/alice,bob/rss"] = buildRSS([]struct{ creator, id, title, imgURL string }{
		{"bob", "3001", "posted while paused", ""},
		{"bob", "2003", "bob newest 3", ""},
		{"alice", "1010", "new alice post", ""},
	})
	mu.Unlock()
	repResume, err := svc.RunGroupCheck(ctx, rt, group, CheckOptions{Manual: true, Reason: "resume"})
	if err != nil {
		t.Fatalf("resume check failed: %v", err)
	}
	if repResume.Rebuilt != 2 || repResume.Delivered != 0 {
		t.Fatalf("expected 2 rebuilt sources and 0 delivered after resume, got %+v", repResume)
	}

	if _, err := svc.Resume(ctx, rt.Snapshot, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec("UPDATE schedule_sources SET last_success=? WHERE group_key=? AND source_key=?", time.Now().Add(-25*time.Hour).Unix(), group.Key(), "bob"); err != nil {
		t.Fatal(err)
	}
	if r, err := svc.RunGroupCheck(ctx, rt, group, CheckOptions{Reason: "interval"}); err != nil || r.Rebuilt != 1 {
		t.Fatalf("only stale source should rebuild: %+v %v", r, err)
	}

	t.Run("纯媒体准备重试耗尽", func(t *testing.T) {
		// 仅媒体模式准备失败 3 次耗尽进入 prepare_exhausted，之后不再无限重试。
		mediaGroup := model.Group{
			ID:            "grp_media",
			Name:          "纯图分组",
			Type:          model.GroupBlogger,
			Enabled:       true,
			WatchUsers:    []string{"imguser"},
			PushTargets:   []string{"telegram:inst:group:200"},
			FilterReposts: true,
			MediaMode:     model.MediaModeOnly,
		}
		mu.Lock()
		rssByEP["/imguser/media/rss"] = buildRSS([]struct{ creator, id, title, imgURL string }{
			{"imguser", "5000", "baseline", ""},
		})
		mu.Unlock()
		if _, err := svc.RunGroupCheck(ctx, rt, mediaGroup, CheckOptions{Manual: true}); err != nil {
			t.Fatalf("media baseline: %v", err)
		}
		mu.Lock()
		rssByEP["/imguser/media/rss"] = buildRSS([]struct{ creator, id, title, imgURL string }{
			{"imguser", "5001", "broken image post", srv.URL + "/pic/media/fail1.jpg"},
			{"imguser", "5000", "baseline", ""},
		})
		mu.Unlock()

		for attempt := 1; attempt <= 3; attempt++ {
			if _, err := svc.RunGroupCheck(ctx, rt, mediaGroup, CheckOptions{Manual: true}); err != nil {
				t.Fatalf("media attempt %d: %v", attempt, err)
			}
		}
		var state5001 string
		var attempts5001 int
		if err := rawDB.QueryRow(`SELECT state, prepare_attempts FROM schedule_tweets WHERE group_key = ? AND status_id = '5001'`, mediaGroup.Key()).Scan(&state5001, &attempts5001); err != nil {
			t.Fatalf("query prepare_exhausted: %v", err)
		}
		if state5001 != "prepare_exhausted" || attempts5001 != 3 {
			t.Fatalf("expected prepare_exhausted after 3 attempts, got state=%q attempts=%d", state5001, attempts5001)
		}
		rep4th, err := svc.RunGroupCheck(ctx, rt, mediaGroup, CheckOptions{Manual: true})
		if err != nil {
			t.Fatalf("media 4th check: %v", err)
		}
		if !rep4th.NoUpdates {
			t.Fatalf("exhausted media tweet must not retry on 4th check, got %+v", rep4th)
		}
		mu.Lock()
		rssByEP["/imguser/media/rss"] = buildRSS([]struct{ creator, id, title, imgURL string }{
			{"imguser", "5002", "photo", srv.URL + "/pic/media/good.jpg"},
			{"imguser", "5001", "previous", ""},
		})
		mu.Unlock()
		tr.failUpload = true
		if r, err := svc.RunGroupCheck(ctx, rt, mediaGroup, CheckOptions{}); err != nil || r.Pending != 1 || r.Skipped != 0 {
			t.Fatalf("upload failure must retain progress: %+v %v", r, err)
		}
		tr.failUpload = false
		mu.Lock()
		saved := rssByEP["/imguser/media/rss"]
		delete(rssByEP, "/imguser/media/rss")
		mu.Unlock()
		if r, err := svc.RunGroupCheck(ctx, rt, mediaGroup, CheckOptions{}); err != nil || r.FailedSources != 1 || r.NoUpdates {
			t.Fatalf("source outage: %+v %v", r, err)
		}
		mu.Lock()
		rssByEP["/imguser/media/rss"] = saved
		mu.Unlock()
		if r, err := svc.RunGroupCheck(ctx, rt, mediaGroup, CheckOptions{}); err != nil || r.Delivered != 1 {
			t.Fatalf("upload did not recover: %+v %v", r, err)
		}
	})
}

// 两个列表同时包含同一批推文。首个合并分块回执未知时，只补发确实未提交的尾部。
func TestInterruptedForwardAcrossLists(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t)
	type post = struct{ creator, id, title, imgURL string }
	var posts []post
	for id := 1016; id >= 1000; id-- {
		posts = append(posts, post{"nasa", fmt.Sprint(id), fmt.Sprintf("post-%d", id), ""})
	}
	body := buildRSS(posts)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	clients, err := network.NewClients(5*time.Second, 5*time.Second, false, "all", "")
	if err != nil {
		t.Fatal(err)
	}
	defer clients.CloseIdleConnections()
	urls := []string{server.URL}
	san := network.NewSanitizer(urls, "")
	view := runenv.View{Router: source.NewRouter("nitter", urls, clients, san), Sanitizer: san}
	view.Delivery.MergeTweetThreshold = 2
	svc := NewService(nil, func() runenv.View { return view }, st, delivery.NewService(), nil)
	tr := newRecordTransport()
	tr.forwardUnknown = true
	svc.Transport = tr
	g := model.Group{ID: "lists", Enabled: true, Type: model.GroupList, WatchLists: []string{"123456789", "987654321"}, PushTargets: []string{"ob:group:1"}, MediaMode: model.MediaModeFull}
	for _, key := range g.Sources() {
		if err := st.SaveWatermark(ctx, g.Key(), key, true, []string{"1000"}); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := svc.RunGroupCheck(ctx, view, g, CheckOptions{Reason: "interval"})
	if err != nil || rep.Unknown != 15 || rep.Pending != 1 || rep.Failed != 0 {
		t.Fatalf("first round: %+v %v", rep, err)
	}
	for _, key := range g.Sources() {
		wm, err := st.GetWatermark(ctx, g.Key(), key)
		if err != nil || len(wm.AnchorIDs) != 1 || wm.AnchorIDs[0] != "1000" {
			t.Fatalf("premature progress for %s: %+v %v", key, wm, err)
		}
	}
	if err := st.RecoverInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	tr.forwardUnknown = false
	rep, err = svc.RunGroupCheck(ctx, view, g, CheckOptions{Reason: "interval"})
	sends := tr.sends[g.PushTargets[0]]
	if err != nil || rep.Delivered != 1 || len(sends) != 2 || !strings.Contains(sends[1], "post-1001") {
		t.Fatalf("retry: %+v %v, sends=%v", rep, err, sends)
	}
	for _, key := range g.Sources() {
		wm, err := st.GetWatermark(ctx, g.Key(), key)
		if err != nil || len(wm.AnchorIDs) == 0 || wm.AnchorIDs[0] != "1016" {
			t.Fatalf("missing progress for %s: %+v %v", key, wm, err)
		}
	}
}

func TestRecoverInterruptedDeliveries(t *testing.T) {
	ctx := context.Background()
	st, db := openTestStore(t)
	const key, target = "tech", "ob:group:1"
	for _, id := range []string{"4001", "4002"} {
		if err := st.SetDeliveryState(ctx, key, id, target, "prepared", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	// 整批预标记必须原子提交，任一条尚未准备好就不能开始。
	if err := st.MarkSending(ctx, key, target, []string{"4001", "missing"}, true); err == nil {
		t.Fatal("missing record allowed batch to start")
	}
	if err := st.MarkSending(ctx, key, target, []string{"4002"}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TRIGGER fail_receipt BEFORE INSERT ON push_history BEGIN SELECT RAISE(ABORT,'audit failed'); END"); err != nil {
		t.Fatal(err)
	}
	rec := store.DeliveryRecord{GroupKey: key, StatusID: "4002", TargetSID: target, DeliveryStatus: model.DeliveryAccepted}
	if err := st.SaveReceipt(ctx, rec, "ref"); err == nil {
		t.Fatal("lost audit error")
	}
	if _, err := db.Exec("DROP TRIGGER fail_receipt"); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"before restart", "after restart"} {
		if stage == "after restart" {
			if err := st.RecoverInterrupted(ctx); err != nil {
				t.Fatal(err)
			}
		}
		retry, err := st.LoadTerminalTargets(ctx, key, "4001")
		if err != nil || len(retry) != 0 {
			t.Fatalf("%s: prepared should remain retryable: %v %v", stage, retry, err)
		}
		sent, err := st.LoadTerminalTargets(ctx, key, "4002")
		if err != nil || sent[target] != model.DeliveryUnknown {
			t.Fatalf("%s: uncertain delivery: %v %v", stage, sent, err)
		}
	}
}

func TestNextCheckBeijing(t *testing.T) {
	at := time.Date(2026, 12, 30, 12, 41, 34, 0, time.UTC)
	for _, tc := range []struct {
		interval int
		daily    []string
		want     string
	}{
		{30, nil, "2026-12-30T21:00:00+08:00"},
		{30, []string{"20:50", "20:40"}, "2026-12-30T20:50:00+08:00"},
		{0, []string{"08:00"}, "2026-12-31T08:00:00+08:00"},
	} {
		next := nextCheck(model.Group{CheckIntervalMinutes: tc.interval, DailyCheckTimes: tc.daily}, at)
		if got := next.Format(time.RFC3339); got != tc.want {
			t.Errorf("next check: got %s want %s", got, tc.want)
		}
	}
}
