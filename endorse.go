package modshare

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/elythia-network/elythia/plugin"
)

/*
 * 賛同 (#4430)。
 *
 * 「このサーバーも、このアカウントに同じ問題を見ている」を、各サーバーが自分の
 * 分だけ発信する。発信元の記録に載せて配らないのは、発信元が賛同を捏造でき、
 * 都合の悪い賛同を落とせるため (#2916 の決定 a)。from は署名で確定するので、
 * 受け側が数える賛同は偽造できない。
 *
 * 単位はアカウント (host + username)。記録には付けない (記録は停止で消える)。
 * 本文は持たず、書き手はサーバー名だけ。
 *
 * 配り方は記録と同じ pull。記録の index を読み終えたら、同じ連鎖の続きで
 * 賛同の一覧をページで読む。1 件は自己完結しているので fetch は無い。
 */

const opEndorsements = "endorsements"

// endorsePageSize is the number of endorsements in one reply. 1 件は id と
// ホスト (ポート付きで最大 259 文字) と名前 (最大 128 文字) と時刻で 500
// バイトに収まるので、100 件で 50 KiB 弱。
const endorsePageSize = 100

// maxEndorsementsPerOrigin caps the endorsements kept from one peer.
var maxEndorsementsPerOrigin = 20000

// endorsementEntry is one endorsement on the wire.
type endorsementEntry struct {
	ID        string    `json:"id"`
	Host      string    `json:"host"`
	Username  string    `json:"username"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// endorsementsReply answers an endorsements request. 範囲の扱いは indexReply と
// 同じ ((After, Next] で一覧に無いものを消す)。
type endorsementsReply struct {
	Op      string             `json:"op"`
	After   string             `json:"after"`
	Next    string             `json:"next"`
	Entries []endorsementEntry `json:"entries"`
	chain
}

// Endorsement is this server's endorsement, as shown to moderators.
type Endorsement struct {
	ID        string    `json:"id"`
	Host      string    `json:"host"`
	Username  string    `json:"username"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// ---- store ----

const endorsedColumns = `id, host, username, created_at, updated_at, expires_at`

func scanEndorsement(sc interface{ Scan(...any) error }) (Endorsement, error) {
	var e Endorsement
	err := sc.Scan(&e.ID, &e.Host, &e.Username, &e.CreatedAt, &e.UpdatedAt, &e.ExpiresAt)
	return e, err
}

// upsertEndorsed endorses one account, or renews the endorsement.
// errSharing is returned when this server shares a record about the account.
var errSharing = errors.New("this server shares a record about the account")

// upsertEndorsed endorses one account, or renews the endorsement. 同じ
// アカウントの記録を共有していれば errSharing (共有が賛同を兼ねる。共有と
// 同時に来ても両方が残らないよう、同じ文で確かめる)。
func upsertEndorsed(ctx context.Context, db *sql.DB, host, username string, ttl time.Duration) (Endorsement, error) {
	t := now()
	e, err := scanEndorsement(db.QueryRowContext(ctx, `
INSERT INTO endorsed (id, host, username, created_at, updated_at, expires_at)
SELECT $1, $2, $3, $4, $4, $5
WHERE NOT EXISTS (SELECT 1 FROM shared WHERE host = $2 AND lower(username) = lower($3))
ON CONFLICT (host, lower(username)) DO UPDATE SET
	username = EXCLUDED.username, updated_at = EXCLUDED.updated_at, expires_at = EXCLUDED.expires_at
RETURNING `+endorsedColumns, newID(), host, username, t, t.Add(ttl)))
	if errors.Is(err, sql.ErrNoRows) {
		return Endorsement{}, errSharing
	}
	if err != nil {
		return Endorsement{}, fmt.Errorf("upsert endorsed: %w", err)
	}
	return e, nil
}

func renewEndorsed(ctx context.Context, db *sql.DB, id string, ttl time.Duration) (*Endorsement, error) {
	t := now()
	e, err := scanEndorsement(db.QueryRowContext(ctx, `
UPDATE endorsed SET updated_at = $2, expires_at = $3 WHERE id = $1 RETURNING `+endorsedColumns, id, t, t.Add(ttl)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("renew endorsed: %w", err)
	}
	return &e, nil
}

func deleteEndorsed(ctx context.Context, db *sql.DB, id string) (*Endorsement, error) {
	e, err := scanEndorsement(db.QueryRowContext(ctx, `DELETE FROM endorsed WHERE id = $1 RETURNING `+endorsedColumns, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("delete endorsed: %w", err)
	}
	return &e, nil
}

// deleteEndorsedFor drops this server's endorsement of an account (共有を
// 始めたとき。共有が賛同を兼ねる)。消したかを返す。
func deleteEndorsedFor(ctx context.Context, db *sql.DB, host, username string) (bool, error) {
	res, err := db.ExecContext(ctx, `DELETE FROM endorsed WHERE host = $1 AND lower(username) = lower($2)`, host, username)
	if err != nil {
		return false, fmt.Errorf("delete endorsed for: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func endorsedFor(ctx context.Context, db *sql.DB, host, username string) (*Endorsement, error) {
	e, err := scanEndorsement(db.QueryRowContext(ctx, `
SELECT `+endorsedColumns+` FROM endorsed WHERE host = $1 AND lower(username) = lower($2)`, host, username))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("endorsed for: %w", err)
	}
	return &e, nil
}

func listEndorsed(ctx context.Context, db *sql.DB) ([]Endorsement, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+endorsedColumns+` FROM endorsed ORDER BY expires_at`)
	if err != nil {
		return nil, fmt.Errorf("list endorsed: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	out := []Endorsement{}
	for rows.Next() {
		e, err := scanEndorsement(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// endorsedPage returns up to limit live endorsements after `after` that the
// scope allows, and whether more follow. 範囲は記録と同じ (scopeFor)。
func endorsedPage(ctx context.Context, db *sql.DB, sc scope, after string, limit int) ([]endorsementEntry, bool, error) {
	if sc.none {
		return []endorsementEntry{}, false, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT id, host, username, expires_at FROM endorsed
WHERE id > $1 AND expires_at > $2 AND ($3 OR host = $4)
ORDER BY id LIMIT $5`, after, now(), sc.all, sc.host, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("endorsed page: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	out := []endorsementEntry{}
	for rows.Next() {
		var e endorsementEntry
		if err := rows.Scan(&e.ID, &e.Host, &e.Username, &e.ExpiresAt); err != nil {
			return nil, false, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// pruneEndorsements deletes the endorsements from origin in (after, next]
// that the list no longer has.
func pruneEndorsements(ctx context.Context, db *sql.DB, origin, after, next string, keep []string) error {
	_, err := db.ExecContext(ctx, `
DELETE FROM endorsements
WHERE origin = $1 AND id > $2 AND ($3 = '' OR id <= $3) AND NOT (id = ANY($4))`, origin, after, next, keep)
	if err != nil {
		return fmt.Errorf("prune endorsements: %w", err)
	}
	return nil
}

// storeEndorsement saves an endorsement from origin. 記録と同じく、その時点で
// origin を承認しているときだけ、件数の上限の内で保存する。
func storeEndorsement(ctx context.Context, db *sql.DB, origin string, e endorsementEntry) error {
	_, err := db.ExecContext(ctx, `
INSERT INTO endorsements (origin, id, host, username, expires_at, received_at)
SELECT $1, $2, $3, $4, $5, $6
WHERE EXISTS (SELECT 1 FROM peers WHERE host = $1 AND status = 'approved' FOR SHARE)
  AND ((SELECT count(*) FROM endorsements WHERE origin = $1) < $7
       OR EXISTS (SELECT 1 FROM endorsements WHERE origin = $1 AND id = $2))
ON CONFLICT (origin, id) DO UPDATE SET
	host = EXCLUDED.host, username = EXCLUDED.username, expires_at = EXCLUDED.expires_at`,
		origin, e.ID, e.Host, e.Username, e.ExpiresAt, now(), maxEndorsementsPerOrigin)
	if err != nil {
		return fmt.Errorf("store endorsement: %w", err)
	}
	return nil
}

// Reporter is one approved server that reports an account: by sharing a
// record, by endorsing it, or both.
type Reporter struct {
	Host     string `json:"host"`
	Record   bool   `json:"record"`
	Endorsed bool   `json:"endorsed"`
}

// Tally is "M of the N approved servers report this account".
//
// このサーバー自身は数えない (別に出す)。分母を承認した相手の数にするのは、
// サーバーは誰でも立てられるので、承認していないものまで数えると、数を
// 水増しできるため (#2916 の決定 a)。
type Tally struct {
	Approved  int        `json:"approved"`
	Reporting int        `json:"reporting"`
	Reporters []Reporter `json:"reporters"`
}

func tallyFor(ctx context.Context, db *sql.DB, host, username string) (Tally, error) {
	t := Tally{Reporters: []Reporter{}}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM peers WHERE status = 'approved'`).Scan(&t.Approved); err != nil {
		return t, fmt.Errorf("count approved: %w", err)
	}
	rows, err := db.QueryContext(ctx, `
SELECT p.host,
	EXISTS (SELECT 1 FROM received r WHERE r.origin = p.host AND r.host = $1 AND lower(r.username) = lower($2) AND r.expires_at > $3),
	EXISTS (SELECT 1 FROM endorsements e WHERE e.origin = p.host AND e.host = $1 AND lower(e.username) = lower($2) AND e.expires_at > $3)
FROM peers p WHERE p.status = 'approved' ORDER BY p.host`, host, username, now())
	if err != nil {
		return t, fmt.Errorf("tally: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	for rows.Next() {
		var r Reporter
		if err := rows.Scan(&r.Host, &r.Record, &r.Endorsed); err != nil {
			return t, err
		}
		if r.Record || r.Endorsed {
			t.Reporters = append(t.Reporters, r)
		}
	}
	t.Reporting = len(t.Reporters)
	return t, rows.Err()
}

// ---- peer ----

func (s *service) handleEndorsements(ctx context.Context, status, from string, req request) (any, error) {
	if req.After != "" && !validID(req.After) {
		return nil, badPayload("after")
	}
	entries, more, err := endorsedPage(ctx, s.pctx.Storage().DB(), scopeFor(status, from), req.After, endorsePageSize)
	if err != nil {
		return nil, err
	}
	r := endorsementsReply{Op: opEndorsements, After: req.After, Entries: entries, chain: req.chain}
	if more {
		r.Next = entries[len(entries)-1].ID
	}
	return r, nil
}

// checkEndorsements validates the shape of an endorsements reply, like
// checkIndex, and each entry.
func checkEndorsements(r endorsementsReply, origin string) error {
	if r.After != "" && !validID(r.After) {
		return fmt.Errorf("after")
	}
	if r.Next != "" && !validID(r.Next) {
		return fmt.Errorf("next")
	}
	if len(r.Entries) > endorsePageSize {
		return fmt.Errorf("too many entries")
	}
	prev := r.After
	for _, e := range r.Entries {
		if !validID(e.ID) || e.ID <= prev || (r.Next != "" && e.ID > r.Next) {
			return fmt.Errorf("entry %q", e.ID)
		}
		h, ok := normalizeHost(e.Host)
		// 送り手自身の利用者への賛同は対象外 (記録と同じ)。
		if !ok || h != e.Host || h == origin || !usernamePattern.MatchString(e.Username) || e.ExpiresAt.IsZero() {
			return fmt.Errorf("entry %q", e.ID)
		}
		prev = e.ID
	}
	if r.Next != "" && (len(r.Entries) == 0 || r.Entries[len(r.Entries)-1].ID != r.Next) {
		return fmt.Errorf("next does not end the page")
	}
	return nil
}

func (s *service) applyEndorsements(ctx context.Context, from string, r endorsementsReply) error {
	db := s.pctx.Storage().DB()
	// 今の連鎖への応答でなければ使わない (applyIndex と同じ理由)。
	if gen, err := currentGen(ctx, db, from); err != nil {
		return err
	} else if gen == 0 || gen != r.Gen {
		return nil
	}
	if err := checkEndorsements(r, from); err != nil {
		s.pctx.Logger().Warn("modshare: invalid endorsements", "from", from, "error", err)
		return stopSync(ctx, db, from, r.chain)
	}
	ids := make([]string, 0, len(r.Entries))
	for _, e := range r.Entries {
		ids = append(ids, e.ID)
	}
	if err := pruneEndorsements(ctx, db, from, r.After, r.Next, ids); err != nil {
		return err
	}
	t := now()
	limit := t.Add(maxTTLDays * 24 * time.Hour)
	for _, e := range r.Entries {
		if !e.ExpiresAt.After(t) {
			continue
		}
		if e.ExpiresAt.After(limit) {
			e.ExpiresAt = limit
		}
		if err := storeEndorsement(ctx, db, from, e); err != nil {
			return err
		}
	}
	if r.Next != "" {
		return s.step(ctx, from, r.chain, request{Op: opEndorsements, After: r.Next})
	}
	// 賛同を読み終えたら、同じ連鎖の続きで投稿の一覧を読む (#4429)。
	return s.step(ctx, from, r.chain, request{Op: opPosts})
}

func (s *service) onEndorsementsReply(ctx context.Context, from string, reply json.RawMessage) error {
	var r endorsementsReply
	if err := json.Unmarshal(reply, &r); err != nil {
		s.pctx.Logger().Warn("modshare: unreadable endorsements", "from", from, "error", err)
		return nil
	}
	return s.applyEndorsements(ctx, from, r)
}

// ---- routes ----

func (rt *router) routeEndorse(req plugin.Request) (any, error) {
	ctx := req.Context()
	var body userBody
	if err := req.Bind(&body); err != nil || body.UserID == "" {
		return nil, badRequest("userId がありません")
	}
	a, err := rt.lookupUser(ctx, req.UserID(), body.UserID)
	if err != nil {
		return nil, err
	}
	if a.Host == nil {
		return nil, badRequest("このサーバーの利用者には賛同できません")
	}
	host, ok := normalizeHost(*a.Host)
	if !ok || !usernamePattern.MatchString(a.Username) {
		return nil, badRequest("この利用者には賛同できません")
	}
	db := rt.pctx.Storage().DB()
	if own, err := sharedFor(ctx, db, host, a.Username); err != nil {
		return nil, err
	} else if own != nil {
		return nil, badRequest("このサーバーが記録を共有しているアカウントです (共有が賛同を兼ねます)")
	}
	// 新しく賛同するのは、他のサーバーから記録が届いているアカウントだけ。
	// 本文の無い賛同だけで、承認した相手の数え (M) を増やさないため。既に
	// 賛同しているなら、期限を延ばすのは記録が消えた後でもよい。
	if cur, err := endorsedFor(ctx, db, host, a.Username); err != nil {
		return nil, err
	} else if cur == nil {
		recs, err := receivedFor(ctx, db, host, a.Username)
		if err != nil {
			return nil, err
		}
		if len(recs) == 0 {
			return nil, badRequest("他のサーバーから記録が届いているアカウントにだけ賛同できます")
		}
	}
	settings, err := loadSettings(ctx, db)
	if err != nil {
		return nil, err
	}
	e, err := upsertEndorsed(ctx, db, host, a.Username, settings.ttl())
	if errors.Is(err, errSharing) {
		return nil, badRequest("このサーバーが記録を共有しているアカウントです (共有が賛同を兼ねます)")
	}
	if err != nil {
		return nil, err
	}
	rt.notify(ctx, host)
	return e, nil
}

func (rt *router) routeUnendorse(req plugin.Request) (any, error) {
	ctx := req.Context()
	var body idBody
	if err := req.Bind(&body); err != nil || !validID(body.ID) {
		return nil, badRequest("id がありません")
	}
	e, err := deleteEndorsed(ctx, rt.pctx.Storage().DB(), body.ID)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, plugin.ErrNotFound("賛同が見つかりません")
	}
	rt.notify(ctx, e.Host)
	return map[string]any{}, nil
}

func (rt *router) routeRenewEndorsement(req plugin.Request) (any, error) {
	ctx := req.Context()
	var body idBody
	if err := req.Bind(&body); err != nil || !validID(body.ID) {
		return nil, badRequest("id がありません")
	}
	db := rt.pctx.Storage().DB()
	settings, err := loadSettings(ctx, db)
	if err != nil {
		return nil, err
	}
	e, err := renewEndorsed(ctx, db, body.ID, settings.ttl())
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, plugin.ErrNotFound("賛同が見つかりません")
	}
	rt.notify(ctx, e.Host)
	return e, nil
}
