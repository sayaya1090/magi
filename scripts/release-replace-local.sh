#!/usr/bin/env bash
# Post-release gate for the magi-post-release stage: put the released magi build on this host and
# bring the magi daemons NERV started onto it.
#
# NERV runs this as a detached script milestone (mode=script, detached=true) because a magi agent
# cannot restart the daemon it is running inside. The result goes back two ways: the exit code,
# and a JSON receipt written atomically (tmp + mv) to NERV_RECEIPT_PATH.
#
# Usage: scripts/release-replace-local.sh [--dry-run] [--repair-receipt]
#
#   --dry-run         report what would be replaced and restarted; change nothing but the log and a
#                     receipt at $RELEASE_REPLACE_STATE_DIR/receipt.dry-run.json (never NERV_RECEIPT_PATH).
#                     With --repair-receipt, verify the existing receipt without modifying it.
#   --repair-receipt  verify an existing legacy receipt (release_id, milestone_id, version, sha) and
#                     the installed binary (version + commit prefix) against NERV_*, then rewrite the
#                     receipt atomically with candidate_sha, completed_at, and status=passed without redeploying.
#
# Environment:
#   NERV_VERSION              required. The released version, with or without a leading "v".
#   NERV_CANDIDATE_SHA        recorded as candidate_sha (and sha) in the receipt; required for --repair-receipt.
#   NERV_RECEIPT_PATH         receipt path (default: $RELEASE_REPLACE_STATE_DIR/receipt.json). Its status
#                             is "passed" or "failed": NERV counts anything but "passed" as failed.
#   NERV_RELEASE_ID, NERV_MILESTONE_ID  recorded in the receipt; required for --repair-receipt.
#   RELEASE_REPLACE_BIN                  the installed binary (default: `command -v magi`, else ~/.local/bin/magi).
#   RELEASE_REPLACE_STATE_DIR    lock, run logs and the backup (default: ~/.local/state/magi/release-replace).
#   RELEASE_REPLACE_SOCKET_DIRS  colon-separated directories searched for daemon-*.sock
#                             (default: every directory directly under /tmp, plus MAGI_SOCKET_DIR).
#   RELEASE_REPLACE_NERV_ROOT    only daemons whose session workdir is under this are touched (default: ~/.nerv).
#   RELEASE_REPLACE_TIMEOUT      seconds to wait for restarted daemons to answer on NERV_VERSION (default: 120).
#
# Exit codes: 0 done or nothing to do, 1 binary not replaced (restored from the backup when it had
# been touched), 2 a daemon was not brought onto NERV_VERSION, 3 another run holds the
# lock, 64 usage error.
#
# Daemons: NERV starts a resident magi from a private copy of the binary placed next to its socket
# (<socket dir>/magi), and `restart` re-executes that copy. So before restarting such a daemon the
# copy is swapped for the installed binary atomically (copy to a temp file in the same directory,
# then mv), once per socket directory, and the copy must then report NERV_VERSION. This writes into
# a copy NERV made: if NERV later moves or checks that copy differently, this step must follow it.
# Daemons running the installed binary itself are restarted as they are. No daemon is ever killed.
#
# Versions compare exactly after dropping a leading "v": a dev build ("0.44.0-dev") is not the
# release "0.44.0". No here-documents: bash 3.2 writes them to a temp file, which a sandboxed
# runner may not be allowed to create.

set -euo pipefail

DRY_RUN=0
REPAIR_RECEIPT=0
for arg in "$@"; do
  case "$arg" in
    --dry-run) DRY_RUN=1 ;;
    --repair-receipt) REPAIR_RECEIPT=1 ;;
    -h | --help)
      sed -n '2,/^$/s/^# \{0,1\}//p' "$0"
      exit 0
      ;;
    *)
      echo "unknown argument: $arg (see --help)" >&2
      exit 64
      ;;
  esac
done

if [[ -z "${NERV_VERSION:-}" ]]; then
  echo "NERV_VERSION is required" >&2
  exit 64
