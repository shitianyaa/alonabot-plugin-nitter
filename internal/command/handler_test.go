package command

import (
	"slices"
	"testing"
)

func TestParseBlacklistArgs(t *testing.T) {
	authors, target := parseBlacklistArgs("@Spam1,spam2，spam3 onebot:inst:group:100", "default:sid")
	if target != "onebot:inst:group:100" {
		t.Fatalf("expected explicit target sid, got %q", target)
	}
	if !slices.Equal(authors, []string{"@Spam1", "spam2", "spam3"}) {
		t.Fatalf("unexpected parsed authors: %+v", authors)
	}

	authors2, target2 := parseBlacklistArgs("user_a", "default:sid")
	if target2 != "default:sid" || !slices.Equal(authors2, []string{"user_a"}) {
		t.Fatalf("unexpected default target parse: target=%q authors=%+v", target2, authors2)
	}
}
