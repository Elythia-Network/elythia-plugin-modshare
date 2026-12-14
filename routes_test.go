package modshare

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/elythia-network/elythia/plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func statusOf(t *testing.T, err error) int {
	t.Helper()
	se, _ := plugin.ExtractStatusError(err)
	require.NotNil(t, se, "%v", err)
	return se.Status
}

func TestShareValidation(t *testing.T) {
	w := newWorld(t)
	for name, body := range map[string]map[string]any{
		"no user":      {"category": "spam", "note": "x"},
		"bad category": {"userId": bob.ID, "category": "nope", "note": "x"},
		"empty note":   {"userId": bob.ID, "category": "spam", "note": "  "},
		"long note":    {"userId": bob.ID, "category": "spam", "note": strings.Repeat("あ", maxNoteRunes+1)},
		"unknown user": {"userId": "u-none", "category": "spam", "note": "x"},
	} {
		_, err := w.a.mod("POST /share", body)
		require.Error(t, err, name)
		assert.Equal(t, 400, statusOf(t, err), name)
	}
	// 上限ちょうどは通る。
	_, err := w.a.mod("POST /share", map[string]any{"userId": bob.ID, "category": "spam", "note": strings.Repeat("あ", maxNoteRunes)})
	require.NoError(t, err)
}

func TestStopAndRenewUnknown(t *testing.T) {
	w := newWorld(t)
	for _, key := range []string{"POST /stop", "POST /renew"} {
		_, err := w.a.mod(key, map[string]any{"id": "missing"})
		assert.Equal(t, 404, statusOf(t, err), key)
		_, err = w.a.mod(key, map[string]any{"id": "../x"})
		assert.Equal(t, 400, statusOf(t, err), key)
	}
}

func TestSettingsValidation(t *testing.T) {
	w := newWorld(t)
	for _, v := range []int{0, maxTTLDays + 1} {
		_, err := w.a.admin("POST /admin/settings", map[string]any{"settings": map[string]any{"ttlDays": v}})
		assert.Equal(t, 400, statusOf(t, err), v)
	}
	_, err := w.a.admin("POST /admin/settings", map[string]any{})
	assert.Equal(t, 400, statusOf(t, err))
	st := decode[stateResponse](t, w.a.mustAdmin("POST /admin/settings", map[string]any{"settings": map[string]any{"ttlDays": 7}}))
	assert.Equal(t, 7, st.Settings.TTLDays)
	// 新しい記録はその期限で作られる。
	sub := w.share(t, w.a, bob.ID, "x")
	assert.InDelta(t, 7*24, sub.ExpiresAt.Sub(sub.UpdatedAt).Hours(), 0.01)
}

func TestSetPeerValidationAndForget(t *testing.T) {
	w := newWorld(t)
	_, err := w.a.admin("POST /admin/peer", map[string]any{"host": "not a host", "status": statusApproved})
	assert.Equal(t, 400, statusOf(t, err))
	_, err = w.a.admin("POST /admin/peer", map[string]any{"host": "b.example", "status": "nope"})
	assert.Equal(t, 400, statusOf(t, err))

	// 大文字と末尾の . はそろえる (本体の peer が渡す from と比べるため)。
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "B.Example.", "status": statusApproved})
	w.b.mustAdmin("POST /admin/peer", map[string]any{"host": "a.example", "status": statusApproved})
	w.nw.pump()
	w.share(t, w.b, bob.ID, "x")
	w.nw.pump()
	require.Equal(t, 1, receivedCount(t, w.a.db, "b.example"))
	st := decode[stateResponse](t, w.a.mustMod("POST /admin/state", map[string]any{}))
	require.Len(t, st.Peers, 1)
	assert.Equal(t, 1, st.Peers[0].Received)
	assert.Equal(t, 1, st.Approved)
	assert.NotNil(t, st.Peers[0].LastSyncedAt)

	// 一覧から消すと、受け取った記録も消える。
	st = decode[stateResponse](t, w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": ""}))
	assert.Empty(t, st.Peers)
	assert.Zero(t, receivedCount(t, w.a.db, "b.example"))
}

