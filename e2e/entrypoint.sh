#!/bin/sh
set -e
cd /app
/app/elythia migrate -config /app/.config/default.yml -direction up
exec /app/elythia serve -config /app/.config/default.yml
