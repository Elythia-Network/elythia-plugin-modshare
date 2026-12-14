package modshare

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

/*
 * peer で送る形。
 *
 * 同期は受け側から取りに行く 2 段 (pull 型)。
 *
 *   1. {"op":"index","after":"<id>"} に、id の昇順で {id, version, expiresAt} を
 *      最大 indexPageSize 件返す。続きがあれば next に最後の id を入れる
 *   2. {"op":"fetch","ids":[...],"resume":"<id>"} に、本体を入るだけ返す。
 *      入らなかった id は rest。resume はそのまま返す (下記)
 *
 * **1 つの相手との同期は 1 本にし、その中では 1 通ずつ間を空けて送る。**
 * 応答が届いてから、stepDelay を置いて次を送る。本体の送信側には throttle が
 * 無く、受け口は 1 つの相手から毎秒 6 / バースト 60 (全プラグインで共有) で
 * 429 を返すので、まとめて送ると取りこぼす。
 * 順に送るための「次にどこから index を読むか」は resume に、連鎖の世代と
 * 番号は gen / step に入れて相手にそのまま返させる。こちらが持つのは、
 * 相手ごとの連鎖の世代・番号・残りの通数だけ。
 *
 * **1 ページの件数 (indexPageSize / maxFetchIDs) は wire の一部。** 受け側は
 * これを超えるページを捨てるので、変えるなら上限を大きくする向きにだけ、
 * 新しい版が行き渡ってから変える。
 *
 * 記録を変えたら {"op":"notify"} を送り、相手に取りに来てもらう。
 *
 * pull 型にするのは、OnReply が二重に呼ばれても同じものを取り直すだけで
 * 済むようにするため (push だと二重の適用を自前で防ぐことになる)。
 * 1 通は本体の既定の上限 64 KiB に収める。wire は素直な JSON に留める
 * (将来、他の形式へ橋渡しできるように。#2916)。
 */

const (
	opIndex  = "index"
	opFetch  = "fetch"
	opNotify = "notify"
)

// indexPageSize is the number of index entries in one reply. 1 件は、受け
// 付ける最長の id (64 文字) と 19 桁の version とオフセット付きの時刻でも
// 160 バイトに収まるので、300 件で 47 KiB。自分で作る id は 24 文字なので、
// 実際は 30 KiB ほど。
const indexPageSize = 300

// maxFetchIDs caps the ids in one fetch request (64 文字の id で 20 KiB)。
// index の 1 ページと同じ数にして、1 ページで要るものが 1 通に入るようにする。
const maxFetchIDs = indexPageSize

// fetchBudget is the encoded size of the subjects one fetch reply carries.
// 64 KiB から、rest と包みの分を引いた値。1 件は note の上限 (2,000 文字、
// JSON のエスケープで最大 12 KiB ほど) を含めても入るので、最低 1 件は進む。
const fetchBudget = 40 << 10

// maxNoteRunes caps the free-text note of a record.
const maxNoteRunes = 2000

// categories are the kinds a record can have. 表示の語は frontend が持つ。
var categories = []string{"spam", "harassment", "hate", "illegal", "impersonation", "other"}

func validCategory(c string) bool { return slices.Contains(categories, c) }

// request is what one peer sends to another.
type request struct {
	Op    string   `json:"op"`
	After string   `json:"after,omitempty"`
	IDs   []string `json:"ids,omitempty"`
	// Resume is where the index continues after this fetch. 相手はそのまま
	// 返す。空なら、この fetch で同期が終わる。
	Resume string `json:"resume,omitempty"`
	// chain identifies the sync chain. 相手はそのまま返す。
	chain
}

// indexEntry is one line of the index.
type indexEntry struct {
	ID        string    `json:"id"`
	Version   int64     `json:"version"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// indexReply answers an index request.
//
// 受け側は (After, Next] の範囲 (Next が空なら After より後の全部) で、
// Entries に無い記録を消す。範囲を応答に持たせるので、受け側は同期の途中の
// 状態を持たなくてよい。
type indexReply struct {
	Op      string       `json:"op"`
	After   string       `json:"after"`
	Next    string       `json:"next"`
	Entries []indexEntry `json:"entries"`
	chain
}

// fetchReply answers a fetch request.
type fetchReply struct {
	Op       string    `json:"op"`
	Subjects []Subject `json:"subjects"`
	// Rest are the requested ids that did not fit. 受け側が取り直す。
	Rest []string `json:"rest,omitempty"`
	// Resume echoes the request.
	Resume string `json:"resume,omitempty"`
	chain
}

// Subject is one record about a remote account, as sent on the wire.
//
// 「同一人物」ではなく「そのアカウントについての記録」。削除と作り直しで
// 追えなくなるので、人を追う形にはしない (#2916 の決定 1)。書き手は
// サーバー名 (受け側では origin) だけで、モデレーター個人は持たない。
type Subject struct {
	ID        string    `json:"id"`
	Version   int64     `json:"version"`
	URI       string    `json:"uri"`
	Username  string    `json:"username"`
	Host      string    `json:"host"`
	Category  string    `json:"category"`
	Note      string    `json:"note"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

var (
	idPattern       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	usernamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	hostPattern     = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?(:[0-9]{1,5})?$`)
)

func validID(id string) bool { return idPattern.MatchString(id) }

// normalizeHost lowercases a host and checks its shape. 本体の peer が渡す
// from と比べられる形にする。
func normalizeHost(h string) (string, bool) {
	h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
	if !hostPattern.MatchString(h) {
		return "", false
	}
	return h, true
}

// errInvalidSubject marks a record that fails validation.
var errInvalidSubject = errors.New("invalid subject")

// validate checks a record received from origin. 相手は同じプラグインを
// 持っているだけで、善良とは限らないので、値域を全部見る。
func (s *Subject) validate(origin string) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", errInvalidSubject, fmt.Sprintf(format, args...))
	}
	if !validID(s.ID) {
		return bad("id")
	}
	if s.Version <= 0 {
		return bad("version")
	}
	if !usernamePattern.MatchString(s.Username) {
		return bad("username")
	}
	host, ok := normalizeHost(s.Host)
	if !ok {
		return bad("host")
	}
	s.Host = host
	// 送り手のサーバー自身の利用者は対象外 (ローカルの利用者を第三者へ
	// 渡すことになるため。#2916 の決定 1)。
	if host == origin {
		return bad("host is the origin")
	}
	if !validURI(s.URI) {
		return bad("uri")
	}
	if u, err := url.Parse(s.URI); err == nil {
		if uh, ok := normalizeHost(u.Host); ok && uh == origin {
			return bad("uri is on the origin")
		}
	}
	if !validCategory(s.Category) {
		return bad("category")
	}
	if !utf8.ValidString(s.Note) || utf8.RuneCountInString(s.Note) > maxNoteRunes {
		return bad("note")
	}
	if s.CreatedAt.IsZero() || s.UpdatedAt.IsZero() || s.ExpiresAt.IsZero() {
		return bad("time")
	}
	return nil
}

func validURI(s string) bool {
	if len(s) > 512 {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil
}