func TestPeerInfo(t *testing.T) {
	w := newWorld(t)
	w.a.api.instances["b.example"] = map[string]any{"followingCount": 3, "followersCount": 5, "notesCount": 7, "usersCount": 2}
	info := decode[peerInfo](t, w.a.mustMod("POST /admin/peer-info", map[string]any{"host": "b.example"}))
	assert.Equal(t, peerInfo{HasPlugin: true, Known: true, FollowingCount: 3, FollowersCount: 5, NotesCount: 7, UsersCount: 2}, info)

	info = decode[peerInfo](t, w.a.mustMod("POST /admin/peer-info", map[string]any{"host": "unknown.example"}))
	assert.Equal(t, peerInfo{}, info)

	_, err := w.a.mod("POST /admin/peer-info", map[string]any{"host": "/"})
	assert.Equal(t, 400, statusOf(t, err))
}

func TestNotifySkipsRejectedAndPluginlessHosts(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.approveAB(t)
	start := len(w.a.h.PeerSends())
	s := &service{pctx: w.a.h.Context()}

	// 対象のサーバーがプラグインを持っていなければ、承認した相手にだけ送る。
	require.NoError(t, s.runNotify(ctx, json.RawMessage(`{"host":"nowhere.example"}`)))
	// 拒否した対象のサーバーには送らない。
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "spam.example", "status": statusRejected})
	start2 := len(w.a.h.PeerSends())
	require.NoError(t, s.runNotify(ctx, json.RawMessage(`{"host":"spam.example"}`)))
	hosts := func(from, to int) []string {
		var out []string
		for _, p := range w.a.h.PeerSends()[from:to] {
			out = append(out, p.Host)
		}
		return out
	}
	assert.Equal(t, []string{"b.example"}, hosts(start, start2))
	assert.Equal(t, []string{"b.example"}, hosts(start2, len(w.a.h.PeerSends())))

	// 承認した相手でも、プラグインを外していれば送れずに終わる (再試行しない)。
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "gone.example", "status": statusApproved})
	err := s.runNotify(ctx, json.RawMessage(`{"host":"x.example"}`))
	require.ErrorIs(t, err, plugin.ErrNoRetry)

	require.ErrorIs(t, s.runNotify(ctx, json.RawMessage(`{`)), plugin.ErrNoRetry)
}

func TestSyncPeerOnlyForApproved(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	s := &service{pctx: w.a.h.Context()}
	before := len(w.a.h.PeerSends())
	require.NoError(t, s.runSyncPeer(ctx, json.RawMessage(`{"host":"b.example"}`)))
	assert.Len(t, w.a.h.PeerSends(), before)
	require.ErrorIs(t, s.runSyncPeer(ctx, json.RawMessage(`[`)), plugin.ErrNoRetry)

	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	before = len(w.a.h.PeerSends())
	require.NoError(t, s.runSyncPeer(ctx, json.RawMessage(`{"host":"b.example"}`)))
	require.Len(t, w.a.h.PeerSends(), before+1)
	assert.JSONEq(t, `{"op":"index","gen":1}`, string(w.a.h.PeerSends()[before].Payload))
}

func TestNotifyFromApprovedQueuesSync(t *testing.T) {
	w := newWorld(t)
	_, err := w.a.h.DeliverPeer("b.example", request{Op: opNotify})
	require.NoError(t, err)
	assert.Empty(t, w.a.h.Enqueues(), "a pending peer does not trigger a sync")

	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	n := len(w.a.h.Enqueues())
	_, err = w.a.h.DeliverPeer("b.example", request{Op: opNotify})
	require.NoError(t, err)
	q := w.a.h.Enqueues()
	require.Len(t, q, n+1)
	assert.Equal(t, jobSyncPeer, q[n].Name)
	assert.Equal(t, syncDelay, q[n].Options.Delay)
	assert.Equal(t, syncDelay, q[n].Options.DedupTTL)
}

