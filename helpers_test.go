package modshare

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/elythia-network/elythia/plugin"
	"github.com/elythia-network/elythia/plugin/plugintest"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

/*
 * テストの道具。
 *
 * DB は本物の PostgreSQL を使い、サーバーごとに別の schema を持たせる。
 * peer は plugintest の記録を、もう一方の受け口へ手で運ぶ (pump)。本体の API は
 * フェイクにする。
 */

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func testDB(t *testing.T, schema string) *sql.DB {
	t.Helper()
	base := fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable",
		envOr("TEST_DB_HOST", "localhost"), envOr("TEST_DB_PORT", "5432"),
		envOr("TEST_DB_USER", "mk"), envOr("TEST_DB_PASS", "mk"),
		envOr("TEST_DB_NAME", "misskey_test"))
	admin, err := sql.Open("pgx", base)
	require.NoError(t, err)
	defer admin.Close() //nolint:errcheck // 使い捨て
	if err := admin.Ping(); err != nil {
		if os.Getenv("MK_PLUGIN_TESTS_REQUIRE_DB") != "" {
			t.Fatalf("PostgreSQL に接続できません (MK_PLUGIN_TESTS_REQUIRE_DB が設定されているので skip しません): %v", err)
		}
		t.Skipf("PostgreSQL に接続できません: %v", err)
	}
	for _, q := range []string{`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`, `CREATE SCHEMA ` + schema} {
		_, err := admin.Exec(q)
		require.NoError(t, err)
	}
	db, err := sql.Open("pgx", base+" search_path="+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = db.Close()
		if a, err := sql.Open("pgx", base); err == nil {
			_, _ = a.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`)
			_ = a.Close()
		}
	})
	return db
}

func setClock(t *testing.T, at time.Time) {
	t.Helper()
	prev := now
	now = func() time.Time { return at }
	t.Cleanup(func() { now = prev })
}

// ---- 本体の API のフェイク ----

type fakeUser struct {
	ID       string
	Username string
	Host     string // 空はローカル
	URI      string
}

type fakeAPI struct {
	mu        sync.Mutex
	users     map[string]fakeUser
	instances map[string]map[string]any
	self      string
	// metaFails makes meta fail, as when the self host cannot be read.
	metaFails bool
}

func newFakeAPI(users ...fakeUser) *fakeAPI {
	f := &fakeAPI{users: map[string]fakeUser{}, instances: map[string]map[string]any{}}
	for _, u := range users {
		f.users[u.ID] = u
	}
	return f
}

func (f *fakeAPI) Anonymous() plugin.Caller       { return fakeCaller{f: f} }
func (f *fakeAPI) AsUser(id string) plugin.Caller { return fakeCaller{f: f, as: id} }
func (f *fakeAPI) user(id string) (fakeUser, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[id]
	return u, ok
}
func (f *fakeAPI) instance(h string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.instances[h]
}

type fakeCaller struct {
	f  *fakeAPI
	as string
}

func (c fakeCaller) Call(_ context.Context, endpoint string, params any) (json.RawMessage, error) {
	p, _ := params.(map[string]any)
	switch endpoint {
	case "users/show":
		id, _ := p["userId"].(string)
		u, ok := c.f.user(id)
		if !ok {
			return nil, &plugin.APIError{Endpoint: endpoint, Status: http.StatusBadRequest, Body: json.RawMessage(`{"error":{"code":"NO_SUCH_USER"}}`)}
		}
		out := map[string]any{"id": u.ID, "username": u.Username, "host": nil, "uri": nil}
		if u.Host != "" {
			out["host"] = u.Host
			out["uri"] = u.URI
		}
		return json.Marshal(out)
	case "federation/show-instance":
		h, _ := p["host"].(string)
		inst := c.f.instance(h)
		if inst == nil {
			// 本体は知らないホストに 204 を返し、プラグインの Call は本文なしを
			// (nil, nil) で返す。
			return nil, nil
		}
		return json.Marshal(inst)
	case "meta":
		if c.f.metaFails {
			return nil, fmt.Errorf("fakeAPI: meta is down")
		}
		return json.Marshal(map[string]any{"uri": "https://" + c.f.self})
	}
	return nil, fmt.Errorf("fakeAPI: unexpected endpoint %s", endpoint)
}

// ---- 2 つのサーバー ----

// node is one Elythia server with this plugin.
type node struct {
	t      *testing.T
	host   string
	h      *plugintest.Harness
	api    *fakeAPI
	db     *sql.DB
	routes plugintest.Handlers
	jobs   *plugintest.JobSet
	// sent is how many of h.PeerSends() were already carried.
	sent int
	// enq is how many of h.Enqueues() were already run.
	enq int
}

func newNode(t *testing.T, host string, peers []string, users ...fakeUser) *node {
	t.Helper()
	schema := "plugin_modshare_test_" + sanitize(host)
	db := testDB(t, schema)
	api := newFakeAPI(users...)
	api.self = host
	h := plugintest.New(t).WithName(Name).WithDB(db).WithAPI(api).WithPeers(peers...)
	n := &node{t: t, host: host, h: h, api: api, db: db}
	h.Peer(Plugin)
	n.routes = h.Routes(Plugin)
	n.jobs = h.Jobs(Plugin)
	return n
}

func sanitize(h string) string {
	out := []byte{}
	for _, c := range []byte(h) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			out = append(out, c)
		} else {
			out = append(out, '_')
		}
	}
	return string(out)
}

func (n *node) call(key string, req plugintest.Request) (any, error) {
	n.t.Helper()
	return n.routes.Call(n.t, key, req)
}

func (n *node) mod(key string, body any) (any, error) {
	n.t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(n.t, err)
	return n.call(key, plugintest.Request{UserID: "mod1", Moderator: true, Body: string(raw)})
}

func (n *node) admin(key string, body any) (any, error) {
	n.t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(n.t, err)
	return n.call(key, plugintest.Request{UserID: "admin1", Administrator: true, Body: string(raw)})
}

func (n *node) mustAdmin(key string, body any) any {
	n.t.Helper()
	res, err := n.admin(key, body)
	require.NoError(n.t, err)
	return res
}

func (n *node) mustMod(key string, body any) any {
	n.t.Helper()
	res, err := n.mod(key, body)
	require.NoError(n.t, err)
	return res
}

// runQueued runs the jobs enqueued since the last call. 遅延と重複排除は
// 本体が行うので、ここでは積まれた順に 1 回ずつ走らせる。
func (n *node) runQueued() int {
	n.t.Helper()
	all := n.h.Enqueues()
	ran := 0
	for _, e := range all[n.enq:] {
		require.NoError(n.t, n.jobs.Run(n.t, e.Name, string(e.Payload)))
		ran++
	}
	n.enq = len(all)
	return ran
}

// network carries peer messages between nodes until nothing moves.
type network struct {
	t     *testing.T
	nodes map[string]*node
	// maxBody is the largest request or reply seen.
	maxBody int
	// messages counts the carried requests.
	messages int
	// maxInFlight is the most requests one node had waiting for one host at
	// the same time.
	maxInFlight int
}

func newNetwork(t *testing.T, nodes ...*node) *network {
	nw := &network{t: t, nodes: map[string]*node{}}
	for _, n := range nodes {
		nw.nodes[n.host] = n
	}
	return nw
}

// pump delivers pending sends and replies, and runs queued jobs, until the
// network is quiet.
func (nw *network) pump() {
	nw.t.Helper()
	for range 100000 {
		moved := false
		for _, n := range nw.nodes {
			if n.runQueued() > 0 {
				moved = true
			}
			sends := n.h.PeerSends()
			waiting := map[string]int{}
			for _, s := range sends[n.sent:] {
				waiting[s.Host]++
				nw.maxInFlight = max(nw.maxInFlight, waiting[s.Host])
			}
			for _, s := range sends[n.sent:] {
				moved = true
				nw.messages++
				nw.note(len(s.Payload) + envelope)
				dst, ok := nw.nodes[s.Host]
				if !ok {
					continue
				}
				var payload any
				require.NoError(nw.t, json.Unmarshal(s.Payload, &payload))
				reply, err := dst.h.DeliverPeer(n.host, payload)
				if err != nil {
					nw.t.Logf("peer %s -> %s failed: %v", n.host, s.Host, err)
					continue
				}
				if reply == nil {
					continue
				}
				raw, err := json.Marshal(reply)
				require.NoError(nw.t, err)
				nw.note(len(raw) + envelope)
				require.NoError(nw.t, n.h.DeliverPeerReply(s.Host, s.ID, json.RawMessage(raw)))
			}
			n.sent = len(sends)
		}
		if !moved {
			return
		}
	}
	nw.t.Fatal("network did not settle")
}

// envelope is a generous allowance for the host's wrapping of the payload
// ({"id":...,"payload":...})。上限と比べるのは包んだ後の大きさなので、余裕を
// 足して測る。
const envelope = 256

func (nw *network) note(size int) {
	if size > nw.maxBody {
		nw.maxBody = size
	}
}

// sync runs the scheduled sync on every node and settles the network.
func (nw *network) sync() {
	nw.t.Helper()
	for _, n := range nw.nodes {
		require.NoError(nw.t, n.jobs.Run(nw.t, jobSync, "{}"))
	}
	nw.pump()
}

func receivedCount(t *testing.T, db *sql.DB, origin string) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM received WHERE origin = $1`, origin).Scan(&n))
	return n
}

func decode[T any](t *testing.T, v any) T {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	var out T
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func plugintestRequest(userID string, moderator, administrator bool) plugintest.Request {
	return plugintest.Request{UserID: userID, Moderator: moderator, Administrator: administrator, Body: "{}"}
}
