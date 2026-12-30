package delivery

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/AlonaBot/AlonaBot/sdk/errcode"
	"github.com/AlonaBot/AlonaBot/sdk/message"
	"github.com/AlonaBot/AlonaBot/sdk/send"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/render"
)

type fakeTransport struct {
	desc     *message.OutboundDescription
	sent     []message.Content
	sendFn   func(idx int, c message.Content) (*message.SendResult, error)
	uploads  int
	failPath string
}

func (f *fakeTransport) Send(_ context.Context, _ string, content message.Content, _ ...send.Options) (*message.SendResult, error) {
	idx := len(f.sent)
	f.sent = append(f.sent, content)
	if f.sendFn != nil {
		return f.sendFn(idx, content)
	}
	return &message.SendResult{Status: message.SendAccepted}, nil
}

func (f *fakeTransport) MessageFormats(_ context.Context, _ string) (*message.OutboundDescription, error) {
	return f.desc, nil
}

func (f *fakeTransport) Upload(_ context.Context, path string, _ string) (*message.MediaRef, error) {
	f.uploads++
	if f.failPath != "" && f.failPath == path {
		return nil, errors.New("upload failure")
	}
	return &message.MediaRef{Token: "tok"}, nil
}

func sampleItem(id, text string, files ...MediaFile) Item {
	tw := model.Tweet{
		ID:           id,
		AuthorName:   "NASA",
		AuthorHandle: "nasa",
		Text:         text,
		URL:          "https://x.com/nasa/status/" + id,
	}
	return Item{
		Rendered: render.FormatTweet(tw, render.Options{MediaMode: model.MediaModeFull}),
		Files:    files,
	}
}

func TestOneBotForwardReceiptsAndFallback(t *testing.T) {
	tr := &fakeTransport{
		desc: &message.OutboundDescription{
			Formats: []message.Format{
				{Name: "forward", Status: message.SupportSupported},
				{Name: "image", Status: message.SupportSupported},
				{Name: "video", Status: message.SupportSupported},
			},
		},
		sendFn: func(_ int, _ message.Content) (*message.SendResult, error) {
			return &message.SendResult{Status: message.SendUnknown}, errors.New("timeout")
		},
	}
	svc := NewService()
	outs := svc.Deliver(context.Background(), tr, "ob:group:1", []Item{
		sampleItem("1", "first"),
		sampleItem("2", "second"),
	}, Options{
		MergeThreshold: 2,
	})
	// Unknown 绝不降级重发。
	if len(tr.sent) != 1 {
		t.Fatalf("expected 1 send attempt on Unknown, got %d", len(tr.sent))
	}
	if outs[0].Status != model.DeliveryUnknown || outs[1].Status != model.DeliveryUnknown {
		t.Fatalf("expected Unknown outcomes, got %+v", outs)
	}

	// 第二块明确拒绝时只降级该块，不重复第一块，后续分块继续发送。
	items := make([]Item, 31)
	for i := range items {
		items[i] = sampleItem(fmt.Sprint(i+1), "post")
	}
	tr.sent = nil
	tr.sendFn = func(i int, _ message.Content) (*message.SendResult, error) {
		if i == 1 {
			return &message.SendResult{Status: message.SendRejected}, nil
		}
		return &message.SendResult{Status: message.SendAccepted}, nil
	}
	outs = svc.Deliver(context.Background(), tr, "ob:group:1", items, Options{MergeThreshold: 2})
	if len(tr.sent) != 18 {
		t.Fatalf("expected 3 forwards and 15 direct sends, got %d", len(tr.sent))
	}
	for i, o := range outs {
		if o.Status != model.DeliveryAccepted || o.TweetID != items[i].Rendered.Tweet.ID {
			t.Fatalf("unexpected receipt %d: %+v", i, o)
		}
	}
}

