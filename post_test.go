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

func post(t *testing.T, n *node, origin, recordID, body string) Post {
	t.Helper()
	return decode[Post](t, n.mustMod("POST /post", map[string]any{"recordOrigin": origin, "recordId": recordID, "body": body}))
}

// postsFor asks n, as from, for every post it hands out: the ids (posts) and
// then their bodies (postfetch)。
func postsFor(t *testing.T, n *node, from string) []postEntry {
	t.Helper()
	res, err := n.h.DeliverPeer(from, request{Op: opPosts})
	require.NoError(t, err)
	ids := []string{}
	for _, e := range decode[postsReply](t, res).Entries {
		ids = append(ids, e.ID)
	}
	if len(ids) == 0 {
		return []postEntry{}
	}
	res, err = n.h.DeliverPeer(from, request{Op: opPostFetch, IDs: ids})
	require.NoError(t, err)
	r := decode[postFetchReply](t, res)
	require.Empty(t, r.Rest)
	return r.Posts
}

func bodies(ps []postEntry) []string {
	out := []string{}
	for _, p := range ps {
		out = append(out, p.Body)
	}
	return out
}

func postCount(t *testing.T, n *node, origin string) int {
	t.Helper()
	var c int
	require.NoError(t, n.db.QueryRow(`SELECT count(*) FROM posts WHERE origin = $1`, origin).Scan(&c))
	return c
}

type threadLine struct {
	Author string
	Own    bool
	Body   string
}

func thread(t *testing.T, n *node, userID string) []threadLine {
	t.Helper()
	out := []threadLine{}
	for _, p := range userView(t, n, userID).Posts {
		out = append(out, threadLine{p.Author, p.Own, p.Body})
	}
	return out
}

func TestThreadAcrossServers(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	rec := w.share(t, w.a, bob.ID, "spam")
	w.nw.pump()

	post(t, w.b, "a.example", rec.ID, "こちらでも同じ投稿を見た")
	w.nw.pump()
	post(t, w.a, "a.example", rec.ID, "ありがとう")
	w.nw.pump()

	want := []threadLine{{"b.example", false, "こちらでも同じ投稿を見た"}, {"a.example", true, "ありがとう"}}
	assert.Equal(t, want, thread(t, w.a, bob.ID))
	assert.Equal(t, []threadLine{{"b.example", true, "こちらでも同じ投稿を見た"}, {"a.example", false, "ありがとう"}}, thread(t, w.b, bob.ID))

	v := userView(t, w.b, bob.ID)
	require.Len(t, v.Posts, 2)
	assert.Equal(t, "a.example", v.Posts[0].RecordOrigin)
	assert.Equal(t, rec.ID, v.Posts[0].RecordID)
	assert.Equal(t, "b.example", v.Self)
}

// アカウントのサーバー (spam.example) の運営者が反論を書ける。反論は、書いた
// サーバーを承認している相手にだけ出る。
func TestRebuttalBySubjectHost(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	rec := w.share(t, w.a, bob.ID, "spam")
	w.nw.pump()
	w.spam.mustAdmin("POST /admin/peer", map[string]any{"host": "a.example", "status": statusApproved})
	w.nw.pump()
	require.Len(t, userView(t, w.spam, bob.ID).Received, 1)

	post(t, w.spam, "a.example", rec.ID, "本人は誤解だと言っている")
	w.nw.pump()
	assert.Empty(t, thread(t, w.a, bob.ID), "a has not approved spam.example")
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "spam.example", "status": statusApproved})
	w.nw.pump()
	assert.Equal(t, []threadLine{{"spam.example", false, "本人は誤解だと言っている"}}, thread(t, w.a, bob.ID))
	// b は spam.example を承認していない。
	assert.Empty(t, thread(t, w.b, bob.ID))
}