func TestRepliesFromUnapprovedOrGarbageAreIgnored(t *testing.T) {
	w := newWorld(t)
	ok := Subject{ID: "s1", Version: 1, URI: "https://spam.example/users/bob", Username: "bob", Host: "spam.example",
		Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().Add(3600e9)}
	// b はまだ承認していない。
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", fetchReply{Op: opFetch, Subjects: []Subject{ok}}))
	assert.Zero(t, receivedCount(t, w.a.db, "b.example"))

	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	for _, raw := range []string{`"x"`, `{"op":"index","entries":"x"}`, `{"op":"fetch","subjects":1}`, `{"op":"other"}`} {
		require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", json.RawMessage(raw)), raw)
	}
	assert.Zero(t, receivedCount(t, w.a.db, "b.example"))

	// 期限切れの記録は保存しない。
	expired := ok
	expired.ExpiresAt = now().Add(-1)
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", fetchReply{Op: opFetch, Subjects: []Subject{expired}}))
	assert.Zero(t, receivedCount(t, w.a.db, "b.example"))

	// 進まない fetch の応答・壊れた rest や resume では、取り直さずに同期を止める。
	for _, r := range []fetchReply{
		{Op: opFetch, Rest: []string{"s2"}},
		{Op: opFetch, Subjects: []Subject{ok}, Rest: []string{"../x"}},
		{Op: opFetch, Subjects: []Subject{ok}, Resume: "../x"},
	} {
		w.a.runQueued()
		_, err := w.a.db.Exec(`UPDATE peers SET sync_budget = 0 WHERE host = 'b.example'`)
		require.NoError(t, err)
		require.NoError(t, w.a.jobs.Run(t, jobSyncPeer, `{"host":"b.example"}`))
		var gen int64
		require.NoError(t, w.a.db.QueryRow(`SELECT sync_gen FROM peers WHERE host = 'b.example'`).Scan(&gen))
		r.chain = chain{Gen: gen}
		require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", r))
		assert.Zero(t, w.a.runQueued(), "%+v", r)
		var budget int
		require.NoError(t, w.a.db.QueryRow(`SELECT sync_budget FROM peers WHERE host = 'b.example'`).Scan(&budget))
		assert.Zero(t, budget, "%+v", r)
	}
}

func TestFetchRestContinues(t *testing.T) {
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.a.runQueued() // 承認で積んだ同期が始まり、index を送る
	ok := Subject{ID: "s1", Version: 1, URI: "https://spam.example/users/bob", Username: "bob", Host: "spam.example",
		Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().Add(3600e9)}
	lastSend := func() string {
		sends := w.a.h.PeerSends()
		return string(sends[len(sends)-1].Payload)
	}
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", fetchReply{Op: opFetch, Subjects: []Subject{ok}, Rest: []string{"s2"}, Resume: "s9", chain: chain{Gen: 1}}))
	require.Equal(t, 1, w.a.runQueued())
	assert.JSONEq(t, `{"op":"fetch","ids":["s2"],"resume":"s9","gen":1,"step":1}`, lastSend())

	// 同じ応答が二重に届いても、連鎖は分かれない。
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", fetchReply{Op: opFetch, Subjects: []Subject{ok}, Rest: []string{"s2"}, Resume: "s9", chain: chain{Gen: 1}}))
	assert.Zero(t, w.a.runQueued())

	// rest が無くなったら、resume から index を読み直す。
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", fetchReply{Op: opFetch, Resume: "s9", chain: chain{Gen: 1, Step: 1}}))
	require.Equal(t, 1, w.a.runQueued())
	assert.JSONEq(t, `{"op":"index","after":"s9","gen":1,"step":2}`, lastSend())

	// 前の世代の連鎖の応答では進まない。index の最後のページの後は、賛同の
	// 一覧を読み、その最後のページで同期を終える (#4430)。
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", indexReply{Op: opIndex, After: "s9", Next: "sa",
		Entries: []indexEntry{{ID: "sa", Version: 1}}, chain: chain{Gen: 0, Step: 2}}))
	assert.Zero(t, w.a.runQueued())
	var budget int
	require.NoError(t, w.a.db.QueryRow(`SELECT sync_budget FROM peers WHERE host = 'b.example'`).Scan(&budget))
	assert.Positive(t, budget)
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", indexReply{Op: opIndex, After: "s9", chain: chain{Gen: 1, Step: 2}}))
	require.Equal(t, 1, w.a.runQueued())
	assert.JSONEq(t, `{"op":"endorsements","gen":1,"step":3}`, lastSend())
	require.NoError(t, w.a.db.QueryRow(`SELECT sync_budget FROM peers WHERE host = 'b.example'`).Scan(&budget))
	assert.Positive(t, budget)
	// 賛同の最後のページの後は投稿の一覧を読み (#4429)、その最後のページで終える。
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", endorsementsReply{Op: opEndorsements, Entries: []endorsementEntry{}, chain: chain{Gen: 1, Step: 3}}))
	require.Equal(t, 1, w.a.runQueued())
	assert.JSONEq(t, `{"op":"posts","gen":1,"step":4}`, lastSend())
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", postsReply{Op: opPosts, Entries: []postRef{}, chain: chain{Gen: 1, Step: 4}}))
	require.NoError(t, w.a.db.QueryRow(`SELECT sync_budget FROM peers WHERE host = 'b.example'`).Scan(&budget))
	assert.Zero(t, budget)
}

