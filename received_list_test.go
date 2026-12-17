package modshare

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func receivedList(t *testing.T, n *node, body map[string]any) receivedListResponse {
	t.Helper()
	return decode[receivedListResponse](t, n.mustMod("POST /admin/received", body))
}

func receivedNotes(items []receivedItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Note)
	}
	return out
}

// TestReceivedList checks the list of records from other servers on the
// admin page (Elythia-Network/elythia#4474): newest first, the filters, the
// pages and the tally of each account.
func TestReceivedList(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	setClock(t, base)
	w.share(t, w.a, bob.ID, "bob の記録")
	setClock(t, base.Add(time.Hour))
	w.share(t, w.a, carol.ID, "carol の記録")
	w.nw.pump()

	all := receivedList(t, w.b, map[string]any{})
	assert.Equal(t, []string{"carol の記録", "bob の記録"}, receivedNotes(all.Items), "newest first")
	assert.Nil(t, all.Next)
	for _, it := range all.Items {
		assert.Equal(t, "a.example", it.Origin)
		assert.Equal(t, 1, it.Tally.Approved)
		assert.Equal(t, 1, it.Tally.Reporting, "a.example reports %s", it.Username)
		assert.False(t, it.Shared)
		assert.False(t, it.Endorsed)
	}

	// 絞り込み: サーバー、アカウント (@ の有無と大文字小文字を問わない)
	assert.Len(t, receivedList(t, w.b, map[string]any{"origin": "A.example"}).Items, 2)
	assert.Empty(t, receivedList(t, w.b, map[string]any{"origin": "spam.example"}).Items)
	byAccount := receivedList(t, w.b, map[string]any{"account": "@BOB@spam.example"})
	assert.Equal(t, []string{"bob の記録"}, receivedNotes(byAccount.Items))
	assert.Equal(t, []string{"bob の記録"}, receivedNotes(receivedList(t, w.b, map[string]any{"account": "bob@spam.example"}).Items))

	// ページ: 1 件ずつ読むと、続きの位置で次の行へ進み、最後は null
	p1 := receivedList(t, w.b, map[string]any{"limit": 1})
	require.Equal(t, []string{"carol の記録"}, receivedNotes(p1.Items))
	require.NotNil(t, p1.Next)
	p2 := receivedList(t, w.b, map[string]any{"limit": 1, "until": p1.Next})
	require.Equal(t, []string{"bob の記録"}, receivedNotes(p2.Items))
	assert.Nil(t, p2.Next, "the last page has no next cursor")
	// 最後の行の位置から読むと、何も無い
	past := receivedList(t, w.b, map[string]any{"limit": 1, "until": map[string]any{"updatedAt": p2.Items[0].UpdatedAt, "origin": p2.Items[0].Origin, "id": p2.Items[0].ID}})
	assert.Empty(t, past.Items)
	assert.Nil(t, past.Next)

	// まだ賛同していないもの: b が bob に賛同すると、bob の行が外れる。
	// b が carol について自分の記録を共有すると、共有が賛同を兼ねるので carol も外れる。
	w.b.mustMod("POST /endorse", map[string]any{"userId": bob.ID})
	listed := receivedList(t, w.b, map[string]any{})
	require.Len(t, listed.Items, 2)
	assert.True(t, listed.Items[1].Endorsed, "bob is endorsed by b")
	assert.Equal(t, []string{"carol の記録"}, receivedNotes(receivedList(t, w.b, map[string]any{"unendorsed": true}).Items))
	w.share(t, w.b, carol.ID, "b の carol の記録")
	assert.True(t, receivedList(t, w.b, map[string]any{}).Items[0].Shared)
	assert.Empty(t, receivedList(t, w.b, map[string]any{"unendorsed": true}).Items)
}