func TestUnpostAndStoppedRecordRemoveThreads(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	rec := w.share(t, w.a, bob.ID, "spam")
	w.nw.pump()
	p := post(t, w.b, "a.example", rec.ID, "x")
	w.nw.pump()
	require.Equal(t, 1, postCount(t, w.a, "b.example"))

	// 自分の投稿を消すと、次の同期で相手からも消える。
	w.b.mustMod("POST /unpost", map[string]any{"id": p.ID})
	assert.Equal(t, "spam.example", lastNotify(t, w.b))
	w.nw.pump()
	assert.Zero(t, postCount(t, w.a, "b.example"))

	// 記録が停止で消えると、スレッドも出なくなる。
	post(t, w.b, "a.example", rec.ID, "y")
	w.nw.pump()
	w.a.mustMod("POST /stop", map[string]any{"id": rec.ID})
	w.nw.pump()
	assert.Empty(t, thread(t, w.b, bob.ID))
	assert.Empty(t, userView(t, w.b, bob.ID).Received)
}

func TestPostRules(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	rec := w.share(t, w.a, bob.ID, "spam")
	w.nw.pump()
	for name, body := range map[string]map[string]any{
		"unknown record": {"recordOrigin": "a.example", "recordId": "missing", "body": "x"},
		"other origin":   {"recordOrigin": "spam.example", "recordId": rec.ID, "body": "x"},
	} {
		_, err := w.b.mod("POST /post", body)
		assert.Equal(t, 404, statusOf(t, err), name)
	}
	for name, body := range map[string]map[string]any{
		"bad origin": {"recordOrigin": "a b", "recordId": rec.ID, "body": "x"},
		"bad id":     {"recordOrigin": "a.example", "recordId": "../x", "body": "x"},
		"empty":      {"recordOrigin": "a.example", "recordId": rec.ID, "body": "  "},
		"too long":   {"recordOrigin": "a.example", "recordId": rec.ID, "body": strings.Repeat("あ", maxPostRunes+1)},
	} {
		_, err := w.b.mod("POST /post", body)
		assert.Equal(t, 400, statusOf(t, err), name)
	}
	post(t, w.b, "a.example", rec.ID, strings.Repeat("あ", maxPostRunes))

	// 承認を外した相手の記録には書けない (行を消さずに承認だけを外した状態でも)。
	_, err := w.b.db.Exec(`UPDATE peers SET status = 'pending' WHERE host = 'a.example'`)
	require.NoError(t, err)
	_, err = w.b.mod("POST /post", map[string]any{"recordOrigin": "a.example", "recordId": rec.ID, "body": "x"})
	assert.Equal(t, 404, statusOf(t, err), "unapproved origin")

	// 期限切れの自分の記録には書けない。
	_, err = w.a.db.Exec(`UPDATE shared SET expires_at = $1`, now().Add(-time.Minute))
	require.NoError(t, err)
	_, err = w.a.mod("POST /post", map[string]any{"recordOrigin": "a.example", "recordId": rec.ID, "body": "x"})
	assert.Equal(t, 404, statusOf(t, err), "expired own record")

	for _, b := range []map[string]any{{"id": "missing"}, {"id": "../x"}} {
		_, err := w.a.mod("POST /unpost", b)
		require.Error(t, err)
	}
}

// 渡す範囲は記録と同じ。承認していない相手には、その相手のサーバーの
// アカウントについての記録への投稿だけ。拒否した相手には何も渡さない。
func TestPostScope(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	rb := w.share(t, w.a, bob.ID, "x")   // spam.example のアカウント
	rc := w.share(t, w.a, carol.ID, "x") // other.example のアカウント
	post(t, w.a, "a.example", rb.ID, "about bob")
	post(t, w.a, "a.example", rc.ID, "about carol")
	page := func(from string) []postEntry { return postsFor(t, w.a, from) }
	got := page("spam.example")
	require.Len(t, got, 1)
	assert.Equal(t, "about bob", got[0].Body)
	assert.Equal(t, "spam.example", got[0].SubjectHost)
	assert.Len(t, page("b.example"), 2)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "spam.example", "status": statusRejected})
	assert.Empty(t, page("spam.example"))
	_, err := w.a.h.DeliverPeer("b.example", request{Op: opPosts, After: "../x"})
	require.Error(t, err)
	// postfetch でも同じ範囲。承認していない (このアカウントたちと関係の無い)
	// 相手に、id を知っていても本文を取らせない。
	all := postsFor(t, w.a, "b.example")
	ids := []string{}
	for _, p := range all {
		ids = append(ids, p.ID)
	}
	res, err := w.a.h.DeliverPeer("nobody.example", request{Op: opPostFetch, IDs: ids})
	require.NoError(t, err)
	assert.Empty(t, decode[postFetchReply](t, res).Posts)
	for _, bad := range []request{{Op: opPostFetch}, {Op: opPostFetch, IDs: []string{"../x"}}, {Op: opPostFetch, IDs: []string{"a"}, Resume: "../x"}} {
		_, err := w.a.h.DeliverPeer("b.example", bad)
		require.Error(t, err)
	}
}

