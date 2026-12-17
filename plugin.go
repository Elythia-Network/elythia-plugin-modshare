// Package modshare is an Elythia server plugin that shares moderation records
// about remote users between Elythia servers whose operators approved each
// other.
//
// 受け取った記録は助言として表示するだけで、凍結などの処分は一切しない。
// 経路は本体の peer (Elythia 同士に閉じた HTTP) で、ActivityPub には出さない。
// 設計は Elythia-Network/elythia#2916。記録の共有は #4428、賛同は #4430、
// やりとりは #4429。
package modshare

import (
	"time"

	"github.com/elythia-network/elythia/plugin"
)

// Name is the plugin name. URL のパス・キュー・schema・peer の宛先に使われる。
const Name = "modshare"

// Plugin is the entry point referenced by the generated registration code.
var Plugin = plugin.Definition{
	Name:       Name,
	Version:    "0.3.0",
	APIVersion: plugin.APIVersion,
	Migrations: migrations,
	Routes:     routes,
	Jobs:       jobs,
	Peered:     true,
	Peer:       peer,
}

// now is the clock. テストで期限を動かすために差し替える。
var now = time.Now

var migrations = []plugin.Migration{
	{Version: 1, SQL: `
CREATE TABLE settings (
	id         smallint PRIMARY KEY CHECK (id = 1),
	data       jsonb NOT NULL,
	updated_at timestamptz NOT NULL DEFAULT now()
);

-- 相手のサーバー。host は本体の peer が渡す正規形 (小文字・既定のポートなし)。
--
-- status:
--   pending   向こうから届いたが、まだ運営者が判断していない
--   approved  運営者が承認した。記録を全件渡し、受け取った記録を表示する
--   rejected  運営者が拒否した。何も渡さない
CREATE TABLE peers (
	host           text PRIMARY KEY,
	status         text NOT NULL CHECK (status IN ('pending', 'approved', 'rejected')),
	first_seen_at  timestamptz NOT NULL DEFAULT now(),
	updated_at     timestamptz NOT NULL DEFAULT now(),
	last_synced_at timestamptz,
	-- 同期の連鎖の状態。1 つの相手との同期は 1 本だけにする。
	--   sync_budget     残りの通数 (0 は同期していない)。終わらない連鎖を止める
	--   sync_active_at  連鎖が最後に進んだ時刻。途中で止まった連鎖を見分ける
	--   sync_gen        連鎖の世代。始めるたびに 1 つ進める
	--   sync_step       今の世代で、次に応答を待っている通の番号
	-- 要求に (世代, 番号) を付けて相手にそのまま返させ、今の連鎖の今の通への
	-- 応答だけで先へ進む。応答が二重に届いても、古い連鎖の応答が遅れて
	-- 届いても、連鎖は分かれない。
	sync_budget    integer NOT NULL DEFAULT 0,
	sync_active_at timestamptz,
	sync_gen       bigint NOT NULL DEFAULT 0,
	sync_step      integer NOT NULL DEFAULT 0
);

-- このサーバーが共有している記録。「共有を停止」は行を消す (次の同期で
-- 受け側からも消える)。id は index を区切るので、並びを照合順序に左右され
-- ないよう COLLATE "C" にする。
CREATE TABLE shared (
	id         text COLLATE "C" PRIMARY KEY,
	uri        text NOT NULL,
	username   text NOT NULL,
	host       text NOT NULL,
	category   text NOT NULL,
	note       text NOT NULL,
	version    bigint NOT NULL,
	created_at timestamptz NOT NULL,
	updated_at timestamptz NOT NULL,
	expires_at timestamptz NOT NULL
);
CREATE UNIQUE INDEX shared_target ON shared (host, lower(username));

-- 他のサーバーから受け取った記録。origin は署名で確定した送り手。
CREATE TABLE received (
	origin      text NOT NULL,
	id          text COLLATE "C" NOT NULL,
	uri         text NOT NULL,
	username    text NOT NULL,
	host        text NOT NULL,
	category    text NOT NULL,
	note        text NOT NULL,
	version     bigint NOT NULL,
	created_at  timestamptz NOT NULL,
	updated_at  timestamptz NOT NULL,
	expires_at  timestamptz NOT NULL,
	received_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (origin, id)
);
CREATE INDEX received_target ON received (host, lower(username));
`},
	{Version: 2, SQL: `
-- 賛同 (Elythia-Network/elythia#4430)。単位はアカウントで、本文は持たない。
-- endorsed はこのサーバーの賛同、endorsements は他のサーバーから受け取った賛同。
CREATE TABLE endorsed (
	id         text COLLATE "C" PRIMARY KEY,
	host       text NOT NULL,
	username   text NOT NULL,
	created_at timestamptz NOT NULL,
	updated_at timestamptz NOT NULL,
	expires_at timestamptz NOT NULL
);
CREATE UNIQUE INDEX endorsed_target ON endorsed (host, lower(username));

CREATE TABLE endorsements (
	origin      text NOT NULL,
	id          text COLLATE "C" NOT NULL,
	host        text NOT NULL,
	username    text NOT NULL,
	expires_at  timestamptz NOT NULL,
	received_at timestamptz NOT NULL,
	PRIMARY KEY (origin, id)
);
CREATE INDEX endorsements_target ON endorsements (host, lower(username));

-- 連鎖が記録を読み終え、その後の一覧 (賛同・投稿) を読んでいるか。前の版の
-- 相手は知らない op に応答しないので、この段階で止まった連鎖は早めに取り直す。
ALTER TABLE peers ADD COLUMN sync_endorsing boolean NOT NULL DEFAULT false;
`},
	{Version: 3, SQL: `
-- やりとり (Elythia-Network/elythia#4429)。記録ごとのスレッドの投稿。
-- posted はこのサーバーの投稿、posts は他のサーバーから受け取った投稿。
-- record_origin / record_id は投稿先の記録 (発信元のホストと記録の id)、
-- subject_host は記録の対象のアカウントのホスト (渡す範囲を決める)。
CREATE TABLE posted (
	id            text COLLATE "C" PRIMARY KEY,
	record_origin text NOT NULL,
	record_id     text NOT NULL,
	subject_host  text NOT NULL,
	-- own_record は投稿先がこのサーバーの記録か。承認していない相手には、
	-- 自分の記録への投稿だけを渡す (他の発信元の記録の存在を伝えないため)。
	own_record    boolean NOT NULL,
	body          text NOT NULL,
	created_at    timestamptz NOT NULL,
	expires_at    timestamptz NOT NULL
);
CREATE INDEX posted_record ON posted (record_origin, record_id);

CREATE TABLE posts (
	origin        text NOT NULL,
	id            text COLLATE "C" NOT NULL,
	record_origin text NOT NULL,
	record_id     text NOT NULL,
	subject_host  text NOT NULL,
	body          text NOT NULL,
	created_at    timestamptz NOT NULL,
	expires_at    timestamptz NOT NULL,
	received_at   timestamptz NOT NULL,
	PRIMARY KEY (origin, id)
);
CREATE INDEX posts_record ON posts (record_origin, record_id);
`},
	{Version: 4, SQL: `
-- 管理ページの届いた記録の一覧 (Elythia-Network/elythia#4474) の並び。
CREATE INDEX received_recent ON received (updated_at DESC, origin DESC, id DESC);
`},
}
