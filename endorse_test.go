package modshare

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func endorse(t *testing.T, n *node, userID string) Endorsement {
	t.Helper()
	return decode[Endorsement](t, n.mustMod("POST /endorse", map[string]any{"userId": userID}))
}

// seedRecord gives n a record from the approved peer b.example about u, so n
// may endorse u (記録が届いているアカウントにだけ賛同できる)。
func seedRecord(t *testing.T, n *node, u fakeUser) {
	t.Helper()
	n.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	require.NoError(t, storeReceived(context.Background(), n.db, "b.example", Subject{
		ID: "seed-" + u.Username, Version: 1, URI: u.URI, Username: u.Username, Host: u.Host,
		Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().Add(365 * 24 * time.Hour),
	}))
}

func endorsementCount(t *testing.T, n *node, origin string) int {
	t.Helper()
	var c int
	require.NoError(t, n.db.QueryRow(`SELECT count(*) FROM endorsements WHERE origin = $1`, origin).Scan(&c))
	return c
}

func TestEndorsementReachesPeerAndIsTallied(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	w.share(t, w.a, bob.ID, "spam")
	w.nw.pump()

	// b には a の記録が届き、承認した 1 つのうち 1 つ (a) が報告している。
	v := userView(t, w.b, bob.ID)
	assert.True(t, v.CanEndorse)
	assert.Equal(t, Tally{Approved: 1, Reporting: 1, Reporters: []Reporter{{Host: "a.example", Record: true}}}, v.Tally)

	e := endorse(t, w.b, bob.ID)
	w.nw.pump()
	assert.Equal(t, 1, endorsementCount(t, w.a, "b.example"))

	// a から見ると、承認した 1 つ (b) が賛同している。a 自身の共有は数えない。
	va := userView(t, w.a, bob.ID)
	assert.NotNil(t, va.Shared)
	assert.False(t, va.CanEndorse, "the server sharing a record does not endorse")
	assert.Equal(t, Tally{Approved: 1, Reporting: 1, Reporters: []Reporter{{Host: "b.example", Endorsed: true}}}, va.Tally)

	// b では自分の賛同が出る。
	vb := userView(t, w.b, bob.ID)
	require.NotNil(t, vb.Endorsement)
	assert.Equal(t, e.ID, vb.Endorsement.ID)

	// 賛同をやめると、次の同期で a からも消える。
	w.b.mustMod("POST /unendorse", map[string]any{"id": e.ID})
	w.nw.pump()
	assert.Zero(t, endorsementCount(t, w.a, "b.example"))
	assert.Equal(t, 0, userView(t, w.a, bob.ID).Tally.Reporting)
}

func TestEndorseRules(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)

	_, err := w.a.mod("POST /endorse", map[string]any{"userId": local.ID})
	assert.Equal(t, 400, statusOf(t, err), "local user")
	_, err = w.a.mod("POST /endorse", map[string]any{})
	assert.Equal(t, 400, statusOf(t, err), "no user")
	_, err = w.a.mod("POST /endorse", map[string]any{"userId": "u-none"})
	assert.Equal(t, 400, statusOf(t, err), "unknown user")
	// 他のサーバーから記録が届いていないアカウントには、新しく賛同できない。
	_, err = w.a.mod("POST /endorse", map[string]any{"userId": carol.ID})
	assert.Equal(t, 400, statusOf(t, err), "no records")
	seedRecord(t, w.a, carol)

	// 賛同した後に共有すると、賛同は外れる (共有が賛同を兼ねる)。
	e := endorse(t, w.a, carol.ID)
	w.share(t, w.a, carol.ID, "x")
	v := userView(t, w.a, carol.ID)
	assert.Nil(t, v.Endorsement)
	_, err = w.a.mod("POST /unendorse", map[string]any{"id": e.ID})
	assert.Equal(t, 404, statusOf(t, err))

	// 共有しているアカウントには賛同できない。
	_, err = w.a.mod("POST /endorse", map[string]any{"userId": carol.ID})
	assert.Equal(t, 400, statusOf(t, err), "shared account")

	for _, key := range []string{"POST /unendorse", "POST /endorsement/renew"} {
		_, err = w.a.mod(key, map[string]any{"id": "missing"})
		assert.Equal(t, 404, statusOf(t, err), key)
		_, err = w.a.mod(key, map[string]any{"id": "../x"})
		assert.Equal(t, 400, statusOf(t, err), key)
	}
}