func TestPostsPaging(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	rec := w.share(t, w.a, bob.ID, "x")
	w.nw.pump()
	ctx := context.Background()
	// JSON のエスケープで膨らむ本文を上限まで、350 件 (id の一覧が 2 ページ)。
	body := strings.Repeat("<", maxPostRunes)
	for i := range 350 {
		saved, err := insertPosted(ctx, w.a.db, postEntry{ownRecord: true, ID: fmt.Sprintf("p%03d", i), RecordOrigin: "a.example", RecordID: rec.ID,
			SubjectHost: "spam.example", Body: body, CreatedAt: now(), ExpiresAt: now().Add(time.Hour)})
		require.NoError(t, err)
		require.True(t, saved)
	}
	w.nw.maxInFlight = 0
	w.nw.sync()
	assert.Equal(t, 350, postCount(t, w.b, "a.example"))
	assert.LessOrEqual(t, w.nw.maxBody, 64<<10, "largest body %d", w.nw.maxBody)
	assert.Equal(t, 1, w.nw.maxInFlight)

	// 2 回目は、知っている投稿の本文を取り直さない (id の一覧だけ)。
	before := w.nw.messages
	w.nw.sync()
	assert.LessOrEqual(t, w.nw.messages-before, 20, "posts are not re-fetched")

	_, err := w.a.db.Exec(`DELETE FROM posted WHERE id IN ('p010', 'p320')`)
	require.NoError(t, err)
	w.nw.sync()
	assert.Equal(t, 348, postCount(t, w.b, "a.example"))
	var budget int
	require.NoError(t, w.b.db.QueryRow(`SELECT sync_budget FROM peers WHERE host = 'a.example'`).Scan(&budget))
	assert.Zero(t, budget, "the chain ends after the last posts page")
}

