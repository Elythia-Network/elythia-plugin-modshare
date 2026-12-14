package modshare

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/elythia-network/elythia/plugin"
)

/*
 * やりとり (#4429)。
 *
 * 記録ごとのスレッド。投稿は、書いたサーバーが自分の分だけを持ち、受け側が
 * 取りに行く (賛同と同じ)。発信元を経由させないので、発信元が他のサーバーの
 * 反論を書き換えたり落としたりできない。
 *
 * 書けるのは、その記録を持っているサーバー (発信元・承認した相手・アカウントの
 * サーバー) のモデレーター。追記型で直せず、自分の投稿だけを消せる。書き手は
 * サーバー名だけ。
 *
 * 「記録を持っているか」は書き手の側でしか確かめられない (受け側は、書き手が
 * その記録を持っているかを知らない)。受け側が表示するのは、承認した相手の
 * 投稿のうち、自分も持っている記録へのものだけ。
 *
 * 配り方は記録と同じ pull の 2 段。賛同の一覧を読み終えたら、同じ連鎖の続きで
 * 投稿の id の一覧をページで読み、知らない投稿だけを postfetch で取る。投稿は
 * 直せないので、id だけで差分が分かる。
 */

const (
	opPosts     = "posts"
	opPostFetch = "postfetch"
)

// postIndexPageSize is the number of post ids in one posts reply. 投稿は直せ
// ないので、受け側は id の一覧だけで差分が分かり、知らない投稿だけを
// postfetch で取る (毎回本文ごと読み直さない)。id は 64 文字までなので、300 件で
// 25 KiB ほど。
const postIndexPageSize = 300

// maxPostFetchIDs caps the ids in one postfetch request.
const maxPostFetchIDs = postIndexPageSize

// postFetchBudget is the encoded size of the posts one postfetch reply
// carries. 本文は 1,000 文字までで、JSON のエスケープで 1 文字最大 6 バイトに
// なるので、1 件は 7 KiB ほど。残りの id (最大 300 件で 20 KiB) を足しても
// 64 KiB に収まる。
const postFetchBudget = 36 << 10

// maxPostRunes caps the body of one post.
const maxPostRunes = 1000

// maxPostsPerOrigin caps the posts kept from one peer.
var maxPostsPerOrigin = 20000

// postEntry is one post on the wire.
//
// SubjectHost is the host of the account the record is about. 渡す範囲 (承認
// していない相手には、その相手のサーバーのアカウントについての記録への投稿
// だけ) を決めるのに使う。
type postEntry struct {
	// ownRecord is whether the post is on this server's record. wire には出さない。
	ownRecord    bool
	ID           string    `json:"id"`
	RecordOrigin string    `json:"recordOrigin"`
	RecordID     string    `json:"recordId"`
	SubjectHost  string    `json:"subjectHost"`
	Body         string    `json:"body"`
	CreatedAt    time.Time `json:"createdAt"`
	ExpiresAt    time.Time `json:"expiresAt"`
}

// postRef is one line of the posts index.
type postRef struct {
	ID string `json:"id"`
}

// postsReply answers a posts request with post ids. 範囲の扱いは indexReply と
// 同じ。
type postsReply struct {
	Op      string    `json:"op"`
	After   string    `json:"after"`
	Next    string    `json:"next"`
	Entries []postRef `json:"entries"`
	chain
}

// postFetchReply answers a postfetch request, like fetchReply.
type postFetchReply struct {
	Op     string      `json:"op"`
	Posts  []postEntry `json:"posts"`
	Rest   []string    `json:"rest,omitempty"`
	Resume string      `json:"resume,omitempty"`
	chain
}

