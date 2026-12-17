package modshare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/elythia-network/elythia/plugin"
)

/*
 * ルート。
 *
 * 本体の API で呼ぶのは、利用者とサーバーの情報を読む users/show、
 * federation/show-instance、meta だけ (TestOnlyReadEndpoints が数える)。
 *
 * 画面はモデレーター以上にしか出ないが、それは UI の都合でしかないので、
 * ここで必ず確かめる。記録を読む・共有するのはモデレーター以上、相手の承認と
 * 設定は管理者だけ (誰に渡すかは、サーバーとしての第三者提供の判断のため)。
 *
 * **処分の経路は持たない。**
 */

func routes(pctx plugin.Context, r plugin.Router) error {
	rt := &router{pctx: pctx}
	r.POST("/user", requireModerator(rt.routeUser))
	r.POST("/share", requireModerator(rt.routeShare))
	r.POST("/stop", requireModerator(rt.routeStop))
	r.POST("/renew", requireModerator(rt.routeRenew))
	r.POST("/endorse", requireModerator(rt.routeEndorse))
	r.POST("/unendorse", requireModerator(rt.routeUnendorse))
	r.POST("/endorsement/renew", requireModerator(rt.routeRenewEndorsement))
	r.POST("/post", requireModerator(rt.routePost))
	r.POST("/unpost", requireModerator(rt.routeUnpost))
	r.POST("/admin/state", requireModerator(rt.routeState))
	r.POST("/admin/received", requireModerator(rt.routeReceived))
	r.POST("/admin/settings", requireAdmin(rt.routeSaveSettings))
	r.POST("/admin/peer", requireAdmin(rt.routeSetPeer))
	r.POST("/admin/peer-info", requireModerator(rt.routePeerInfo))
	return nil
}

type router struct {
	pctx plugin.Context

	mu sync.Mutex
	// self is this server's host, read once from meta.
	self string
}

// selfHost returns this server's host (meta の uri から)。ローカルの利用者に
// ついて、他のサーバーから届いた記録を引くのに使う。
func (rt *router) selfHost(ctx context.Context) (string, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.self != "" {
		return rt.self, nil
	}
	raw, err := rt.pctx.API().Anonymous().Call(ctx, "meta", map[string]any{"detail": false})
	if err != nil {
		return "", err
	}
	var m struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", err
	}
	u, err := url.Parse(m.URI)
	if err != nil {
		return "", err
	}
	h, ok := normalizeHost(u.Host)
	if !ok {
		return "", fmt.Errorf("meta uri %q has no host", m.URI)
	}
	rt.self = h
	return h, nil
}

func requireModerator(h plugin.Handler) plugin.Handler {
	return func(req plugin.Request) (any, error) {
		if !req.IsModerator() && !req.IsAdministrator() {
			return nil, plugin.Errorf(http.StatusForbidden, "権限がありません")
		}
		return h(req)
	}
}

func requireAdmin(h plugin.Handler) plugin.Handler {
	return func(req plugin.Request) (any, error) {
		if !req.IsAdministrator() {
			return nil, plugin.Errorf(http.StatusForbidden, "管理者だけが変更できます")
		}
		return h(req)
	}
}

func badRequest(format string, args ...any) error {
	return plugin.Errorf(http.StatusBadRequest, format, args...)
}

// account is the part of users/show this plugin reads.
type account struct {
	ID       string  `json:"id"`
	Username string  `json:"username"`
	Host     *string `json:"host"`
	URI      *string `json:"uri"`
}

// lookupUser reads one account as the moderator who asked. 画面から渡された
// 名前やホストは使わず、本体に聞き直す (ローカルの利用者を共有させないため)。
func (rt *router) lookupUser(ctx context.Context, asUser, userID string) (*account, error) {
	raw, err := rt.pctx.API().AsUser(asUser).Call(ctx, "users/show", map[string]any{"userId": userID})
	if err != nil {
		var apiErr *plugin.APIError
		if errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 {
			return nil, badRequest("利用者が見つかりません")
		}
		return nil, err
	}
	var a account
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	return &a, nil
}

type userBody struct {
	UserID string `json:"userId"`
}

