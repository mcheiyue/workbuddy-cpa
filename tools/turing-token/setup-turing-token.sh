#!/usr/bin/env bash
set -euo pipefail

# Offline verifier/preparer. It never downloads or executes an installer.
SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
PREFIX=${WINEPREFIX:-/var/lib/workbuddy-turing}
SDK_ARCHIVE=
SDK_SHA256=
NODE_ARCHIVE=
NODE_SHASUMS=
SDK_DEST=/opt/workbuddy-turing
NODE_DEST=/opt/workbuddy-turing/node
RUNNER_CONFIG=/opt/workbuddy-turing/worker.env
WORKER_SCRIPT=${WORKER_SCRIPT:-$SCRIPT_DIR/worker.js}
BRIDGE_SCRIPT=${BRIDGE_SCRIPT:-$SCRIPT_DIR/bridge.py}
SDK_VERSION=${TURING_SDK_VERSION:-5.13.2}
SERVICE_USER=${TURING_SERVICE_USER:-workbuddy}
VARIANT_MARKER=
SOURCE_URLS=()
ALLOW_HOSTS=()

usage() {
  cat >&2 <<'EOF'
Usage: setup-turing-token.sh --sdk-archive FILE --sdk-sha256 HEX \
  --node-archive FILE --node-shasums FILE --variant-marker FILE \
  --source-url URL --allow-host HOST [--source-url URL --allow-host HOST ...]

Checks already downloaded artifacts, installs the local worker/bridge scripts and prepares only the stable WINEPREFIX.
No network access, installer execution, or package installation is performed.
EOF
  exit 2
}

while (($#)); do
  case "$1" in
    --sdk-archive) SDK_ARCHIVE=${2:?missing value}; shift 2 ;;
    --sdk-sha256) SDK_SHA256=${2:?missing value}; shift 2 ;;
    --node-archive) NODE_ARCHIVE=${2:?missing value}; shift 2 ;;
    --node-shasums) NODE_SHASUMS=${2:?missing value}; shift 2 ;;
    --variant-marker) VARIANT_MARKER=${2:?missing value}; shift 2 ;;
    --source-url) SOURCE_URLS+=("${2:?missing value}"); shift 2 ;;
    --allow-host) ALLOW_HOSTS+=("${2:?missing value}"); shift 2 ;;
    --sdk-dest) SDK_DEST=${2:?missing value}; shift 2 ;;
    --node-dest) NODE_DEST=${2:?missing value}; shift 2 ;;
    --runner-config) RUNNER_CONFIG=${2:?missing value}; shift 2 ;;
    --worker-script) WORKER_SCRIPT=${2:?missing value}; shift 2 ;;
    --bridge-script) BRIDGE_SCRIPT=${2:?missing value}; shift 2 ;;
    --service-user) SERVICE_USER=${2:?missing value}; shift 2 ;;
    --prefix) PREFIX=${2:?missing value}; shift 2 ;;
    -h|--help) usage ;;
    *) echo 'setup-turing-token: unknown argument' >&2; usage ;;
  esac
done

