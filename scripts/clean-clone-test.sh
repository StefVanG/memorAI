#!/usr/bin/env bash
# clean-clone-test: the clean-clone test of the public release (spec
# step 7). It git-clones the repo passed as the argument (a local
# path, never the network) into a fresh temp dir, builds memorai from
# the clone, and walks the main commands on synthetic data with a
# fresh data home under the temp dir that carries the clone's example
# config — its roots overridden to a folder under the temp dir, so
# the walk never creates or touches anything in a real home.
#
# The walk: init, note, rule, a rule proposed over MCP (the way an
# agent stores a record: said_by agent is queued, never stored),
# query, brief, pending, approve, summary, backup, restore into a
# second fresh home, guard on the clone. Every command's exit status
# is checked. On success the script prints CLEAN CLONE OK and exits 0;
# any failure prints the failing step and its output and exits 1.
#
# The script refuses to run with MEMORAI_HOME set to a location
# outside the temp dir: it must not run against a real data home.
#
# usage: scripts/clean-clone-test.sh <local repo path>

set -euo pipefail

die() { printf 'clean-clone: %s\n' "$*" >&2; exit 1; }

[ "$#" -eq 1 ] || die "usage: $0 <local repo path>"
REPO=$1
[ -d "$REPO" ] || die "not a directory: $REPO"
git -C "$REPO" rev-parse --git-dir >/dev/null 2>&1 || die "not a git repo: $REPO"
command -v git >/dev/null 2>&1 || die "git is not on PATH"
command -v go  >/dev/null 2>&1 || die "go is not on PATH"

TMP=$(mktemp -d "${TMPDIR:-/tmp}/memorai-clean-clone.XXXXXX") || die "mktemp failed"
trap 'rm -rf "$TMP"' EXIT

# A MEMORAI_HOME the caller passed in must sit under the temp dir —
# which nothing can, so far: anything else is a real home this test
# must not touch.
if [ -n "${MEMORAI_HOME:-}" ]; then
  case "${MEMORAI_HOME}" in
    "$TMP"/*) ;;
    *) die "MEMORAI_HOME (${MEMORAI_HOME}) is outside the temp dir ($TMP); unset it and re-run" ;;
  esac
fi

printf 'clean-clone: temp dir %s\n' "$TMP"

CLONE=$TMP/clone
git clone --quiet "$REPO" "$CLONE" || die "git clone of $REPO failed"

BIN=$TMP/memorai
(cd "$CLONE" && go build -o "$BIN" ./cmd/memorai) || die "go build ./cmd/memorai failed in the clone"

# The fresh data home and its config: the clone's example config with
# roots pointed at a folder under the temp dir (the one change; the
# override is checked after the write).
MEM1=$TMP/home
ROOTS=$TMP/roots
mkdir -p "$MEM1" "$ROOTS"
[ -f "$CLONE/docs/example-config.json" ] || die "the clone has no docs/example-config.json"
sed "s|\"roots\"[[:space:]]*:[[:space:]]*\[[^]]*\]|\"roots\": [\"$ROOTS\"]|" \
  "$CLONE/docs/example-config.json" > "$MEM1/config.json" \
  || die "writing the temp config failed"
grep -Fq "\"roots\": [\"$ROOTS\"]" "$MEM1/config.json" \
  || die "the temp config does not point roots at $ROOTS"

export MEMORAI_HOME=$MEM1
# Non-interactive passphrase for backup and restore: with stdin not a
# terminal the CLI reads it from this variable and never prints it.
export MEMORAI_PASSPHRASE='clean-clone-test-passphrase'

O=$TMP/out
mkdir -p "$O"

# mcli runs a memorai command from the clone's directory — its repo
# identity is part of the walk's read scope — with stdin from
# /dev/null (no interactive prompts), and fails the test on a
# non-zero exit, printing the captured output.
mcli() {
  local label=$1 out=$2
  shift 2
  printf '== %s\n' "$label"
  if ! (cd "$CLONE" && "$BIN" "$@" </dev/null >"$out" 2>&1); then
    cat "$out" >&2
    die "$label: non-zero exit"
  fi
}

mcli init "$O/init" init
mcli note "$O/note" note cc.note "a synthetic note for the clean-clone walk"
mcli rule "$O/rule" rule cc.rule "a synthetic rule for the clean-clone walk"
grep -Fq "stored: note cc.note" "$O/note" || die "note: unexpected output"
grep -Fq "stored: rule cc.rule" "$O/rule" || die "rule: unexpected output"

# The review item the walk approves comes over MCP, the way an agent
# stores a record: said_by agent is never stored, it is queued. The
# FIFO keeps the server's stdin open until the queued line is in the
# output — stdin at EOF first makes the server exit before it has
# written its answers. FD 9 holds the write end (opened read-write,
# so the open never blocks); closing it sends the server its EOF.
# The server must not inherit fd 9: a second, inherited write end
# would keep the FIFO open forever and the server would never see
# the EOF.
FIFO=$TMP/mcp-in
mkfifo "$FIFO"
exec 9<>"$FIFO"
printf '== mcp (memorai_rule, said_by agent)\n'
( cd "$CLONE" && exec 9>&- && exec "$BIN" mcp <"$FIFO" >"$O/mcp" 2>&1 ) &
MCPPID=$!
{
  printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"clean-clone","version":"0"}}}'
  printf '%s\n' '{"jsonrpc":"2.0","method":"notifications/initialized"}'
  printf '%s\n' '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memorai_rule","arguments":{"key":"cc.mcp-rule","text":"a synthetic rule the agent proposed over MCP","evidence":"synthetic data for the clean-clone test","said_by":"agent"}}}'
} >&9
ITEM=''
for _ in $(seq 1 100); do
  ITEM=$(sed -n 's/.*queued for review: rule-\([0-9][0-9]*\).*/\1/p' "$O/mcp" | head -n 1)
  [ -n "$ITEM" ] && break
  sleep 0.1