type userResponse struct {
	// Remote is false for a local account (共有の対象外)。ローカルの利用者に
	// ついても、他のサーバーから届いた記録は Received に入る。そのサーバーの
	// 記録は、こちらの利用者の分だけが渡ってくる (#2916 の決定 4)。
	Remote bool `json:"remote"`
	// Shared is this server's record about the account, if any.
	Shared *Subject `json:"shared"`
	// Received are the records from approved peers.
	Received []Received `json:"received"`
	// Endorsement is this server's endorsement of the account, if any.
	Endorsement *Endorsement `json:"endorsement"`
	// CanEndorse is whether a moderator may endorse the account here: a
	// remote account with records from other servers that this server does
	// not share a record about (共有が賛同を兼ねる)。
	CanEndorse bool `json:"canEndorse"`
	// Tally counts the approved servers that report the account.
	Tally Tally `json:"tally"`
	// Posts are the threads on the records above (Shared and Received),
	// oldest first. 記録には recordOrigin と recordId で対応付ける。
	Posts []Post `json:"posts"`
	// Self is this server's host (自分の記録の recordOrigin)。
	Self string `json:"self"`
	// TTLDays is the expiry a new or renewed record gets.
	TTLDays int `json:"ttlDays"`
}

// routeUser returns what is known about one account, for the moderation
// page of that account.
func (rt *router) routeUser(req plugin.Request) (any, error) {
	ctx := req.Context()
	var body userBody
	if err := req.Bind(&body); err != nil || body.UserID == "" {
		return nil, badRequest("userId がありません")
	}
	a, err := rt.lookupUser(ctx, req.UserID(), body.UserID)
	if err != nil {
		return nil, err
	}
	db := rt.pctx.Storage().DB()
	settings, err := loadSettings(ctx, db)
	if err != nil {
		return nil, err
	}
	res := &userResponse{Received: []Received{}, TTLDays: settings.TTLDays, Posts: []Post{}}
	var host string
	if a.Host == nil {
		if host, err = rt.selfHost(ctx); err != nil {
			return nil, err
		}
	} else {
		h, ok := normalizeHost(*a.Host)
		if !ok {
			return res, nil
		}
		host = h
		res.Remote = true
		if res.Shared, err = sharedFor(ctx, db, host, a.Username); err != nil {
			return nil, err
		}
	}
	if res.Received, err = receivedFor(ctx, db, host, a.Username); err != nil {
		return nil, err
	}
	if res.Tally, err = tallyFor(ctx, db, host, a.Username); err != nil {
		return nil, err
	}
	// 自ホストが取れないときは、自分の記録のスレッドだけを出さない (画面全体を
	// 失敗させない)。取れた後はキャッシュされる。
	if self, err := rt.selfHost(ctx); err != nil {
		rt.pctx.Logger().Warn("modshare: meta lookup failed", "error", err)
	} else {
		res.Self = self
	}
	refs := make([]recordRef, 0, len(res.Received)+1)
	for _, r := range res.Received {
		refs = append(refs, recordRef{Origin: r.Origin, ID: r.ID})
	}
	if res.Shared != nil && res.Self != "" {
		refs = append(refs, recordRef{Origin: res.Self, ID: res.Shared.ID})
	}
	if res.Posts, err = threadsFor(ctx, db, res.Self, refs); err != nil {
		return nil, err
	}
	if res.Remote {
		if res.Endorsement, err = endorsedFor(ctx, db, host, a.Username); err != nil {
			return nil, err
		}
		res.CanEndorse = res.Shared == nil && (len(res.Received) > 0 || res.Endorsement != nil)
	}
	return res, nil
}

func (rt *router) routeShare(req plugin.Request) (any, error) {
	ctx := req.Context()
	var body struct {
		UserID   string `json:"userId"`
		Category string `json:"category"`
		Note     string `json:"note"`
	}
	if err := req.Bind(&body); err != nil || body.UserID == "" {
		return nil, badRequest("userId がありません")
	}
	if !validCategory(body.Category) {
		return nil, badRequest("種類が選べるものではありません")
	}
	body.Note = strings.TrimSpace(body.Note)
	if body.Note == "" {
		return nil, badRequest("内容を書いてください")
	}
	if !utf8.ValidString(body.Note) || utf8.RuneCountInString(body.Note) > maxNoteRunes {
		return nil, badRequest("内容は%d文字までにしてください", maxNoteRunes)
	}
	a, err := rt.lookupUser(ctx, req.UserID(), body.UserID)
	if err != nil {
		return nil, err
	}
	if a.Host == nil {
		return nil, badRequest("このサーバーの利用者は共有できません")
	}
	host, ok := normalizeHost(*a.Host)
	if !ok || !usernamePattern.MatchString(a.Username) || a.URI == nil || !validURI(*a.URI) {
		return nil, badRequest("この利用者は共有できません")
	}
	db := rt.pctx.Storage().DB()
	settings, err := loadSettings(ctx, db)
	if err != nil {
		return nil, err
	}
	sub, err := upsertShared(ctx, db, shareInput{
		URI: *a.URI, Username: a.Username, Host: host, Category: body.Category, Note: body.Note,
	}, settings.ttl())
	if err != nil {
		return nil, err
	}
	// 共有が賛同を兼ねるので、同じアカウントへの賛同は外す (二重に数えない)。
	if _, err := deleteEndorsedFor(ctx, db, host, a.Username); err != nil {
		return nil, err
	}
	rt.notify(ctx, host)
	return sub, nil
}

