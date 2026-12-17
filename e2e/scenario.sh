#!/bin/sh
# The e2e scenario. Runs in the `runner` service against three Elythia
# servers (alpha, beta, gamma) that run this plugin.
#
#   alpha  記録を共有する側
#   beta   alpha と互いに承認して、記録を受け取る側
#   gamma  記録の対象のアカウント (bob) の持ち主。途中まで alpha も beta も
#          gamma を承認しない (手順 6 で承認する)
#
# beta は bob に賛同し、alpha がそれを数える (#4430)。
#
# 期待と違えば、理由を出して 0 以外で終わる。
set -eu

PASS=e2e-pass-123
# 知らせ (notify) と相手の同期は、それぞれ 30 秒遅らせて積まれる。届くまでに
# 1 分ほどかかるので、余裕を見て待つ。
WAIT=${E2E_WAIT:-180}

step() { echo "==> $*"; }
fail() { echo "FAIL: $*" >&2; exit 1; }

# api <host> <endpoint> <json> [token]: prints the body; fails on a non-2xx.
api() {
  body=$3
  if [ -n "${4:-}" ]; then body=$(printf '%s' "$body" | jq -c --arg t "$4" '. + {i: $t}'); fi
  out=$(curl -sS -m 30 --cacert /certs/bundle.pem -H 'Content-Type: application/json' \
    -X POST "https://$1/api/$2" -d "$body" -w '\n%{http_code}')
  code=$(printf '%s' "$out" | tail -n 1)
  resp=$(printf '%s' "$out" | sed '$d')
  case $code in
    2*) printf '%s' "$resp" ;;
    *) fail "$1 $2 -> $code $resp" ;;
  esac
}

# until_true <description> <command...>: retries the command until it
# succeeds or WAIT seconds pass.
until_true() {
  desc=$1; shift
  end=$(($(date +%s) + WAIT))
  while ! "$@" >/dev/null 2>&1; do
    [ "$(date +%s)" -lt "$end" ] || fail "timed out: $desc"
    sleep 3
  done
  echo "    ok: $desc"
}

eq() { [ "$1" = "$2" ]; }

# need <value> <what>: fails when a value read from a response is empty.
# $(...) の中の fail はサブシェルを抜けるだけなので、受け取った後に確かめる。
need() { [ -n "$1" ] && [ "$1" != null ] || fail "could not read $2"; }

# ---- 準備 ----

step "wait for the servers"
for h in alpha beta gamma; do
  until_true "$h is up" curl -sf -m 10 --cacert /certs/bundle.pem "https://$h/api/meta" -X POST -H 'Content-Type: application/json' -d '{}'
done

step "1. every server declares the plugin in nodeinfo"
for h in alpha beta gamma; do
  got=$(curl -sS -m 30 --cacert /certs/bundle.pem "https://$h/nodeinfo/2.1" | jq -c '.metadata.elythiaPlugins')
  echo "$got" | jq -e 'index("modshare") != null' >/dev/null || fail "$h nodeinfo plugins: $got"
done

step "create the administrators and allow federation"
for h in alpha beta gamma; do
  tok=$(api "$h" admin/accounts/create "{\"username\":\"admin\",\"password\":\"$PASS\"}" | jq -r .token)
  [ -n "$tok" ] && [ "$tok" != null ] || fail "no token on $h"
  eval "TOK_$h=\$tok"
  # 新しい DB の連合の設定は none なので、他のサーバーのアカウントを引けない。
  api "$h" admin/update-meta '{"federation":"all"}' "$tok" >/dev/null
done

