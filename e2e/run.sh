#!/usr/bin/env bash
# Runs the e2e (Elythia-Network/elythia#4431): builds Elythia with this plugin,
# starts three servers, runs scenario.sh, and checks the logs.
#
# Elythia のリポジトリのルートの下の plugins/modshare に置いた状態で流す
# (compose の build context が ../../.. のため)。
#
#   plugins/modshare/e2e/run.sh
#
# 3 台のログは E2E_LOGS (既定は ${TMPDIR:-/tmp}/modshare-e2e-logs) に残す。
# build context (Elythia のリポジトリ) の外に置くのは、中に書くと毎回 Go の
# ビルドの cache が外れるため。後片付けは成否に関係なく行う。
set -euo pipefail

cd "$(dirname "$0")"
LOGS=${E2E_LOGS:-${TMPDIR:-/tmp}/modshare-e2e-logs}
compose() { docker compose -f compose.yml "$@"; }

[ -f ../../../go.mod ] && [ -d ../../../tools/pluginbuild ] || {
  echo "run.sh: put this plugin at plugins/modshare in an Elythia checkout" >&2; exit 1; }

cleanup() {
  mkdir -p "$LOGS"
  for s in app-alpha app-beta app-gamma nginx-alpha nginx-beta nginx-gamma; do
    compose logs --no-color "$s" > "$LOGS/$s.log" 2>&1 || true
  done
  compose --profile run down -v --remove-orphans >/dev/null 2>&1 || true
}
trap cleanup EXIT

# 前の回が片付けずに終わっていても (kill -9 など)、残ったコンテナと DB を
# 使わない。
compose --profile run down -v --remove-orphans >/dev/null 2>&1 || true

E2E_GO_VERSION=$(awk '/^go [0-9]/ {print $2; exit}' ../../../go.mod)
export E2E_GO_VERSION

echo "==> build (Go $E2E_GO_VERSION)"
compose build
echo "==> start three servers"
compose up -d --wait --wait-timeout 300

echo "==> scenario"
# 3 台は上で起動済み。依存をもう一度起こさない (certs を走らせ直さない)。
compose --profile run run --rm --no-deps runner

echo "==> 9. no ERROR, and no warning from this plugin, in the servers' logs"
# プラグインの wire の異常 (読めない応答・壊れた index・送れない知らせ) は
# WARN で出るので、それも落とす。
logs=$(compose logs --no-color app-alpha app-beta app-gamma)
# pipefail の下では、echo | grep -q は grep が先に終わると SIGPIPE で失敗に
# なるので、here-string で渡す。
grep -q 'msg="plugin loaded" name=modshare' <<<"$logs" || { echo "FAIL: could not read the servers' logs" >&2; exit 1; }
errors=$(grep -E 'level=ERROR|"level":"ERROR"|level=WARN msg="?modshare:' <<<"$logs" || true)
if [ -n "$errors" ]; then
  echo "FAIL: ERROR or plugin warnings in the logs:" >&2
  echo "$errors" >&2
  exit 1
fi
echo "PASS: e2e (logs: $LOGS)"