type idBody struct {
	ID string `json:"id"`
}

func (rt *router) routeStop(req plugin.Request) (any, error) {
	ctx := req.Context()
	var body idBody
	if err := req.Bind(&body); err != nil || !validID(body.ID) {
		return nil, badRequest("id がありません")
	}
	sub, err := stopShared(ctx, rt.pctx.Storage().DB(), body.ID)
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, plugin.ErrNotFound("記録が見つかりません")
	}
	rt.notify(ctx, sub.Host)
	return map[string]any{}, nil
}

func (rt *router) routeRenew(req plugin.Request) (any, error) {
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
	sub, err := renewShared(ctx, db, body.ID, settings.ttl())
	if err != nil {
		return nil, err
	}
	if sub == nil {
		return nil, plugin.ErrNotFound("記録が見つかりません")
	}
	rt.notify(ctx, sub.Host)
	return sub, nil
}

// notify queues the change notice. 積めなくても記録の変更は済んでいて、
// 相手は毎時の同期で取りに来るので、失敗はログに残すだけにする。
func (rt *router) notify(ctx context.Context, host string) {
	if err := enqueueNotify(ctx, rt.pctx, host); err != nil {
		rt.pctx.Logger().Warn("modshare: enqueue notify failed", "error", err)
	}
}

type sharedRow struct {
	Subject
	// Expiring is true when the record leaves the index within expiringWithin.
	Expiring bool `json:"expiring"`
	// Expired is true when the record is no longer in the index.
	Expired bool `json:"expired"`
}

type peerRow struct {
	Peer
	// Received is the number of live records from this peer.
	Received int `json:"received"`
	// Endorsements is the number of live endorsements from this peer.
	Endorsements int `json:"endorsements"`
	// Posts is the number of live posts from this peer.
	Posts int `json:"posts"`
}

type endorsedRow struct {
	Endorsement
	Expiring bool `json:"expiring"`
	Expired  bool `json:"expired"`
}

type stateResponse struct {
	Settings Settings    `json:"settings"`
	CanEdit  bool        `json:"canEdit"`
	Peers    []peerRow   `json:"peers"`
	Shared   []sharedRow `json:"shared"`
	// Endorsed are this server's endorsements.
	Endorsed []endorsedRow `json:"endorsed"`
	// Approved is the number of approved peers.
	Approved int `json:"approved"`
}

func (rt *router) routeState(req plugin.Request) (any, error) {
	ctx := req.Context()
	db := rt.pctx.Storage().DB()
	s, err := loadSettings(ctx, db)
	if err != nil {
		return nil, err
	}
	res := &stateResponse{Settings: s, CanEdit: req.IsAdministrator(), Peers: []peerRow{}, Shared: []sharedRow{}, Endorsed: []endorsedRow{}}
	peers, err := listPeers(ctx, db)
	if err != nil {
		return nil, err
	}
	counts, err := countByOrigin(ctx, db, "received")
	if err != nil {
		return nil, err
	}
	ecounts, err := countByOrigin(ctx, db, "endorsements")
	if err != nil {
		return nil, err
	}
	pcounts, err := countByOrigin(ctx, db, "posts")
	if err != nil {
		return nil, err
	}
	for _, p := range peers {
		res.Peers = append(res.Peers, peerRow{Peer: p, Received: counts[p.Host], Endorsements: ecounts[p.Host], Posts: pcounts[p.Host]})
		if p.Status == statusApproved {
			res.Approved++
		}
	}
	shared, err := listShared(ctx, db)
	if err != nil {
		return nil, err
	}
	t := now()
	for _, sub := range shared {
		res.Shared = append(res.Shared, sharedRow{
			Subject:  sub,
			Expired:  !sub.ExpiresAt.After(t),
			Expiring: sub.ExpiresAt.After(t) && sub.ExpiresAt.Sub(t) <= expiringWithin,
		})
	}
	endorsed, err := listEndorsed(ctx, db)
	if err != nil {
		return nil, err
	}
	for _, e := range endorsed {
		res.Endorsed = append(res.Endorsed, endorsedRow{
			Endorsement: e,
			Expired:     !e.ExpiresAt.After(t),
			Expiring:    e.ExpiresAt.After(t) && e.ExpiresAt.Sub(t) <= expiringWithin,
		})
	}
	return res, nil
}