// TestReceivedListHidesWithdrawnAndExpired checks that the list shows only
// what receivedFor shows: records from approved peers within their expiry.
func TestReceivedListHidesWithdrawnAndExpired(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	setClock(t, base)
	w.share(t, w.a, bob.ID, "spam")
	w.nw.pump()
	require.Len(t, receivedList(t, w.b, map[string]any{}).Items, 1)

	// 期限を過ぎたものは出ない (消す前でも)
	setClock(t, base.Add(10000*24*time.Hour))
	assert.Empty(t, receivedList(t, w.b, map[string]any{}).Items)
	setClock(t, base)

	// 承認を外した相手のものは出ない。承認を外すと行も消えるので、行を消さずに
	// 承認だけを外した状態でも出ないことを確かめる (receivedFor と同じ)。
	_, err := w.b.db.Exec(`UPDATE peers SET status = 'pending' WHERE host = 'a.example'`)
	require.NoError(t, err)
	assert.Empty(t, receivedList(t, w.b, map[string]any{}).Items)
	w.b.mustAdmin("POST /admin/peer", map[string]any{"host": "a.example", "status": statusPending})
	assert.Empty(t, receivedList(t, w.b, map[string]any{}).Items)
}

func TestReceivedListValidation(t *testing.T) {
	w := newWorld(t)
	for _, body := range []map[string]any{
		{"origin": "not a host"},
		{"account": "bob"},
		{"account": "@bob@"},
		{"account": "b o b@spam.example"},
		{"until": map[string]any{"updatedAt": "2026-12-01T00:00:00Z", "origin": "a.example", "id": ""}},
		{"until": map[string]any{"origin": "a.example", "id": "x"}},
		{"until": map[string]any{"updatedAt": "2026-12-01T00:00:00Z", "origin": "", "id": "x"}},
	} {
		_, err := w.b.mod("POST /admin/received", body)
		assert.Equal(t, 400, statusOf(t, err), "%v", body)
	}
	// 上限を超える limit は上限に丸める (落とさない)
	_, err := w.b.mod("POST /admin/received", map[string]any{"limit": 100000})
	assert.NoError(t, err)
}

func TestParseAccount(t *testing.T) {
	for in, want := range map[string][2]string{
		"@bob@spam.example":   {"spam.example", "bob"},
		"bob@Spam.Example.":   {"spam.example", "bob"},
		" @Bob@spam.example ": {"spam.example", "Bob"},
	} {
		h, u, ok := parseAccount(in)
		require.True(t, ok, in)
		assert.Equal(t, want, [2]string{h, u}, in)
	}
	for _, in := range []string{"", "bob", "@bob", "bob@", "bob@@spam.example", "b!b@spam.example"} {
		_, _, ok := parseAccount(in)
		assert.False(t, ok, in)
	}
}

// TestReceivedListTies checks the order and the pages among rows with the
// same updated_at: origin descending, then id descending, with no row skipped
// or repeated across pages.
func TestReceivedListTies(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.approveAB(t)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	setClock(t, at)
	w.share(t, w.a, bob.ID, "a の bob")
	w.share(t, w.a, carol.ID, "a の carol")
	w.nw.pump()
	// 同じ時刻の、別の相手 (spam.example) からの記録
	w.b.mustAdmin("POST /admin/peer", map[string]any{"host": "spam.example", "status": statusApproved})
	require.NoError(t, storeReceived(ctx, w.b.db, "spam.example", Subject{ID: "zz-spam", Version: 1, URI: "https://other.example/users/carol",
		Username: "carol", Host: "other.example", Category: "spam", Note: "spam の carol", CreatedAt: at, UpdatedAt: at, ExpiresAt: at.Add(24 * time.Hour)}))

	all := receivedList(t, w.b, map[string]any{})
	require.Len(t, all.Items, 3)
	assert.Equal(t, "spam.example", all.Items[0].Origin, "origin descending among the same updated_at")
	assert.Greater(t, all.Items[1].ID, all.Items[2].ID, "id descending within an origin")

	var paged []string
	var until any
	for range 5 {
		body := map[string]any{"limit": 1}
		if until != nil {
			body["until"] = until
		}
		p := receivedList(t, w.b, body)
		paged = append(paged, receivedNotes(p.Items)...)
		if p.Next == nil {
			break
		}
		until = p.Next
	}
	assert.Equal(t, receivedNotes(all.Items), paged, "the pages give the same rows in the same order")

	// サーバーでの絞り込みは、もう一方の相手の行を外す
	assert.Equal(t, []string{"spam の carol"}, receivedNotes(receivedList(t, w.b, map[string]any{"origin": "spam.example"}).Items))
	assert.Len(t, receivedList(t, w.b, map[string]any{"origin": "a.example"}).Items, 2)
}

