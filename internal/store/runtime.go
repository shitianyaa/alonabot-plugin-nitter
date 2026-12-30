package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/AlonaBot/AlonaBot/sdk/sqlitedb"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
)

const (
	PauseScopeAll     = "__all__"
	MaxSeenPerSource  = 300
	MaxAnchorIDs      = 20
	MaxPrepareAttempt = 3
)

// Watermark 表示单个来源的扫描水位与初始化状态。
type Watermark struct {
	Initialized bool
	AnchorIDs   []string
	UpdatedAt   int64
}

// SourceState 表示单个来源的上次成功时间及是否需重建基线。
type SourceState struct {
	LastSuccess     int64
	PendingRecovery bool
}

// DeliveryRecord 用于记录一条推送审计日志。
type DeliveryRecord struct {
	GroupKey       string
	SourceKey      string
	StatusID       string
	StatusURL      string
	TargetSID      string
	DeliveryStatus model.DeliveryStatus
	DeliveryError  string
}

// DB 包装数据库连接，生产期通过 sqlitedb.Open(ctx) 获取，测试可直接传入 sqlitedb.OpenFile。
type DB struct {
	Override *sql.DB
}

func (d DB) conn(ctx context.Context) (*sql.DB, error) {
	if d.Override != nil {
		return d.Override, nil
	}
	return sqlitedb.Open(ctx)
}