[[ "$(uname -m)" == x86_64 ]] || { echo 'setup-turing-token: x86_64 is required' >&2; exit 1; }
[[ $EUID -eq 0 ]] || { echo 'setup-turing-token: run as root' >&2; exit 1; }
id "$SERVICE_USER" >/dev/null 2>&1 || { echo 'setup-turing-token: service user is missing' >&2; exit 1; }
command -v sha256sum >/dev/null || { echo 'setup-turing-token: sha256sum is required' >&2; exit 1; }
command -v unzip >/dev/null || { echo 'setup-turing-token: unzip is required' >&2; exit 1; }
command -v od >/dev/null || { echo 'setup-turing-token: od is required' >&2; exit 1; }
command -v tr >/dev/null || { echo 'setup-turing-token: tr is required' >&2; exit 1; }
[[ "$SDK_VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+([+-][A-Za-z0-9.-]+)?$ ]] || {
  echo 'setup-turing-token: invalid SDK version' >&2
  exit 1
}
[[ "$SDK_DEST" == /* && "$NODE_DEST" == /* && "$RUNNER_CONFIG" == /* ]] || {
  echo 'setup-turing-token: destination paths must be absolute Linux paths' >&2
  exit 1
}
[[ -n "$SDK_ARCHIVE" && -n "$SDK_SHA256" && -n "$NODE_ARCHIVE" && -n "$NODE_SHASUMS" && -n "$VARIANT_MARKER" ]] || usage
[[ ${#SOURCE_URLS[@]} -gt 0 && ${#SOURCE_URLS[@]} -eq ${#ALLOW_HOSTS[@]} ]] || {
  echo 'setup-turing-token: every source URL needs an explicit allowlisted host' >&2
  exit 1
}

host_from_url() {
  local url=$1 host
  [[ "$url" == https://* ]] || return 1
  host=${url#https://}
  host=${host%%/*}
  host=${host%%:*}
  [[ "$host" =~ ^[A-Za-z0-9.-]+$ ]] || return 1
  printf '%s' "${host,,}"
}

host_allowed() {
  local host=$1 allowed=${2,,}
  [[ "$host" == "$allowed" || "$host" == *"."$allowed ]] || return 1
}

for i in "${!SOURCE_URLS[@]}"; do
  host=$(host_from_url "${SOURCE_URLS[$i]}") || {
    echo 'setup-turing-token: source URL must use HTTPS with a valid host' >&2; exit 1;
  }
  host_allowed "$host" "${ALLOW_HOSTS[$i]}" || {
    echo 'setup-turing-token: source URL is outside its explicit allowlist' >&2; exit 1;
  }
done

[[ -f "$SDK_ARCHIVE" && -f "$NODE_ARCHIVE" && -f "$NODE_SHASUMS" && -f "$VARIANT_MARKER" ]] || {
  echo 'setup-turing-token: an input artifact is missing' >&2; exit 1;
}
[[ -f "$WORKER_SCRIPT" && -f "$BRIDGE_SCRIPT" ]] || {
  echo 'setup-turing-token: worker.js or bridge.py is missing' >&2; exit 1;
}
printf '%s  %s\n' "${SDK_SHA256,,}" "$SDK_ARCHIVE" | sha256sum -c - >/dev/null

node_name=$(basename "$NODE_ARCHIVE")
node_sha=$(awk -v f="$node_name" '$2 == f { print $1; exit }' "$NODE_SHASUMS")
[[ "$node_sha" =~ ^[0-9A-Fa-f]{64}$ ]] || {
  echo 'setup-turing-token: Node archive SHA is missing from official SHASUMS' >&2; exit 1;
}
printf '%s  %s\n' "$node_sha" "$NODE_ARCHIVE" | sha256sum -c - >/dev/null || {
  echo 'setup-turing-token: Node archive failed official SHASUMS verification' >&2; exit 1;
}

grep -Eiq '(^|[^[:alnum:]])(cn|china|domestic)([^[:alnum:]]|$)' "$VARIANT_MARKER" || {
  echo 'setup-turing-token: domestic variant marker is missing' >&2; exit 1;
}

stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
mkdir -p "$PREFIX"
chmod 0700 "$PREFIX"
mkdir -p "$SDK_DEST" "$NODE_DEST"
chmod 0700 "$SDK_DEST" "$NODE_DEST"

# Extract only the SDK subtree, with a traversal check before writing files.
mapfile -t sdk_entries < <(unzip -Z1 "$SDK_ARCHIVE" | awk '/(^|\/)turing-sdk\// && $0 !~ /(^|\/)\.\.($|\/)/ { print }')
((${#sdk_entries[@]} > 0)) || { echo 'setup-turing-token: archive has no turing-sdk subtree' >&2; exit 1; }
for entry in "${sdk_entries[@]}"; do
  [[ "$entry" != /* && "$entry" != *'..'* ]] || { echo 'setup-turing-token: unsafe SDK archive path' >&2; exit 1; }
done
unzip -q "$SDK_ARCHIVE" "${sdk_entries[@]}" -d "$stage/sdk"
sdk_node=$(find "$stage/sdk" -type f -path '*/build/Release/turing_sdk.node' -print -quit)
[[ -n "$sdk_node" ]] || { echo 'setup-turing-token: turing_sdk.node is missing' >&2; exit 1; }
sdk_root=$(dirname "$(dirname "$(dirname "$sdk_node")")")
rm -rf "$SDK_DEST/turing-sdk"
mkdir -p "$SDK_DEST"
cp -pR "$sdk_root" "$SDK_DEST/turing-sdk"
[[ -f "$SDK_DEST/turing-sdk/build/Release/turing_sdk.node" ]] || {
  echo 'setup-turing-token: extracted SDK layout is invalid' >&2; exit 1;
}
for extracted_marker in \
  "$SDK_DEST/turing-sdk/turing-sdk-variant.json" \
  "$SDK_DEST/turing-sdk/build/Release/turing-sdk-variant.json"; do
  if [[ -f "$extracted_marker" ]]; then
    grep -Eiq '(^|[^[:alnum:]])(cn|china|domestic)([^[:alnum:]]|$)' "$extracted_marker" || {
      echo 'setup-turing-token: extracted SDK is not marked domestic' >&2; exit 1;
    }
  fi
done

# Copy the reviewed domestic marker into the SDK root and retain it with the SDK.
install -m 0600 "$VARIANT_MARKER" "$SDK_DEST/turing-sdk/domestic.variant"

# Extract only the official Windows node.exe after verifying its archive hash.
mapfile -t node_entries < <(unzip -Z1 "$NODE_ARCHIVE" | awk '/^node-v[^/]+\/node\.exe$/ { print }')
((${#node_entries[@]} == 1)) || { echo 'setup-turing-token: Node archive must contain one node.exe' >&2; exit 1; }
unzip -p "$NODE_ARCHIVE" "${node_entries[0]}" > "$stage/node.exe"
[[ -s "$stage/node.exe" ]] || { echo 'setup-turing-token: node.exe extraction failed' >&2; exit 1; }
install -m 0700 "$stage/node.exe" "$NODE_DEST/node.exe"
install -m 0700 "$WORKER_SCRIPT" "$SDK_DEST/worker.js"
install -m 0700 "$BRIDGE_SCRIPT" "$SDK_DEST/bridge.py"

wine_path() {
  local linux_path=$1
  [[ "$linux_path" == /* ]] || return 1
  printf 'Z:%s' "$linux_path"
}
SDK_WIN_DIR=$(wine_path "$SDK_DEST/turing-sdk") || { echo 'setup-turing-token: SDK path conversion failed' >&2; exit 1; }
HANDOFF_WIN_DIR=$(wine_path '/run/workbuddy-turing/handoff') || { echo 'setup-turing-token: handoff path conversion failed' >&2; exit 1; }
bridge_secret=
if [[ -f "$RUNNER_CONFIG" ]]; then
  bridge_secret=$(sed -n 's/^TURING_BRIDGE_SECRET=\([0-9a-fA-F]*\)$/\1/p' "$RUNNER_CONFIG" | head -n 1)
fi
if [[ ! "$bridge_secret" =~ ^[0-9a-fA-F]{64}$ ]]; then
  bridge_secret=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
fi
[[ "$bridge_secret" =~ ^[0-9a-fA-F]{64}$ ]] || { echo 'setup-turing-token: bridge secret generation failed' >&2; exit 1; }
mkdir -p "$(dirname "$RUNNER_CONFIG")"
cat > "$RUNNER_CONFIG" <<EOF
TURING_SDK_DIR=$SDK_WIN_DIR
TURING_SDK_VERSION=$SDK_VERSION
TURING_HANDOFF_DIR=$HANDOFF_WIN_DIR
TURING_TCP_HOST=127.0.0.1
TURING_TCP_PORT=18631
TURING_BRIDGE_SOCKET=/run/workbuddy-turing/token.sock
TURING_BRIDGE_SECRET=$bridge_secret
EOF
chmod 0600 "$RUNNER_CONFIG"
chmod -R u=rwX,go= "$SDK_DEST" "$NODE_DEST" "$PREFIX"
chmod 0600 "$SDK_DEST/turing-sdk/domestic.variant" "$RUNNER_CONFIG"
chown -R "$SERVICE_USER:$SERVICE_USER" "$SDK_DEST" "$NODE_DEST" "$PREFIX"
chown "$SERVICE_USER:$SERVICE_USER" "$RUNNER_CONFIG"

printf '%s\n' 'setup-turing-token: artifacts verified; SDK, node.exe, runner config and WINEPREFIX prepared'
printf '%s\n' 'setup-turing-token: no installer, Wine process or network request was executed'