func manyPosts(n int) []postEntry {
	out := make([]postEntry, n)
	for i := range out {
		out[i] = postEntry{ID: fmt.Sprintf("p%04d", i), RecordOrigin: "a.example", RecordID: "r1", SubjectHost: "spam.example",
			Body: "x", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
	}
	return out
}

func TestCheckPosts(t *testing.T) {
	r := func(ids ...string) []postRef {
		out := []postRef{}
		for _, id := range ids {
			out = append(out, postRef{ID: id})
		}
		return out
	}
	assert.NoError(t, checkPosts(postsReply{After: "a", Next: "c", Entries: r("b", "c")}))
	many := []postRef{}
	for i := range postIndexPageSize + 1 {
		many = append(many, postRef{ID: fmt.Sprintf("p%04d", i)})
	}
	for name, x := range map[string]postsReply{
		"bad after":      {After: "../x"},
		"next not last":  {Next: "c", Entries: r("a", "b")},
		"not increasing": {Entries: r("b", "b")},
		"before after":   {After: "c", Entries: r("b")},
		"bad id":         {Entries: r("../x")},
		"too many":       {Entries: many},
	} {
		assert.Error(t, checkPosts(x), name)
	}
}

func TestCheckPost(t *testing.T) {
	assert.NoError(t, checkPost(manyPosts(1)[0]))
	// アカウントのサーバー自身が反論を書くので、subjectHost が送り手と同じでもよい
	// (checkPost は送り手を見ない)。
	bad := func(f func(*postEntry)) postEntry { x := manyPosts(1)[0]; f(&x); return x }
	for name, p := range map[string]postEntry{
		"bad id":            bad(func(x *postEntry) { x.ID = "../x" }),
		"bad record origin": bad(func(x *postEntry) { x.RecordOrigin = "a b" }),
		"unnormalized":      bad(func(x *postEntry) { x.RecordOrigin = "A.example" }),
		"bad subject host":  bad(func(x *postEntry) { x.SubjectHost = "Spam.example" }),
		"bad record id":     bad(func(x *postEntry) { x.RecordID = "../x" }),
		"empty body":        bad(func(x *postEntry) { x.Body = " " }),
		"nul":               bad(func(x *postEntry) { x.Body = "a\x00b" }),
		"long body":         bad(func(x *postEntry) { x.Body = strings.Repeat("x", maxPostRunes+1) }),
		"no time":           bad(func(x *postEntry) { x.CreatedAt = time.Time{} }),
		"no expiry":         bad(func(x *postEntry) { x.ExpiresAt = time.Time{} }),
	} {
		assert.Error(t, checkPost(p), name)
	}
}

func TestPostsStoredOnlyFromApprovedImmutableCappedAndClamped(t *testing.T) {
	ctx := context.Background()
	prev := maxPostsPerOrigin
	maxPostsPerOrigin = 2
	t.Cleanup(func() { maxPostsPerOrigin = prev })
	w := newWorld(t)
	e := manyPosts(3)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusPending})
	require.NoError(t, storePost(ctx, w.a.db, "b.example", e[0]))
	assert.Zero(t, postCount(t, w.a, "b.example"))

	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	require.NoError(t, storePost(ctx, w.a.db, "b.example", e[0]))
	// 投稿は直せない。同じ id で別の本文が届いても変えない (上限に届く前に確かめる)。
	changed := e[0]
	changed.Body = "changed"
	require.NoError(t, storePost(ctx, w.a.db, "b.example", changed))
	var body string
	require.NoError(t, w.a.db.QueryRow(`SELECT body FROM posts WHERE id = $1`, e[0].ID).Scan(&body))
	assert.Equal(t, "x", body)

	for _, p := range e[1:] {
		require.NoError(t, storePost(ctx, w.a.db, "b.example", p))
	}
	assert.Equal(t, 2, postCount(t, w.a, "b.example"))
	st := decode[stateResponse](t, w.a.mustMod("POST /admin/state", map[string]any{}))
	assert.Equal(t, 2, st.Peers[0].Posts)

	// 拒否すると消える。期限切れは毎時の処理で消える。
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusRejected})
	assert.Zero(t, postCount(t, w.a, "b.example"))
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	require.NoError(t, storePost(ctx, w.a.db, "b.example", e[0]))
	_, err := w.a.db.Exec(`UPDATE posts SET expires_at = $1`, now().Add(-time.Minute))
	require.NoError(t, err)
	w.a.runQueued()
	require.NoError(t, w.a.jobs.Run(t, jobSync, "{}"))
	assert.Zero(t, postCount(t, w.a, "b.example"))

	// 遠い先の期限は丸め、期限切れと前の世代のページは保存しない。
	var gen int64
	require.NoError(t, w.a.db.QueryRow(`SELECT sync_gen FROM peers WHERE host = 'b.example'`).Scan(&gen))
	far, old := e[1], e[2]
	far.ExpiresAt = now().AddDate(100, 0, 0)
	old.ExpiresAt = now().Add(-time.Minute)
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", postFetchReply{Op: opPostFetch, Posts: []postEntry{far, old}, chain: chain{Gen: gen + 1}}))
	assert.Zero(t, postCount(t, w.a, "b.example"), "stale chain")
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", postFetchReply{Op: opPostFetch, Posts: []postEntry{far, old}, chain: chain{Gen: gen}}))
	assert.Equal(t, 1, postCount(t, w.a, "b.example"))
	var exp time.Time
	require.NoError(t, w.a.db.QueryRow(`SELECT expires_at FROM posts WHERE id = $1`, far.ID).Scan(&exp))
	assert.WithinDuration(t, now().Add(maxTTLDays*24*time.Hour), exp, time.Minute)

	// 壊れた投稿は捨てる。壊れた id の一覧は使わずに同期を止める。
	bad := e[0]
	bad.ID, bad.Body = "p9999", ""
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", postFetchReply{Op: opPostFetch, Posts: []postEntry{bad}, chain: chain{Gen: gen}}))
	assert.Equal(t, 1, postCount(t, w.a, "b.example"))
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", postsReply{Op: opPosts, Entries: []postRef{{ID: "z"}, {ID: "a"}}, chain: chain{Gen: gen}}))
	var budget int
	require.NoError(t, w.a.db.QueryRow(`SELECT sync_budget FROM peers WHERE host = 'b.example'`).Scan(&budget))
	assert.Zero(t, budget)
	assert.Equal(t, 1, postCount(t, w.a, "b.example"))
}

