package modshare

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Settings is what the operator configures from the admin page.
//
// 1 行の jsonb に置く。読むときは既定値の上に重ねるので、後から足した項目は
// 保存し直さなくても既定値で動く。
type Settings struct {
	// TTLDays is how long a shared record stays in the index without being
	// renewed. 放置された記録が永久に効き続けないようにする (#2916 の決定 b)。
	TTLDays int `json:"ttlDays"`
}

const (
	defaultTTLDays = 180
	maxTTLDays     = 730
	// expiringWithin is when the admin page marks a shared record as close to
	// its expiry. 発信元がまだ有効なら更新できるように知らせる。
	expiringWithin = 14 * 24 * time.Hour
)

// maxPending caps the pending peers. テストで小さくするため変数にしている。
var maxPending = 100

// maxReceivedPerOrigin caps the records kept from one peer. 承認した相手でも、
// 壊れていれば上限なく送ってくることがある。
var maxReceivedPerOrigin = 20000

func defaultSettings() Settings { return Settings{TTLDays: defaultTTLDays} }

func (s Settings) validate() error {
	if s.TTLDays < 1 || s.TTLDays > maxTTLDays {
		return fmt.Errorf("期限は1日から%d日の間にしてください", maxTTLDays)
	}
	return nil
}

func (s Settings) ttl() time.Duration { return time.Duration(s.TTLDays) * 24 * time.Hour }

