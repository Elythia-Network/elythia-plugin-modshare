package modshare

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/elythia-network/elythia/plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 3 つのサーバー: a と b は互いに承認する。spam.example はアカウントの
// 持ち主のサーバーで、a も b もまだ承認していない。
var (
	bob   = fakeUser{ID: "u-bob", Username: "bob", Host: "spam.example", URI: "https://spam.example/users/bob"}
	carol = fakeUser{ID: "u-carol", Username: "carol", Host: "other.example", URI: "https://other.example/users/carol"}
	local = fakeUser{ID: "u-local", Username: "alice"}
)

type world struct {
	a, b, spam *node
	nw         *network
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{
		a: newNode(t, "a.example", []string{"b.example", "spam.example"}, bob, carol, local),
		b: newNode(t, "b.example", []string{"a.example", "spam.example"}, bob, carol),
		// spam.example では bob はローカルの利用者 (host が無い)。
		spam: newNode(t, "spam.example", []string{"a.example", "b.example"}, fakeUser{ID: bob.ID, Username: bob.Username}),
	}
	w.nw = newNetwork(t, w.a, w.b, w.spam)
	return w
}

// approve makes a and b approve each other.
func (w *world) approveAB(t *testing.T) {
	t.Helper()
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.b.mustAdmin("POST /admin/peer", map[string]any{"host": "a.example", "status": statusApproved})
	w.nw.pump()
}

func (w *world) share(t *testing.T, n *node, userID, note string) Subject {
	t.Helper()
	res := n.mustMod("POST /share", map[string]any{"userId": userID, "category": "spam", "note": note})
	return decode[Subject](t, res)
}

func userView(t *testing.T, n *node, userID string) userResponse {
	t.Helper()
	return decode[userResponse](t, n.mustMod("POST /user", map[string]any{"userId": userID}))
}

func TestShareReachesApprovedPeer(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	sub := w.share(t, w.a, bob.ID, "同じ文面のスパムを繰り返している")
	w.nw.pump()

	v := userView(t, w.b, bob.ID)
	require.Len(t, v.Received, 1)
	assert.Equal(t, "a.example", v.Received[0].Origin)
	assert.Equal(t, sub.ID, v.Received[0].ID)
	assert.Equal(t, "同じ文面のスパムを繰り返している", v.Received[0].Note)

	// 発信元では、自分の記録として出る。
	va := userView(t, w.a, bob.ID)
	require.NotNil(t, va.Shared)
	assert.Equal(t, sub.ID, va.Shared.ID)
	assert.Empty(t, va.Received)
}

func TestUnapprovedPeerIsNotShown(t *testing.T) {
	w := newWorld(t)
	// a は b を承認したが、b は a を承認していない。
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "b.example", "status": statusApproved})
	w.nw.pump()
	w.share(t, w.a, bob.ID, "spam")
	w.nw.pump()
	w.nw.sync()

	assert.Empty(t, userView(t, w.b, bob.ID).Received)
	assert.Zero(t, receivedCount(t, w.b.db, "a.example"))
	// a からの知らせで、b の一覧に a が保留として出る。
	st, err := peerStatus(context.Background(), w.b.db, "a.example")
	require.NoError(t, err)
	assert.Equal(t, statusPending, st)
}

func TestReceivedHiddenWhenApprovalWithdrawn(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	w.share(t, w.a, bob.ID, "spam")
	w.nw.pump()
	require.Equal(t, 1, receivedCount(t, w.b.db, "a.example"))

	w.b.mustAdmin("POST /admin/peer", map[string]any{"host": "a.example", "status": statusRejected})
	assert.Empty(t, userView(t, w.b, bob.ID).Received)
	assert.Zero(t, receivedCount(t, w.b.db, "a.example"))

	// 拒否した相手からの応答は捨てる。
	w.nw.sync()
	assert.Zero(t, receivedCount(t, w.b.db, "a.example"))
}

// lastNotify is the host of the last queued notify job on n.
func lastNotify(t *testing.T, n *node) string {
	t.Helper()
	q := n.h.Enqueues()
	require.NotEmpty(t, q)
	last := q[len(q)-1]
	require.Equal(t, jobNotify, last.Name)
	return decode[hostPayload](t, last.Payload).Host
}

