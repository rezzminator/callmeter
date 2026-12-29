#!/usr/bin/env bash
# The drill of callmeter's alarms: scripts/alarm-drill.sh [{id} {fault|quiet}];
# with no argument every case. Each case causes its situation on a throwaway
# CALLMETER_HOME under a temporary directory, sends a SessionStart payload
# through the plugin's wrapper, shows what the person would see and fails unless
# it is exactly what is expected. It never touches the real store or logs.
# Ids: recording-stopped, disk-nearly-full, and all-stopped (binary, store and
# disk gone at once).
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/callmeter-drill.XXXXXX")
holder=
cleanup() {
  if [ -n "$holder" ]; then
    kill "$holder" 2>/dev/null || true
  fi
  chmod -R u+rwX "$work" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT
(cd "$repo" && go build -o "$work/callmeter" ./cmd/callmeter)

payload='{"hook_event_name":"SessionStart","session_id":"11111111-aaaa-4bbb-8ccc-000000000001","source":"startup"}'
huge=4611686018427387904
failed=0

# fresh NAME: an empty machine with one run recorded.
fresh() {
  lab=$work/$1
  mkdir -p "$lab/user"
  start CALLMETER_ALARM_DISK_BYTES=1 >/dev/null
}

# start [VAR=VALUE...]: one SessionStart hook; prints its stdout.
start() {
  printf '%s' "$payload" | env -i PATH="$PATH" HOME="$lab/user" CALLMETER_HOME="$lab/state" PLUGIN_LOG_DIR="$lab/logs" \
    CALLMETER_SELF_CHECK=off CALLMETER_BIN="$work/callmeter" CALLMETER_ALARM_DISK_BYTES=1 "$@" \
    "$repo/plugins/callmeter/libexec/callmeter" hook 2>"$lab/stderr" 9>&-
}

# see WHAT WANT GOT: WANT is the whole message, a pattern, or "" for none.
see() {
  # shellcheck disable=SC2053 # WANT is a pattern on purpose
  if [[ $3 == $2 ]]; then
    printf 'ok   %s: %s\n' "$1" "${3:-(no message)}"
  else
    printf 'FAIL %s: got %s, want %s\n' "$1" "${3:-(no message)}" "${2:-(no message)}"
    failed=1
  fi
}

said() { printf '{"systemMessage":"%s"}' "$1"; }
stopped() { said "callmeter records nothing on this machine: $1 — run \`callmeter doctor\`"; }

recording_stopped_fault() {
  fresh stopped
  chmod 400 "$lab"/state/callmeter.db*
  chmod 500 "$lab/state"
  see "store unwritable (hook exit $(start >"$lab/out" && echo 0 || echo $?))" "$(stopped 'the store cannot be read or written')" "$(<"$lab/out")"
  see "the loss is counted: missed.log lines" 1 "$(wc -l <"$lab/logs/callmeter/missed.log" | tr -d ' ')"
  see "the same cause again" "" "$(start)"
  chmod 700 "$lab/state"
  chmod 600 "$lab"/state/callmeter.db*
  see "repaired" "$(said 'callmeter records again')" "$(start)"
  see "the end, once" "" "$(start)"
}

recording_stopped_quiet() {
  fresh busy
  mkfifo "$lab/release"
  # This shell holds the FIFO's write end: the holder reads a byte on release,
  # or the end of the file once the shell is gone, however it ended.
  exec 9<>"$lab/release"
  python3 -I - "$lab/state/callmeter.db" "$lab/locked" 8<"$lab/release" 9>&- <<'PY' &
import os, sqlite3, sys
db = sqlite3.connect(sys.argv[1], isolation_level=None)
db.execute("BEGIN IMMEDIATE")
open(sys.argv[2], "w").close()
os.read(8, 1)
db.execute("ROLLBACK")
PY
  holder=$!
  until [ -e "$lab/locked" ]; do
    kill -0 "$holder" 2>/dev/null || { echo "FAIL the store's holder ended before it locked" >&2; exit 1; }
    sleep 0.1
  done
  see "one busy store, a hook gave up" "" "$(start)"
  printf x >&9
  exec 9>&-
  wait "$holder"
  holder=
  see "the next run" "" "$(start)"
  see "one counted loss" 1 "$("$work/callmeter" version >/dev/null && sqlite3 -readonly "$lab/state/callmeter.db" \
    "SELECT COALESCE(SUM(n),0) FROM run_counts WHERE outcome IN ('failed','cut','lost')")"
}

disk_fault() {
  fresh disk
  see "free space under the limit" '{"systemMessage":"callmeter: only * GB free where it records, under 4611686018.4 GB — free space"}' \
    "$(start CALLMETER_ALARM_DISK_BYTES=$huge)"
  see "the same day again" "" "$(start CALLMETER_ALARM_DISK_BYTES=$huge)"
  see "room again" "$(said 'callmeter: the disk it records on has room again')" "$(start)"
}

disk_quiet() {
  fresh roomy
  see "free space over the limit" "" "$(start)"
}

all_stopped() {
  fresh all
  chmod 500 "$lab/state"
  chmod 400 "$lab"/state/callmeter.db*
  # No binary to run, no download, the store unwritable: the wrapper speaks.
  local gone=(CALLMETER_BIN= CALLMETER_RELEASE_BASE=file://"$lab/nowhere")
  see "binary and store gone" "$(stopped 'its program could not run')" "$(start "${gone[@]}")"
  see "again" "" "$(start "${gone[@]}")"
  chmod 700 "$lab/state"
  chmod 600 "$lab"/state/callmeter.db*
  see "everything back" "$(said 'callmeter records again')" "$(start)"
}

case "${1-} ${2-}" in
" ")
  recording_stopped_fault
  recording_stopped_quiet
  disk_fault
  disk_quiet
  all_stopped
  ;;
"recording-stopped fault") recording_stopped_fault ;;
"recording-stopped quiet") recording_stopped_quiet ;;
"disk-nearly-full fault") disk_fault ;;
"disk-nearly-full quiet") disk_quiet ;;
"all-stopped fault") all_stopped ;;
*)
  echo "usage: scripts/alarm-drill.sh [{recording-stopped|disk-nearly-full|all-stopped} {fault|quiet}]" >&2
  exit 2
  ;;
esac
exit "$failed"
