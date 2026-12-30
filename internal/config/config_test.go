package config

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
)

func TestEncodeGroupsForPatchAndNormalizers(t *testing.T) {
	input := []model.Group{
		{
			ID:                   "tech",
			Name:                 "科技组",
			Type:                 model.GroupBlogger,
			Enabled:              true,
			WatchUsers:           []string{"nasa", "spacex"},
			PushTargets:          []string{"onebot:inst:group:100"},
			CheckIntervalMinutes: 30,
			DailyCheckTimes:      []string{"08:00"},
			FilterReposts:        true,
			FilterSensitive:      true,
			MaxTweetsPerCheck:    10,
			MediaMode:            model.MediaModeFull,
			OmitStatusURL:        true,
			TranslateEnabled:     true,
		},
		{
			Name:                 "AI List",
			Type:                 model.GroupList,
			Enabled:              false,
			WatchLists:           []string{"123456789"},
			PushTargets:          []string{"telegram:inst:group:200"},
			CheckIntervalMinutes: 60,
			MediaMode:            model.MediaModeOnly,
		},
	}

	encoded := EncodeGroupsForPatch(input)
	if len(encoded) != 2 {
		t.Fatalf("expected 2 encoded entries, got %d", len(encoded))
	}
	bRow, ok := encoded[0]["blogger"].(map[string]any)
	if !ok {
		t.Fatalf("expected blogger tagged key, got %+v", encoded[0])
	}
	if bRow["name"] != "科技组" || bRow["id"] != "tech" || bRow["max_tweets_per_check"] != 10 || bRow["filter_sensitive"] != true {
		t.Fatalf("unexpected blogger payload: %+v", bRow)
	}
	if users, ok := bRow["watch_users"].([]string); !ok || !slices.Equal(users, []string{"nasa", "spacex"}) {
		t.Fatalf("unexpected watch_users: %#v", bRow["watch_users"])
	}

	lRow, ok := encoded[1]["list"].(map[string]any)
	if !ok {
		t.Fatalf("expected list tagged key, got %+v", encoded[1])
	}
	if lists, ok := lRow["watch_lists"].([]string); !ok || !slices.Equal(lists, []string{"123456789"}) {
		t.Fatalf("unexpected watch_lists: %#v", lRow["watch_lists"])
	}

	// 验证自建实例去重与尾斜杠裁剪，且保留密钥路径。
	insts, err := normalizeInstances([]string{"http://127.0.0.1:8080/sec-key/", "http://127.0.0.1:8080/sec-key"})
	if err != nil {
		t.Fatalf("normalizeInstances failed: %v", err)
	}
	if !slices.Equal(insts, []string{"http://127.0.0.1:8080/sec-key"}) {
		t.Fatalf("unexpected normalized instances: %+v", insts)
	}
	if !slices.Equal(normalizeDailyTimes([]string{"8:5", "08:05", "25:99"}), []string{"08:05"}) {
		t.Fatalf("unexpected normalized daily times")
	}
}

func TestPrepareGroupIDs(t *testing.T) {
	raw := json.RawMessage(`{"other":9007199254740993,"push":{"tweet_groups":[
		{"blogger":{"name":"原组","id":"grp_keep"}},
		{"list":{"name":"复制","id":"GRP_KEEP"}},
		{"blogger":{"name":"新组"}},
		{"blogger":{"name":"新组"}}
	]}}`)
	prepare := func(input json.RawMessage) json.RawMessage {
		t.Helper()
		output, err := PrepareGroupIDs(t.Context(), input)
		if err != nil {
			t.Fatal(err)
		}
		return output
	}
	got := prepare(raw)
	if !bytes.Equal(prepare(raw), got) || !bytes.Equal(prepare(got), got) {
		t.Fatal("repeated config preparation changed group IDs")
	}
	var cfg struct {
		Other int64
		Push  struct {
			Groups []map[string]map[string]string `json:"tweet_groups"`
		}
	}
	if err := json.Unmarshal(got, &cfg); err != nil {
		t.Fatal(err)
	}
	rows := cfg.Push.Groups
	if cfg.Other != 9007199254740993 || len(rows) != 4 || rows[0]["blogger"]["id"] != "grp_keep" || rows[1]["list"]["name"] != "复制" {
		t.Fatalf("existing fields changed: %s", got)
	}
	seen := map[string]bool{}
	for _, row := range rows {
		for _, fields := range row {
			id := strings.ToLower(fields["id"])
			if id == "" || seen[id] {
				t.Fatalf("missing or duplicate group ID: %s", got)
			}
			seen[id] = true
		}
	}
}