func TestChangesQueueNotify(t *testing.T) {
	w := newWorld(t)
	sub := w.share(t, w.a, bob.ID, "x")
	assert.Equal(t, "spam.example", lastNotify(t, w.a))
	n := len(w.a.h.Enqueues())
	w.a.mustMod("POST /renew", map[string]any{"id": sub.ID})
	require.Len(t, w.a.h.Enqueues(), n+1)
	assert.Equal(t, "spam.example", lastNotify(t, w.a))
	w.a.mustMod("POST /stop", map[string]any{"id": sub.ID})
	require.Len(t, w.a.h.Enqueues(), n+2)
	assert.Equal(t, "spam.example", lastNotify(t, w.a))
}

func TestStopRemovesFromPeerOnNextSync(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	sub := w.share(t, w.a, bob.ID, "spam")
	w.nw.pump()
	require.Len(t, userView(t, w.b, bob.ID).Received, 1)

	// 知らせが届かなくても (相手が落ちていた)、次の定期の同期で消える。
	w.a.mustMod("POST /stop", map[string]any{"id": sub.ID})
	w.a.enq = len(w.a.h.Enqueues())
	w.nw.sync()
	assert.Empty(t, userView(t, w.b, bob.ID).Received)
	assert.Zero(t, receivedCount(t, w.b.db, "a.example"))
}

func TestUpdateBumpsVersion(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	first := w.share(t, w.a, bob.ID, "first")
	w.nw.pump()
	second := w.share(t, w.a, bob.ID, "second")
	assert.Equal(t, first.ID, second.ID)
	assert.Equal(t, first.Version+1, second.Version)
	w.nw.pump()
	v := userView(t, w.b, bob.ID)
	require.Len(t, v.Received, 1)
	assert.Equal(t, "second", v.Received[0].Note)
}

func TestExpiredLeavesIndexAndPeer(t *testing.T) {
	base := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	setClock(t, base)
	w := newWorld(t)
	w.approveAB(t)
	w.a.mustAdmin("POST /admin/settings", map[string]any{"settings": map[string]any{"ttlDays": 30}})
	sub := w.share(t, w.a, bob.ID, "spam")
	w.nw.pump()
	require.Equal(t, 1, receivedCount(t, w.b.db, "a.example"))

	// 期限の近いものは発信元に知らせる。
	setClock(t, base.Add(20*24*time.Hour))
	st := decode[stateResponse](t, w.a.mustMod("POST /admin/state", map[string]any{}))
	require.Len(t, st.Shared, 1)
	assert.True(t, st.Shared[0].Expiring)

	setClock(t, base.Add(31*24*time.Hour))
	entries, _, err := indexPage(context.Background(), w.a.db, scope{all: true}, "", indexPageSize)
	require.NoError(t, err)
	assert.Empty(t, entries)
	// 受け側は、発信元から届かなくても期限で表示しない。
	assert.Empty(t, userView(t, w.b, bob.ID).Received)
	w.nw.sync()
	assert.Zero(t, receivedCount(t, w.b.db, "a.example"))

	st = decode[stateResponse](t, w.a.mustMod("POST /admin/state", map[string]any{}))
	require.Len(t, st.Shared, 1)
	assert.True(t, st.Shared[0].Expired)

	// 更新すると、また配られる。
	w.a.mustMod("POST /renew", map[string]any{"id": sub.ID})
	w.nw.pump()
	assert.Equal(t, 1, receivedCount(t, w.b.db, "a.example"))
}

func TestSubjectHostSeesOnlyItsOwnUsers(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	w.share(t, w.a, bob.ID, "spam")   // spam.example の利用者
	w.share(t, w.a, carol.ID, "spam") // other.example の利用者
	w.nw.pump()

	// spam.example は a に知らされて、a を保留として持つ。承認すると取りに行く。
	st, err := peerStatus(context.Background(), w.spam.db, "a.example")
	require.NoError(t, err)
	assert.Equal(t, statusPending, st)
	w.spam.mustAdmin("POST /admin/peer", map[string]any{"host": "a.example", "status": statusApproved})
	w.nw.pump()

	// a は spam.example を承認していないので、spam.example の利用者の分だけ渡す。
	var hosts []string
	rows, err := w.spam.db.Query(`SELECT host FROM received WHERE origin = 'a.example'`)
	require.NoError(t, err)
	defer rows.Close() //nolint:errcheck // テスト
	for rows.Next() {
		var h string
		require.NoError(t, rows.Scan(&h))
		hosts = append(hosts, h)
	}
	assert.Equal(t, []string{"spam.example"}, hosts)

	// spam.example のモデレーターには、ローカルの bob のページに出る。
	v := userView(t, w.spam, bob.ID)
	assert.False(t, v.Remote)
	assert.Nil(t, v.Shared)
	require.Len(t, v.Received, 1)
	assert.Equal(t, "a.example", v.Received[0].Origin)

	// a の一覧には spam.example が保留のまま。
	sa, err := peerStatus(context.Background(), w.a.db, "spam.example")
	require.NoError(t, err)
	assert.Equal(t, statusPending, sa)
}