func TestEndorsementRenewAndChangesQueueNotify(t *testing.T) {
	base := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	setClock(t, base)
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/settings", map[string]any{"settings": map[string]any{"ttlDays": 30}})
	seedRecord(t, w.a, bob)
	e := endorse(t, w.a, bob.ID)
	assert.Equal(t, "spam.example", lastNotify(t, w.a))
	assert.Equal(t, base.Add(30*24*time.Hour), e.ExpiresAt.UTC())

	setClock(t, base.Add(20*24*time.Hour))
	st := decode[stateResponse](t, w.a.mustMod("POST /admin/state", map[string]any{}))
	require.Len(t, st.Endorsed, 1)
	assert.True(t, st.Endorsed[0].Expiring)

	// 既に賛同していれば、記録が消えた後でも「賛同する」で延ばせる。
	_, err := w.a.db.Exec(`DELETE FROM received`)
	require.NoError(t, err)
	endorse(t, w.a, bob.ID)

	n := len(w.a.h.Enqueues())
	r := decode[Endorsement](t, w.a.mustMod("POST /endorsement/renew", map[string]any{"id": e.ID}))
	assert.Equal(t, base.Add(50*24*time.Hour), r.ExpiresAt.UTC())
	require.Len(t, w.a.h.Enqueues(), n+1)
	assert.Equal(t, "spam.example", lastNotify(t, w.a))

	w.a.mustMod("POST /unendorse", map[string]any{"id": e.ID})
	require.Len(t, w.a.h.Enqueues(), n+2)
	assert.Equal(t, "spam.example", lastNotify(t, w.a))
}

// 渡す範囲は記録と同じ。承認していない相手にはその相手のサーバーの
// アカウントへの賛同だけ、拒否した相手には何も渡さない。
func TestEndorsementScope(t *testing.T) {
	w := newWorld(t)
	seedRecord(t, w.a, bob)
	seedRecord(t, w.a, carol)
	endorse(t, w.a, bob.ID)   // spam.example のアカウント
	endorse(t, w.a, carol.ID) // other.example のアカウント
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusPending})
	page := func(from string) []endorsementEntry {
		res, err := w.a.h.DeliverPeer(from, request{Op: opEndorsements})
		require.NoError(t, err)
		return decode[endorsementsReply](t, res).Entries
	}
	got := page("spam.example")
	require.Len(t, got, 1)
	assert.Equal(t, "spam.example", got[0].Host)

	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	assert.Len(t, page("b.example"), 2)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "spam.example", "status": statusRejected})
	assert.Empty(t, page("spam.example"))

	_, err := w.a.h.DeliverPeer("b.example", request{Op: opEndorsements, After: "../x"})
	require.Error(t, err)
}

func TestEndorsementsPaging(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	ctx := context.Background()
	// 最長のホストとユーザー名で 250 件 (3 ページ)。
	host := strings.Repeat("a", 60) + "." + strings.Repeat("b", 60) + "." + strings.Repeat("c", 60) + "." + strings.Repeat("d", 60) + ".example"
	for i := range 250 {
		_, err := upsertEndorsed(ctx, w.a.db, host, fmt.Sprintf("%0128d", i), time.Hour)
		require.NoError(t, err)
	}
	w.nw.maxInFlight = 0
	w.nw.sync()
	assert.Equal(t, 250, endorsementCount(t, w.b, "a.example"))
	assert.LessOrEqual(t, w.nw.maxBody, 64<<10, "largest body %d", w.nw.maxBody)
	assert.Equal(t, 1, w.nw.maxInFlight)

	// 途中のページで消えたものも消える。
	_, err := w.a.db.Exec(`DELETE FROM endorsed WHERE id IN (SELECT id FROM endorsed ORDER BY id LIMIT 1 OFFSET 150)`)
	require.NoError(t, err)
	w.nw.sync()
	assert.Equal(t, 249, endorsementCount(t, w.b, "a.example"))
	var budget int
	require.NoError(t, w.b.db.QueryRow(`SELECT sync_budget FROM peers WHERE host = 'a.example'`).Scan(&budget))
	assert.Zero(t, budget, "the chain ends after the last endorsements page")
}

