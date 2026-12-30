package subscription

import (
	"context"
	"time"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/delivery"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
	"github.com/shitianyaa/alonabot-plugin-nitter/internal/store"
)

func (r *checkRun) dispatch(ctx context.Context) error {
	s, snap, group, report, log := r.service, r.view, r.group, r.report, r.log
	prepared, groupKey := r.prepared, group.Key()
	// Stage 4: 多目标共用媒体先预上传一次复用 MediaRef，再逐目标投递（prepared -> sending -> terminal）+ 跨源补写 + 水位推进。
	if len(group.PushTargets) > 1 && len(prepared) > 0 {
		batch := make([]delivery.Item, len(prepared))
		for i, p := range prepared {
			batch[i] = p.item
		}
		batch = delivery.PreuploadItems(ctx, s.Transport, batch)
		for i := range prepared {
			prepared[i].item = batch[i]
		}
	}

	// 预先加载本组全部目标的黑名单。
	blacklists := make(map[string]map[string]struct{}, len(group.PushTargets))
	for _, target := range group.PushTargets {
		bl, err := s.Store.BlacklistSet(ctx, target)
		if err != nil {
			return err
		}
		blacklists[target] = bl
	}

	// 逐目标按推文顺序投递（同一目标可享受 OneBot 合并转发或 Telegram 相册）。
	completedTargets := make(map[string]map[string]bool, len(prepared))
	for _, p := range prepared {
		term, err := s.Store.LoadTerminalTargets(ctx, groupKey, p.cand.tweet.ID)
		if err != nil {
			return err
		}
		m := make(map[string]bool, len(group.PushTargets))
		for sid := range term {
			m[sid] = true
		}
		completedTargets[p.cand.tweet.ID] = m
	}

	for ti, target := range group.PushTargets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if ti > 0 && snap.Delivery.SendTargetInterval > 0 {
			select {
			case <-time.After(snap.Delivery.SendTargetInterval):
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		if paused, err := s.Store.IsPaused(ctx, groupKey); err != nil {
			return err
		} else if paused {
			report.Paused = true
			log.InfoContext(ctx, "推送已暂停，停止向剩余目标投递")
			return nil
		}
		bl := blacklists[target]
		var toSend []delivery.Item
		var toSendIdx []int

		for pi, p := range prepared {
			id := p.cand.tweet.ID
			if completedTargets[id][target] {
				log.DebugContext(ctx, "目标已有投递终态，跳过重复发送", "target", target, "status_id", id)
				continue
			}
			// 目标作者黑名单命中：仅标记该目标为 skipped，不影响其他目标。
			if _, blocked := bl[p.cand.tweet.EffectiveAuthor()]; blocked {
				report.Skipped++
				log.DebugContext(ctx, "命中目标作者黑名单，跳过投递", "target", target, "status_id", id)
				if err := s.Store.SetDeliveryState(ctx, groupKey, id, target, string(model.DeliverySkipped), "", "target_blacklist"); err != nil {
					return err
				}
				completedTargets[id][target] = true
				continue
			}
			if err := s.Store.SetDeliveryState(ctx, groupKey, id, target, "prepared", "", ""); err != nil {
				return err
			}
			toSend = append(toSend, p.item)
			toSendIdx = append(toSendIdx, pi)
		}
		if len(toSend) == 0 {
			continue
		}

		outcomes := s.Delivery.Deliver(ctx, s.Transport, target, toSend, delivery.Options{
			MergeThreshold: snap.Delivery.MergeTweetThreshold,
			TrackAttempt: func(ids []string, sending bool) error {
				return s.Store.MarkSending(ctx, groupKey, target, ids, sending)
			},
		})

		for k, out := range outcomes {
			p := prepared[toSendIdx[k]]
			id := p.cand.tweet.ID
			if !out.Status.Terminal() {
				if out.Err != nil {
					return out.Err
				}
				report.Pending++
				log.WarnContext(ctx, "尚未提交推文，保留进度", "target", target, "status_id", id)
				continue
			}
			errText := snap.SanitizeErr(out.Err)
			if err := s.Store.SaveReceipt(ctx, store.DeliveryRecord{
				GroupKey:       groupKey,
				SourceKey:      p.cand.ownerSource,
				StatusID:       id,
				StatusURL:      p.cand.tweet.URL,
				TargetSID:      target,
				DeliveryStatus: out.Status,
				DeliveryError:  errText,
			}, out.MessageRef); err != nil {
				return err
			}
			switch out.Status {
			case model.DeliveryAccepted:
				report.Delivered++
			case model.DeliveryPartial:
				report.Partial++
			case model.DeliveryRejected, model.DeliveryFailed:
				report.Failed++
			case model.DeliveryUnknown:
				report.Unknown++
			case model.DeliverySkipped:
				report.Skipped++
			default:
				continue
			}
			// 结果未知也属于自动投递终态，避免重复发送。
			completedTargets[id][target] = true
			if out.Status == model.DeliveryAccepted || out.Status == model.DeliverySkipped {
				log.DebugContext(ctx, "订阅推文投递结果", "target", target, "status_id", id, "status", out.Status)
			} else {
				log.WarnContext(ctx, "订阅推文未完整送达", "target", target, "status_id", id, "status", out.Status, "error", errText)
			}
		}
	}

	// 检查每条推文是否全部目标均已终态，若是则写 handled seen 并跨源补写。
	for _, p := range prepared {
		id := p.cand.tweet.ID
		allDone := true
		for _, target := range group.PushTargets {
			if !completedTargets[id][target] {
				allDone = false
				break
			}
		}
		if allDone {
			if err := r.finish(ctx, p.cand, "handled"); err != nil {
				return err
			}
		}
	}
	return nil
}