// TestReceivedListUnendorsedSkipsLocalAndExpired checks that "unendorsed"
// lists only the accounts this server could still endorse: not its own users,
// and accounts whose endorsement has expired count as not endorsed.
func TestReceivedListUnendorsedSkipsLocalAndExpired(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.approveAB(t)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	setClock(t, base)
	w.share(t, w.a, bob.ID, "bob")
	w.nw.pump()
	// b のローカルの利用者についての、a からの記録
	require.NoError(t, storeReceived(ctx, w.b.db, "a.example", Subject{ID: "local-1", Version: 1, URI: "https://b.example/users/x",
		Username: "x", Host: "b.example", Category: "spam", Note: "b のローカルの x", CreatedAt: base, UpdatedAt: base, ExpiresAt: base.Add(400 * 24 * time.Hour)}))
	assert.Len(t, receivedList(t, w.b, map[string]any{}).Items, 2)
	assert.Equal(t, []string{"bob"}, receivedNotes(receivedList(t, w.b, map[string]any{"unendorsed": true}).Items))

	// b の賛同は期限が短い。期限が切れると、賛同していないものとして戻る
	w.b.mustAdmin("POST /admin/settings", map[string]any{"settings": map[string]any{"ttlDays": 1}})
	w.b.mustMod("POST /endorse", map[string]any{"userId": bob.ID})
	assert.Empty(t, receivedList(t, w.b, map[string]any{"unendorsed": true}).Items)
	setClock(t, base.Add(2*24*time.Hour))
	listed := receivedList(t, w.b, map[string]any{"account": "@bob@spam.example"})
	require.Len(t, listed.Items, 1)
	assert.False(t, listed.Items[0].Endorsed, "an expired endorsement does not count")
	assert.Equal(t, []string{"bob"}, receivedNotes(receivedList(t, w.b, map[string]any{"unendorsed": true}).Items))

	// 自分の共有は、期限が切れても賛同の対象から外したまま (routeUser の CanEndorse と同じ)
	w.share(t, w.b, bob.ID, "b の bob")
	setClock(t, base.Add(4*24*time.Hour))
	listed = receivedList(t, w.b, map[string]any{"account": "@bob@spam.example"})
	require.Len(t, listed.Items, 1)
	assert.True(t, listed.Items[0].Shared, "an expired share still counts")
	assert.False(t, userView(t, w.b, bob.ID).CanEndorse)
	assert.Empty(t, receivedList(t, w.b, map[string]any{"unendorsed": true}).Items)
}

// TestReceivedListUnendorsedNeedsSelfHost checks that only the unendorsed
// filter fails when the self host cannot be read: without it, this server's
// own users would slip into the list of accounts it could still endorse.
func TestReceivedListUnendorsedNeedsSelfHost(t *testing.T) {
	w := newWorld(t)
	w.approveAB(t)
	w.share(t, w.a, bob.ID, "bob")
	w.nw.pump()
	w.b.api.metaFails = true

	assert.Len(t, receivedList(t, w.b, map[string]any{}).Items, 1)
	_, err := w.b.mod("POST /admin/received", map[string]any{"unendorsed": true})
	require.Error(t, err)
}