fi
if ((REPAIR_RECEIPT)); then
  if [[ -z "${NERV_RELEASE_ID:-}" || -z "${NERV_MILESTONE_ID:-}" || -z "${NERV_CANDIDATE_SHA:-}" ]]; then
    echo "--repair-receipt requires NERV_RELEASE_ID, NERV_MILESTONE_ID, and NERV_CANDIDATE_SHA" >&2
    exit 64
  fi
fi
WANT="${NERV_VERSION#v}"
SHA="${NERV_CANDIDATE_SHA:-}"
STATE_DIR="${RELEASE_REPLACE_STATE_DIR:-$HOME/.local/state/magi/release-replace}"
# NERV settles the milestone from whatever lands at NERV_RECEIPT_PATH and counts anything but
# "passed" as failed, so a dry run never writes there.
if ((DRY_RUN && !REPAIR_RECEIPT)); then
  RECEIPT="$STATE_DIR/receipt.dry-run.json"
else
  RECEIPT="${NERV_RECEIPT_PATH:-$STATE_DIR/receipt.json}"
fi
NERV_ROOT="${RELEASE_REPLACE_NERV_ROOT:-$HOME/.nerv}"
TIMEOUT="${RELEASE_REPLACE_TIMEOUT:-120}"
if [[ -z "${RELEASE_REPLACE_BIN:-}" ]]; then
  RELEASE_REPLACE_BIN="$(command -v magi 2>/dev/null || true)"
  RELEASE_REPLACE_BIN="${RELEASE_REPLACE_BIN:-$HOME/.local/bin/magi}"
fi
SOCKET_DIRS=()
if [[ -n "${RELEASE_REPLACE_SOCKET_DIRS:-}" ]]; then
  rest="$RELEASE_REPLACE_SOCKET_DIRS:"
  while [[ -n "$rest" ]]; do
    SOCKET_DIRS+=("${rest%%:*}")
    rest="${rest#*:}"
  done
