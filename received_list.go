package modshare

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/elythia-network/elythia/plugin"
)

/*
 * 管理ページの「他のサーバーから届いた記録」の一覧 (Elythia-Network/elythia#4474)。
 *
 * 届いた記録は、今まで対象のユーザーのモデレーション画面でしか見られなかった。
 * 一覧は読むだけで、賛同ややりとりは、行を開いたときに出すユーザーの欄
 * (UserPanel) から行う。出す範囲は receivedFor と同じで、承認した相手の、
 * 期限内のものだけ。
 */

const (
	receivedPageDefault = 30
	receivedPageMax     = 100
)

// receivedCursor is the position after which the next page starts. 並びは
// updated_at の新しい順で、同じ時刻は origin と id の逆順で決める。
type receivedCursor struct {
	UpdatedAt time.Time `json:"updatedAt"`
	Origin    string    `json:"origin"`
	ID        string    `json:"id"`
}

type receivedListBody struct {
	// Origin limits the list to one server.
	Origin string `json:"origin"`
	// Account limits the list to one account, as "@user@host" or "user@host".
	Account string `json:"account"`
	// Unendorsed keeps the remote accounts this server neither shares a
	// record about nor endorses (the accounts it could still endorse).
	Unendorsed bool            `json:"unendorsed"`
	Until      *receivedCursor `json:"until"`
	Limit      int             `json:"limit"`
}

// receivedItem is one row of the list.
type receivedItem struct {
	Received
	// Shared and Endorsed tell whether this server shares a record about, or
	// endorses, the account of the row (共有が賛同を兼ねる)。
	//
	// 共有は期限が切れていても数える。routeUser の CanEndorse と同じで、自分の
	// 記録があるアカウントには、期限が切れていても賛同できない (更新して共有する)。
	// 賛同は、期限の切れたものを数えない (UserPanel は期限を延ばす操作を出す)。
	Shared   bool  `json:"shared"`
	Endorsed bool  `json:"endorsed"`
	Tally    Tally `json:"tally"`
}

type receivedListResponse struct {
	Items []receivedItem `json:"items"`
	// Next is the cursor of the following page, or null at the end.
	Next *receivedCursor `json:"next"`
}

// receivedFilter is a validated receivedListBody.
type receivedFilter struct {
	// self is this server's host. unendorsed のときだけ使い、ローカルの利用者の
	// 記録を外す (ローカルの利用者は共有も賛同もできない)。
	self       string
	origin     string
	host       string
	username   string
	unendorsed bool
	until      *receivedCursor
	limit      int
}

// parseAccount reads "@user@host" or "user@host".
func parseAccount(s string) (host, username string, ok bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "@")
	username, host, found := strings.Cut(s, "@")
	if !found || !usernamePattern.MatchString(username) {
		return "", "", false
	}
	host, ok = normalizeHost(host)
	return host, username, ok
}

func (b receivedListBody) filter() (receivedFilter, error) {
	f := receivedFilter{unendorsed: b.Unendorsed, until: b.Until, limit: b.Limit}
	if b.Origin != "" {
		h, ok := normalizeHost(b.Origin)
		if !ok {
			return f, badRequest("サーバー名の形が正しくありません")
		}
		f.origin = h
	}
	if strings.TrimSpace(b.Account) != "" {
		h, u, ok := parseAccount(b.Account)
		if !ok {
			return f, badRequest("アカウントは @ユーザー名@ホスト の形で書いてください")
		}
		f.host, f.username = h, u
	}
	if f.until != nil && (f.until.UpdatedAt.IsZero() || f.until.Origin == "" || !validID(f.until.ID)) {
		return f, badRequest("続きの位置が正しくありません")
	}
	switch {
	case f.limit <= 0:
		f.limit = receivedPageDefault
	case f.limit > receivedPageMax:
		f.limit = receivedPageMax
	}
	return f, nil
}