func TestCheckEndorsements(t *testing.T) {
	exp := time.Now().Add(time.Hour)
	e := func(id string) endorsementEntry {
		return endorsementEntry{ID: id, Host: "spam.example", Username: "bob", ExpiresAt: exp}
	}
	assert.NoError(t, checkEndorsements(endorsementsReply{After: "a", Next: "c", Entries: []endorsementEntry{e("b"), e("c")}}, "b.example"))
	bad := func(f func(*endorsementEntry)) endorsementsReply {
		x := e("a")
		f(&x)
		return endorsementsReply{Entries: []endorsementEntry{x}}
	}
	for name, r := range map[string]endorsementsReply{
		"bad after":       {After: "../x"},
		"next not last":   {Next: "c", Entries: []endorsementEntry{e("a"), e("b")}},
		"not increasing":  {Entries: []endorsementEntry{e("b"), e("b")}},
		"before after":    {After: "c", Entries: []endorsementEntry{e("b")}},
		"too many":        {Entries: manyEndorsements(endorsePageSize + 1)},
		"origin's user":   bad(func(x *endorsementEntry) { x.Host = "b.example" }),
		"unnormalized":    bad(func(x *endorsementEntry) { x.Host = "Spam.Example" }),
		"bad host":        bad(func(x *endorsementEntry) { x.Host = "a b" }),
		"bad username":    bad(func(x *endorsementEntry) { x.Username = "a b" }),
		"no expiry":       bad(func(x *endorsementEntry) { x.ExpiresAt = time.Time{} }),
		"bad id in entry": bad(func(x *endorsementEntry) { x.ID = "../x" }),
	} {
		assert.Error(t, checkEndorsements(r, "b.example"), name)
	}
}

func manyEndorsements(n int) []endorsementEntry {
	out := make([]endorsementEntry, n)
	for i := range out {
		out[i] = endorsementEntry{ID: fmt.Sprintf("e%04d", i), Host: "spam.example", Username: "bob", ExpiresAt: time.Now().Add(time.Hour)}
	}
	return out
}

// 前の版 (0.1.0) の相手は賛同の op を知らず、応答が来ない。記録の同期の
// 日時は、賛同の一覧を読む前に付いている。
func TestOldPeerWithoutEndorsementsStillMarksRecordsSynced(t *testing.T) {
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.a.runQueued() // 世代 1 の index を送った
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", indexReply{Op: opIndex, Entries: []indexEntry{}, chain: chain{Gen: 1}}))
	var synced *time.Time
	require.NoError(t, w.a.db.QueryRow(`SELECT last_synced_at FROM peers WHERE host = 'b.example'`).Scan(&synced))
	assert.NotNil(t, synced)
	require.Equal(t, 1, w.a.runQueued())
	sends := w.a.h.PeerSends()
	assert.JSONEq(t, `{"op":"endorsements","gen":1,"step":1}`, string(sends[len(sends)-1].Payload))
}

