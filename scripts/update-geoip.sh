#!/usr/bin/env bash
# Downloads the free DB-IP Lite City database (CC BY 4.0, refreshed monthly)
# and puts it where Paymux reads it. Paymux loads a replaced file within the
# hour; no restart. Run it weekly, for example from cron:
#
#   17 4 * * 1 /path/to/paymux/scripts/update-geoip.sh /path/to/paymux/data/geoip.mmdb
#
# Only the database is downloaded: no address or other data is sent.
set -euo pipefail

dest=${1:-${PAYMUX_GEOIP_DB:-./data/geoip.mmdb}}
dir=$(dirname "$dest")
mkdir -p "$dir"
tmp=$(mktemp "$dir/.geoip.XXXXXX")
trap 'rm -f "$tmp" "$tmp.gz"' EXIT

got=""
for month in "$(date -u +%Y-%m)" "$(date -u -d "$(date -u +%Y-%m-01) -1 day" +%Y-%m)"; do
	if curl -fsSL --retry 3 --max-time 600 -o "$tmp.gz" "https://download.db-ip.com/free/dbip-city-lite-$month.mmdb.gz"; then
		got=$month
		break
	fi
done
if [ -z "$got" ]; then
	echo "update-geoip: no DB-IP Lite City file found for this or last month" >&2
	exit 1
fi
gunzip -c "$tmp.gz" >"$tmp"

# A real City database is over 50 MB and carries the MaxMind DB marker.
size=$(stat -c %s "$tmp")
if [ "$size" -lt 50000000 ] || ! grep -aq 'MaxMind.com' <(tail -c 200000 "$tmp"); then
	echo "update-geoip: the downloaded file does not look like a City database ($size bytes)" >&2
	exit 1
fi
if [ -f "$dest" ] && cmp -s "$tmp" "$dest"; then
	echo "update-geoip: $got is already in place"
	exit 0
fi
chmod 0644 "$tmp"
mv -f "$tmp" "$dest"
echo "update-geoip: installed DB-IP Lite City $got ($size bytes) at $dest"
