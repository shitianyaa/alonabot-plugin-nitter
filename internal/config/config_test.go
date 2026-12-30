package config

import (
	"slices"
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
	if bRow["name"] != "科技组" || bRow["id"] != "tech" {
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

	// 验证自动分配与去重分组 ID。
	assigned, changed := EnsureGroupIDs([]model.Group{
		{ID: "grp_keep", Name: "保留"},
		{ID: "", Name: "新建"},
		{ID: "grp_keep", Name: "复制"},
	})
	if !changed {
		t.Fatalf("expected EnsureGroupIDs changed=true")
	}
	if assigned[0].ID != "grp_keep" {
		t.Fatalf("existing unique ID must be preserved, got %q", assigned[0].ID)
	}
	if assigned[1].ID == "" || assigned[2].ID == "" || assigned[1].ID == assigned[2].ID || assigned[2].ID == "grp_keep" {
		t.Fatalf("expected unique auto-assigned IDs, got %+v", assigned)
	}
	if _, changedAgain := EnsureGroupIDs(assigned); changedAgain {
		t.Fatalf("second EnsureGroupIDs pass should be idempotent")
	}
}