func TestTelegramAlbumAndCaptionSplit(t *testing.T) {
	tr := &fakeTransport{
		desc: &message.OutboundDescription{
			Formats: []message.Format{
				{Name: "text", Status: message.SupportSupported, TextLimit: &message.TextLimit{Max: 4096}},
				{Name: "markdown", Status: message.SupportSupported},
				{Name: "image", Status: message.SupportSupported},
			},
			Combinations: []message.CombinationRule{
				{Name: "telegram.album"},
			},
		},
	}
	longText := strings.Repeat("a", 1200)
	svc := NewService()
	outs := svc.Deliver(context.Background(), tr, "tg:group:-1001", []Item{
		sampleItem("10", longText,
			MediaFile{Kind: model.MediaImage, Path: "a.jpg", MIME: "image/jpeg"},
			MediaFile{Kind: model.MediaImage, Path: "b.jpg", MIME: "image/jpeg"},
		),
	}, Options{})
	if len(outs) != 1 || outs[0].Status != model.DeliveryAccepted {
		t.Fatalf("expected accepted, got %+v", outs)
	}
	// 正文 > 1024 UTF-16，应先发 Markdown 正文，再发含 2 张图的相册链。
	if len(tr.sent) != 2 {
		t.Fatalf("expected 2 physical sends (markdown + album), got %d", len(tr.sent))
	}
	if _, ok := tr.sent[0].(message.MarkdownSegment); !ok {
		t.Fatalf("expected first send to be MarkdownSegment, got %T", tr.sent[0])
	}
	chain, ok := tr.sent[1].(message.Chain)
	if !ok || len(chain) != 2 {
		t.Fatalf("expected second send to be 2-item album chain, got %T (len=%d)", tr.sent[1], len(chain))
	}

	for _, status := range []message.SupportStatus{message.SupportUnsupported, message.SupportSupported} {
		tr.desc.Formats[1].Status = status
		tr.sent = nil
		item := sampleItem("11", strings.Repeat("文😀", 3100))
		out := svc.Deliver(context.Background(), tr, "tg:long", []Item{item}, Options{})
		var full strings.Builder
		for _, part := range tr.sent {
			seg, ok := part.(message.TextSegment)
			if !ok || utf16Len(seg.Text) > 4096 {
				t.Fatalf("bad chunk %T", part)
			}
			full.WriteString(seg.Text)
		}
		if len(out) != 1 || out[0].Status != model.DeliveryAccepted || full.String() != item.Rendered.PlainText {
			t.Fatal("long text lost or duplicated")
		}
	}
}

func TestQQOfficialMarkdownFallbackAndMemory(t *testing.T) {
	tr := &fakeTransport{
		desc: &message.OutboundDescription{
			Formats: []message.Format{
				{Name: "text", Status: message.SupportSupported},
				{Name: "markdown", Status: message.SupportSupported},
				{Name: "image", Status: message.SupportSupported},
			},
		},
		sendFn: func(_ int, c message.Content) (*message.SendResult, error) {
			if _, ok := c.(message.MarkdownSegment); ok {
				return &message.SendResult{Status: message.SendRejected}, errcode.PermissionDenied.New("markdown not enabled")
			}
			return &message.SendResult{Status: message.SendAccepted}, nil
		},
	}
	svc := NewService()
	outs := svc.Deliver(context.Background(), tr, "qq:group:open123", []Item{
		sampleItem("21", "hello qq"),
		sampleItem("22", "second qq"),
	}, Options{})
	if outs[0].Status != model.DeliveryAccepted || outs[1].Status != model.DeliveryAccepted {
		t.Fatalf("expected both accepted after plain fallback, got %+v", outs)
	}
	// 第 1 条尝试 Markdown 被拒后自动退纯文本（2 次调用）；第 2 条已记住降级直接发纯文本（1 次调用），共 3 次。
	if len(tr.sent) != 3 {
		t.Fatalf("expected 3 total calls (md reject + plain + remembered plain), got %d", len(tr.sent))
	}

	for _, tc := range []struct {
		result message.SendStatus
		want   model.DeliveryStatus
		calls  int
	}{
		{message.SendRejected, model.DeliveryPartial, 3}, {message.SendUnknown, model.DeliveryUnknown, 2},
	} {
		tr.sent = nil
		tr.sendFn = func(i int, _ message.Content) (*message.SendResult, error) {
			if i == 1 {
				return &message.SendResult{Status: tc.result}, nil
			}
			return &message.SendResult{Status: message.SendAccepted}, nil
		}
		photo := MediaFile{Kind: model.MediaImage}
		res := svc.Deliver(context.Background(), tr, "qq:other", []Item{sampleItem("23", "photos", photo, photo)}, Options{})
		if res[0].Status != tc.want || len(tr.sent) != tc.calls {
			t.Fatalf("mixed receipts: %+v, calls %d", res, len(tr.sent))
		}
	}
}

func TestSharedMediaAcrossTargets(t *testing.T) {
	for _, tc := range []struct {
		failPath string
		want     model.DeliveryStatus
		images   int
	}{
		{"", model.DeliveryAccepted, 2}, {"b.jpg", model.DeliveryPartial, 1},
	} {
		tr := &fakeTransport{failPath: tc.failPath}
		refs, err := UploadFiles(t.Context(), tr, []MediaFile{{Kind: model.MediaImage, Path: "a.jpg"}, {Kind: model.MediaImage, Path: "b.jpg"}})
		item := sampleItem("31", "multi target photo")
		item.Preuploaded, item.MediaErr = refs, err
		svc := NewService()
		for _, sid := range []string{"group:1", "group:2"} {
			out := svc.Deliver(t.Context(), tr, sid, []Item{item}, Options{})
			if out[0].Status != tc.want || len(tr.sent[len(tr.sent)-1].(message.Chain)) != 1+tc.images {
				t.Fatalf("target %s got %+v", sid, out)
			}
		}
		if tr.uploads != 2 {
			t.Fatalf("expected one attempt per file across targets, got %d", tr.uploads)
		}
	}
}
