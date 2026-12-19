#!/bin/bash
# Build nri-net-path and run it every minute on this Mac with launchd, sending
# events straight to New Relic (no infrastructure agent, no root).
#
# Needs: Go, a targets file (local/targets.yml, see config/targets.mac.example.yml),
# and an ingest (licence or insert) key in ~/.config/netpath/ingest-key (mode 600).
# Usage: scripts/install-mac.sh <account-id> [interval-seconds]
set -euo pipefail
cd "$(dirname "$0")/.."
ACCOUNT="${1:?usage: scripts/install-mac.sh <account-id> [interval-seconds]}"
INTERVAL="${2:-60}"
KEY="$HOME/.config/netpath/ingest-key"
LABEL=com.dantecortijo.netpath
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
ROOT="$(pwd)"

[ -s "$KEY" ] || { echo "Put the ingest key in $KEY first (chmod 600)."; exit 1; }
[ "$(stat -f %Lp "$KEY")" = 600 ] || chmod 600 "$KEY"
[ -f local/targets.yml ] || { mkdir -p local; cp config/targets.mac.example.yml local/targets.yml; echo "Created local/targets.yml from the example."; }

go build -o bin/nri-net-path ./cmd

# Local IP->ASN database (MaxMind GeoLite2-ASN). The New Relic network agent ships one; copy it with
#   docker cp <network-agent-container>:/etc/network-agent/GeoLite2-ASN.mmdb ~/.config/netpath/
ASN_DB="${ASN_DB:-$HOME/.config/netpath/GeoLite2-ASN.mmdb}"
[ -f "$ASN_DB" ] || echo "note: no ASN database at $ASN_DB (hops will have no ASN)"

cat > "$PLIST" <<PL
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>$LABEL</string>
  <key>ProgramArguments</key><array><string>$ROOT/bin/nri-net-path</string></array>
  <key>WorkingDirectory</key><string>$ROOT</string>
  <key>EnvironmentVariables</key><dict>
    <key>TARGETS_FILE</key><string>$ROOT/local/targets.yml</string>
    <key>NR_ACCOUNT_ID</key><string>$ACCOUNT</string>
    <key>NR_INGEST_KEY_FILE</key><string>$KEY</string>
    <key>RETRIES</key><string>10</string>
    <key>MAX_HOPS</key><string>30</string>
    <key>GEOIP_ENABLE</key><string>false</string>
    <key>ASN_DB</key><string>$ASN_DB</string>
  </dict>
  <key>StartInterval</key><integer>$INTERVAL</integer>
  <key>RunAtLoad</key><true/>
  <key>StandardOutPath</key><string>$HOME/Library/Logs/netpath.log</string>
  <key>StandardErrorPath</key><string>$HOME/Library/Logs/netpath.log</string>
</dict></plist>
PL
launchctl bootout "gui/$(id -u)/$LABEL" 2>/dev/null || true
launchctl bootstrap "gui/$(id -u)" "$PLIST"
echo "Loaded $LABEL (every ${INTERVAL}s). Log: ~/Library/Logs/netpath.log"
