package model

import (
	"slices"
	"testing"
)

func TestStatusLinkExtraction(t *testing.T) {
	text := "看这个 https://x.com/NASA/status/1880000000000000001?s=20 和重复 https://twitter.com/nasa/status/1880000000000000001 以及非法 https://evil.example/nasa/status/12345 和 https://vxtwitter.com/i/status/1880000000000000002。"
	links := ExtractStatusLinks(text)
	if len(links) != 2 {
		t.Fatalf("expected 2 links, got %d: %+v", len(links), links)
	}
	if links[0].Username != "nasa" || links[0].StatusID != "1880000000000000001" {
		t.Fatalf("unexpected first link: %+v", links[0])
	}
	if links[1].Username != "" || links[1].StatusID != "1880000000000000002" {
		t.Fatalf("unexpected second link: %+v", links[1])
	}
}

func TestNormalizeAndCompare(t *testing.T) {
	for raw, want := range map[string]string{
		" @NASA ":                          "nasa",
		"https://x.com/NASA?s=21":          "nasa",
		"https://twitter.com/SpaceX/media": "spacex",
		"x.com/OpenAI":                     "openai",
		"https://x.com/home":               "",
		"https://x.com/i/lists/123456789":  "",
		"https://evil.example/nasa":        "",
		"bad/user":                         "",
	} {
		if got := NormalizeUsername(raw); got != want {
			t.Fatalf("NormalizeUsername(%q) = %q, want %q", raw, got, want)
		}
	}
	if got := NormalizeListID("https://x.com/i/lists/123456789?s=20"); got != "123456789" {
		t.Fatalf("NormalizeListID = %q", got)
	}
	if CompareStatusID("99", "100") >= 0 {
		t.Fatalf("expected 99 < 100")
	}
	anchors := NormalizeAnchorIDs([]string{"10", "bad", "10", "20", "30"}, 2)
	if !slices.Equal(anchors, []string{"10", "20"}) {
		t.Fatalf("unexpected anchors: %v", anchors)
	}
}