// 承認した相手からでも、形の崩れたページは使わずに同期を止める。前の連鎖の
// ページも使わない。
func TestInvalidOrStaleEndorsementsIgnored(t *testing.T) {
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.a.runQueued() // 世代 1 の連鎖
	good := endorsementEntry{ID: "e1", Host: "spam.example", Username: "bob", ExpiresAt: now().Add(time.Hour)}

	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", endorsementsReply{Op: opEndorsements,
		Entries: []endorsementEntry{good}, chain: chain{Gen: 2}}))
	assert.Zero(t, endorsementCount(t, w.a, "b.example"), "stale chain")

	badHost := good
	badHost.ID, badHost.Host = "e2", "b.example"
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", endorsementsReply{Op: opEndorsements,
		Entries: []endorsementEntry{good, badHost}, chain: chain{Gen: 1}}))
	assert.Zero(t, endorsementCount(t, w.a, "b.example"), "invalid page")
	var budget int
	require.NoError(t, w.a.db.QueryRow(`SELECT sync_budget FROM peers WHERE host = 'b.example'`).Scan(&budget))
	assert.Zero(t, budget, "an invalid page stops the chain")

	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", "garbage"))
}

func TestEndorsementsStoredOnlyFromApprovedAndDropped(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	e := endorsementEntry{ID: "e1", Host: "spam.example", Username: "bob", ExpiresAt: now().Add(time.Hour)}
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusPending})
	require.NoError(t, storeEndorsement(ctx, w.a.db, "b.example", e))
	assert.Zero(t, endorsementCount(t, w.a, "b.example"))

	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	require.NoError(t, storeEndorsement(ctx, w.a.db, "b.example", e))
	assert.Equal(t, 1, endorsementCount(t, w.a, "b.example"))
	st := decode[stateResponse](t, w.a.mustMod("POST /admin/state", map[string]any{}))
	assert.Equal(t, 1, st.Peers[0].Endorsements)

	// 行を消さずに承認だけを外した状態でも、数えない。
	_, err := w.a.db.Exec(`UPDATE peers SET status = 'pending' WHERE host = 'b.example'`)
	require.NoError(t, err)
	tally, err := tallyFor(ctx, w.a.db, "spam.example", "bob")
	require.NoError(t, err)
	assert.Equal(t, Tally{Reporters: []Reporter{}}, tally)

	// 承認を外す (拒否) と消える。一覧から消しても消える。
	_, err = w.a.db.Exec(`UPDATE peers SET status = 'approved' WHERE host = 'b.example'`)
	require.NoError(t, err)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusRejected})
	assert.Zero(t, endorsementCount(t, w.a, "b.example"))
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	require.NoError(t, storeEndorsement(ctx, w.a.db, "b.example", e))
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": ""})
	assert.Zero(t, endorsementCount(t, w.a, "b.example"))
}

func TestEndorsementExpiryCapAndClamp(t *testing.T) {
	ctx := context.Background()
	prev := maxEndorsementsPerOrigin
	maxEndorsementsPerOrigin = 2
	t.Cleanup(func() { maxEndorsementsPerOrigin = prev })
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	for _, id := range []string{"e1", "e2", "e3"} {
		require.NoError(t, storeEndorsement(ctx, w.a.db, "b.example", endorsementEntry{ID: id, Host: "spam.example", Username: id, ExpiresAt: now().Add(time.Hour)}))
	}
	assert.Equal(t, 2, endorsementCount(t, w.a, "b.example"))

	// 期限切れは毎時の処理で消える。
	_, err := w.a.db.Exec(`UPDATE endorsements SET expires_at = $1 WHERE id = 'e1'`, now().Add(-time.Minute))
	require.NoError(t, err)
	require.NoError(t, w.a.jobs.Run(t, jobSync, "{}"))
	assert.Equal(t, 1, endorsementCount(t, w.a, "b.example"))

	// 遠い先の期限は 730 日に丸め、期限切れは保存しない。
	w.a.runQueued()
	var gen int64
	require.NoError(t, w.a.db.QueryRow(`SELECT sync_gen FROM peers WHERE host = 'b.example'`).Scan(&gen))
	_, err = w.a.db.Exec(`DELETE FROM endorsements`)
	require.NoError(t, err)
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", endorsementsReply{Op: opEndorsements, chain: chain{Gen: gen},
		Entries: []endorsementEntry{
			{ID: "f1", Host: "spam.example", Username: "bob", ExpiresAt: now().AddDate(100, 0, 0)},
			{ID: "f2", Host: "spam.example", Username: "old", ExpiresAt: now().Add(-time.Minute)},
		}}))
	var exp time.Time
	require.NoError(t, w.a.db.QueryRow(`SELECT expires_at FROM endorsements WHERE id = 'f1'`).Scan(&exp))
	assert.WithinDuration(t, now().Add(maxTTLDays*24*time.Hour), exp, time.Minute)
	assert.Equal(t, 1, endorsementCount(t, w.a, "b.example"))
}