// RecoverInterrupted 在插件启动激活时恢复上次异常中断遗留的投递状态：
// 丢弃未提交的 prepared，将遗留 sending 结算为 unknown 并写入历史，避免重复盲发。
func (d DB) RecoverInterrupted(ctx context.Context) error {
	db, err := d.conn(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := time.Now().Unix()
	removed, err := tx.ExecContext(ctx, "DELETE FROM schedule_delivery WHERE state = 'prepared'")
	if err != nil {
		return err
	}
	prepared, err := removed.RowsAffected()
	if err != nil {
		return err
	}

	rows, err := tx.QueryContext(ctx, `SELECT group_key, status_id, target_sid FROM schedule_delivery WHERE state = 'sending'`)
	if err != nil {
		return err
	}
	type staleRow struct{ groupKey, statusID, targetSID string }
	var stale []staleRow
	for rows.Next() {
		var r staleRow
		if scanErr := rows.Scan(&r.groupKey, &r.statusID, &r.targetSID); scanErr != nil {
			rows.Close()
			return scanErr
		}
		stale = append(stale, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, r := range stale {
		if _, err := tx.ExecContext(ctx,
			`UPDATE schedule_delivery SET state = 'unknown', err_text = 'interrupted_while_sending', updated_at = ? WHERE group_key = ? AND status_id = ? AND target_sid = ?`,
			now, r.groupKey, r.statusID, r.targetSID,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO push_history (group_key, source_key, status_id, status_url, target_sid, delivery_status, delivery_error, pushed_at) VALUES (?, '', ?, '', ?, ?, 'interrupted_while_sending', ?)`,
			r.groupKey, r.statusID, r.targetSID, string(model.DeliveryUnknown), now,
		); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if prepared > 0 || len(stale) > 0 {
		slog.InfoContext(ctx, fmt.Sprintf("中断投递恢复完成，%d 条未提交可重试，%d 条回执未知不重发", prepared, len(stale)), "prepared", prepared, "unknown", len(stale))
	}
	return nil
}

// GetWatermark 读取指定分组和来源的水位记录。
func (d DB) GetWatermark(ctx context.Context, groupKey, sourceKey string) (Watermark, error) {
	db, err := d.conn(ctx)
	if err != nil {
		return Watermark{}, err
	}
	var initInt int
	var rawJSON string
	var updatedAt int64
	err = db.QueryRowContext(ctx,
		`SELECT initialized, status_ids_json, updated_at FROM scan_watermarks WHERE group_key = ? AND source_key = ?`,
		groupKey, sourceKey,
	).Scan(&initInt, &rawJSON, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Watermark{}, nil
	}
	if err != nil {
		return Watermark{}, err
	}
	var anchors []string
	_ = json.Unmarshal([]byte(rawJSON), &anchors)
	return Watermark{
		Initialized: initInt != 0,
		AnchorIDs:   model.NormalizeAnchorIDs(anchors, MaxAnchorIDs),
		UpdatedAt:   updatedAt,
	}, nil
}

// SaveWatermark 保存或更新来源的扫描水位与成功时间戳。
func (d DB) SaveWatermark(ctx context.Context, groupKey, sourceKey string, initialized bool, anchors []string) error {
	db, err := d.conn(ctx)
	if err != nil {
		return err
	}
	norm := model.NormalizeAnchorIDs(anchors, MaxAnchorIDs)
	encoded, _ := json.Marshal(norm)
	now := time.Now().Unix()
	initVal := 0
	if initialized {
		initVal = 1
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO scan_watermarks (group_key, source_key, initialized, status_ids_json, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(group_key, source_key) DO UPDATE SET
			initialized = excluded.initialized,
			status_ids_json = excluded.status_ids_json,
			updated_at = excluded.updated_at`,
		groupKey, sourceKey, initVal, string(encoded), now,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO schedule_sources (group_key, source_key, last_success, pending_recovery)
		VALUES (?, ?, ?, 0)
		ON CONFLICT(group_key, source_key) DO UPDATE SET
			last_success = excluded.last_success,
			pending_recovery = 0`,
		groupKey, sourceKey, now,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// GetSourceState 返回来源的上次成功时间和恢复基线标记。
func (d DB) GetSourceState(ctx context.Context, groupKey, sourceKey string) (SourceState, error) {
	db, err := d.conn(ctx)
	if err != nil {
		return SourceState{}, err
	}
	var st SourceState
	var pend int
	err = db.QueryRowContext(ctx,
		`SELECT last_success, pending_recovery FROM schedule_sources WHERE group_key = ? AND source_key = ?`,
		groupKey, sourceKey,
	).Scan(&st.LastSuccess, &pend)
	if errors.Is(err, sql.ErrNoRows) {
		return SourceState{}, nil
	}
	if err != nil {
		return SourceState{}, err
	}
	st.PendingRecovery = pend != 0
	return st, nil
}

// LoadSeenSet 返回指定来源已见推文集合（status_id -> handled）。
func (d DB) LoadSeenSet(ctx context.Context, groupKey, sourceKey string) (map[string]bool, error) {
	db, err := d.conn(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		`SELECT status_id, handled FROM seen_tweets WHERE group_key = ? AND source_key = ?`,
		groupKey, sourceKey,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]bool)
	for rows.Next() {
		var id string
		var handled int
		if err := rows.Scan(&id, &handled); err != nil {
			return nil, err
		}
		out[id] = handled != 0
	}
	return out, rows.Err()
}

// IsHandledInGroup 判断状态 ID 是否已在本分组任意来源完成终态处理（用于跨源去重）。
func (d DB) IsHandledInGroup(ctx context.Context, groupKey, statusID string) (bool, error) {
	db, err := d.conn(ctx)
	if err != nil {
		return false, err
	}
	var exists int
	err = db.QueryRowContext(ctx,
		`SELECT 1 FROM seen_tweets WHERE group_key = ? AND status_id = ? AND handled = 1 LIMIT 1`,
		groupKey, statusID,
	).Scan(&exists)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	err = db.QueryRowContext(ctx,
		`SELECT 1 FROM schedule_tweets WHERE group_key = ? AND status_id = ? AND state IN ('handled', 'limit_skipped', 'sensitive_filtered', 'media_policy_skipped', 'prepare_exhausted') LIMIT 1`,
		groupKey, statusID,
	).Scan(&exists)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return false, err
}

// MarkSeen 批量写入 seen_tweets 并裁剪超过 300 条的陈旧记录；已为 handled=1 的记录不会被降回 0。
func (d DB) MarkSeen(ctx context.Context, groupKey, sourceKey string, statusIDs []string, handled bool) error {
	if len(statusIDs) == 0 {
		return nil
	}
	db, err := d.conn(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := time.Now().Unix()
	hVal := 0
	if handled {
		hVal = 1
	}
	for _, raw := range statusIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO seen_tweets (group_key, source_key, status_id, seen_at, handled)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(group_key, source_key, status_id) DO UPDATE SET
				seen_at = excluded.seen_at,
				handled = MAX(seen_tweets.handled, excluded.handled)`,
			groupKey, sourceKey, id, now, hVal,
		); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM seen_tweets
		WHERE group_key = ? AND source_key = ?
		  AND status_id NOT IN (
			SELECT status_id FROM seen_tweets
			WHERE group_key = ? AND source_key = ?
			ORDER BY seen_at DESC, rowid DESC
			LIMIT ?
		  )`,
		groupKey, sourceKey, groupKey, sourceKey, MaxSeenPerSource,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// IncrementPrepareAttempt 累加单条推文的媒体准备失败次数，返回最新次数。
func (d DB) IncrementPrepareAttempt(ctx context.Context, groupKey, sourceKey, statusID string) (int, error) {
	db, err := d.conn(ctx)
	if err != nil {
		return 0, err
	}
	now := time.Now().Unix()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO schedule_tweets (group_key, status_id, source_key, state, prepare_attempts, updated_at)
		VALUES (?, ?, ?, 'prepare_failed', 1, ?)
		ON CONFLICT(group_key, status_id) DO UPDATE SET
			prepare_attempts = schedule_tweets.prepare_attempts + 1,
			state = CASE WHEN schedule_tweets.prepare_attempts + 1 >= ? THEN 'prepare_exhausted' ELSE 'prepare_failed' END,
			updated_at = excluded.updated_at`,
		groupKey, statusID, sourceKey, now, MaxPrepareAttempt,
	); err != nil {
		return 0, err
	}
	var attempts int
	err = db.QueryRowContext(ctx,
		`SELECT prepare_attempts FROM schedule_tweets WHERE group_key = ? AND status_id = ?`,
		groupKey, statusID,
	).Scan(&attempts)
	return attempts, err
}

// MarkTweetState 记录单条推文的调度终态（如 handled / limit_skipped / sensitive_filtered / prepare_exhausted）。
func (d DB) MarkTweetState(ctx context.Context, groupKey, sourceKey, statusID, state string) error {
	db, err := d.conn(ctx)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO schedule_tweets (group_key, status_id, source_key, state, prepare_attempts, updated_at)
		VALUES (?, ?, ?, ?, 0, ?)
		ON CONFLICT(group_key, status_id) DO UPDATE SET
			state = excluded.state,
			updated_at = excluded.updated_at`,
		groupKey, statusID, sourceKey, state, time.Now().Unix(),
	)
	return err
}

// LoadTerminalTargets 返回某条推文已经达到终态的目标集合（accepted/rejected/unknown/skipped/partial）。
func (d DB) LoadTerminalTargets(ctx context.Context, groupKey, statusID string) (map[string]model.DeliveryStatus, error) {
	db, err := d.conn(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		`SELECT target_sid, state FROM schedule_delivery WHERE group_key = ? AND status_id = ?`,
		groupKey, statusID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]model.DeliveryStatus)
	for rows.Next() {
		var sid, st string
		if err := rows.Scan(&sid, &st); err != nil {
			return nil, err
		}
		// 同组检查串行。上轮中断后即使尚未重启，也不能盲目重发已提交的消息。
		if st == "sending" {
			out[sid] = model.DeliveryUnknown
		} else if model.DeliveryStatus(st).Terminal() {
			out[sid] = model.DeliveryStatus(st)
		}
	}
	return out, rows.Err()
}

// MarkSending 在一次事务中只更新即将提交的消息。合并转发明确被拒降级时恢复为待发送。
func (d DB) MarkSending(ctx context.Context, groupKey, target string, ids []string, sending bool) error {
	db, err := d.conn(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	from, to := "prepared", "sending"
	if !sending {
		from, to = to, from
	}
	for _, id := range ids {
		res, err := tx.ExecContext(ctx, "UPDATE schedule_delivery SET state=?,updated_at=? WHERE group_key=? AND target_sid=? AND status_id=? AND state=?", to, time.Now().Unix(), groupKey, target, id, from)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return errors.New("投递状态不符合预期，停止提交")
		}
	}
	return tx.Commit()
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// SetDeliveryState 更新逐目标投递状态（prepared -> sending -> 终态）。
func (d DB) SetDeliveryState(ctx context.Context, groupKey, statusID, targetSID, state, messageRef, errText string) error {
	db, err := d.conn(ctx)
	if err != nil {
		return err
	}
	return setState(ctx, db, groupKey, statusID, targetSID, state, messageRef, errText)
}

func setState(ctx context.Context, db executor, groupKey, statusID, targetSID, state, messageRef, errText string) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO schedule_delivery (group_key, status_id, target_sid, state, message_ref, err_text, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(group_key, status_id, target_sid) DO UPDATE SET
			state = excluded.state,
			message_ref = excluded.message_ref,
			err_text = excluded.err_text,
			updated_at = excluded.updated_at`,
		groupKey, statusID, targetSID, state, messageRef, errText, time.Now().Unix(),
	)
	return err
}

// RecordPushHistory 写入轻量推送审计记录。
func (d DB) RecordPushHistory(ctx context.Context, rec DeliveryRecord) error {
	db, err := d.conn(ctx)
	if err != nil {
		return err
	}
	return addHistory(ctx, db, rec)
}

func addHistory(ctx context.Context, db executor, rec DeliveryRecord) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO push_history (group_key, source_key, status_id, status_url, target_sid, delivery_status, delivery_error, pushed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.GroupKey, rec.SourceKey, rec.StatusID, rec.StatusURL, rec.TargetSID,
		string(rec.DeliveryStatus), rec.DeliveryError, time.Now().Unix(),
	)
	return err
}

// SaveReceipt 原子记录平台回执和审计历史。提交失败时保留 sending 以避免盲目重发。
func (d DB) SaveReceipt(ctx context.Context, rec DeliveryRecord, ref string) error {
	db, err := d.conn(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := setState(ctx, tx, rec.GroupKey, rec.StatusID, rec.TargetSID, string(rec.DeliveryStatus), ref, rec.DeliveryError); err != nil {
		return err
	}
	if err := addHistory(ctx, tx, rec); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearProgress 重置指定分组（或空字符串表示全部分组）的已读进度、水位与调度状态。
func (d DB) ClearProgress(ctx context.Context, groupKey string) error {
	db, err := d.conn(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	tables := []string{"seen_tweets", "scan_watermarks", "schedule_sources", "schedule_tweets", "schedule_delivery"}
	for _, tbl := range tables {
		if groupKey == "" {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl+" WHERE group_key = ?", groupKey); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Pause 暂停指定作用域。
func (d DB) Pause(ctx context.Context, scopeKey string) error {
	db, err := d.conn(ctx)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO group_pause (scope_key,paused,updated_at) VALUES (?,1,?)
        ON CONFLICT(scope_key) DO UPDATE SET paused=1,updated_at=excluded.updated_at`, scopeKey, time.Now().Unix())
	return err
}

// Resume 在同一事务内标记原先被暂停的来源并解除暂停。重复恢复不影响正常分组的水位。
func (d DB) Resume(ctx context.Context, scopeKey string) error {
	db, err := d.conn(ctx)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	all := scopeKey == PauseScopeAll
	if _, err := tx.ExecContext(ctx, `UPDATE schedule_sources SET pending_recovery=1
        WHERE (? OR group_key=?) AND EXISTS (
            SELECT 1 FROM group_pause WHERE paused=1 AND (scope_key=group_key OR (? AND scope_key=?))
        )`, all, scopeKey, all, PauseScopeAll); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM group_pause WHERE ? OR scope_key=?", all, scopeKey); err != nil {
		return err
	}
	return tx.Commit()
}

// IsPaused 判断全局或指定分组当前是否处于暂停状态。
func (d DB) IsPaused(ctx context.Context, groupKey string) (bool, error) {
	db, err := d.conn(ctx)
	if err != nil {
		return false, err
	}
	var exists int
	err = db.QueryRowContext(ctx,
		`SELECT 1 FROM group_pause WHERE scope_key IN (?, ?) AND paused = 1 LIMIT 1`,
		PauseScopeAll, groupKey,
	).Scan(&exists)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return false, err
}

// BlacklistAdd 将一个或多个作者加入目标会话的跨分组黑名单。
func (d DB) BlacklistAdd(ctx context.Context, targetSID string, authors []string) ([]string, error) {
	db, err := d.conn(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	now := time.Now().Unix()
	var added []string
	for _, raw := range authors {
		u := model.NormalizeUsername(raw)
		if u == "" {
			continue
		}
		res, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO target_blacklist (target_sid, author_handle, created_at) VALUES (?, ?, ?)`,
			targetSID, u, now,
		)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added = append(added, u)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return added, nil
}

// BlacklistRemove 从目标会话的黑名单中移除指定作者。
func (d DB) BlacklistRemove(ctx context.Context, targetSID string, authors []string) ([]string, error) {
	db, err := d.conn(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var removed []string
	for _, raw := range authors {
		u := model.NormalizeUsername(raw)
		if u == "" {
			continue
		}
		res, err := tx.ExecContext(ctx,
			`DELETE FROM target_blacklist WHERE target_sid = ? AND author_handle = ?`,
			targetSID, u,
		)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			removed = append(removed, u)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return removed, nil
}

// BlacklistList 返回目标会话的黑名单作者（按字母升序）。
func (d DB) BlacklistList(ctx context.Context, targetSID string) ([]string, error) {
	db, err := d.conn(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		`SELECT author_handle FROM target_blacklist WHERE target_sid = ? ORDER BY author_handle ASC`,
		targetSID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// BlacklistSet 返回目标会话黑名单的快速查找集合。
func (d DB) BlacklistSet(ctx context.Context, targetSID string) (map[string]struct{}, error) {
	list, err := d.BlacklistList(ctx, targetSID)
	if err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, len(list))
	for _, u := range list {
		set[u] = struct{}{}
	}
	return set, nil
}