func TestRejectedPeerGetsNothing(t *testing.T) {
	w := newWorld(t)
	w.share(t, w.a, bob.ID, "spam")
	w.a.mustAdmin("POST /admin/peer", map[string]any{"host": "spam.example", "status": statusRejected})
	res, err := w.a.h.DeliverPeer("spam.example", request{Op: opIndex})
	require.NoError(t, err)
	assert.Empty(t, decode[indexReply](t, res).Entries)
	all, err := sharedByIDs(context.Background(), w.a.db, scopeFor(statusRejected, "spam.example"), []string{"x"})
	require.NoError(t, err)
	assert.Empty(t, all)
}

func TestLocalUserCannotBeShared(t *testing.T) {
	w := newWorld(t)
	_, err := w.a.mod("POST /share", map[string]any{"userId": local.ID, "category": "spam", "note": "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "このサーバーの利用者")
	assert.False(t, userView(t, w.a, local.ID).Remote)
}

func TestManyRecordsStayUnderBodyLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	w := newWorld(t)
	w.approveAB(t)
	ctx := context.Background()
	// 最大の note で 3,000 件。JSON のエスケープで膨らむ文字も混ぜる。
	note := strings.Repeat("<&>", maxNoteRunes/3) + "xx"
	require.Equal(t, maxNoteRunes, len([]rune(note)))
	for i := range 3000 {
		_, err := upsertShared(ctx, w.a.db, shareInput{
			URI: fmt.Sprintf("https://spam.example/users/u%d", i), Username: fmt.Sprintf("u%d", i),
			Host: "spam.example", Category: "spam", Note: note,
		}, 180*24*time.Hour)
		require.NoError(t, err)
	}
	// 承認のときの知らせと同期は数えない (数通だけ)。
	w.nw.maxInFlight = 0
	w.nw.sync()
	assert.Equal(t, 3000, receivedCount(t, w.b.db, "a.example"))
	assert.LessOrEqual(t, w.nw.maxBody, 64<<10, "largest body %d", w.nw.maxBody)
	// 連鎖は 1 通ごとに間を空ける (取りに行くのは b)。
	steps := 0
	for _, e := range w.b.h.Enqueues() {
		if e.Name == jobStep {
			steps++
			assert.Equal(t, stepDelay, e.Options.Delay)
		}
	}
	assert.Greater(t, steps, 100)
	t.Logf("messages=%d maxBody=%d", w.nw.messages, w.nw.maxBody)
	// 1 つの相手へは 1 通ずつ。受け口の上限 (毎秒 6 / バースト 60) に当てない。
	assert.Equal(t, 1, w.nw.maxInFlight)

	// 2 回目は変わったものが無いので、index だけで済む。
	before := w.nw.messages
	w.nw.sync()
	assert.Equal(t, 3000, receivedCount(t, w.b.db, "a.example"))
	// 承認した相手は 1 つずつ (a→b, b→a)。a は 3,000 件で index が 10 ページ、
	// 続けて賛同と投稿の一覧が 1 ページずつ。
	assert.LessOrEqual(t, w.nw.messages-before, 16)

	// 途中のページで消えたものも消える。
	_, err := w.a.db.Exec(`DELETE FROM shared WHERE username IN ('u10', 'u2999')`)
	require.NoError(t, err)
	w.nw.sync()
	assert.Equal(t, 2998, receivedCount(t, w.b.db, "a.example"))
}

func TestPeerRejectsBadPayload(t *testing.T) {
	w := newWorld(t)
	for _, p := range []any{
		map[string]any{"op": "nope"},
		map[string]any{"op": opIndex, "after": "../x"},
		map[string]any{"op": opFetch},
		map[string]any{"op": opFetch, "ids": []string{"a b"}},
	} {
		_, err := w.a.h.DeliverPeer("b.example", p)
		require.ErrorIs(t, err, plugin.ErrBadPeerPayload, "%v", p)
	}
}

func TestInvalidRepliesAreIgnored(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	ctx := context.Background()
	ok := Subject{ID: "s1", Version: 1, URI: "https://spam.example/users/bob", Username: "bob", Host: "spam.example",
		Category: "spam", Note: "x", CreatedAt: now(), UpdatedAt: now(), ExpiresAt: now().Add(time.Hour)}
	bad := []func(*Subject){
		func(s *Subject) { s.Host = "a.example" }, // 送り手自身の利用者
		func(s *Subject) { s.Category = "nope" },
		func(s *Subject) { s.Note = strings.Repeat("x", maxNoteRunes+1) },
		func(s *Subject) { s.URI = "javascript:alert(1)" },
		func(s *Subject) { s.Version = 0 },
		func(s *Subject) { s.ID = "../x" },
		func(s *Subject) { s.Username = "a b" },
	}
	for i, f := range bad {
		s := ok
		s.ID = fmt.Sprintf("bad%d", i)
		f(&s)
		require.NoError(t, w.b.h.DeliverPeerReply("a.example", "x", fetchReply{Op: opFetch, Subjects: []Subject{s}}))
	}
	assert.Zero(t, receivedCount(t, w.b.db, "a.example"))
	require.NoError(t, w.b.h.DeliverPeerReply("a.example", "x", fetchReply{Op: opFetch, Subjects: []Subject{ok}}))
	assert.Equal(t, 1, receivedCount(t, w.b.db, "a.example"))

	// 形の崩れた index は、範囲の中で一覧に無いものも消さない。
	s3 := ok
	s3.ID = "s3"
	require.NoError(t, storeReceived(ctx, w.b.db, "a.example", s3))
	require.NoError(t, w.b.h.DeliverPeerReply("a.example", "x", indexReply{Op: opIndex, Next: "s3",
		Entries: []indexEntry{{ID: "s2", Version: 1, ExpiresAt: now().Add(time.Hour)}}}))
	assert.Equal(t, 2, receivedCount(t, w.b.db, "a.example"))
	_, err := w.b.db.Exec(`DELETE FROM received WHERE id = 's3'`)
	require.NoError(t, err)

	// 範囲の外の id を持つ index は、何も消さない。
	for _, r := range []indexReply{
		{Op: opIndex, After: "s2", Entries: []indexEntry{{ID: "s1", Version: 1, ExpiresAt: now().Add(time.Hour)}}},
		{Op: opIndex, Next: "s0", Entries: []indexEntry{{ID: "s1", Version: 1, ExpiresAt: now().Add(time.Hour)}}},
		{Op: opIndex, Entries: []indexEntry{{ID: "s2", Version: 1}, {ID: "s1", Version: 1}}},
	} {
		require.NoError(t, w.b.h.DeliverPeerReply("a.example", "x", r))
	}
	assert.Equal(t, 1, receivedCount(t, w.b.db, "a.example"))

	// 古い版の応答が後から届いても、新しい版を戻さない。
	newer := ok
	newer.Version, newer.Note = 3, "newer"
	require.NoError(t, storeReceived(ctx, w.b.db, "a.example", newer))
	require.NoError(t, w.b.h.DeliverPeerReply("a.example", "x", fetchReply{Op: opFetch, Subjects: []Subject{ok}}))
	var got string
	require.NoError(t, w.b.db.QueryRow(`SELECT note FROM received WHERE id = 's1'`).Scan(&got))
	assert.Equal(t, "newer", got)
}

func TestDuplicateRepliesAreHarmless(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	w.share(t, w.a, bob.ID, "spam")
	w.nw.pump()
	// 同じ交換の応答がもう一度届いても、件数は変わらない。
	for _, s := range w.b.h.PeerSends() {
		if s.Host != "a.example" {
			continue
		}
		var p any
		require.NoError(t, json.Unmarshal(s.Payload, &p))
		reply, err := w.a.h.DeliverPeer("b.example", p)
		require.NoError(t, err)
		if reply != nil {
			raw, _ := json.Marshal(reply)
			require.NoError(t, w.b.h.DeliverPeerReply("a.example", s.ID, json.RawMessage(raw)))
		}
	}
	assert.Equal(t, 1, receivedCount(t, w.b.db, "a.example"))
}

func TestPermissions(t *testing.T) {
	w := newWorld(t)
	for _, key := range []string{"POST /user", "POST /share", "POST /stop", "POST /renew", "POST /endorse", "POST /unendorse", "POST /endorsement/renew", "POST /post", "POST /unpost", "POST /admin/state", "POST /admin/received", "POST /admin/peer-info"} {
		_, err := w.a.call(key, plugintestRequest("u1", false, false))
		assert.Equal(t, 403, statusOf(t, err), key)
	}
	for _, key := range []string{"POST /admin/settings", "POST /admin/peer"} {
		_, err := w.a.call(key, plugintestRequest("mod1", true, false))
		assert.Equal(t, 403, statusOf(t, err), key)
	}
}
