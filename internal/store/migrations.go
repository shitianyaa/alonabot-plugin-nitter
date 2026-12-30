// Package store 封装受管 SQLite 运行态持久化（去重、水位、逐目标提交、黑名单、暂停态与投递审计）。
// 订阅分组声明由 AlonaBot 配置唯一托管，本包不建分组镜像表。
package store

import (
	"context"
	"database/sql"

	"github.com/AlonaBot/AlonaBot/sdk/sqlitedb"
)

// Migrations 返回插件受管 SQLite 的版本化迁移定义。
func Migrations() []sqlitedb.Migration {
	return []sqlitedb.Migration{
		{
			ID: 1,
			Up: func(ctx context.Context, tx *sql.Tx) error {
				stmts := []string{
					`CREATE TABLE IF NOT EXISTS seen_tweets (
						group_key TEXT NOT NULL,
						source_key TEXT NOT NULL,
						status_id TEXT NOT NULL,
						seen_at INTEGER NOT NULL,
						handled INTEGER NOT NULL DEFAULT 0,
						PRIMARY KEY (group_key, source_key, status_id)
					)`,
					`CREATE INDEX IF NOT EXISTS idx_seen_group_source ON seen_tweets(group_key, source_key, seen_at DESC)`,
					`CREATE TABLE IF NOT EXISTS scan_watermarks (
						group_key TEXT NOT NULL,
						source_key TEXT NOT NULL,
						initialized INTEGER NOT NULL DEFAULT 0,
						status_ids_json TEXT NOT NULL DEFAULT '[]',
						updated_at INTEGER NOT NULL,
						PRIMARY KEY (group_key, source_key)
					)`,
					`CREATE TABLE IF NOT EXISTS schedule_sources (
						group_key TEXT NOT NULL,
						source_key TEXT NOT NULL,
						last_success INTEGER NOT NULL DEFAULT 0,
						pending_recovery INTEGER NOT NULL DEFAULT 0,
						PRIMARY KEY (group_key, source_key)
					)`,
					`CREATE TABLE IF NOT EXISTS schedule_tweets (
						group_key TEXT NOT NULL,
						status_id TEXT NOT NULL,
						source_key TEXT NOT NULL,
						state TEXT NOT NULL DEFAULT '',
						prepare_attempts INTEGER NOT NULL DEFAULT 0,
						updated_at INTEGER NOT NULL,
						PRIMARY KEY (group_key, status_id)
					)`,
					`CREATE TABLE IF NOT EXISTS schedule_delivery (
						group_key TEXT NOT NULL,
						status_id TEXT NOT NULL,
						target_sid TEXT NOT NULL,
						state TEXT NOT NULL,
						message_ref TEXT NOT NULL DEFAULT '',
						err_text TEXT NOT NULL DEFAULT '',
						updated_at INTEGER NOT NULL,
						PRIMARY KEY (group_key, status_id, target_sid)
					)`,
					`CREATE TABLE IF NOT EXISTS target_blacklist (
						target_sid TEXT NOT NULL,
						author_handle TEXT NOT NULL,
						created_at INTEGER NOT NULL,
						PRIMARY KEY (target_sid, author_handle)
					)`,
					`CREATE TABLE IF NOT EXISTS group_pause (
						scope_key TEXT PRIMARY KEY,
						paused INTEGER NOT NULL DEFAULT 0,
						updated_at INTEGER NOT NULL
					)`,
					`CREATE TABLE IF NOT EXISTS push_history (
						id INTEGER PRIMARY KEY AUTOINCREMENT,
						group_key TEXT NOT NULL,
						source_key TEXT NOT NULL,
						status_id TEXT NOT NULL,
						status_url TEXT NOT NULL DEFAULT '',
						target_sid TEXT NOT NULL,
						delivery_status TEXT NOT NULL,
						delivery_error TEXT NOT NULL DEFAULT '',
						pushed_at INTEGER NOT NULL
					)`,
					`CREATE INDEX IF NOT EXISTS idx_history_group_time ON push_history(group_key, pushed_at DESC)`,
				}
				for _, q := range stmts {
					if _, err := tx.ExecContext(ctx, q); err != nil {
						return err
					}
				}
				return nil
			},
		},
	}
}
