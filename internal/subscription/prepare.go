package subscription

import (
	"context"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/delivery"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/media"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/render"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/store"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/translate"
)

type preparedItem struct {
	cand    selectedCandidate
	item    delivery.Item
	cleanup func()
}

func (r *checkRun) cleanup() {
	for _, p := range r.prepared {
		if p.cleanup != nil {
			p.cleanup()
		}
	}
}

func (r *checkRun) prepare(ctx context.Context) error {
	s, snap, group, log := r.service, r.view, r.group, r.log
	groupKey, allCandidates, mediaOnly := group.Key(), r.candidates, r.mediaOnly()
	// Stage 3: 准备（翻译 + 媒体下载，单轮临时文件统一 defer 清理）。
	if group.TranslateEnabled && group.MediaMode == model.MediaModeFull {
		tweets := make([]model.Tweet, len(allCandidates))
		for i := range allCandidates {
			tweets[i] = allCandidates[i].tweet
		}
		translate.Enrich(ctx, s.Translator, tweets, translate.Options{
			Model:        snap.Translation.Model,
			Prompt:       snap.Translation.Prompt,
			BatchEnabled: snap.Translation.BatchEnabled,
			BatchSize:    snap.Translation.BatchSize,
		})
		for i := range allCandidates {
			allCandidates[i].tweet = tweets[i]
		}
	}

	dl := snap.Downloader
	r.prepared = make([]preparedItem, 0, len(allCandidates))
	for _, cand := range allCandidates {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var files []delivery.MediaFile
		var cleanup func()
		var dlErr error
		if snap.Media.SendImages || snap.Media.SendVideos {
			var downloaded []media.Downloaded
			downloaded, cleanup, dlErr = dl.PrepareTweet(ctx, cand.tweet, media.PrepareOptions{
				SendImages:       snap.Media.SendImages,
				SendVideos:       snap.Media.SendVideos,
				Quality:          snap.Media.Quality,
				MaxDurationSec:   snap.Media.MaxVideoDurationSecond,
				MaxSizeBytes:     snap.Media.MaxSizeBytes,
				MaxMediaPerTweet: snap.Media.MaxMediaPerTweet,
				TempDir:          snap.TempDir,
			})
			for _, f := range downloaded {
				files = append(files, delivery.MediaFile{Kind: f.Kind, Path: f.Path, MIME: f.MIME})
			}
		}

		// 仅媒体模式且未能获得任何媒体：区分策略跳过与可重试失败（3 次耗尽进 prepare_exhausted）。
		if mediaOnly && len(files) == 0 {
			if cleanup != nil {
				cleanup()
			}
			if dlErr != nil {
				attempts, err := s.Store.IncrementPrepareAttempt(ctx, groupKey, cand.ownerSource, cand.tweet.ID)
				if err != nil {
					return err
				}
				if attempts >= store.MaxPrepareAttempt {
					log.WarnContext(ctx, "纯媒体推文准备连续失败已耗尽重试次数", "source", cand.ownerSource, "status_id", cand.tweet.ID,
						"attempts", attempts, "error", snap.SanitizeErr(dlErr))
					for _, target := range group.PushTargets {
						if err := s.Store.RecordPushHistory(ctx, store.DeliveryRecord{
							GroupKey:       groupKey,
							SourceKey:      cand.ownerSource,
							StatusID:       cand.tweet.ID,
							StatusURL:      cand.tweet.URL,
							TargetSID:      target,
							DeliveryStatus: model.DeliveryFailed,
							DeliveryError:  "prepare_exhausted: " + snap.SanitizeErr(dlErr),
						}); err != nil {
							return err
						}
					}
					if err := r.finish(ctx, cand, "prepare_exhausted"); err != nil {
						return err
					}
				} else {
					log.WarnContext(ctx, "订阅媒体准备失败，下轮重试", "source", cand.ownerSource,
						"status_id", cand.tweet.ID, "attempts", attempts, "error", snap.SanitizeErr(dlErr))
					// 第 1、2 次准备失败不写 handled seen，所有关联来源均等待下轮重试。
				}
				continue
			}
			r.skip(ctx, cand.ownerSource, cand.tweet.ID, "media_policy")
			if err := r.finish(ctx, cand, "media_policy_skipped"); err != nil {
				return err
			}
			continue
		}

		if dlErr != nil {
			log.WarnContext(ctx, "订阅媒体下载失败，继续投递文本", "status_id", cand.tweet.ID, "error", snap.SanitizeErr(dlErr))
		}
		rendered := render.FormatTweet(cand.tweet, render.Options{
			MediaMode:                  group.MediaMode,
			OmitStatusURL:              group.OmitStatusURL,
			HideOriginalWhenTranslated: group.HideOriginalWhenTranslated,
			HideSensitiveQuote:         group.FilterSensitive,
		})
		r.prepared = append(r.prepared, preparedItem{
			cand:    cand,
			item:    delivery.Item{Rendered: rendered, Files: files},
			cleanup: cleanup,
		})
	}

	return nil
}