func TestPackFetchKeepsAtLeastOne(t *testing.T) {
	big := Subject{ID: "a", Note: strings.Repeat("<", maxNoteRunes)}
	subs := []Subject{big, big, big, big, big, big}
	for i := range subs {
		subs[i].ID = string(rune('a' + i))
	}
	r := packFetch(subs)
	require.NotEmpty(t, r.Subjects)
	raw, err := json.Marshal(r)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(raw), 64<<10)
	assert.Equal(t, len(subs), len(r.Subjects)+len(r.Rest))
	assert.NotEmpty(t, r.Rest)
}

func TestNormalizeHost(t *testing.T) {
	for in, want := range map[string]string{"Remote.Example.": "remote.example", " a.example ": "a.example", "a.example:8443": "a.example:8443"} {
		got, ok := normalizeHost(in)
		assert.True(t, ok, in)
		assert.Equal(t, want, got)
	}
	for _, in := range []string{"", "a b", "https://a.example", "a.example/x", "-a.example", "user@a.example"} {
		_, ok := normalizeHost(in)
		assert.False(t, ok, in)
	}
}

func TestCheckIndex(t *testing.T) {
	e := func(id string) indexEntry { return indexEntry{ID: id, Version: 1} }
	assert.NoError(t, checkIndex(indexReply{After: "a", Next: "c", Entries: []indexEntry{e("b"), e("c")}}))
	assert.NoError(t, checkIndex(indexReply{Entries: []indexEntry{}}))
	for name, r := range map[string]indexReply{
		"bad after":         {After: "../x"},
		"bad next":          {Next: "../x", Entries: []indexEntry{e("a")}},
		"next not last":     {Next: "c", Entries: []indexEntry{e("a"), e("b")}},
		"next without page": {Next: "c"},
		"not increasing":    {Entries: []indexEntry{e("b"), e("b")}},
		"before after":      {After: "c", Entries: []indexEntry{e("b")}},
		"zero version":      {Entries: []indexEntry{{ID: "a"}}},
		"too many":          {Entries: make([]indexEntry, indexPageSize+1)},
	} {
		assert.Error(t, checkIndex(r), name)
	}
}

func TestValidURI(t *testing.T) {
	assert.True(t, validURI("https://remote.example/users/bob"))
	for _, s := range []string{"", "javascript:alert(1)", "https://", "https://u:p@remote.example/", "ftp://remote.example/", "https://remote.example/" + strings.Repeat("x", 512), "://"} {
		assert.False(t, validURI(s), s)
	}
}

// 承認していない相手の行は保存しない。何かの理由で残っていても (承認を外すのと
// 応答の保存が重なったなど)、表示はしない。
func TestReceivedFromUnapprovedOriginIsNotShown(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	ok := Subject{ID: "s1", Version: 1, URI: bob.URI, Username: "bob", Host: "spam.example",
		Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().Add(3600e9)}
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusPending})
	require.NoError(t, storeReceived(ctx, w.a.db, "b.example", ok))
	assert.Zero(t, receivedCount(t, w.a.db, "b.example"))

	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	require.NoError(t, storeReceived(ctx, w.a.db, "b.example", ok))
	assert.Len(t, userView(t, w.a, bob.ID).Received, 1)

	// 行を消さずに承認だけを外した状態を作る。
	_, err := w.a.db.Exec(`UPDATE peers SET status = 'pending' WHERE host = 'b.example'`)
	require.NoError(t, err)
	assert.Empty(t, userView(t, w.a, bob.ID).Received)
}

