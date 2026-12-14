#!/bin/sh
# Generates the self-signed certificates for the e2e hosts. Runs in the
# `certs` service. 各 Elythia は bundle.pem を SSL_CERT_FILE で信頼する。
set -e
apk add --no-cache openssl >/dev/null
# 既にあれば作り直さない。作り直すと、読み込み済みの nginx と食い違う
# (compose が依存として certs をもう一度走らせることがある)。前の回の
# volume は run.sh が始める前に消すので、期限の切れたものは残らない。
for h in alpha beta gamma; do
  [ -f "/certs/$h.crt" ] && continue
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 \
    -keyout "/certs/$h.key" -out "/certs/$h.crt" \
    -subj "/CN=$h" -addext "subjectAltName=DNS:$h" 2>/dev/null
done
cat /certs/alpha.crt /certs/beta.crt /certs/gamma.crt > /certs/bundle.pem
