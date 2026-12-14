package modshare

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/elythia-network/elythia/plugin"
)

/*
 * peer の受け答え。
 *
 * 受け口 (Handle) は index / fetch / notify に答える。from は本体が署名で
 * 確定したホストなので、そのまま送り手として扱う。中身は信用しない。
 *
 * 応答 (OnReply) は届かないことも、二度届くこともある。応答には自分が
 * 何への答えかを書かせる (op と範囲と、連鎖の世代・番号)。記録の保存と削除は
 * 同じ応答をもう一度処理しても同じ結果になり、連鎖は今の通への最初の応答で
 * だけ先へ進む。
 */

// syncDelay coalesces notify bursts from one peer into one sync.
const syncDelay = 30 * time.Second

// stepDelay is the gap between two messages of one sync chain. 1 秒に 4 通
// までにして、受け口の上限 (毎秒 6) の枠を他のプラグインにも残す。
const stepDelay = 250 * time.Millisecond

func peer(pctx plugin.Context, p plugin.Peer) error {
	s := &service{pctx: pctx}
	p.Handle(s.handle)
	p.OnReply(s.onReply)
	return nil
}

type service struct{ pctx plugin.Context }

func badPayload(format string, args ...any) error {
	return fmt.Errorf("%w: %s", plugin.ErrBadPeerPayload, fmt.Sprintf(format, args...))
}

func (s *service) handle(ctx context.Context, from string, payload json.RawMessage) (any, error) {
	var req request
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil, fmt.Errorf("%w: %w", plugin.ErrBadPeerPayload, err)
	}
	db := s.pctx.Storage().DB()
	status, err := notePending(ctx, db, from)
	if err != nil {
		return nil, err
	}
	switch req.Op {
	case opNotify:
		if status == statusApproved {
			// 承認した相手の記録が変わった。取りに行く。続けて届いた notify は
			// 重複排除で 1 回の同期にまとめる。
			if err := enqueueSyncPeer(ctx, s.pctx, from); err != nil {
				return nil, err
			}
		}
		return nil, nil
	case opIndex:
		if req.After != "" && !validID(req.After) {
			return nil, badPayload("after")
		}
		entries, more, err := indexPage(ctx, db, scopeFor(status, from), req.After, indexPageSize)
		if err != nil {
			return nil, err
		}
		r := indexReply{Op: opIndex, After: req.After, Entries: entries, chain: req.chain}
		if more {
			r.Next = entries[len(entries)-1].ID
		}
		return r, nil
	case opFetch:
		if len(req.IDs) == 0 || len(req.IDs) > maxFetchIDs {
			return nil, badPayload("ids")
		}
		if req.Resume != "" && !validID(req.Resume) {
			return nil, badPayload("resume")
		}
		for _, id := range req.IDs {
			if !validID(id) {
				return nil, badPayload("ids")
			}
		}
		subjects, err := sharedByIDs(ctx, db, scopeFor(status, from), req.IDs)
		if err != nil {
			return nil, err
		}
		r := packFetch(subjects)
		r.Resume = req.Resume
		r.chain = req.chain
		return r, nil
	case opEndorsements:
		return s.handleEndorsements(ctx, status, from, req)
	case opPosts:
		return s.handlePosts(ctx, status, from, req)
	case opPostFetch:
		return s.handlePostFetch(ctx, status, from, req)
	default:
		return nil, badPayload("op %q", req.Op)
	}
}

// packFetch puts as many subjects as fit in fetchBudget into the reply and
// lists the rest. 最低 1 件は入れる (1 件は必ず予算に収まる大きさに制限している)。
func packFetch(subjects []Subject) fetchReply {
	r := fetchReply{Op: opFetch, Subjects: []Subject{}}
	size := 0
	for i, sub := range subjects {
		raw, err := json.Marshal(sub)
		if err != nil {
			continue
		}
		if len(r.Subjects) > 0 && size+len(raw)+1 > fetchBudget {
			for _, rest := range subjects[i:] {
				r.Rest = append(r.Rest, rest.ID)
			}
			break
		}
		size += len(raw) + 1
		r.Subjects = append(r.Subjects, sub)
	}
	return r
}

