package render

import (
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"strings"
	"testing"
	"time"
)

func TestPublicationTime(t *testing.T) {
	const id = "2138223049220731125"
	for _, tc := range []struct {
		tweet model.Tweet
		want  string
	}{
		{model.Tweet{ID: id, PublishedAt: time.Date(2026, 12, 31, 17, 1, 2, 0, time.UTC)}, "2027-01-01 01:01"},
		{model.Tweet{ID: id}, "2026-12-30 18:37"},
		{model.Tweet{ID: "42"}, ""},
	} {
		r := FormatTweet(tc.tweet, Options{MediaMode: model.MediaModeFull})
		for _, body := range []string{r.PlainText, r.MarkdownText} {
			if tc.want == "" && strings.Contains(body, "北京时间") || tc.want != "" && !strings.Contains(body, tc.want+"（北京时间）") {
				t.Errorf("unexpected publication time in %q", body)
			}
		}
	}
}