func (rt *router) routeSaveSettings(req plugin.Request) (any, error) {
	ctx := req.Context()
	db := rt.pctx.Storage().DB()
	var body struct {
		Settings json.RawMessage `json:"settings"`
	}
	if err := req.Bind(&body); err != nil || len(body.Settings) == 0 || string(body.Settings) == "null" {
		return nil, badRequest("設定を読めません")
	}
	// 今の設定の上に重ねる。後から足した項目を知らない古い画面から保存しても、
	// その項目が黙ってゼロ値に戻らないようにするため。
	s, err := loadSettings(ctx, db)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body.Settings, &s); err != nil {
		return nil, badRequest("設定を読めません")
	}
	if err := s.validate(); err != nil {
		return nil, badRequest("%s", err.Error())
	}
	if err := saveSettings(ctx, db, s); err != nil {
		return nil, err
	}
	return rt.routeState(req)
}

// routeSetPeer approves, holds, rejects or forgets a peer.
func (rt *router) routeSetPeer(req plugin.Request) (any, error) {
	ctx := req.Context()
	var body struct {
		Host   string `json:"host"`
		Status string `json:"status"`
	}
	if err := req.Bind(&body); err != nil {
		return nil, badRequest("読めません")
	}
	host, ok := normalizeHost(body.Host)
	if !ok {
		return nil, badRequest("ホスト名の形ではありません (例: remote.example)")
	}
	db := rt.pctx.Storage().DB()
	switch body.Status {
	case statusApproved, statusPending, statusRejected:
		if err := setPeerStatus(ctx, db, host, body.Status); err != nil {
			return nil, err
		}
		if body.Status == statusApproved {
			// 承認したらすぐに取りに行く。こちらが承認したことを相手にも
			// 知らせ、向こうの一覧に保留として出るようにする。
			if err := enqueueSyncPeer(ctx, rt.pctx, host); err != nil {
				rt.pctx.Logger().Warn("modshare: enqueue sync failed", "host", host, "error", err)
			}
			if _, err := rt.pctx.Peer().Send(ctx, host, request{Op: opNotify}); err != nil {
				rt.pctx.Logger().Info("modshare: notify on approval failed", "host", host, "error", err)
			}
		}
	case "":
		if err := deletePeer(ctx, db, host); err != nil {
			return nil, err
		}
	default:
		return nil, badRequest("status が選べるものではありません")
	}
	return rt.routeState(req)
}

type peerInfo struct {
	// HasPlugin is whether the peer declares this plugin (nodeinfo).
	HasPlugin bool `json:"hasPlugin"`
	// HasPluginUnknown is true when the check failed (nodeinfo を取れなかった)。
	HasPluginUnknown bool `json:"hasPluginUnknown"`
	// Known is whether this server has an instance row for the host.
	Known          bool `json:"known"`
	FollowingCount int  `json:"followingCount"`
	FollowersCount int  `json:"followersCount"`
	// NotesCount and UsersCount are what this server has seen of the host.
	NotesCount int `json:"notesCount"`
	UsersCount int `json:"usersCount"`
}

// peerInfoTimeout bounds the lookup. nodeinfo の取得を待つことがある。
const peerInfoTimeout = 15 * time.Second

// routePeerInfo returns what helps an operator decide on a peer: whether it
// runs this plugin, and the follow relations with it. 判断は運営者が行う
// (「連合している」は信頼の代わりにならない。#2916 の決定 5)。
func (rt *router) routePeerInfo(req plugin.Request) (any, error) {
	ctx, cancel := context.WithTimeout(req.Context(), peerInfoTimeout)
	defer cancel()
	var body struct {
		Host string `json:"host"`
	}
	if err := req.Bind(&body); err != nil {
		return nil, badRequest("読めません")
	}
	host, ok := normalizeHost(body.Host)
	if !ok {
		return nil, badRequest("ホスト名の形ではありません")
	}
	info := &peerInfo{}
	if has, err := rt.pctx.Peer().Has(ctx, host); err == nil {
		info.HasPlugin = has
	} else {
		info.HasPluginUnknown = true
	}
	raw, err := rt.pctx.API().AsUser(req.UserID()).Call(ctx, "federation/show-instance", map[string]any{"host": host})
	if err != nil {
		return nil, err
	}
	// 本体は、知らないホストには 204 (本文なし) を返す。
	if len(raw) == 0 || string(raw) == "null" {
		return info, nil
	}
	var inst *struct {
		FollowingCount int `json:"followingCount"`
		FollowersCount int `json:"followersCount"`
		NotesCount     int `json:"notesCount"`
		UsersCount     int `json:"usersCount"`
	}
	if err := json.Unmarshal(raw, &inst); err != nil {
		return nil, err
	}
	if inst != nil {
		info.Known = true
		info.FollowingCount = inst.FollowingCount
		info.FollowersCount = inst.FollowersCount
		info.NotesCount = inst.NotesCount
		info.UsersCount = inst.UsersCount
	}
	return info, nil
}
