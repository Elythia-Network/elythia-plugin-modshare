package modshare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/elythia-network/elythia/plugin"
)

/*
 * 定期の同期と、変更の知らせ。
 *
 * 送る側には本体の throttle が無いので、送る量はここで決める。同期は 1 時間に
 * 1 回 (と、承認した相手から知らせが届いたとき)、承認した相手ごとに 1 本の
 * 連鎖で、index と変わったものの fetch を 1 通ずつ stepDelay を空けて送る。
 * 同じ相手との連鎖が走っている間は、新しい同期を始めない。
 */

const (
	jobSync     = "sync"
	jobSyncPeer = "sync-peer"
	jobNotify   = "notify"
	jobStep     = "step"
)

// stepPayload is one delayed message of a sync chain.
type stepPayload struct {
	Host    string  `json:"host"`
	Request request `json:"request"`
}

func jobs(pctx plugin.Context, j plugin.Jobs) error {
	s := &service{pctx: pctx}
	j.Handle(jobSync, s.runSync)
	j.Handle(jobSyncPeer, s.runSyncPeer)
	j.Handle(jobNotify, s.runNotify)
	j.Handle(jobStep, s.runStep)
	// 毎時 17 分。ちょうどの時刻は他の定期処理と重なりやすいので外す。
	j.Schedule("17 * * * *", jobSync, map[string]any{})
	return nil
}

type hostPayload struct {
	Host string `json:"host"`
}

// busyRetry is how long a sync request waits when a chain with the same peer
// is running. 重複排除はその半分にする (同じ長さだと、時計のずれで積み直しが
// 黙って抑止されうる)。
const busyRetry = time.Minute

func enqueueSyncPeer(ctx context.Context, pctx plugin.Context, host string) error {
	return pctx.Queue().Enqueue(ctx, jobSyncPeer, hostPayload{Host: host},
		plugin.WithDelay(syncDelay), plugin.WithDedup(syncDelay))
}

// enqueueNotify asks the notify job to tell the peers that a record about an
// account on host changed.
func enqueueNotify(ctx context.Context, pctx plugin.Context, host string) error {
	return pctx.Queue().Enqueue(ctx, jobNotify, hostPayload{Host: host},
		plugin.WithDelay(syncDelay), plugin.WithDedup(syncDelay))
}

func (s *service) runSync(ctx context.Context, _ json.RawMessage) error {
	db := s.pctx.Storage().DB()
	if n, err := dropExpired(ctx, db); err != nil {
		return err
	} else if n > 0 {
		s.pctx.Logger().Info("modshare: dropped expired records, endorsements and posts", "count", n)
	}
	hosts, err := approvedPeers(ctx, db)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		// 1 つの相手が落ちていても、他の相手の同期は続ける。
		if _, err := s.startSync(ctx, h); err != nil {
			s.pctx.Logger().Warn("modshare: sync failed", "host", h, "error", err)
		}
	}
	return nil
}

// startSync begins the sync chain with host unless one is already running,
// and reports whether it began.
func (s *service) startSync(ctx context.Context, host string) (bool, error) {
	db := s.pctx.Storage().DB()
	c, ok, err := startSync(ctx, db, host)
	if err != nil || !ok {
		return false, err
	}
	if err := s.send(ctx, host, request{Op: opIndex, chain: c}); err != nil {
		// 送れなかった連鎖は手放す。持ったままだと、止まったと見なすまでの
		// 10 分、次の同期が始まらない。
		return true, errors.Join(err, stopSync(ctx, db, host, c))
	}
	return true, nil
}

// runStep sends one delayed message of a sync chain. 送れなければ連鎖は
// そこで止まり、次の同期 (止まったと見なした後) でやり直す。
func (s *service) runStep(ctx context.Context, payload json.RawMessage) error {
	var p stepPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return plugin.NoRetry(err)
	}
	// 積んだ後に承認を外した・別の連鎖が始まったなら送らない。
	gen, err := currentGen(ctx, s.pctx.Storage().DB(), p.Host)
	if err != nil {
		return err
	}
	if gen == 0 || gen != p.Request.Gen {
		return nil
	}
	if err := s.send(ctx, p.Host, p.Request); err != nil {
		return plugin.NoRetry(errors.Join(err, stopSync(ctx, s.pctx.Storage().DB(), p.Host, p.Request.chain)))
	}
	return nil
}

func (s *service) runSyncPeer(ctx context.Context, payload json.RawMessage) error {
	var p hostPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return plugin.NoRetry(err)
	}
	db := s.pctx.Storage().DB()
	status, err := peerStatus(ctx, db, p.Host)
	if err != nil || status != statusApproved {
		return err
	}
	started, err := s.startSync(ctx, p.Host)
	if err != nil {
		return plugin.NoRetry(err)
	}
	if !started {
		// 同期の途中に届いた知らせ。走っている連鎖は、知らせより前に読んだ
		// ページの変更を拾わないので、少し後にもう一度試す (終わっているか、
		// 止まったと見なせれば、そのときに始まる。まだ走っていれば、また後へ
		// 回す)。
		return s.pctx.Queue().Enqueue(ctx, jobSyncPeer, hostPayload{Host: p.Host},
			plugin.WithDelay(busyRetry), plugin.WithDedup(busyRetry/2))
	}
	return nil
}

// runNotify tells the approved peers, and the server of the account the
// record is about, that something changed.
//
// 対象のサーバーにも知らせるのは、そこの運営者が自分の利用者について何が
// 言われているかを知り、反論できるようにするため (#2916 の決定 4)。相手が
// このプラグインを持っていなければ送らない。拒否した相手には送らない。
func (s *service) runNotify(ctx context.Context, payload json.RawMessage) error {
	var p hostPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return plugin.NoRetry(err)
	}
	db := s.pctx.Storage().DB()
	hosts, err := approvedPeers(ctx, db)
	if err != nil {
		return err
	}
	targets := append([]string{}, hosts...)
	if h, ok := normalizeHost(p.Host); ok && !slices.Contains(targets, h) {
		status, err := peerStatus(ctx, db, h)
		if err != nil {
			return err
		}
		if status != statusRejected {
			if has, err := s.pctx.Peer().Has(ctx, h); err == nil && has {
				targets = append(targets, h)
			}
		}
	}
	var failed int
	for _, h := range targets {
		if err := s.send(ctx, h, request{Op: opNotify}); err != nil {
			failed++
			s.pctx.Logger().Warn("modshare: notify failed", "host", h, "error", err)
		}
	}
	if failed > 0 {
		// 知らせが届かなくても、相手は毎時の同期で取りに来る。再試行はしない。
		return plugin.NoRetry(fmt.Errorf("notify failed for %d of %d hosts", failed, len(targets)))
	}
	return nil
}