func (s *service) onReply(ctx context.Context, from, _ string, reply json.RawMessage) error {
	var head struct {
		Op string `json:"op"`
	}
	if err := json.Unmarshal(reply, &head); err != nil {
		s.pctx.Logger().Warn("modshare: unreadable reply", "from", from, "error", err)
		return nil
	}
	db := s.pctx.Storage().DB()
	// 承認を外した後に届いた応答は捨てる。
	status, err := peerStatus(ctx, db, from)
	if err != nil {
		return err
	}
	if status != statusApproved {
		return nil
	}
	switch head.Op {
	case opIndex:
		var r indexReply
		if err := json.Unmarshal(reply, &r); err != nil {
			s.pctx.Logger().Warn("modshare: unreadable index", "from", from, "error", err)
			return nil
		}
		return s.applyIndex(ctx, from, r)
	case opFetch:
		var r fetchReply
		if err := json.Unmarshal(reply, &r); err != nil {
			s.pctx.Logger().Warn("modshare: unreadable fetch", "from", from, "error", err)
			return nil
		}
		return s.applyFetch(ctx, from, r)
	case opEndorsements:
		return s.onEndorsementsReply(ctx, from, reply)
	case opPosts:
		return s.onPostsReply(ctx, from, reply)
	case opPostFetch:
		return s.onPostFetchReply(ctx, from, reply)
	default:
		return nil
	}
}

// checkIndex validates the shape of an index reply: ids are valid, strictly
// increasing, inside (After, Next], and the page is not longer than ours.
func checkIndex(r indexReply) error {
	if r.After != "" && !validID(r.After) {
		return fmt.Errorf("after")
	}
	if r.Next != "" && !validID(r.Next) {
		return fmt.Errorf("next")
	}
	if len(r.Entries) > indexPageSize {
		return fmt.Errorf("too many entries")
	}
	prev := r.After
	for _, e := range r.Entries {
		if !validID(e.ID) || e.ID <= prev || e.Version <= 0 {
			return fmt.Errorf("entry %q", e.ID)
		}
		if r.Next != "" && e.ID > r.Next {
			return fmt.Errorf("entry %q after next", e.ID)
		}
		prev = e.ID
	}
	// 続きがあると言うなら、範囲の終わりはこのページの最後の id。そうで
	// ないと、範囲の中で一覧に無いものを消す判定がずれる。
	if r.Next != "" && (len(r.Entries) == 0 || r.Entries[len(r.Entries)-1].ID != r.Next) {
		return fmt.Errorf("next does not end the page")
	}
	return nil
}

func (s *service) applyIndex(ctx context.Context, from string, r indexReply) error {
	db := s.pctx.Storage().DB()
	if err := checkIndex(r); err != nil {
		s.pctx.Logger().Warn("modshare: invalid index", "from", from, "error", err)
		return stopSync(ctx, db, from, r.chain)
	}
	// 今の連鎖への応答でなければ使わない。止まったと見なした前の連鎖の応答が
	// 遅れて届くと、その後に取り込んだ記録を古い一覧で消してしまうため。
	if gen, err := currentGen(ctx, db, from); err != nil {
		return err
	} else if gen == 0 || gen != r.Gen {
		return nil
	}
	ids := make([]string, 0, len(r.Entries))
	for _, e := range r.Entries {
		ids = append(ids, e.ID)
	}
	// 一覧から落ちたもの (共有の停止・期限切れ) を消す。
	if _, err := pruneRange(ctx, db, from, r.After, r.Next, ids); err != nil {
		return err
	}
	have, err := localVersions(ctx, db, from, ids)
	if err != nil {
		return err
	}
	t := now()
	var need []string
	for _, e := range r.Entries {
		if !e.ExpiresAt.After(t) {
			continue
		}
		if v, ok := have[e.ID]; !ok || v < e.Version {
			need = append(need, e.ID)
		}
	}
	// 1 ページの要るものは 1 通の fetch に入る (maxFetchIDs == indexPageSize)。
	// 続きの index は、fetch が済んでから読む。
	if len(need) > 0 {
		return s.step(ctx, from, r.chain, request{Op: opFetch, IDs: need, Resume: r.Next})
	}
	return s.continueIndex(ctx, from, r.chain, r.Next)
}