// 発信元に届かなくなっても、期限が過ぎた記録は毎時の処理で消える。
func TestExpiredDroppedWithoutOrigin(t *testing.T) {
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	ok := Subject{ID: "s1", Version: 1, URI: bob.URI, Username: "bob", Host: "spam.example",
		Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().Add(-1)}
	require.NoError(t, storeReceived(context.Background(), w.a.db, "b.example", ok))
	require.Equal(t, 1, receivedCount(t, w.a.db, "b.example"))
	require.NoError(t, w.a.jobs.Run(t, jobSync, "{}"))
	assert.Zero(t, receivedCount(t, w.a.db, "b.example"))
}

// URI だけでは照合しない。相手が host を偽り、URI を別のアカウントにした
// 記録で、そのアカウントのページに記録を付けられないように。
func TestReceivedNotMatchedByURIAlone(t *testing.T) {
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	s := Subject{ID: "s1", Version: 1, URI: bob.URI, Username: "someone", Host: "other.example",
		Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().Add(3600e9)}
	require.NoError(t, storeReceived(context.Background(), w.a.db, "b.example", s))
	assert.Empty(t, userView(t, w.a, bob.ID).Received)
}

// 本体の API は、読むものしか呼ばない。呼び出しの全てをソースから数える
// (テストが通った経路だけを見ると、通らなかった経路の呼び出しを見逃す)。
func TestOnlyReadEndpoints(t *testing.T) {
	allowed := map[string]bool{"users/show": true, "federation/show-instance": true, "meta": true}
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	callRe := regexp.MustCompile(`\.Call\(\s*\w+\s*,\s*"([^"]+)"`)
	found := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		require.NoError(t, err)
		calls := strings.Count(string(src), ".Call(")
		ms := callRe.FindAllStringSubmatch(string(src), -1)
		// 名前を変数で渡す呼び出しがあれば、ここで数が合わなくなる。
		require.Len(t, ms, calls, f)
		for _, m := range ms {
			assert.True(t, allowed[m[1]], "%s calls %s", f, m[1])
			found++
		}
	}
	require.Equal(t, 3, found)
}

func TestSecondSyncDoesNotStartWhileRunning(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	before := len(w.a.h.PeerSends())
	require.NoError(t, w.a.jobs.Run(t, jobSync, "{}"))
	require.NoError(t, w.a.jobs.Run(t, jobSync, "{}"))
	require.NoError(t, w.a.jobs.Run(t, jobSyncPeer, `{"host":"b.example"}`))
	assert.Len(t, w.a.h.PeerSends(), before+1)

	// 止まった連鎖 (応答が届かなかった) は、時間が過ぎればやり直す。
	setClock(t, now().Add(syncStale+time.Minute))
	require.NoError(t, w.a.jobs.Run(t, jobSync, "{}"))
	assert.Len(t, w.a.h.PeerSends(), before+2)
}

// 壊れた相手が、進んでいるように見える応答を返し続けても、連鎖は予算で止まる。
func TestSyncChainStopsAtBudget(t *testing.T) {
	prev := syncBudget
	syncBudget = 5
	t.Cleanup(func() { syncBudget = prev })
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.a.runQueued()
	require.NoError(t, w.a.jobs.Run(t, jobSync, "{}"))
	before := len(w.a.h.PeerSends())
	for i := range 20 {
		s := Subject{ID: fmt.Sprintf("s%02d", i), Version: 1, URI: bob.URI, Username: "bob", Host: "spam.example",
			Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().Add(time.Hour)}
		require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", fetchReply{Op: opFetch, Subjects: []Subject{s}, Rest: []string{"zz"}, chain: chain{Gen: 1, Step: i}}))
		w.a.runQueued()
	}
	// 最初の index は予算の外なので、続けて送るのは予算の 5 通まで。最後の
	// 1 通は予算を使い切った後に積まれ、送る前に捨てられる。
	assert.Equal(t, 4, len(w.a.h.PeerSends())-before)
}