// listReceived returns one page of live records from approved peers, newest
// first, and the cursor of the next page.
func listReceived(ctx context.Context, db *sql.DB, f receivedFilter) ([]receivedItem, *receivedCursor, error) {
	var (
		untilAt     any
		untilOrigin string
		untilID     string
	)
	if f.until != nil {
		untilAt, untilOrigin, untilID = f.until.UpdatedAt, f.until.Origin, f.until.ID
	}
	// 1 件多く読み、続きがあるかを知る。
	rows, err := db.QueryContext(ctx, `
SELECT r.id, r.version, r.uri, r.username, r.host, r.category, r.note, r.created_at, r.updated_at, r.expires_at, r.origin, r.received_at,
	EXISTS (SELECT 1 FROM shared s WHERE s.host = r.host AND lower(s.username) = lower(r.username)),
	EXISTS (SELECT 1 FROM endorsed e WHERE e.host = r.host AND lower(e.username) = lower(r.username) AND e.expires_at > $1)
FROM received r JOIN peers p ON p.host = r.origin AND p.status = 'approved'
WHERE r.expires_at > $1
	AND ($2 = '' OR r.origin = $2)
	AND ($3 = '' OR (r.host = $3 AND lower(r.username) = lower($4)))
	AND (NOT $5
		OR (r.host <> $10
			AND NOT EXISTS (SELECT 1 FROM shared s WHERE s.host = r.host AND lower(s.username) = lower(r.username))
			AND NOT EXISTS (SELECT 1 FROM endorsed e WHERE e.host = r.host AND lower(e.username) = lower(r.username) AND e.expires_at > $1)))
	AND ($6::timestamptz IS NULL OR (r.updated_at, r.origin, r.id) < ($6::timestamptz, $7, $8))
ORDER BY r.updated_at DESC, r.origin DESC, r.id DESC
LIMIT $9`,
		now(), f.origin, f.host, f.username, f.unendorsed, untilAt, untilOrigin, untilID, f.limit+1, f.self)
	if err != nil {
		return nil, nil, fmt.Errorf("list received: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	items := []receivedItem{}
	for rows.Next() {
		var it receivedItem
		if err := rows.Scan(&it.ID, &it.Version, &it.URI, &it.Username, &it.Host, &it.Category, &it.Note,
			&it.CreatedAt, &it.UpdatedAt, &it.ExpiresAt, &it.Origin, &it.ReceivedAt, &it.Shared, &it.Endorsed); err != nil {
			return nil, nil, err
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var next *receivedCursor
	if len(items) > f.limit {
		items = items[:f.limit]
		last := items[len(items)-1]
		next = &receivedCursor{UpdatedAt: last.UpdatedAt, Origin: last.Origin, ID: last.ID}
	}
	// 「承認済み N 中 M」はアカウントごとに数える。同じアカウントの行は 1 回だけ数える。
	tallies := map[string]Tally{}
	for i := range items {
		key := items[i].Host + "\x00" + strings.ToLower(items[i].Username)
		t, ok := tallies[key]
		if !ok {
			if t, err = tallyFor(ctx, db, items[i].Host, items[i].Username); err != nil {
				return nil, nil, err
			}
			tallies[key] = t
		}
		items[i].Tally = t
	}
	return items, next, nil
}

func (rt *router) routeReceived(req plugin.Request) (any, error) {
	var body receivedListBody
	if err := req.Bind(&body); err != nil {
		return nil, badRequest("要求の形が正しくありません")
	}
	f, err := body.filter()
	if err != nil {
		return nil, err
	}
	// 自ホストが取れないときは、賛同していないものの絞り込みだけを失敗させる。
	// 空のまま続けると、賛同できないローカルの利用者の行が混ざり、絞り込みの意味が
	// 変わってしまう。取れた後はキャッシュされる。
	if f.unendorsed {
		if f.self, err = rt.selfHost(req.Context()); err != nil {
			return nil, err
		}
	}
	items, next, err := listReceived(req.Context(), rt.pctx.Storage().DB(), f)
	if err != nil {
		return nil, err
	}
	return &receivedListResponse{Items: items, Next: next}, nil
}