done
exec 9>&-
MCP_RC=0
wait "$MCPPID" || MCP_RC=$?
if [ "$MCP_RC" -ne 0 ] || [ -z "$ITEM" ]; then
  cat "$O/mcp" >&2
  die "mcp: server exit $MCP_RC, the rule was not queued"
fi

mcli query "$O/query" query cc.note
grep -Fq "a synthetic note for the clean-clone walk" "$O/query" \
  || die "query: the note is not in the answers"

mcli brief "$O/brief" brief
grep -Fq "a synthetic rule for the clean-clone walk" "$O/brief" \
  || die "brief: the rule is not in the standing memory"

mcli pending "$O/pending" pending
grep -Fq "rule-$ITEM cc.mcp-rule" "$O/pending" \
  || die "pending: the queued rule is not listed"

mcli approve "$O/approve" approve "rule-$ITEM"
grep -Fq "approved: rule-$ITEM" "$O/approve" || die "approve: unexpected output"

mcli summary "$O/summary" summary

mcli backup "$O/backup" backup "$TMP/backup.memorai"
grep -Fq "backup: $TMP/backup.memorai" "$O/backup" || die "backup: unexpected output"
[ -s "$TMP/backup.memorai" ] || die "backup: the file is missing or empty"

# Restore into a second fresh home: no init, no --force — the
# install creates the home and takes the store lock itself.
MEM2=$TMP/home2
printf '== restore\n'
if ! (cd "$CLONE" && MEMORAI_HOME="$MEM2" "$BIN" restore "$TMP/backup.memorai" </dev/null >"$O/restore" 2>&1); then
  cat "$O/restore" >&2
  die "restore: non-zero exit"
fi
printf '== restored store\n'
if ! (cd "$CLONE" && MEMORAI_HOME="$MEM2" "$BIN" query cc.note </dev/null >"$O/restored" 2>&1); then
  cat "$O/restored" >&2
  die "restored store: query failed"
fi
grep -Fq "a synthetic note for the clean-clone walk" "$O/restored" \
  || die "restore: the note is missing from the restored store"

# The guard on the clone's tracked content. The pass criterion: no
# finding anywhere, or findings confined to docs/example-config.json
# — the example config's own example private terms flag themselves,
# and a private term is never suppressed (not even by
# guard_ignore_terms). Any other line is a finding in the public tree
# or an error, and fails the test.
printf '== guard\n'
(cd "$CLONE" && "$BIN" guard "$CLONE" </dev/null >"$O/guard" 2>&1) || true
EXTRA=$(grep -v '^docs/example-config.json:' "$O/guard" | grep -v '^guard: no findings$' || true)
if [ -n "$EXTRA" ]; then
  printf '%s\n' "$EXTRA" >&2
  die "guard: findings in the clone outside docs/example-config.json"
fi

printf 'CLEAN CLONE OK\n'
