package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
)

// PrepareGroupIDs 在 SDK 校验候选配置前补齐分组 ID，避免热更新回调再次提交配置。
func PrepareGroupIDs(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var root map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil, err
	}
	push, _ := root["push"].(map[string]any)
	rows, _ := push["tweet_groups"].([]any)
	seen := make(map[string]bool, len(rows))
	type missingID struct {
		key    string
		fields map[string]any
	}
	var pending []missingID
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, _ := row.(map[string]any)
		if len(entry) != 1 {
			continue // 非法模板交由 SDK 校验。
		}
		for key, value := range entry {
			fields, ok := value.(map[string]any)
			if !ok || (key != "blogger" && key != "list") {
				continue
			}
			id, _ := fields["id"].(string)
			id = strings.ToLower(strings.TrimSpace(id))
			if id == "" || seen[id] {
				pending = append(pending, missingID{key, fields})
			} else {
				seen[id] = true
			}
		}
	}
	if len(pending) == 0 {
		return raw, nil
	}
	// 先保留所有已有 ID。SDK 可重复准备同一份候选配置，生成结果必须一致。
	for i, group := range pending {
		data, err := json.Marshal(group.fields)
		if err != nil {
			return nil, err
		}
		for n := i; ; n++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			sum := sha256.Sum256(fmt.Appendf(nil, "%s:%d:%s", group.key, n, data))
			id := fmt.Sprintf("grp_%x", sum[:4])
			if !seen[id] {
				group.fields["id"] = id
				seen[id] = true
				break
			}
		}
	}
	return json.Marshal(root)
}