// 賛同の段階で止まった連鎖 (前の版の相手) は、3 分で取り直す。記録の段階なら
// 10 分待つ。本体の再送の幅 (165 秒ほど) の内では取り直さない。
func TestChainStoppedInEndorsementsIsRetakenSoon(t *testing.T) {
	base := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	setClock(t, base)
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.a.runQueued() // 世代 1
	ctx := context.Background()
	_, ok, err := startSync(ctx, w.a.db, "b.example")
	require.NoError(t, err)
	assert.False(t, ok, "a chain in the records stage is not taken over")

	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", indexReply{Op: opIndex, Entries: []indexEntry{}, chain: chain{Gen: 1}}))
	setClock(t, base.Add(170*time.Second))
	_, ok, err = startSync(ctx, w.a.db, "b.example")
	require.NoError(t, err)
	assert.False(t, ok, "not within the host's retry window")
	setClock(t, base.Add(4*time.Minute))
	c, ok, err := startSync(ctx, w.a.db, "b.example")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, int64(2), c.Gen)

	// 新しい連鎖は記録の段階から始まるので、すぐには取り直されない。
	setClock(t, base.Add(6*time.Minute))
	_, ok, err = startSync(ctx, w.a.db, "b.example")
	require.NoError(t, err)
	assert.False(t, ok)
}

// 記録の同期の日時は、今の連鎖の分だけ付ける。止まった連鎖や前の世代の
// 応答では付けない。
func TestRecordsSyncedOnlyForTheRunningChain(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.a.runQueued() // 世代 1
	synced := func() *time.Time {
		var s *time.Time
		require.NoError(t, w.a.db.QueryRow(`SELECT last_synced_at FROM peers WHERE host = 'b.example'`).Scan(&s))
		return s
	}
	require.NoError(t, markRecordsSynced(ctx, w.a.db, "b.example", chain{Gen: 2}))
	assert.Nil(t, synced(), "another generation")
	require.NoError(t, stopSync(ctx, w.a.db, "b.example", chain{Gen: 1}))
	require.NoError(t, markRecordsSynced(ctx, w.a.db, "b.example", chain{Gen: 1}))
	assert.Nil(t, synced(), "a stopped chain")
}

func TestCanEndorse(t *testing.T) {
	w := newWorld(t)
	assert.False(t, userView(t, w.a, bob.ID).CanEndorse, "no records, no endorsement")
	seedRecord(t, w.a, bob)
	assert.True(t, userView(t, w.a, bob.ID).CanEndorse)
	endorse(t, w.a, bob.ID)
	_, err := w.a.db.Exec(`DELETE FROM received`)
	require.NoError(t, err)
	_, err = w.a.db.Exec(`UPDATE endorsed SET expires_at = $1`, now().Add(-time.Minute))
	require.NoError(t, err)
	assert.True(t, userView(t, w.a, bob.ID).CanEndorse, "an expired endorsement can be renewed")
	assert.False(t, userView(t, w.a, local.ID).CanEndorse, "local user")
}

// 共有と賛同が同時に来ても、両方は残らない。
func TestEndorseWhileSharingIsRefusedInTheSameStatement(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.share(t, w.a, bob.ID, "x")
	_, err := upsertEndorsed(ctx, w.a.db, "spam.example", "BOB", time.Hour)
	require.ErrorIs(t, err, errSharing)
	var n int
	require.NoError(t, w.a.db.QueryRow(`SELECT count(*) FROM endorsed`).Scan(&n))
	assert.Zero(t, n)
}