// continueIndex reads the next index page. 記録の index を読み終えたら、
// 同じ連鎖の続きで賛同の一覧を読む (#4430)。
func (s *service) continueIndex(ctx context.Context, from string, c chain, next string) error {
	if next != "" {
		return s.step(ctx, from, c, request{Op: opIndex, After: next})
	}
	// 記録の同期はここで済んでいる。賛同は後から足した部分で、前の版 (0.1.0)
	// の相手は知らない op に 400 を返し、応答が来ないまま連鎖が止まる。
	// 記録の同期の日時は先に付けておく (管理画面の「最後の同期」が止まって
	// 見えないように)。
	if err := markRecordsSynced(ctx, s.pctx.Storage().DB(), from, c); err != nil {
		return err
	}
	return s.step(ctx, from, c, request{Op: opEndorsements})
}

// step queues the next message of the sync chain with host, after stepDelay.
//
// 連鎖の 1 通ごとに予算を使う。予算を使い切ったら止める (相手が壊れていて、
// 進んでいるように見える応答を返し続けても終わるように)。同期していない
// (応答が二重に届いた・古い連鎖の応答・承認を外した・連鎖が止まったと見なした)
// ときも送らない。
func (s *service) step(ctx context.Context, host string, answered chain, req request) error {
	next, ok, err := stepSync(ctx, s.pctx.Storage().DB(), host, answered)
	if err != nil {
		return err
	}
	if !ok {
		s.pctx.Logger().Debug("modshare: reply does not advance the sync chain", "host", host, "op", req.Op)
		return nil
	}
	req.chain = next
	return s.pctx.Queue().Enqueue(ctx, jobStep, stepPayload{Host: host, Request: req}, plugin.WithDelay(stepDelay))
}

func (s *service) applyFetch(ctx context.Context, from string, r fetchReply) error {
	db := s.pctx.Storage().DB()
	t := now()
	for _, sub := range r.Subjects {
		if err := sub.validate(from); err != nil {
			s.pctx.Logger().Warn("modshare: invalid subject", "from", from, "error", err)
			continue
		}
		if !sub.ExpiresAt.After(t) {
			continue
		}
		// 期限はこちらの上限までに丸める。相手が遠い先の期限を付けても、
		// 相手の一覧から落ちた後に、こちらの期限切れの処理で消えるように
		// (一覧に載っている間は、期限が過ぎても次の同期で取り直す)。
		if limit := t.Add(maxTTLDays * 24 * time.Hour); sub.ExpiresAt.After(limit) {
			sub.ExpiresAt = limit
		}
		if err := storeReceived(ctx, db, from, sub); err != nil {
			return err
		}
	}
	if r.Resume != "" && !validID(r.Resume) {
		s.pctx.Logger().Warn("modshare: invalid resume", "from", from)
		return stopSync(ctx, db, from, r.chain)
	}
	if len(r.Rest) == 0 {
		return s.continueIndex(ctx, from, r.chain, r.Resume)
	}
	// 入りきらなかった分を取り直す。1 件も進まない応答が続くと終わらないので、
	// 進んだときだけ続ける。
	if len(r.Subjects) == 0 || len(r.Rest) > maxFetchIDs {
		s.pctx.Logger().Warn("modshare: fetch made no progress", "from", from)
		return stopSync(ctx, db, from, r.chain)
	}
	for _, id := range r.Rest {
		if !validID(id) {
			s.pctx.Logger().Warn("modshare: invalid rest", "from", from)
			return stopSync(ctx, db, from, r.chain)
		}
	}
	return s.step(ctx, from, r.chain, request{Op: opFetch, IDs: r.Rest, Resume: r.Resume})
}

func (s *service) send(ctx context.Context, host string, req request) error {
	if _, err := s.pctx.Peer().Send(ctx, host, req); err != nil {
		return fmt.Errorf("send %s to %s: %w", req.Op, host, err)
	}
	return nil
}