// 行を消さずに承認だけを外した相手の投稿は、スレッドに出さない。
func TestThreadHidesPostsFromUnapprovedOrigin(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.approveAB(t)
	rec := w.share(t, w.a, bob.ID, "x")
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "spam.example", "status": statusApproved})
	p := manyPosts(1)[0]
	p.RecordID = rec.ID
	require.NoError(t, storePost(ctx, w.a.db, "spam.example", p))
	assert.Len(t, thread(t, w.a, bob.ID), 1)
	_, err := w.a.db.Exec(`UPDATE peers SET status = 'pending' WHERE host = 'spam.example'`)
	require.NoError(t, err)
	assert.Empty(t, thread(t, w.a, bob.ID))
}

// 期限の切れた投稿は、自分のものでも受け取ったものでも、スレッドに出さない。
func TestThreadHidesExpiredPosts(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.approveAB(t)
	rec := w.share(t, w.a, bob.ID, "x")
	post(t, w.a, "a.example", rec.ID, "mine")
	p := manyPosts(1)[0]
	p.RecordID = rec.ID
	require.NoError(t, storePost(ctx, w.a.db, "b.example", p))
	assert.Len(t, thread(t, w.a, bob.ID), 2)
	for _, q := range []string{`UPDATE posted SET expires_at = $1`, `UPDATE posts SET expires_at = $1`} {
		_, err := w.a.db.Exec(q, now().Add(-time.Minute))
		require.NoError(t, err)
	}
	assert.Empty(t, thread(t, w.a, bob.ID))
}

// 投稿先の記録を持たなくなったら (停止・承認を外した)、自分の投稿を配らない。
func TestPostsOnRecordsNoLongerHeldAreNotDistributed(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	own := w.share(t, w.a, bob.ID, "x")
	w.share(t, w.b, carol.ID, "from b")
	w.nw.pump()
	recv := userView(t, w.a, carol.ID).Received
	require.Len(t, recv, 1)
	post(t, w.a, "a.example", own.ID, "on own")
	post(t, w.a, "b.example", recv[0].ID, "on b's")
	page := func(from string) []string { return bodies(postsFor(t, w.a, from)) }
	assert.ElementsMatch(t, []string{"on own", "on b's"}, page("b.example"))

	w.a.mustMod("POST /stop", map[string]any{"id": own.ID})
	assert.Equal(t, []string{"on b's"}, page("b.example"))

	// b の記録を持たなくなる (b の承認を外して、受け取った記録を消す)。b への
	// 応答は b の状態で決まるので、別の承認した相手から見る。
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "other.example", "status": statusApproved})
	assert.Equal(t, []string{"on b's"}, page("other.example"))
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusRejected})
	assert.Empty(t, page("other.example"))
}

// 承認していない相手には、その相手のアカウントについての「自分の記録」への投稿
// だけを渡す。他の発信元の記録への投稿は渡さない。
func TestPendingPeerGetsOnlyPostsOnOwnRecords(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.approveAB(t)
	own := w.share(t, w.a, bob.ID, "x")
	// b から届いた、spam.example のアカウント (bob) についての記録。
	require.NoError(t, storeReceived(ctx, w.a.db, "b.example", Subject{ID: "rb", Version: 1, URI: bob.URI, Username: "bob",
		Host: "spam.example", Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().Add(time.Hour)}))
	post(t, w.a, "a.example", own.ID, "on own")
	post(t, w.a, "b.example", "rb", "on b's")
	assert.Equal(t, []string{"on own"}, bodies(postsFor(t, w.a, "spam.example")))
}

