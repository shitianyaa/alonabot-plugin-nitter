package subscription

import (
	"context"
	"fmt"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/delivery"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/logtext"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/media"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/render"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/store"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/translate"
)

type preparedItem struct {
	cand selectedCandidate
	item delivery.Item
}

func (r *checkRun) prepare(ctx context.Context) error {
	s, snap, group, log := r.service, r.view, r.group, r.log
	groupKey, allCandidates, mediaOnly := group.Key(), r.candidates, r.mediaOnly()
	// Stage 3: 准备（翻译 + 媒体下载，上传后立即清理临时文件）。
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

		// 上传和下载同属提交前的准备阶段。仅媒体模式准备不全时留到下轮，
		// 避免把上传故障误判为无媒体，也避免为补发附件重复发送已送达的内容。
		var refs []delivery.UploadedMedia
		if dlErr == nil || !mediaOnly {
			var uploadErr error
			refs, uploadErr = delivery.UploadFiles(ctx, s.Transport, files)
			if uploadErr != nil {
				dlErr = uploadErr
			}
		}
		if cleanup != nil {
			cleanup()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if mediaOnly && (dlErr != nil || len(refs) == 0) {
			if dlErr != nil {
				attempts, err := s.Store.IncrementPrepareAttempt(ctx, groupKey, cand.ownerSource, cand.tweet.ID)
				if err != nil {
					return err
				}
				if attempts >= store.MaxPrepareAttempt {
					r.report.Failed += len(group.PushTargets)
					log.WarnContext(ctx, fmt.Sprintf("%s推文 %s 媒体准备失败%s，已耗尽 %d 次尝试", logtext.Prefix(ctx), cand.tweet.ID, logtext.Cause(dlErr), attempts), "source", cand.ownerSource, "status_id", cand.tweet.ID,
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
					r.report.Pending += len(group.PushTargets)
					log.WarnContext(ctx, fmt.Sprintf("%s推文 %s 媒体准备失败%s（%d/%d），下轮重试", logtext.Prefix(ctx), cand.tweet.ID, logtext.Cause(dlErr), attempts, store.MaxPrepareAttempt), "source", cand.ownerSource,
						"status_id", cand.tweet.ID, "attempts", attempts, "error", snap.SanitizeErr(dlErr))
					// 第 1、2 次准备失败不写 handled seen，所有关联来源均等待下轮重试。
				}
				continue
			}
			r.report.Skipped += len(group.PushTargets)
			r.skip(ctx, cand.ownerSource, cand.tweet.ID, "media_policy")
			if err := r.finish(ctx, cand, "media_policy_skipped"); err != nil {
				return err
			}
			continue
		}

		if dlErr != nil {
			log.WarnContext(ctx, logtext.Prefix(ctx)+"推文 "+cand.tweet.ID+" 媒体准备失败"+logtext.Cause(dlErr)+"，继续投递可用内容", "status_id", cand.tweet.ID, "error", snap.SanitizeErr(dlErr))
		}
		rendered := render.FormatTweet(cand.tweet, render.Options{
			MediaMode:                  group.MediaMode,
			OmitStatusURL:              group.OmitStatusURL,
			HideOriginalWhenTranslated: group.HideOriginalWhenTranslated,
			HideSensitiveQuote:         group.FilterSensitive,
		})
		r.prepared = append(r.prepared, preparedItem{
			cand: cand,
			item: delivery.Item{Rendered: rendered, Preuploaded: refs, MediaErr: dlErr},
		})
	}

	return nil
}
