package translate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
)

type fakeGen struct {
	calls int
	fn    func(call int, system, prompt string) (string, error)
}

func (f *fakeGen) Generate(_ context.Context, _, system, prompt string) (string, error) {
	f.calls++
	return f.fn(f.calls, system, prompt)
}

func TestNeedsTranslation(t *testing.T) {
	if NeedsTranslation("今天天气真不错 https://x.com/nasa/status/1 @nasa") {
		t.Fatalf("Chinese tweet should not require translation")
	}
	if !NeedsTranslation("NASA launches a new space telescope today!") {
		t.Fatalf("English tweet should require translation")
	}
	if !NeedsTranslation("新しいロケットを打ち上げました") {
		t.Fatalf("Japanese tweet with kanji should still require translation")
	}
}

func TestBatchBisectFallback(t *testing.T) {
	tweets := []model.Tweet{
		{ID: "1", Text: "First English tweet"},
		{ID: "2", Text: "Second English tweet"},
	}
	gen := &fakeGen{
		fn: func(call int, system, prompt string) (string, error) {
			if system != "" {
				// 首次批量失败，触发二分拆批回退到单条翻译。
				return "", errors.New("max output tokens")
			}
			if strings.Contains(prompt, "First") {
				return "第一条中文译文", nil
			}
			return "第二条中文译文", nil
		},
	}
	Enrich(context.Background(), gen, tweets, Options{BatchEnabled: true, BatchSize: 10})
	if tweets[0].TranslatedText != "第一条中文译文" || tweets[1].TranslatedText != "第二条中文译文" {
		t.Fatalf("unexpected translations after bisect: %+v", tweets)
	}
}