func TestOwnPostsCapAndExpiry(t *testing.T) {
	prev := maxPostsPerOrigin
	maxPostsPerOrigin = 1
	t.Cleanup(func() { maxPostsPerOrigin = prev })
	w := newWorld(t)
	rec := w.share(t, w.a, bob.ID, "x")
	post(t, w.a, "a.example", rec.ID, "one")
	_, err := w.a.mod("POST /post", map[string]any{"recordOrigin": "a.example", "recordId": rec.ID, "body": "two"})
	assert.Equal(t, 400, statusOf(t, err))

	// 期限の切れた自分の投稿は、毎時の処理で消える。
	_, err = w.a.db.Exec(`UPDATE posted SET expires_at = $1`, now().Add(-time.Minute))
	require.NoError(t, err)
	require.NoError(t, w.a.jobs.Run(t, jobSync, "{}"))
	var n int
	require.NoError(t, w.a.db.QueryRow(`SELECT count(*) FROM posted`).Scan(&n))
	assert.Zero(t, n)
}

func TestStopDropsOwnPostsOnTheRecord(t *testing.T) {
	w := newWorld(t)
	rec := w.share(t, w.a, bob.ID, "x")
	other := w.share(t, w.a, carol.ID, "y")
	post(t, w.a, "a.example", rec.ID, "on bob")
	post(t, w.a, "a.example", other.ID, "on carol")
	w.a.mustMod("POST /stop", map[string]any{"id": rec.ID})
	var bodies []string
	rows, err := w.a.db.Query(`SELECT body FROM posted`)
	require.NoError(t, err)
	defer rows.Close() //nolint:errcheck // テスト
	for rows.Next() {
		var b string
		require.NoError(t, rows.Scan(&b))
		bodies = append(bodies, b)
	}
	assert.Equal(t, []string{"on carol"}, bodies)
}

// 期限の切れた投稿と、期限の切れた記録への投稿は配らない。
func TestExpiredPostsAndRecordsAreNotDistributed(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	r1 := w.share(t, w.a, bob.ID, "x")
	r2 := w.share(t, w.a, carol.ID, "y")
	post(t, w.a, "a.example", r1.ID, "expired post")
	post(t, w.a, "a.example", r2.ID, "on expired record")
	assert.Len(t, postsFor(t, w.a, "b.example"), 2)
	_, err := w.a.db.Exec(`UPDATE posted SET expires_at = $1 WHERE body = 'expired post'`, now().Add(-time.Minute))
	require.NoError(t, err)
	_, err = w.a.db.Exec(`UPDATE shared SET expires_at = $1 WHERE id = $2`, now().Add(-time.Minute), r2.ID)
	require.NoError(t, err)
	assert.Empty(t, postsFor(t, w.a, "b.example"))
}

// 本文を取る経路でも、壊れた投稿は捨てる (上限に関係なく)。
func TestPostFetchDropsInvalidPosts(t *testing.T) {
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.a.runQueued() // 世代 1
	bad := manyPosts(2)
	bad[0].RecordOrigin = "A.example"
	bad[1].Body = "a\x00b"
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", postFetchReply{Op: opPostFetch, Posts: bad, chain: chain{Gen: 1}}))
	assert.Zero(t, postCount(t, w.a, "b.example"))
}

// 前の世代の連鎖の投稿の一覧が遅れて届いても、今の投稿を消さない。
func TestStalePostsIndexDoesNotPrune(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.a.runQueued() // 世代 1
	require.NoError(t, storePost(ctx, w.a.db, "b.example", manyPosts(1)[0]))
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", postsReply{Op: opPosts, Entries: []postRef{}, chain: chain{Gen: 0}}))
	assert.Equal(t, 1, postCount(t, w.a, "b.example"))
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", postsReply{Op: opPosts, Entries: []postRef{}, chain: chain{Gen: 1}}))
	assert.Zero(t, postCount(t, w.a, "b.example"))
}