func loadSettings(ctx context.Context, db *sql.DB) (Settings, error) {
	s := defaultSettings()
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT data FROM settings WHERE id = 1`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return s, fmt.Errorf("load settings: %w", err)
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return defaultSettings(), fmt.Errorf("decode settings: %w", err)
	}
	return s, nil
}

func saveSettings(ctx context.Context, db *sql.DB, s Settings) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `
INSERT INTO settings (id, data, updated_at) VALUES (1, $1, now())
ON CONFLICT (id) DO UPDATE SET data = EXCLUDED.data, updated_at = now()`, raw)
	if err != nil {
		return fmt.Errorf("save settings: %w", err)
	}
	return nil
}

// ---- peers ----

const (
	statusPending  = "pending"
	statusApproved = "approved"
	statusRejected = "rejected"
)

// Peer is one row of the peers table.
type Peer struct {
	Host         string     `json:"host"`
	Status       string     `json:"status"`
	FirstSeenAt  time.Time  `json:"firstSeenAt"`
	UpdatedAt    time.Time  `json:"updatedAt"`
	LastSyncedAt *time.Time `json:"lastSyncedAt"`
	// Syncing is whether a sync chain with the peer is running.
	Syncing bool `json:"syncing"`
}

// peerStatus returns the status of host, or "" when it is unknown.
func peerStatus(ctx context.Context, db *sql.DB, host string) (string, error) {
	var s string
	err := db.QueryRowContext(ctx, `SELECT status FROM peers WHERE host = $1`, host).Scan(&s)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("peer status: %w", err)
	}
	return s, nil
}

// notePending records host as pending when it is unknown, and returns its
// status afterwards. 知らない相手から初めて届いたら、承認を求めるために
// 保留として残す (#2916 の決定 5)。
//
// 保留は maxPending 件までにする。ホストは誰でも立てられるので、上限が無いと
// 名前を変えながら届けるだけで一覧が埋まる。上限を超えた相手は記録しないが、
// 応える範囲は初見の相手と同じ (その相手のサーバーの利用者の記録だけ)。
func notePending(ctx context.Context, db *sql.DB, host string) (string, error) {
	_, err := db.ExecContext(ctx, `
INSERT INTO peers (host, status, first_seen_at, updated_at)
SELECT $1, 'pending', $2, $2
WHERE (SELECT count(*) FROM peers WHERE status = 'pending') < $3
ON CONFLICT (host) DO NOTHING`, host, now(), maxPending)
	if err != nil {
		return "", fmt.Errorf("note pending peer: %w", err)
	}
	return peerStatus(ctx, db, host)
}

// setPeerStatus sets the status of host. 承認から外したときは、その相手から
// 受け取った記録を消す (表示しないものを持ち続けない)。
func setPeerStatus(ctx context.Context, db *sql.DB, host, status string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // Commit の後は何もしない
	t := now()
	if _, err := tx.ExecContext(ctx, `
INSERT INTO peers (host, status, first_seen_at, updated_at) VALUES ($1, $2, $3, $3)
ON CONFLICT (host) DO UPDATE SET status = EXCLUDED.status, updated_at = EXCLUDED.updated_at, sync_budget = 0`, host, status, t); err != nil {
		return fmt.Errorf("set peer status: %w", err)
	}
	if status != statusApproved {
		for _, q := range []string{`DELETE FROM received WHERE origin = $1`, `DELETE FROM endorsements WHERE origin = $1`, `DELETE FROM posts WHERE origin = $1`} {
			if _, err := tx.ExecContext(ctx, q, host); err != nil {
				return fmt.Errorf("drop received records, endorsements and posts: %w", err)
			}
		}
	}
	return tx.Commit()
}

func deletePeer(ctx context.Context, db *sql.DB, host string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // Commit の後は何もしない
	if _, err := tx.ExecContext(ctx, `DELETE FROM peers WHERE host = $1`, host); err != nil {
		return fmt.Errorf("delete peer: %w", err)
	}
	for _, q := range []string{`DELETE FROM received WHERE origin = $1`, `DELETE FROM endorsements WHERE origin = $1`, `DELETE FROM posts WHERE origin = $1`} {
		if _, err := tx.ExecContext(ctx, q, host); err != nil {
			return fmt.Errorf("drop received records, endorsements and posts: %w", err)
		}
	}
	return tx.Commit()
}

func listPeers(ctx context.Context, db *sql.DB) ([]Peer, error) {
	rows, err := db.QueryContext(ctx, `
SELECT host, status, first_seen_at, updated_at, last_synced_at, sync_budget > 0 FROM peers
ORDER BY CASE status WHEN 'pending' THEN 0 WHEN 'approved' THEN 1 ELSE 2 END, host`)
	if err != nil {
		return nil, fmt.Errorf("list peers: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	out := []Peer{}
	for rows.Next() {
		var p Peer
		if err := rows.Scan(&p.Host, &p.Status, &p.FirstSeenAt, &p.UpdatedAt, &p.LastSyncedAt, &p.Syncing); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func approvedPeers(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT host FROM peers WHERE status = 'approved' ORDER BY host`)
	if err != nil {
		return nil, fmt.Errorf("approved peers: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

var (
	// syncBudget is the most messages one sync chain may send. 上限の記録
	// (maxReceivedPerOrigin) を、内容を上限まで書いた状態で取り直し、上限の
	// 賛同と投稿を読んでも足りる数 (1 通の fetch に 3 件ほど入る)。
	syncBudget = maxReceivedPerOrigin/3 + maxReceivedPerOrigin/indexPageSize + maxEndorsementsPerOrigin/endorsePageSize + maxPostsPerOrigin/postIndexPageSize + maxPostsPerOrigin/5 + 100
)

const (
	// syncStale is when a chain that stopped moving is considered dead (応答が
	// 届かなかった)。それより後なら、新しい同期を始めてよい。
	syncStale = 10 * time.Minute
	// endorsingStale is when a chain stopped after the records (in the
	// endorsements or posts stage) is considered dead. 記録は読み終えているので、早めに取り直してよい。前の版の
	// 相手は賛同の op に応答せず、10 分待つと、その間の知らせの同期が遅れる。
	//
	// **本体の peer の再送の幅より長くする。** 1 通は、429・5xx・タイムアウトで
	// 15 / 30 / 60 秒を空けて計 4 回 (1 回 15 秒まで) 試されるので、健全な
	// 相手でも応答まで 165 秒ほどかかることがある。それより短いと、進んでいる
	// 連鎖を取り直して、同じ作業を繰り返す。
	endorsingStale = 3 * time.Minute
)

// chain identifies one message of a sync chain: the generation of the chain
// and the number of the message in it. 要求に付けて送り、相手はそのまま返す。
type chain struct {
	Gen  int64 `json:"gen,omitempty"`
	Step int   `json:"step,omitempty"`
}

// startSync claims the sync chain with an approved host and returns its
// first message. ok が false のときは、承認していないか、同期が進んでいる最中。
// 1 つの相手との同期を 1 本にし、受け口のレート制限に当てないため。
func startSync(ctx context.Context, db *sql.DB, host string) (chain, bool, error) {
	t := now()
	var c chain
	err := db.QueryRowContext(ctx, `
UPDATE peers SET sync_budget = $2, sync_active_at = $3, sync_gen = sync_gen + 1, sync_step = 0, sync_endorsing = false
WHERE host = $1 AND status = 'approved' AND (sync_budget = 0 OR sync_active_at IS NULL OR sync_active_at < $4
	OR (sync_endorsing AND sync_active_at < $5))
RETURNING sync_gen`, host, syncBudget, t, t.Add(-syncStale), t.Add(-endorsingStale)).Scan(&c.Gen)
	if errors.Is(err, sql.ErrNoRows) {
		return chain{}, false, nil
	}
	if err != nil {
		return chain{}, false, fmt.Errorf("start sync: %w", err)
	}
	return c, true, nil
}

// stepSync advances the chain past the message answered by c and returns the
// next message. ok が false のときは、c が今の連鎖の今の通ではない (応答が
// 二重に届いた・古い連鎖の応答)、予算を使い切った、同期していない (承認を
// 外した・止まった) のどれか。
func stepSync(ctx context.Context, db *sql.DB, host string, c chain) (chain, bool, error) {
	res, err := db.ExecContext(ctx, `
UPDATE peers SET sync_budget = sync_budget - 1, sync_active_at = $2, sync_step = sync_step + 1
WHERE host = $1 AND status = 'approved' AND sync_budget > 0 AND sync_gen = $3 AND sync_step = $4`,
		host, now(), c.Gen, c.Step)
	if err != nil {
		return chain{}, false, fmt.Errorf("step sync: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return chain{}, false, err
	}
	return chain{Gen: c.Gen, Step: c.Step + 1}, true, nil
}

// markSynced ends the chain whose last message c answered.
func markSynced(ctx context.Context, db *sql.DB, host string, c chain) error {
	_, err := db.ExecContext(ctx, `
UPDATE peers SET last_synced_at = $2, sync_budget = 0
WHERE host = $1 AND sync_gen = $3 AND sync_step = $4 AND sync_budget > 0`, host, now(), c.Gen, c.Step)
	return err
}

// markRecordsSynced records that the records of chain c are synced, without
// ending the chain (賛同と投稿の一覧が続く)。
func markRecordsSynced(ctx context.Context, db *sql.DB, host string, c chain) error {
	_, err := db.ExecContext(ctx, `
UPDATE peers SET last_synced_at = $2, sync_endorsing = true
WHERE host = $1 AND sync_gen = $3 AND sync_budget > 0`, host, now(), c.Gen)
	return err
}

// stopSync ends the chain c without marking it synced (連鎖が壊れた応答で
// 止まったとき)。他の世代の連鎖には触れない。
func stopSync(ctx context.Context, db *sql.DB, host string, c chain) error {
	_, err := db.ExecContext(ctx, `UPDATE peers SET sync_budget = 0 WHERE host = $1 AND sync_gen = $2`, host, c.Gen)
	return err
}

// currentGen returns the generation of the running chain with an approved
// host, or 0.
func currentGen(ctx context.Context, db *sql.DB, host string) (int64, error) {
	var g int64
	err := db.QueryRowContext(ctx, `
SELECT sync_gen FROM peers WHERE host = $1 AND status = 'approved' AND sync_budget > 0`, host).Scan(&g)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return g, err
}

// ---- shared (this server's records) ----

const subjectColumns = `id, version, uri, username, host, category, note, created_at, updated_at, expires_at`

func scanSubject(sc interface{ Scan(...any) error }) (Subject, error) {
	var s Subject
	err := sc.Scan(&s.ID, &s.Version, &s.URI, &s.Username, &s.Host, &s.Category, &s.Note, &s.CreatedAt, &s.UpdatedAt, &s.ExpiresAt)
	return s, err
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// shareInput is what the moderator enters for one account.
type shareInput struct {
	URI      string
	Username string
	Host     string
	Category string
	Note     string
}

// upsertShared creates or updates the record about one account. 更新は
// version を上げて期限を延ばす。受け側は version で差分を知る。
func upsertShared(ctx context.Context, db *sql.DB, in shareInput, ttl time.Duration) (Subject, error) {
	t := now()
	row := db.QueryRowContext(ctx, `
INSERT INTO shared (id, version, uri, username, host, category, note, created_at, updated_at, expires_at)
VALUES ($1, 1, $2, $3, $4, $5, $6, $7, $7, $8)
ON CONFLICT (host, lower(username)) DO UPDATE SET
	version = shared.version + 1, uri = EXCLUDED.uri, username = EXCLUDED.username,
	category = EXCLUDED.category, note = EXCLUDED.note,
	updated_at = EXCLUDED.updated_at, expires_at = EXCLUDED.expires_at
RETURNING `+subjectColumns,
		newID(), in.URI, in.Username, in.Host, in.Category, in.Note, t, t.Add(ttl))
	s, err := scanSubject(row)
	if err != nil {
		return Subject{}, fmt.Errorf("upsert shared: %w", err)
	}
	return s, nil
}

// renewShared pushes the expiry of a record forward. 中身は変えないが、
// 受け側の期限も延ばすため version を上げる。
func renewShared(ctx context.Context, db *sql.DB, id string, ttl time.Duration) (*Subject, error) {
	t := now()
	row := db.QueryRowContext(ctx, `
UPDATE shared SET version = version + 1, updated_at = $2, expires_at = $3 WHERE id = $1
RETURNING `+subjectColumns, id, t, t.Add(ttl))
	s, err := scanSubject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("renew shared: %w", err)
	}
	return &s, nil
}

// stopShared removes a record from the index. 戻り値は消した記録 (無ければ nil)。
//
// その記録への自分の投稿も消す。記録が無いと配らず、画面にも出ず、消す手段も
// 無いまま上限の枠を使い続けるため。
func stopShared(ctx context.Context, db *sql.DB, id string) (*Subject, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // Commit の後は何もしない
	s, err := scanSubject(tx.QueryRowContext(ctx, `DELETE FROM shared WHERE id = $1 RETURNING `+subjectColumns, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stop shared: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM posted WHERE own_record AND record_id = $1`, id); err != nil {
		return nil, fmt.Errorf("drop posts on stopped record: %w", err)
	}
	return &s, tx.Commit()
}

func sharedFor(ctx context.Context, db *sql.DB, host, username string) (*Subject, error) {
	row := db.QueryRowContext(ctx, `SELECT `+subjectColumns+` FROM shared WHERE host = $1 AND lower(username) = lower($2)`, host, username)
	s, err := scanSubject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("shared for: %w", err)
	}
	return &s, nil
}

func listShared(ctx context.Context, db *sql.DB) ([]Subject, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+subjectColumns+` FROM shared ORDER BY expires_at`)
	if err != nil {
		return nil, fmt.Errorf("list shared: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	out := []Subject{}
	for rows.Next() {
		s, err := scanSubject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// scope is which of this server's records a requester may see.
//
// 承認した相手には全件。承認していない (保留・初見の) 相手には、その相手の
// サーバーの利用者についての記録だけ。対象のサーバーの運営者が、自分の
// 利用者について何が言われているかを知り、反論できるようにする (#2916 の
// 決定 4)。拒否した相手には何も渡さない。
type scope struct {
	all  bool
	none bool
	host string
}

func scopeFor(status, requester string) scope {
	switch status {
	case statusApproved:
		return scope{all: true}
	case statusRejected:
		return scope{none: true}
	default:
		return scope{host: requester}
	}
}

// indexPage returns up to limit live entries after the id `after`, and
// whether more follow.
func indexPage(ctx context.Context, db *sql.DB, sc scope, after string, limit int) ([]indexEntry, bool, error) {
	if sc.none {
		return []indexEntry{}, false, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT id, version, expires_at FROM shared
WHERE id > $1 AND expires_at > $2 AND ($3 OR host = $4)
ORDER BY id LIMIT $5`, after, now(), sc.all, sc.host, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("index page: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	out := []indexEntry{}
	for rows.Next() {
		var e indexEntry
		if err := rows.Scan(&e.ID, &e.Version, &e.ExpiresAt); err != nil {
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

// sharedByIDs returns the live records among ids that the scope allows, in
// id order.
func sharedByIDs(ctx context.Context, db *sql.DB, sc scope, ids []string) ([]Subject, error) {
	if sc.none || len(ids) == 0 {
		return []Subject{}, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT `+subjectColumns+` FROM shared
WHERE id = ANY($1) AND expires_at > $2 AND ($3 OR host = $4)
ORDER BY id`, ids, now(), sc.all, sc.host)
	if err != nil {
		return nil, fmt.Errorf("shared by ids: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	out := []Subject{}
	for rows.Next() {
		s, err := scanSubject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ---- received ----

// Received is a record from another server, as shown to moderators.
type Received struct {
	Subject
	Origin     string    `json:"origin"`
	ReceivedAt time.Time `json:"receivedAt"`
}

// localVersions returns the version of each record from origin among ids.
func localVersions(ctx context.Context, db *sql.DB, origin string, ids []string) (map[string]int64, error) {
	out := map[string]int64{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT id, version FROM received WHERE origin = $1 AND id = ANY($2)`, origin, ids)
	if err != nil {
		return nil, fmt.Errorf("local versions: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	for rows.Next() {
		var (
			id string
			v  int64
		)
		if err := rows.Scan(&id, &v); err != nil {
			return nil, err
		}
		out[id] = v
	}
	return out, rows.Err()
}

// pruneRange deletes the records from origin in (after, next] (next が空なら
// after より後の全部) that the index no longer lists.
func pruneRange(ctx context.Context, db *sql.DB, origin, after, next string, keep []string) (int64, error) {
	res, err := db.ExecContext(ctx, `
DELETE FROM received
WHERE origin = $1 AND id > $2 AND ($3 = '' OR id <= $3) AND NOT (id = ANY($4))`, origin, after, next, keep)
	if err != nil {
		return 0, fmt.Errorf("prune received: %w", err)
	}
	return res.RowsAffected()
}

// storeReceived saves a record from origin unless a newer or equal version is
// already there. 同じ応答が二度届いても、古い応答が後から届いても壊れない。
//
// 保存は、その時点で origin を承認しているときだけ行う (承認を外すのと応答の
// 処理が重なっても、外した相手の行を残さない)。新しい記録は、origin からの
// 記録が maxReceivedPerOrigin 件に達していたら保存しない。
func storeReceived(ctx context.Context, db *sql.DB, origin string, s Subject) error {
	_, err := db.ExecContext(ctx, `
INSERT INTO received (origin, id, version, uri, username, host, category, note, created_at, updated_at, expires_at, received_at)
SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12
WHERE EXISTS (SELECT 1 FROM peers WHERE host = $1 AND status = 'approved' FOR SHARE)
  AND ((SELECT count(*) FROM received WHERE origin = $1) < $13
       OR EXISTS (SELECT 1 FROM received WHERE origin = $1 AND id = $2))
ON CONFLICT (origin, id) DO UPDATE SET
	version = EXCLUDED.version, uri = EXCLUDED.uri, username = EXCLUDED.username, host = EXCLUDED.host,
	category = EXCLUDED.category, note = EXCLUDED.note, created_at = EXCLUDED.created_at,
	updated_at = EXCLUDED.updated_at, expires_at = EXCLUDED.expires_at, received_at = EXCLUDED.received_at
WHERE received.version < EXCLUDED.version`,
		origin, s.ID, s.Version, s.URI, s.Username, s.Host, s.Category, s.Note, s.CreatedAt, s.UpdatedAt, s.ExpiresAt, now(), maxReceivedPerOrigin)
	if err != nil {
		return fmt.Errorf("store received: %w", err)
	}
	return nil
}

// dropExpired deletes received records past their expiry. 発信元に届かなく
// なっても、期限で消えるようにする。
func dropExpired(ctx context.Context, db *sql.DB) (int64, error) {
	var total int64
	for _, q := range []string{`DELETE FROM received WHERE expires_at <= $1`, `DELETE FROM endorsements WHERE expires_at <= $1`, `DELETE FROM posts WHERE expires_at <= $1`, `DELETE FROM posted WHERE expires_at <= $1`} {
		res, err := db.ExecContext(ctx, q, now())
		if err != nil {
			return 0, fmt.Errorf("drop expired: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// receivedFor returns what approved peers say about one account. 承認した
// 相手のものだけを、期限内のものだけ返す。
//
// 照合は (host, username) だけで行う。actor の URI でも照合すると、相手が
// host を偽った記録 (host は別のサーバー、URI は相手自身の利用者) で、
// 相手自身の利用者や任意のアカウントに記録を付けられてしまう。
func receivedFor(ctx context.Context, db *sql.DB, host, username string) ([]Received, error) {
	rows, err := db.QueryContext(ctx, `
SELECT r.id, r.version, r.uri, r.username, r.host, r.category, r.note, r.created_at, r.updated_at, r.expires_at, r.origin, r.received_at
FROM received r JOIN peers p ON p.host = r.origin AND p.status = 'approved'
WHERE r.expires_at > $3 AND r.host = $1 AND lower(r.username) = lower($2)
ORDER BY r.updated_at DESC`, host, username, now())
	if err != nil {
		return nil, fmt.Errorf("received for: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	out := []Received{}
	for rows.Next() {
		var r Received
		if err := rows.Scan(&r.ID, &r.Version, &r.URI, &r.Username, &r.Host, &r.Category, &r.Note,
			&r.CreatedAt, &r.UpdatedAt, &r.ExpiresAt, &r.Origin, &r.ReceivedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// countByOrigin counts the live rows of table (received or endorsements) by
// origin. table はこのファイルの定数だけを渡す。
func countByOrigin(ctx context.Context, db *sql.DB, table string) (map[string]int, error) {
	if table != "received" && table != "endorsements" && table != "posts" {
		return nil, fmt.Errorf("count: unknown table %q", table)
	}
	rows, err := db.QueryContext(ctx, `SELECT origin, count(*) FROM `+table+` WHERE expires_at > $1 GROUP BY origin`, now())
	if err != nil {
		return nil, fmt.Errorf("count received: %w", err)
	}
	defer rows.Close() //nolint:errcheck // 読み取りだけ
	out := map[string]int{}
	for rows.Next() {
		var (
			o string
			n int
		)
		if err := rows.Scan(&o, &n); err != nil {
			return nil, err
		}
		out[o] = n
	}
	return out, rows.Err()
}