else
  SOCKET_DIRS=(/tmp/*/)
  if [[ -n "${MAGI_SOCKET_DIR:-}" ]]; then
    SOCKET_DIRS+=("$MAGI_SOCKET_DIR")
  fi
fi

mkdir -p "$STATE_DIR"
STARTED_AT="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
LOG="$STATE_DIR/run-$(date -u +%Y%m%dT%H%M%SZ)-$$.log"
: >"$LOG"
LOCK="$STATE_DIR/lock"
LOCK_HOLDER=""
ROLLED_BACK=false
TAB="$(printf '\t')"
NL="
"

log() { printf '%s %s\n' "$(date -u +%H:%M:%SZ)" "$*" | tee -a "$LOG" >&2; }

RECEIPT_PY='
import json, sys
(out, rid, mid, ver, sha, status, rolled_back, summary, err, started, finished, log_path) = sys.argv[1:13]
try:
    with open(log_path, encoding="utf-8", errors="replace") as f:
        tail = f.read().splitlines()[-40:]
except OSError:
    tail = []
with open(out, "w", encoding="utf-8") as f:
    json.dump({"release_id": rid, "milestone_id": mid, "version": ver,
               "candidate_sha": sha, "sha": sha,
               "status": status, "summary": summary, "rolled_back": rolled_back == "true",
               "error": err, "started_at": started,
               "completed_at": finished, "finished_at": finished,
               "log_tail": "\n".join(tail)}, f, indent=2)
    f.write("\n")
'

REPAIR_RECEIPT_PY='
import datetime, json, re, sys
(src, out, want_rid, want_mid, want_ver, want_sha, bin_ver_out, dry_run) = sys.argv[1:9]

def fail(msg):
    print(msg, file=sys.stderr)
    sys.exit(1)

try:
    with open(src, encoding="utf-8") as f:
        data = json.load(f)
except (OSError, ValueError) as e:
    fail(f"cannot read receipt {src}: {e}")

if not isinstance(data, dict):
    fail("receipt must be a JSON object")

got_rid = str(data.get("release_id") or "").strip()
if got_rid != want_rid:
    fail(f"release_id mismatch: receipt has {got_rid!r}, want {want_rid!r}")

got_mid = str(data.get("milestone_id") or "").strip()
if got_mid != want_mid:
    fail(f"milestone_id mismatch: receipt has {got_mid!r}, want {want_mid!r}")

got_ver = str(data.get("version") or "").strip().lstrip("v")
if got_ver != want_ver:
    fail(f"version mismatch: receipt has {got_ver!r}, want {want_ver!r}")

csha = str(data.get("candidate_sha") or "").strip()
lsha = str(data.get("sha") or "").strip()
if csha and lsha and csha.lower() != lsha.lower():
    fail(f"receipt candidate_sha ({csha}) disagrees with sha ({lsha})")
got_sha = csha or lsha
if not got_sha or got_sha.lower() != want_sha.lower():
    fail(f"candidate_sha mismatch: receipt has {got_sha!r}, want {want_sha!r}")

status = str(data.get("status") or "").strip()
if status not in ("succeeded", "passed"):
    fail(f"receipt status {status!r} is not eligible for recovery (want succeeded or passed)")
if data.get("rolled_back") is True:
    fail("receipt indicates rollback; refusing recovery")
if str(data.get("error") or "").strip():
    fail("receipt contains an error; refusing recovery")

line = bin_ver_out.strip()
ver_tok = line[len("magi "):] if line.startswith("magi ") else line
installed_ver = ver_tok.split()[0].lstrip("v") if ver_tok.split() else ""
if installed_ver != want_ver:
    fail(f"installed binary version mismatch: got {installed_ver!r}, want {want_ver!r}")

m = re.search(r"\(commit\s+([0-9a-fA-F]{7,40})(?=[,\s\)])", line)
if not m:
    fail(f"installed binary --version lacks a valid commit SHA: {line!r}")
installed_commit = m.group(1).lower()
if not want_sha.lower().startswith(installed_commit):
    fail(f"installed binary commit {installed_commit!r} does not match candidate_sha {want_sha!r}")

if dry_run == "1":
    sys.exit(0)

data["candidate_sha"] = want_sha
data["sha"] = want_sha
data["status"] = "passed"
completed_at = str(data.get("completed_at") or "").strip()
finished_at = str(data.get("finished_at") or "").strip()
ts = completed_at or finished_at or datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
data["completed_at"] = ts
data["finished_at"] = ts
with open(out, "w", encoding="utf-8") as f:
    json.dump(data, f, indent=2)
    f.write("\n")
'

# write_receipt <status> <summary> <error>: the receipt NERV reads, swapped in whole with mv.
write_receipt() {
  local dir tmp
  dir="$(dirname "$RECEIPT")"
  mkdir -p "$dir"
  tmp="$(mktemp "$dir/.receipt.XXXXXX")"
  python3 -I -c "$RECEIPT_PY" "$tmp" "${NERV_RELEASE_ID:-}" "${NERV_MILESTONE_ID:-}" "$WANT" "$SHA" "$1" \
    "$ROLLED_BACK" "$2" "$3" "$STARTED_AT" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$LOG"
  mv -f "$tmp" "$RECEIPT"
}

# finish <exit code> <status> <summary> [error]
finish() {
  log "result: $2: $3${4:+ ($4)}"
  write_receipt "$2" "$3" "${4:-}"
  exit "$1"
}

# take_lock: mkdir is the lock. A lock whose pid is gone is reclaimed; one with no pid yet is
# only reclaimed after a minute, so a run caught between mkdir and writing its pid is not robbed.
take_lock() {
  if mkdir "$LOCK" 2>/dev/null; then
    echo "$$" >"$LOCK/pid"
    return 0
  fi
  local holder
  holder="$(cat "$LOCK/pid" 2>/dev/null || true)"
  if [[ -n "$holder" ]] && kill -0 "$holder" 2>/dev/null; then
    LOCK_HOLDER="$holder"
    return 1
  fi
  if [[ -z "$holder" ]] && [[ -z "$(find "$LOCK" -maxdepth 0 -mmin +1 2>/dev/null)" ]]; then
    LOCK_HOLDER="unknown (just taken)"
    return 1
  fi
  log "reclaiming stale lock (pid ${holder:-none} is gone)"
  rm -rf "$LOCK"
  mkdir "$LOCK" && echo "$$" >"$LOCK/pid"
}

# bin_version <binary>: "magi 0.44.0 (commit ...)" -> "0.44.0".
bin_version() {
  local out
  out="$("$1" --version 2>/dev/null)" || return 1
  out="${out#magi }"
  out="${out%% *}"
  printf '%s\n' "${out#v}"
}

# rpc <socket> <method> <timeout s>: one newline-delimited JSON request on the daemon socket.
# Prints the answer's version (without "v"); exits non-zero when unreachable or not ok.
RPC_PY='
import json, socket, sys
path, method, timeout = sys.argv[1], sys.argv[2], float(sys.argv[3])
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.settimeout(timeout)
buf = b""
try:
    s.connect(path)
    s.sendall((json.dumps({"method": method}) + "\n").encode())
    while b"\n" not in buf:
        chunk = s.recv(65536)
        if not chunk:
            break
        buf += chunk
except OSError as e:
    print("unreachable: %s" % e, file=sys.stderr)
    sys.exit(2)
finally:
    s.close()
try:
    resp = json.loads(buf.split(b"\n", 1)[0])
except ValueError:
    print("unreadable answer: %r" % buf[:200], file=sys.stderr)
    sys.exit(2)
if not resp.get("ok"):
    print(resp.get("error") or "not ok", file=sys.stderr)
    sys.exit(1)
print(str(resp.get("version") or "").lstrip("v"))
'
rpc() { python3 -I -c "$RPC_PY" "$@"; }

# Sockets of daemons NERV started: daemon-*.sock with a session file whose workdir is under
# NERV_ROOT. Prints "<socket>\t<1 if it runs a private copy, else 0>\t<workdir>" per daemon.
DISCOVER_PY='
import glob, json, os, sys
root = os.path.realpath(sys.argv[1])
seen = set()
for d in sys.argv[2:]:
    if not d:
        continue
    for sock in sorted(glob.glob(os.path.join(d, "daemon-*.sock"))):
        real = os.path.realpath(sock)
        if real in seen:
            continue
        seen.add(real)
        try:
            with open(sock + ".session", encoding="utf-8") as f:
                sess = json.load(f)
        except (OSError, ValueError):
            continue
        wd = str(sess.get("workdir") or "")
        if not wd:
            continue
        wd = os.path.realpath(wd)
        if wd != root and not wd.startswith(root + os.sep):
            continue
        private = os.path.isfile(os.path.join(os.path.dirname(sock), "magi"))
        print("%s\t%d\t%s" % (sock, 1 if private else 0, wd))
'

# replace_copy <socket dir>: swap <dir>/magi for the installed binary (temp file + mv in the same
# directory, so the daemon never sees a half-written file), once per directory. The copy must then
# report WANT; otherwise the daemon is not restarted.
COPIED_DIRS=""
n_copied=0
replace_copy() {
  local dir="$1" copy="$1/magi" staged old v
  case "$NL$COPIED_DIRS" in *"$NL$dir$NL"*) return 0 ;; esac
  old="$(bin_version "$copy" || true)"
  if [[ "$old" != "$WANT" ]]; then
    staged="$dir/.magi-release-replace.$$"
    # 0700 like the copy NERV writes: the copy is the daemon's own, not something to share.
    if ! cp "$RELEASE_REPLACE_BIN" "$staged" 2>>"$LOG" || ! chmod 700 "$staged" 2>>"$LOG" ||
      ! mv -f "$staged" "$copy" 2>>"$LOG"; then
      rm -f "$staged"
      log "$copy: could not be replaced"
      return 1
    fi
    v="$(bin_version "$copy" || true)"
    if [[ "$v" != "$WANT" ]]; then
      log "$copy: replaced but reports ${v:-nothing}, want $WANT"
      return 1
    fi
    log "$copy: replaced (${old:-unknown} -> $WANT)"
    n_copied=$((n_copied + 1))
  fi
  COPIED_DIRS="$COPIED_DIRS$dir$NL"
}

if ! take_lock; then
  if ((REPAIR_RECEIPT)); then
    log "repair-receipt: lock $LOCK held by pid $LOCK_HOLDER"
    exit 3
  fi
  finish 3 failed "not run: another release-replace run is in progress" "lock $LOCK held by pid $LOCK_HOLDER"
fi
trap 'rm -rf "$LOCK"' EXIT

if ((REPAIR_RECEIPT)); then
  if [[ ! -x "$RELEASE_REPLACE_BIN" ]]; then
    log "repair-receipt failed: $RELEASE_REPLACE_BIN is not an executable"
    exit 1
  fi
  if ! INSTALLED_OUT="$("$RELEASE_REPLACE_BIN" --version 2>/dev/null)" || [[ -z "$INSTALLED_OUT" ]]; then
    log "repair-receipt failed: $RELEASE_REPLACE_BIN --version failed"
    exit 1
  fi
  repair_dir="$(dirname "$RECEIPT")"
  repair_tmp=""
  if ((!DRY_RUN)); then
    mkdir -p "$repair_dir"
    repair_tmp="$(mktemp "$repair_dir/.receipt.XXXXXX")"
  fi
  repair_err=""
  if ! repair_err="$(python3 -I -c "$REPAIR_RECEIPT_PY" "$RECEIPT" "${repair_tmp:-/dev/null}" \
    "$NERV_RELEASE_ID" "$NERV_MILESTONE_ID" "$WANT" "$SHA" "$INSTALLED_OUT" "$DRY_RUN" 2>&1)"; then
    [[ -n "$repair_tmp" ]] && rm -f "$repair_tmp"
    log "repair-receipt failed for $RECEIPT: ${repair_err:-unknown error}"
    exit 1
  fi
  if ((DRY_RUN)); then
    log "repair-receipt (dry-run): verified $RECEIPT against $INSTALLED_OUT; would set candidate_sha=$SHA, completed_at, and status=passed"
  else
    mv -f "$repair_tmp" "$RECEIPT"
    log "repair-receipt: updated $RECEIPT (candidate_sha=$SHA, completed_at populated, status=passed) verified against $INSTALLED_OUT"
  fi
  exit 0
fi

mode=""
if ((DRY_RUN)); then mode=" (dry-run)"; fi
log "release-replace$mode: want $WANT sha=${SHA:-none} binary=$RELEASE_REPLACE_BIN"

# 1) The binary. Same version: nothing to do. Otherwise back up, --update-core (it verifies the
#    download against checksums.txt and pre-flights --version), and put the backup back if it
#    failed or did not land on WANT (--update-core installs the latest release, which may differ).
if [[ ! -x "$RELEASE_REPLACE_BIN" ]]; then
  finish 1 failed "binary not replaced" "$RELEASE_REPLACE_BIN is not an executable"
fi
if ! HAVE="$(bin_version "$RELEASE_REPLACE_BIN")" || [[ -z "$HAVE" ]]; then
  finish 1 failed "binary not replaced" "$RELEASE_REPLACE_BIN --version failed"
fi
if [[ "$HAVE" == "$WANT" ]]; then
  BINARY_NOTE="binary already $WANT"
  log "$BINARY_NOTE; not replacing"
elif ((DRY_RUN)); then
  BINARY_NOTE="binary would be updated $HAVE -> $WANT"
  log "dry-run: would back up $RELEASE_REPLACE_BIN and run --update-core ($HAVE -> $WANT)"
else
  BACKUP="$STATE_DIR/magi.$HAVE.bak"
  cp -p "$RELEASE_REPLACE_BIN" "$BACKUP"
  log "backed up $HAVE to $BACKUP; running $RELEASE_REPLACE_BIN --update-core"
  rc=0
  "$RELEASE_REPLACE_BIN" --update-core >>"$LOG" 2>&1 || rc=$?
  NEW="$(bin_version "$RELEASE_REPLACE_BIN" || echo unknown)"
  if ((rc != 0)) || [[ "$NEW" != "$WANT" ]]; then
    log "update did not land on $WANT (exit $rc, binary reports ${NEW:-nothing}); restoring $HAVE"
    staged="$(dirname "$RELEASE_REPLACE_BIN")/.magi-release-replace.$$"
    cp -p "$BACKUP" "$staged"
    mv -f "$staged" "$RELEASE_REPLACE_BIN"
    ROLLED_BACK=true
    BACK="$(bin_version "$RELEASE_REPLACE_BIN" || echo unknown)"
    log "restored: binary reports $BACK"
    finish 1 failed "binary not replaced; restored $BACK" \
      "--update-core exit $rc, binary reported ${NEW:-nothing}, want $WANT"
  fi
  BINARY_NOTE="binary updated $HAVE -> $WANT"
  log "$BINARY_NOTE"
fi

# 2) The daemons NERV started.
DAEMONS="$(python3 -I -c "$DISCOVER_PY" "$NERV_ROOT" "${SOCKET_DIRS[@]}")"
n_found=0 n_current=0 n_private=0 n_restarted=0 n_gone=0 n_planned=0
TO_CHECK=""
FAILED=""
set -f
IFS="$NL"
for line in $DAEMONS; do
  IFS=" $TAB$NL"
  sock="${line%%"$TAB"*}"
  rest="${line#*"$TAB"}"
  private="${rest%%"$TAB"*}"
  workdir="${rest#*"$TAB"}"
  [[ -n "$sock" ]] || continue
  n_found=$((n_found + 1))
  if ! got="$(rpc "$sock" about 5 2>>"$LOG")"; then
    log "skip $sock: not answering (workdir $workdir)"
    n_gone=$((n_gone + 1))
    continue
  fi
  if [[ "$got" == "$WANT" ]]; then
    log "$sock: already $WANT"
    n_current=$((n_current + 1))
  elif ((DRY_RUN)); then
    if [[ "$private" == 1 ]]; then
      log "dry-run: would replace $(dirname "$sock")/magi with $RELEASE_REPLACE_BIN, then restart $sock (${got:-unknown} -> $WANT, workdir $workdir)"
      n_private=$((n_private + 1))
    else
      log "dry-run: would restart $sock (${got:-unknown} -> $WANT, workdir $workdir)"
    fi
    n_planned=$((n_planned + 1))
  elif [[ "$private" == 1 ]] && ! { n_private=$((n_private + 1)) && replace_copy "$(dirname "$sock")"; }; then
    FAILED="$FAILED${FAILED:+; }$(basename "$sock") private copy not replaced, not restarted"
  elif rpc "$sock" restart 10 >/dev/null 2>>"$LOG"; then
    log "$sock: restart accepted (was ${got:-unknown})"
    TO_CHECK="$TO_CHECK$sock$NL"
    n_restarted=$((n_restarted + 1))
  else
    log "$sock: restart refused"
    FAILED="$FAILED${FAILED:+; }$(basename "$sock") refused restart"
  fi
done
IFS=" $TAB$NL"

# 3) Every restarted daemon must answer about with WANT within TIMEOUT seconds.
if [[ -n "$TO_CHECK" ]]; then
  deadline=$(($(date +%s) + TIMEOUT))
  IFS="$NL"
  for sock in $TO_CHECK; do
    IFS=" $TAB$NL"
    got=""
    while :; do
      got="$(rpc "$sock" about 5 2>/dev/null || true)"
      if [[ "$got" == "$WANT" ]] || (($(date +%s) >= deadline)); then
        break
      fi
      sleep 2
    done
    if [[ "$got" == "$WANT" ]]; then
      log "$sock: back on $WANT"
    else
      log "$sock: still ${got:-not answering} after ${TIMEOUT}s"
      FAILED="$FAILED${FAILED:+; }$(basename "$sock") reports ${got:-nothing} after restart"
    fi
  done
  IFS=" $TAB$NL"
fi
set +f

DAEMON_NOTE="daemons: $n_found found, $n_current current, $n_restarted restarted, $n_private on a private copy ($n_copied copies replaced), $n_gone not answering"
if ((DRY_RUN)); then
  finish 0 dry-run "$BINARY_NOTE; $DAEMON_NOTE, $n_planned would restart"
fi
if [[ -n "$FAILED" ]]; then
  finish 2 failed "$BINARY_NOTE; $DAEMON_NOTE" "$FAILED"
fi
finish 0 passed "$BINARY_NOTE; $DAEMON_NOTE"