// Post is one post of a thread, as shown to moderators.
type Post struct {
	ID           string `json:"id"`
	RecordOrigin string `json:"recordOrigin"`
	RecordID     string `json:"recordId"`
	// Author is the server that wrote the post.
	Author    string    `json:"author"`
	Own       bool      `json:"own"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// ---- store ----

// insertPosted saves this server's post unless it already has
// maxPostsPerOrigin posts. 保存したかを返す。
func insertPosted(ctx context.Context, db *sql.DB, p postEntry) (bool, error) {
	res, err := db.ExecContext(ctx, `
INSERT INTO posted (id, record_origin, record_id, subject_host, own_record, body, created_at, expires_at)
SELECT $1, $2, $3, $4, $5, $6, $7, $8
WHERE (SELECT count(*) FROM posted) < $9`, p.ID, p.RecordOrigin, p.RecordID, p.SubjectHost, p.ownRecord, p.Body, p.CreatedAt, p.ExpiresAt, maxPostsPerOrigin)
	if err != nil {
		return false, fmt.Errorf("insert posted: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// deletePosted deletes this server's post and returns the host of the account
// its record is about ("" when there was none).
func deletePosted(ctx context.Context, db *sql.DB, id string) (string, error) {
	var host string
	err := db.QueryRowContext(ctx, `DELETE FROM posted WHERE id = $1 RETURNING subject_host`, id).Scan(&host)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("delete posted: %w", err)
	}
	return host, nil
}

// distributable is the condition on posted (as p) for a post this server
// hands out to a requester. $2 は今の時刻、$3 は承認した相手か、$4 は相手の
// ホスト。
//
// 配るのは、投稿先の記録を今も持っているものだけ (自分の記録なら期限内の
// 共有、他の発信元の記録なら承認している相手から届いた期限内のもの)。停止した
// 記録や、承認を外した相手の記録への投稿を配り続けないため。
//
// 承認した相手には全部、承認していない相手には、その相手のサーバーの
// アカウントについての「自分の記録」への投稿だけを渡す。他の発信元の記録への
// 投稿を渡すと、その発信元が渡さないと決めた相手に、記録の存在を伝えることに
// なるため。拒否した相手には何も渡さない (呼ぶ前に除く)。
const distributable = `p.expires_at > $2 AND ($3 OR (p.own_record AND p.subject_host = $4))
  AND CASE WHEN p.own_record
      THEN EXISTS (SELECT 1 FROM shared s WHERE s.id = p.record_id AND s.expires_at > $2)
      ELSE EXISTS (SELECT 1 FROM received r JOIN peers pe ON pe.host = r.origin AND pe.status = 'approved'
                   WHERE r.origin = p.record_origin AND r.id = p.record_id AND r.expires_at > $2)
      END`

// postedPage returns up to limit ids of the posts this server hands out to
// the requester after `after`, and whether more follow.
func postedPage(ctx context.Context, db *sql.DB, sc scope, after string, limit int) ([]postRef, bool, error) {
	if sc.none {
		return []postRef{}, false, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT p.id FROM posted p WHERE p.id > $1 AND `+distributable+`
ORDER BY p.id LIMIT $5`, after, now(), sc.all, sc.host, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("posted page: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	out := []postRef{}
	for rows.Next() {
		var p postRef
		if err := rows.Scan(&p.ID); err != nil {
			return nil, false, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// postedByIDs returns the posts among ids that this server hands out to the
// requester, in id order.
func postedByIDs(ctx context.Context, db *sql.DB, sc scope, ids []string) ([]postEntry, error) {
	if sc.none || len(ids) == 0 {
		return []postEntry{}, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT p.id, p.record_origin, p.record_id, p.subject_host, p.body, p.created_at, p.expires_at
FROM posted p WHERE p.id = ANY($1) AND `+distributable+`
ORDER BY p.id`, ids, now(), sc.all, sc.host)
	if err != nil {
		return nil, fmt.Errorf("posted by ids: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	out := []postEntry{}
	for rows.Next() {
		var p postEntry
		if err := rows.Scan(&p.ID, &p.RecordOrigin, &p.RecordID, &p.SubjectHost, &p.Body, &p.CreatedAt, &p.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// knownPosts returns which of ids from origin this server already holds.
func knownPosts(ctx context.Context, db *sql.DB, origin string, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT id FROM posts WHERE origin = $1 AND id = ANY($2)`, origin, ids)
	if err != nil {
		return nil, fmt.Errorf("known posts: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func prunePosts(ctx context.Context, db *sql.DB, origin, after, next string, keep []string) error {
	_, err := db.ExecContext(ctx, `
DELETE FROM posts
WHERE origin = $1 AND id > $2 AND ($3 = '' OR id <= $3) AND NOT (id = ANY($4))`, origin, after, next, keep)
	if err != nil {
		return fmt.Errorf("prune posts: %w", err)
	}
	return nil
}

// storePost saves a post from origin. 記録と同じく、その時点で origin を承認
// しているときだけ、件数の上限の内で保存する。投稿は直せないので、既にあれば
// 何もしない。
func storePost(ctx context.Context, db *sql.DB, origin string, p postEntry) error {
	_, err := db.ExecContext(ctx, `
INSERT INTO posts (origin, id, record_origin, record_id, subject_host, body, created_at, expires_at, received_at)
SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9
WHERE EXISTS (SELECT 1 FROM peers WHERE host = $1 AND status = 'approved' FOR SHARE)
  AND (SELECT count(*) FROM posts WHERE origin = $1) < $10
ON CONFLICT (origin, id) DO NOTHING`,
		origin, p.ID, p.RecordOrigin, p.RecordID, p.SubjectHost, p.Body, p.CreatedAt, p.ExpiresAt, now(), maxPostsPerOrigin)
	if err != nil {
		return fmt.Errorf("store post: %w", err)
	}
	return nil
}

// recordRef identifies a record: its origin server and its id.
type recordRef struct {
	Origin string
	ID     string
}

// threadsFor returns the live posts on the given records: this server's posts
// and those from approved peers, oldest first.
func threadsFor(ctx context.Context, db *sql.DB, self string, refs []recordRef) ([]Post, error) {
	out := []Post{}
	if len(refs) == 0 {
		return out, nil
	}
	origins := make([]string, len(refs))
	ids := make([]string, len(refs))
	for i, r := range refs {
		origins[i], ids[i] = r.Origin, r.ID
	}
	rows, err := db.QueryContext(ctx, `
WITH refs AS (SELECT * FROM unnest($1::text[], $2::text[]) AS r(origin, id))
SELECT p.id, p.record_origin, p.record_id, $3, true, p.body, p.created_at, p.expires_at
FROM posted p JOIN refs ON refs.origin = p.record_origin AND refs.id = p.record_id
WHERE p.expires_at > $4
UNION ALL
SELECT p.id, p.record_origin, p.record_id, p.origin, false, p.body, p.created_at, p.expires_at
FROM posts p JOIN refs ON refs.origin = p.record_origin AND refs.id = p.record_id
JOIN peers pe ON pe.host = p.origin AND pe.status = 'approved'
WHERE p.expires_at > $4
ORDER BY 7, 1`, origins, ids, self, now())
	if err != nil {
		return nil, fmt.Errorf("threads: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	for rows.Next() {
		var p Post
		if err := rows.Scan(&p.ID, &p.RecordOrigin, &p.RecordID, &p.Author, &p.Own, &p.Body, &p.CreatedAt, &p.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---- peer ----

func (s *service) handlePosts(ctx context.Context, status, from string, req request) (any, error) {
	if req.After != "" && !validID(req.After) {
		return nil, badPayload("after")
	}
	entries, more, err := postedPage(ctx, s.pctx.Storage().DB(), scopeFor(status, from), req.After, postIndexPageSize)
	if err != nil {
		return nil, err
	}
	r := postsReply{Op: opPosts, After: req.After, Entries: entries, chain: req.chain}
	if more {
		r.Next = entries[len(entries)-1].ID
	}
	return r, nil
}

func (s *service) handlePostFetch(ctx context.Context, status, from string, req request) (any, error) {
	if len(req.IDs) == 0 || len(req.IDs) > maxPostFetchIDs {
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
	posts, err := postedByIDs(ctx, s.pctx.Storage().DB(), scopeFor(status, from), req.IDs)
	if err != nil {
		return nil, err
	}
	r := postFetchReply{Op: opPostFetch, Posts: []postEntry{}, Resume: req.Resume, chain: req.chain}
	size := 0
	for i, p := range posts {
		raw, err := json.Marshal(p)
		if err != nil {
			continue
		}
		if len(r.Posts) > 0 && size+len(raw)+1 > postFetchBudget {
			for _, rest := range posts[i:] {
				r.Rest = append(r.Rest, rest.ID)
			}
			break
		}
		size += len(raw) + 1
		r.Posts = append(r.Posts, p)
	}
	return r, nil
}

func validPostBody(b string) bool {
	// PostgreSQL の text は NUL を持てない。届いたものを保存しようとして失敗し、
	// その相手との同期が止まるのを防ぐ。
	return strings.TrimSpace(b) != "" && utf8.ValidString(b) && !strings.ContainsRune(b, 0) &&
		utf8.RuneCountInString(b) <= maxPostRunes
}

// checkPosts validates the shape of a posts reply (ids only), like
// checkIndex.
func checkPosts(r postsReply) error {
	if r.After != "" && !validID(r.After) {
		return fmt.Errorf("after")
	}
	if len(r.Entries) > postIndexPageSize {
		return fmt.Errorf("too many entries")
	}
	prev := r.After
	for _, p := range r.Entries {
		if !validID(p.ID) || p.ID <= prev || (r.Next != "" && p.ID > r.Next) {
			return fmt.Errorf("entry %q", p.ID)
		}
		prev = p.ID
	}
	if r.Next != "" && (len(r.Entries) == 0 || r.Entries[len(r.Entries)-1].ID != r.Next) {
		return fmt.Errorf("next does not end the page")
	}
	return nil
}

// checkPost validates one post. 対象のアカウントのサーバーが反論を書くので、
// subjectHost が送り手と同じでもよい (記録と違う)。
func checkPost(p postEntry) error {
	ro, ok1 := normalizeHost(p.RecordOrigin)
	sh, ok2 := normalizeHost(p.SubjectHost)
	if !validID(p.ID) || !ok1 || !ok2 || ro != p.RecordOrigin || sh != p.SubjectHost || !validID(p.RecordID) ||
		!validPostBody(p.Body) || p.CreatedAt.IsZero() || p.ExpiresAt.IsZero() {
		return fmt.Errorf("post %q", p.ID)
	}
	return nil
}

func (s *service) applyPosts(ctx context.Context, from string, r postsReply) error {
	db := s.pctx.Storage().DB()
	if gen, err := currentGen(ctx, db, from); err != nil {
		return err
	} else if gen == 0 || gen != r.Gen {
		return nil
	}
	if err := checkPosts(r); err != nil {
		s.pctx.Logger().Warn("modshare: invalid posts", "from", from, "error", err)
		return stopSync(ctx, db, from, r.chain)
	}
	ids := make([]string, 0, len(r.Entries))
	for _, p := range r.Entries {
		ids = append(ids, p.ID)
	}
	if err := prunePosts(ctx, db, from, r.After, r.Next, ids); err != nil {
		return err
	}
	known, err := knownPosts(ctx, db, from, ids)
	if err != nil {
		return err
	}
	var need []string
	for _, id := range ids {
		if !known[id] {
			need = append(need, id)
		}
	}
	// 1 ページの知らないものは 1 通の postfetch に入る (maxPostFetchIDs ==
	// postIndexPageSize)。続きの一覧は、取り終えてから読む。
	if len(need) > 0 {
		return s.step(ctx, from, r.chain, request{Op: opPostFetch, IDs: need, Resume: r.Next})
	}
	return s.continuePosts(ctx, from, r.chain, r.Next)
}

// continuePosts reads the next page of the posts index, or ends the chain.
func (s *service) continuePosts(ctx context.Context, from string, c chain, next string) error {
	if next != "" {
		return s.step(ctx, from, c, request{Op: opPosts, After: next})
	}
	return markSynced(ctx, s.pctx.Storage().DB(), from, c)
}

func (s *service) applyPostFetch(ctx context.Context, from string, r postFetchReply) error {
	db := s.pctx.Storage().DB()
	if gen, err := currentGen(ctx, db, from); err != nil {
		return err
	} else if gen == 0 || gen != r.Gen {
		return nil
	}
	t := now()
	limit := t.Add(maxTTLDays * 24 * time.Hour)
	for _, p := range r.Posts {
		if err := checkPost(p); err != nil {
			s.pctx.Logger().Warn("modshare: invalid post", "from", from, "error", err)
			continue
		}
		if !p.ExpiresAt.After(t) {
			continue
		}
		if p.ExpiresAt.After(limit) {
			p.ExpiresAt = limit
		}
		if err := storePost(ctx, db, from, p); err != nil {
			return err
		}
	}
	if r.Resume != "" && !validID(r.Resume) {
		s.pctx.Logger().Warn("modshare: invalid resume", "from", from)
		return stopSync(ctx, db, from, r.chain)
	}
	if len(r.Rest) == 0 {
		return s.continuePosts(ctx, from, r.chain, r.Resume)
	}
	// 入りきらなかった分を取り直す。進まない応答では止める。
	if len(r.Posts) == 0 || len(r.Rest) > maxPostFetchIDs {
		s.pctx.Logger().Warn("modshare: postfetch made no progress", "from", from)
		return stopSync(ctx, db, from, r.chain)
	}
	for _, id := range r.Rest {
		if !validID(id) {
			s.pctx.Logger().Warn("modshare: invalid rest", "from", from)
			return stopSync(ctx, db, from, r.chain)
		}
	}
	return s.step(ctx, from, r.chain, request{Op: opPostFetch, IDs: r.Rest, Resume: r.Resume})
}

func (s *service) onPostsReply(ctx context.Context, from string, reply json.RawMessage) error {
	var r postsReply
	if err := json.Unmarshal(reply, &r); err != nil {
		s.pctx.Logger().Warn("modshare: unreadable posts", "from", from, "error", err)
		return nil
	}
	return s.applyPosts(ctx, from, r)
}

func (s *service) onPostFetchReply(ctx context.Context, from string, reply json.RawMessage) error {
	var r postFetchReply
	if err := json.Unmarshal(reply, &r); err != nil {
		s.pctx.Logger().Warn("modshare: unreadable postfetch", "from", from, "error", err)
		return nil
	}
	return s.applyPostFetch(ctx, from, r)
}

// ---- routes ----

// recordHere returns the host of the account a record is about, when this
// server holds the record: its own shared record, or one received from an
// approved peer. 無ければ ""。
func recordHere(ctx context.Context, db *sql.DB, self, origin, id string) (string, error) {
	var host string
	var err error
	if origin == self {
		err = db.QueryRowContext(ctx, `SELECT host FROM shared WHERE id = $1 AND expires_at > $2`, id, now()).Scan(&host)
	} else {
		err = db.QueryRowContext(ctx, `
SELECT r.host FROM received r JOIN peers p ON p.host = r.origin AND p.status = 'approved'
WHERE r.origin = $1 AND r.id = $2 AND r.expires_at > $3`, origin, id, now()).Scan(&host)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("record here: %w", err)
	}
	return host, nil
}

func (rt *router) routePost(req plugin.Request) (any, error) {
	ctx := req.Context()
	var body struct {
		RecordOrigin string `json:"recordOrigin"`
		RecordID     string `json:"recordId"`
		Body         string `json:"body"`
	}
	if err := req.Bind(&body); err != nil {
		return nil, badRequest("読めません")
	}
	origin, ok := normalizeHost(body.RecordOrigin)
	if !ok || !validID(body.RecordID) {
		return nil, badRequest("記録が指定されていません")
	}
	body.Body = strings.TrimSpace(body.Body)
	if !validPostBody(body.Body) {
		return nil, badRequest("本文は1文字以上%d文字までにしてください", maxPostRunes)
	}
	self, err := rt.selfHost(ctx)
	if err != nil {
		return nil, err
	}
	db := rt.pctx.Storage().DB()
	host, err := recordHere(ctx, db, self, origin, body.RecordID)
	if err != nil {
		return nil, err
	}
	if host == "" {
		return nil, plugin.ErrNotFound("記録が見つかりません")
	}
	settings, err := loadSettings(ctx, db)
	if err != nil {
		return nil, err
	}
	t := now()
	p := postEntry{ownRecord: origin == self, ID: newID(), RecordOrigin: origin, RecordID: body.RecordID, SubjectHost: host,
		Body: body.Body, CreatedAt: t, ExpiresAt: t.Add(settings.ttl())}
	// 相手が持つ上限 (maxPostsPerOrigin) を超えて書くと、相手の同期が毎回
	// 予算を使い切って止まる。数えるのと入れるのは同じ文で行う (同時に書くと
	// 数件超えうるが、超えた分は相手が保存しないだけ)。
	saved, err := insertPosted(ctx, db, p)
	if err != nil {
		return nil, err
	}
	if !saved {
		return nil, badRequest("このサーバーの投稿が上限 (%d 件) に達しています。古い投稿を消してください", maxPostsPerOrigin)
	}
	rt.notify(ctx, host)
	return Post{ID: p.ID, RecordOrigin: origin, RecordID: p.RecordID, Author: self, Own: true,
		Body: p.Body, CreatedAt: p.CreatedAt, ExpiresAt: p.ExpiresAt}, nil
}

func (rt *router) routeUnpost(req plugin.Request) (any, error) {
	ctx := req.Context()
	var body idBody
	if err := req.Bind(&body); err != nil || !validID(body.ID) {
		return nil, badRequest("id がありません")
	}
	host, err := deletePosted(ctx, rt.pctx.Storage().DB(), body.ID)
	if err != nil {
		return nil, err
	}
	if host == "" {
		return nil, plugin.ErrNotFound("投稿が見つかりません")
	}
	rt.notify(ctx, host)
	return map[string]any{}, nil
}