step "create bob on gamma and dave on beta"
BOB_GAMMA=$(api gamma admin/accounts/create "{\"username\":\"bob\",\"password\":\"$PASS\"}" "$TOK_gamma" | jq -r .id)
api beta admin/accounts/create "{\"username\":\"dave\",\"password\":\"$PASS\"}" "$TOK_beta" >/dev/null
resolve() { api "$1" ap/show "{\"uri\":\"$2\"}" "$3" | jq -r .object.id; }
BOB_ALPHA=$(resolve alpha https://gamma/@bob "$TOK_alpha")
BOB_BETA=$(resolve beta https://gamma/@bob "$TOK_beta")
DAVE_ALPHA=$(resolve alpha https://beta/@dave "$TOK_alpha")
need "$BOB_GAMMA" "bob on gamma"; need "$BOB_ALPHA" "bob on alpha"; need "$BOB_BETA" "bob on beta"; need "$DAVE_ALPHA" "dave on alpha"
echo "    bob: gamma=$BOB_GAMMA alpha=$BOB_ALPHA beta=$BOB_BETA, dave: alpha=$DAVE_ALPHA"

# ---- シナリオ ----

ms() { api "$1" "plugin/modshare/$2" "$3" "$4"; }
# received <host> <userId> <token>: the records shown for that account.
received() { ms "$1" user "{\"userId\":\"$2\"}" "$3" | jq -c '[.received[] | {origin, host, username, note, version}]'; }

step "2. alpha and beta approve each other; a record alpha shares reaches beta"
ms alpha admin/peer '{"host":"beta","status":"approved"}' "$TOK_alpha" >/dev/null
ms beta admin/peer '{"host":"alpha","status":"approved"}' "$TOK_beta" >/dev/null
BOB_RECORD=$(ms alpha share "{\"userId\":\"$BOB_ALPHA\",\"category\":\"spam\",\"note\":\"first\"}" "$TOK_alpha" | jq -r .id)
need "$BOB_RECORD" "the shared record"
bob_on_beta() { received beta "$BOB_BETA" "$TOK_beta" | jq -e "length == 1 and .[0].origin == \"alpha\" and .[0].note == \"$1\" and .[0].version == $2" ; }
until_true "beta shows alpha's record about bob" bob_on_beta first 1

step "3. an update reaches beta with a new version"
v=$(ms alpha share "{\"userId\":\"$BOB_ALPHA\",\"category\":\"spam\",\"note\":\"second\"}" "$TOK_alpha" | jq -r .version)
eq "$v" 2 || fail "version after update: $v"
until_true "beta shows the update" bob_on_beta second 2

step "4. gamma (bob's server) sees alpha as pending, and after approving gets only its own users' records"
ms alpha share "{\"userId\":\"$DAVE_ALPHA\",\"category\":\"harassment\",\"note\":\"about dave\"}" "$TOK_alpha" >/dev/null
alpha_pending_on_gamma() { ms gamma admin/state '{}' "$TOK_gamma" | jq -e '[.peers[] | select(.host == "alpha" and .status == "pending")] | length == 1'; }
until_true "gamma lists alpha as pending" alpha_pending_on_gamma
ms gamma admin/peer '{"host":"alpha","status":"approved"}' "$TOK_gamma" >/dev/null
bob_on_gamma() {
  ms gamma user "{\"userId\":\"$BOB_GAMMA\"}" "$TOK_gamma" |
    jq -e '.remote == false and .shared == null and (.received | length == 1 and .[0].origin == "alpha" and .[0].note == "second")'
}
until_true "gamma shows the record on its local bob" bob_on_gamma
# beta には dave の記録も届く (beta は承認されている)。gamma には届かない。
dave_on_beta() { ms beta admin/state '{}' "$TOK_beta" | jq -e '[.peers[] | select(.host == "alpha")][0].received == 2'; }
until_true "beta has both records" dave_on_beta
n=$(ms gamma admin/state '{}' "$TOK_gamma" | jq '[.peers[] | select(.host == "alpha")][0].received')
eq "$n" 1 || fail "gamma should hold only the record about its own user, holds $n"

step "4b. beta lists the received records on the admin page, newest first, and filters them (#4474)"
listed() { ms beta admin/received "$1" "$TOK_beta"; }
# dave の記録は bob の更新の後に共有したので、先に並ぶ。賛同する前の「まだ賛同して
# いないもの」には bob だけが出る (dave は beta の利用者で、賛同の対象ではない)
listed '{"unendorsed":true}' | jq -e '[.items[] | .username] == ["bob"]' >/dev/null || fail "beta's unendorsed list before endorsing: $(listed '{"unendorsed":true}')"
listed '{}' | jq -e '[.items[] | .username] == ["dave","bob"] and (.items | all(.origin == "alpha")) and .next == null' >/dev/null ||
  fail "beta's list: $(listed '{}')"
listed '{"account":"@bob@gamma"}' | jq -e '[.items[] | .note] == ["second"] and .items[0].tally.reporting == 1' >/dev/null ||
  fail "beta's list filtered by bob: $(listed '{"account":"@bob@gamma"}')"
p1=$(listed '{"limit":1}')
echo "$p1" | jq -e '(.items | length) == 1 and .next != null' >/dev/null || fail "the first page: $p1"
listed "{\"limit\":1,\"until\":$(echo "$p1" | jq -c .next)}" | jq -e '[.items[] | .username] == ["bob"] and .next == null' >/dev/null ||
  fail "the second page"

step "5. beta endorses bob; alpha counts beta among the approved servers (#4430)"
v=$(ms beta user "{\"userId\":\"$BOB_BETA\"}" "$TOK_beta")
echo "$v" | jq -e '.canEndorse == true and .tally.approved == 1 and .tally.reporting == 1' >/dev/null || fail "beta's view before endorsing: $v"
ENDORSEMENT=$(ms beta endorse "{\"userId\":\"$BOB_BETA\"}" "$TOK_beta" | jq -r .id)
need "$ENDORSEMENT" "the endorsement"
# 賛同したアカウントは、一覧の「まだ賛同していないもの」から外れる。dave は beta の
# 利用者で、賛同の対象ではないので、初めから出ない (#4474)
listed '{"unendorsed":true}' | jq -e '.items == []' >/dev/null || fail "beta's unendorsed list: $(listed '{"unendorsed":true}')"
beta_endorses_on_alpha() {
  ms alpha user "{\"userId\":\"$BOB_ALPHA\"}" "$TOK_alpha" |
    jq -e '.tally.approved == 1 and .tally.reporting == 1 and .tally.reporters[0].host == "beta" and .tally.reporters[0].endorsed == true'
}
until_true "alpha counts beta's endorsement" beta_endorses_on_alpha
# 賛同は bob のサーバー (gamma) にも伝わる。gamma の一覧に beta が保留として
# 並び、承認すると、ローカルの bob に数が出る。
beta_pending_on_gamma() { ms gamma admin/state '{}' "$TOK_gamma" | jq -e '[.peers[] | select(.host == "beta" and .status == "pending")] | length == 1'; }
until_true "gamma lists beta as pending" beta_pending_on_gamma
ms gamma admin/peer '{"host":"beta","status":"approved"}' "$TOK_gamma" >/dev/null
beta_endorses_on_gamma() {
  ms gamma user "{\"userId\":\"$BOB_GAMMA\"}" "$TOK_gamma" |
    jq -e '.tally.approved == 2 and ([.tally.reporters[] | select(.host == "beta" and .endorsed)] | length == 1)'
}
until_true "gamma counts beta's endorsement on its local bob" beta_endorses_on_gamma
ms beta unendorse "{\"id\":\"$ENDORSEMENT\"}" "$TOK_beta" >/dev/null
no_endorsement_on_alpha() { ms alpha user "{\"userId\":\"$BOB_ALPHA\"}" "$TOK_alpha" | jq -e '.tally.reporting == 0'; }
until_true "alpha no longer counts beta after it stops endorsing" no_endorsement_on_alpha
no_endorsement_on_gamma() {
  ms gamma user "{\"userId\":\"$BOB_GAMMA\"}" "$TOK_gamma" | jq -e '[.tally.reporters[] | select(.host == "beta")] | length == 0'
}
until_true "gamma no longer counts beta either" no_endorsement_on_gamma

step "6. beta writes in the thread of alpha's record; alpha and gamma show it (#4429)"
POST_ID=$(ms beta post "{\"recordOrigin\":\"alpha\",\"recordId\":\"$BOB_RECORD\",\"body\":\"seen here too\"}" "$TOK_beta" | jq -r .id)
need "$POST_ID" "the post"
post_on() {
  ms "$1" user "{\"userId\":\"$2\"}" "$3" |
    jq -e '[.posts[] | select(.author == "beta" and .body == "seen here too" and .recordOrigin == "alpha")] | length == 1'
}
until_true "alpha shows beta's post" post_on alpha "$BOB_ALPHA" "$TOK_alpha"
# beta から見て gamma は承認していない相手なので、他の発信元 (alpha) の記録への
# 投稿は渡さない。beta が gamma を承認すると渡る。渡らないことは、gamma が
# 投稿の後に beta と同期を終えたのを待ってから確かめる (待たないと、まだ同期して
# いないだけで通ってしまう)。
since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
# 同期が最後 (投稿の段階) まで終わったこと: 記録の同期の日時が since より後で、
# 同期中でない。
gamma_synced_beta() {
  ms gamma admin/state '{}' "$TOK_gamma" |
    jq -e --arg t "$since" '[.peers[] | select(.host == "beta" and .lastSyncedAt != null and .lastSyncedAt > $t and .syncing == false)] | length == 1'
}
ms beta endorse "{\"userId\":\"$BOB_BETA\"}" "$TOK_beta" >/dev/null # gamma への知らせを起こす
until_true "gamma finished a sync with beta after the post" gamma_synced_beta
post_on gamma "$BOB_GAMMA" "$TOK_gamma" >/dev/null 2>&1 && fail "gamma got beta's post on alpha's record before beta approved gamma"
# 同じ同期で届いたもの (beta の賛同) が届いていることも確かめる。
ms gamma user "{\"userId\":\"$BOB_GAMMA\"}" "$TOK_gamma" |
  jq -e '[.tally.reporters[] | select(.host == "beta" and .endorsed)] | length == 1' >/dev/null ||
  fail "gamma did not get beta's endorsement in the same sync"
ms beta admin/peer '{"host":"gamma","status":"approved"}' "$TOK_beta" >/dev/null
until_true "gamma shows beta's post after beta approves gamma" post_on gamma "$BOB_GAMMA" "$TOK_gamma"
# gamma (bob のサーバー) が反論を書く。alpha は gamma を承認すると、それを見る。
ms gamma post "{\"recordOrigin\":\"alpha\",\"recordId\":\"$BOB_RECORD\",\"body\":\"rebuttal\"}" "$TOK_gamma" >/dev/null
ms alpha admin/peer '{"host":"gamma","status":"approved"}' "$TOK_alpha" >/dev/null
rebuttal_on_alpha() {
  ms alpha user "{\"userId\":\"$BOB_ALPHA\"}" "$TOK_alpha" |
    jq -e '[.posts[] | select(.author == "gamma" and .body == "rebuttal")] | length == 1'
}
until_true "alpha shows gamma's rebuttal after approving gamma" rebuttal_on_alpha

step "7. stopping the share removes the record (and its thread) from beta and gamma"
ms alpha stop "{\"id\":\"$BOB_RECORD\"}" "$TOK_alpha" >/dev/null
gone() { received "$1" "$2" "$3" | jq -e 'length == 0'; }
until_true "beta no longer shows bob's record" gone beta "$BOB_BETA" "$TOK_beta"
until_true "gamma no longer shows bob's record" gone gamma "$BOB_GAMMA" "$TOK_gamma"
no_thread() { ms "$1" user "{\"userId\":\"$2\"}" "$3" | jq -e '.posts | length == 0'; }
until_true "beta no longer shows the thread" no_thread beta "$BOB_BETA" "$TOK_beta"
until_true "gamma no longer shows the thread" no_thread gamma "$BOB_GAMMA" "$TOK_gamma"

step "8. rejecting a peer drops what it sent"
DAVE_BETA=$(api beta users/show '{"username":"dave"}' "$TOK_beta" | jq -r .id)
need "$DAVE_BETA" "dave on beta"
n=$(received beta "$DAVE_BETA" "$TOK_beta" | jq 'length')
eq "$n" 1 || fail "beta should show alpha's record on dave before rejecting, shows $n"
n=$(ms beta admin/peer '{"host":"alpha","status":"rejected"}' "$TOK_beta" | jq '[.peers[] | select(.host == "alpha")][0].received')
eq "$n" 0 || fail "beta still counts $n records from alpha after rejecting"
n=$(received beta "$DAVE_BETA" "$TOK_beta" | jq 'length')
eq "$n" 0 || fail "beta still shows $n records on dave"

step "8b. a report about bob on alpha: its text, read from the reports, is shared and reaches gamma (#4475)"
# 通報のカードの欄 (ReportPanel) と同じ経路。通報の本文は枠に渡らないので、通報の id で
# 1 件を読み (reportId、Elythia-Network/elythia#2868)、モデレーターが共有する。bob の記録は
# 手順 7 で停止したので、新しく共有になる。
COMMENT="e2e report $(date +%s)"
api alpha users/report-abuse "{\"userId\":\"$BOB_ALPHA\",\"comment\":\"$COMMENT\"}" "$TOK_alpha" >/dev/null
REPORT=$(api alpha admin/abuse-user-reports '{"limit":100}' "$TOK_alpha" | jq -r --arg u "$BOB_ALPHA" --arg c "$COMMENT" '[.[] | select(.targetUserId == $u and .comment == $c)][0].id')
need "$REPORT" "the report"
text=$(api alpha admin/abuse-user-reports "{\"reportId\":\"$REPORT\"}" "$TOK_alpha" | jq -r 'if length == 1 then .[0].comment else empty end')
eq "$text" "$COMMENT" || fail "alpha could not read the report text: $text"
ms alpha share "{\"userId\":\"$BOB_ALPHA\",\"category\":\"spam\",\"note\":$(jq -Rn --arg t "$text" '$t')}" "$TOK_alpha" >/dev/null
report_on_gamma() { received gamma "$BOB_GAMMA" "$TOK_gamma" | jq -e --arg t "$COMMENT" 'length == 1 and .[0].note == $t'; }
until_true "gamma shows the record shared from the report" report_on_gamma

echo "PASS"