func TestReceivedCapPerOrigin(t *testing.T) {
	prev := maxReceivedPerOrigin
	maxReceivedPerOrigin = 2
	t.Cleanup(func() { maxReceivedPerOrigin = prev })
	ctx := context.Background()
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	s := Subject{Version: 1, URI: bob.URI, Username: "bob", Host: "spam.example",
		Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().Add(time.Hour)}
	for _, id := range []string{"s1", "s2", "s3"} {
		s.ID = id
		require.NoError(t, storeReceived(ctx, w.a.db, "b.example", s))
	}
	assert.Equal(t, 2, receivedCount(t, w.a.db, "b.example"))
	// 既にある記録の更新は通る。
	s.ID, s.Version, s.Note = "s1", 2, "updated"
	require.NoError(t, storeReceived(ctx, w.a.db, "b.example", s))
	var note string
	require.NoError(t, w.a.db.QueryRow(`SELECT note FROM received WHERE id = 's1'`).Scan(&note))
	assert.Equal(t, "updated", note)
}

func TestPendingCap(t *testing.T) {
	prev := maxPending
	maxPending = 2
	t.Cleanup(func() { maxPending = prev })
	w := newWorld(t)
	for _, h := range []string{"p1.example", "p2.example", "p3.example"} {
		_, err := w.a.h.DeliverPeer(h, request{Op: opNotify})
		require.NoError(t, err)
	}
	st := decode[stateResponse](t, w.a.mustMod("POST /admin/state", map[string]any{}))
	assert.Len(t, st.Peers, 2)
	// 記録しなかった相手にも、初見の相手と同じ範囲で答える。
	w.share(t, w.a, bob.ID, "x")
	res, err := w.a.h.DeliverPeer("spam.example", request{Op: opIndex})
	require.NoError(t, err)
	assert.Len(t, decode[indexReply](t, res).Entries, 1)
}

func TestFarExpiryIsClamped(t *testing.T) {
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	s := Subject{ID: "s1", Version: 1, URI: bob.URI, Username: "bob", Host: "spam.example",
		Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().AddDate(100, 0, 0)}
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", fetchReply{Op: opFetch, Subjects: []Subject{s}}))
	var exp time.Time
	require.NoError(t, w.a.db.QueryRow(`SELECT expires_at FROM received WHERE id = 's1'`).Scan(&exp))
	assert.WithinDuration(t, now().Add(maxTTLDays*24*time.Hour), exp, time.Minute)
}

// 送り手自身の利用者を指す URI の記録は捨てる。
func TestURIOnOriginRejected(t *testing.T) {
	s := Subject{ID: "s1", Version: 1, URI: "https://b.example/users/x", Username: "x", Host: "other.example",
		Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().Add(time.Hour)}
	require.ErrorIs(t, s.validate("b.example"), errInvalidSubject)
	require.NoError(t, s.validate("c.example"))
}

// 積んだ後に別の連鎖が始まった・承認を外した step は送らない。
func TestStaleStepIsNotSent(t *testing.T) {
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.a.runQueued()
	before := len(w.a.h.PeerSends())
	require.NoError(t, w.a.jobs.Run(t, jobStep, `{"host":"b.example","request":{"op":"index","gen":7,"step":3}}`))
	assert.Len(t, w.a.h.PeerSends(), before)
	// 連鎖が走っていないときは、世代の無い step も送らない。
	_, err := w.a.db.Exec(`UPDATE peers SET sync_budget = 0, sync_gen = 0 WHERE host = 'b.example'`)
	require.NoError(t, err)
	require.NoError(t, w.a.jobs.Run(t, jobStep, `{"host":"b.example","request":{"op":"index"}}`))
	assert.Len(t, w.a.h.PeerSends(), before)
	_, err = w.a.db.Exec(`UPDATE peers SET sync_budget = 5, sync_gen = 1 WHERE host = 'b.example'`)
	require.NoError(t, err)
	assert.Len(t, w.a.h.PeerSends(), before)
	require.NoError(t, w.a.jobs.Run(t, jobStep, `{"host":"b.example","request":{"op":"index","gen":1,"step":1}}`))
	assert.Len(t, w.a.h.PeerSends(), before+1)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusRejected})
	require.NoError(t, w.a.jobs.Run(t, jobStep, `{"host":"b.example","request":{"op":"index","gen":1,"step":1}}`))
	assert.Len(t, w.a.h.PeerSends(), before+1)
}

