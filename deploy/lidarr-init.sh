#!/bin/sh
# One-shot setup for the test stack: points Lidarr at Tagarr and creates a root folder.
# Safe to run repeatedly (idempotent).
set -eu

LIDARR_URL="${LIDARR_URL:-http://lidarr:8686}"
TAGARR_METADATA_URL="${TAGARR_METADATA_URL:-http://tagarr:8689/api/v0.4}"
KEY="${LIDARR_API_KEY:?LIDARR_API_KEY is required}"
MUSIC_DIR="${MUSIC_DIR:-/music}"

api() { curl -fsS -H "X-Api-Key: ${KEY}" -H "Content-Type: application/json" "$@"; }

# Lidarr's image doesn't chown the music folder; its user must be able to write it.
mkdir -p "${MUSIC_DIR}"
chown "${PUID:-1000}:${PGID:-1000}" "${MUSIC_DIR}" || true

echo "lidarr-init: waiting for Lidarr at ${LIDARR_URL} ..."
i=0
until api "${LIDARR_URL}/api/v1/system/status" >/dev/null 2>&1; do
  i=$((i + 1))
  [ "$i" -gt 100 ] && { echo "lidarr-init: Lidarr did not come up" >&2; exit 1; }
  sleep 3
done

# 1. Metadata source (a database setting, not exposed in Lidarr's UI: GET, modify, PUT). Only set while it is
#    empty or the official server, so a URL changed later (e.g. /k/<key>/api/v0.4 for key mode) survives restarts.
cfg=$(api "${LIDARR_URL}/api/v1/config/metadataprovider")
current=$(printf '%s' "$cfg" | sed -nE 's#.*"metadataSource"[[:space:]]*:[[:space:]]*"([^"]*)".*#\1#p')
case "$current" in
  "" | *api.lidarr.audio*)
    if printf '%s' "$cfg" | grep -q '"metadataSource"'; then
      new=$(printf '%s' "$cfg" | sed -E "s#\"metadataSource\"[[:space:]]*:[[:space:]]*(\"[^\"]*\"|null)#\"metadataSource\": \"${TAGARR_METADATA_URL}\"#")
    else
      new=$(printf '%s' "$cfg" | sed -E "0,/\\{/s##{\"metadataSource\": \"${TAGARR_METADATA_URL}\",#")
    fi
    api -X PUT --data "$new" "${LIDARR_URL}/api/v1/config/metadataprovider" >/dev/null
    echo "lidarr-init: metadata source set to ${TAGARR_METADATA_URL}"
    ;;
  *)
    echo "lidarr-init: metadata source already set (${current%%/k/*}...), leaving it alone"
    ;;
esac

# 2. Root folder (Lidarr can't add artists without one).
if api "${LIDARR_URL}/api/v1/rootfolder" | grep -Eq "\"path\"[[:space:]]*:[[:space:]]*\"${MUSIC_DIR}/?\""; then
  echo "lidarr-init: root folder ${MUSIC_DIR} exists"
else
  api -X POST --data "{\"name\":\"Music\",\"path\":\"${MUSIC_DIR}\",\"defaultMetadataProfileId\":1,\"defaultQualityProfileId\":1,\"defaultMonitorOption\":\"all\",\"defaultNewItemMonitorOption\":\"all\",\"defaultTags\":[]}" \
    "${LIDARR_URL}/api/v1/rootfolder" >/dev/null
  echo "lidarr-init: root folder ${MUSIC_DIR} created"
fi
echo "lidarr-init: done"