// 同期の途中に届いた知らせは、止まったと見なせる時間の後に試し直す。
func TestSyncPeerRetriesWhileBusy(t *testing.T) {
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.a.runQueued()
	n := len(w.a.h.Enqueues())
	require.NoError(t, w.a.jobs.Run(t, jobSyncPeer, `{"host":"b.example"}`))
	q := w.a.h.Enqueues()
	require.Len(t, q, n+1)
	assert.Equal(t, jobSyncPeer, q[n].Name)
	assert.Equal(t, busyRetry, q[n].Options.Delay)
	assert.Equal(t, busyRetry/2, q[n].Options.DedupTTL)
}

// 送れなかった連鎖は手放し、次の同期をすぐ始められる。
func TestFailedSendReleasesChain(t *testing.T) {
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "gone.example", "status": statusApproved})
	// gone.example はプラグインを持たないので、最初の index を送れない。
	require.ErrorIs(t, w.a.jobs.Run(t, jobSyncPeer, `{"host":"gone.example"}`), plugin.ErrNoRetry)
	var budget int
	require.NoError(t, w.a.db.QueryRow(`SELECT sync_budget FROM peers WHERE host = 'gone.example'`).Scan(&budget))
	assert.Zero(t, budget)
}

// 前の連鎖の index が遅れて届いても、今の記録を消さない。
func TestStaleIndexDoesNotPrune(t *testing.T) {
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.a.runQueued() // 世代 1 の連鎖が始まる
	s := Subject{ID: "s1", Version: 1, URI: bob.URI, Username: "bob", Host: "spam.example",
		Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().Add(time.Hour)}
	require.NoError(t, storeReceived(context.Background(), w.a.db, "b.example", s))
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", indexReply{Op: opIndex, Entries: []indexEntry{}, chain: chain{Gen: 0}}))
	assert.Equal(t, 1, receivedCount(t, w.a.db, "b.example"))
	// 今の連鎖の応答なら消す。
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", indexReply{Op: opIndex, Entries: []indexEntry{}, chain: chain{Gen: 1}}))
	assert.Zero(t, receivedCount(t, w.a.db, "b.example"))
}

// 前の世代の連鎖の fetch の応答では、連鎖を進めず、同期を終えたことにもしない。
func TestStaleFetchDoesNotAdvance(t *testing.T) {
	w := newWorld(t)
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.a.runQueued() // 世代 1 の連鎖が始まる (step 0 の応答を待つ)
	ok := Subject{ID: "s1", Version: 1, URI: bob.URI, Username: "bob", Host: "spam.example",
		Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().Add(time.Hour)}
	// rest があれば続きを取る形、無ければ同期を終える形。どちらも前の世代。
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", fetchReply{Op: opFetch, Subjects: []Subject{ok}, Rest: []string{"s2"}, chain: chain{Gen: 2}}))
	assert.Zero(t, w.a.runQueued())
	require.NoError(t, w.a.h.DeliverPeerReply("b.example", "x", fetchReply{Op: opFetch, Subjects: []Subject{ok}, chain: chain{Gen: 2}}))
	var (
		budget int
		synced *time.Time
	)
	require.NoError(t, w.a.db.QueryRow(`SELECT sync_budget, last_synced_at FROM peers WHERE host = 'b.example'`).Scan(&budget, &synced))
	assert.Positive(t, budget)
	assert.Nil(t, synced)
}

// 管理画面は、同期が走っている間 syncing を出す (e2e が同期の終わりを待つのに使う)。
func TestStateShowsSyncing(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	st := decode[stateResponse](t, w.a.mustMod("POST /admin/state", map[string]any{}))
	require.Len(t, st.Peers, 1)
	assert.False(t, st.Peers[0].Syncing)
	require.NoError(t, w.a.jobs.Run(t, jobSync, "{}"))
	st = decode[stateResponse](t, w.a.mustMod("POST /admin/state", map[string]any{}))
	assert.True(t, st.Peers[0].Syncing)
	w.nw.pump()
	st = decode[stateResponse](t, w.a.mustMod("POST /admin/state", map[string]any{}))
	assert.False(t, st.Peers[0].Syncing)
}
