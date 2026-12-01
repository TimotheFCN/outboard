#!/usr/bin/env bash
# End-to-end check of the Mac side on this Mac, through the local transport.
# Uses a throwaway OUTBOARD_HOME and its own pueued; never touches ~/.outboard.
# Usage: scripts/e2e-local.sh   (requires: go, pueue, Homebrew rsync, git, jq)
set -euo pipefail
cd "$(dirname "$0")/.."
go build -o bin/outboard ./cmd/outboard
B="$PWD/bin/outboard"
T="$(mktemp -d /tmp/ob-e2e.XXXX)" # short: pueue's socket path must fit in 104 bytes
export OUTBOARD_HOME="$T/home" OUTBOARD_LOCAL=1 XDG_CONFIG_HOME="$T/cfg"
trap 'pueue -c "$T/home/pueue/pueue.yml" shutdown >/dev/null 2>&1 || true; echo "left $T for inspection"' EXIT

pass() { printf '  ok  %s\n' "$1"; }
fail() { printf 'FAIL  %s\n' "$1"; exit 1; }
expect_exit() { local want=$1; shift; set +e; "$@" >/dev/null 2>&1; local got=$?; set -e; [ "$got" = "$want" ] || fail "exit $got, want $want: $*"; }

"$B" mac init-dev >/dev/null
R="$T/repo"; mkdir -p "$R/sub"; cd "$R"
git init -q
printf 'hello\n' > a.txt; printf 'x\n' > sub/b.txt; printf 'SECRET=1\n' > .env
printf '.env\nbuild/\n' > .gitignore; ln -s a.txt link; ln -s /etc/passwd evil
git add -A; git -c user.email=t@t -c user.name=t commit -qm init; echo untracked > u.txt

out=$("$B" --json sync)
[ "$(jq .files <<<"$out")" = 5 ] || fail "sync file count: $out"
jq -e '.skipped[] | select(.path=="evil")' <<<"$out" >/dev/null || fail "escaping symlink not skipped"
pass "sync respects .gitignore and skips escaping symlinks"

out=$("$B" run --wait 30s -- sh -c 'ls -A; env')
grep -q '^\.env$' <<<"$out" && fail ".env was synced"
grep -q '^SSH_' <<<"$out" && fail "SSH env leaked into job"
grep -q '^PATH=.*/opt/homebrew/bin:' <<<"$out" || fail "curated PATH missing"
pass "jobs get a curated env and no ignored files"

SECRET_TOKEN=s3cr3t-e2e "$B" run --secret-env SECRET_TOKEN --wait 30s -- sh -c 'test "${#SECRET_TOKEN}" = 10' >/dev/null || fail "secret not delivered"
! grep -rq s3cr3t-e2e "$T/home/pueue/data/state.json" "$T/home/jobs" "$T/home/secrets" || fail "secret persisted"
pass "secrets reach the job and are not persisted"

J=$("$B" --json run --lane heavy --sh -- 'sleep 41 & sleep 42' | jq -r .job.id)
for _ in $(seq 50); do [ "$("$B" --json wait "$J" --timeout 1s | jq -r .state)" = running ] && break; done
expect_exit 75 "$B" run -- true
pass "second writer on the same worktree gets workspace_busy (75)"
expect_exit 3 "$B" wait "$J" --timeout 1s
pass "bounded wait exits 3 while running"
[ "$("$B" --json cancel "$J" | jq -r .state)" = cancelled ] || fail "cancel state"
pgrep -f 'sleep 4[12]' >/dev/null && fail "process group survived cancel"
"$B" run --wait 20s -- true >/dev/null || fail "lock not released by cancel"
pass "cancel kills the process group and releases the lock"

"$B" --json run --lane heavy -- sleep 3 >/dev/null
out=$("$B" --json run --wait 60s -- true 2>/dev/null) || fail "run --wait did not wait for the busy worktree"
[ "$(jq -r .job.state <<<"$out")" = succeeded ] || fail "waited run state: $out"
[ -n "$(jq -r '.sync.repo_cache // empty' <<<"$out")" ] || fail "repo_cache missing from sync result"
pass "run --wait queues behind the job holding the worktree"

git mv sub/b.txt sub/c.txt; echo more >> a.txt
[ "$("$B" --json sync | jq .deleted)" = 1 ] || fail "rename did not delete old path"
pass "tracked deletions/renames propagate"

"$B" run --wait 20s --sh -- '{ cat a.txt; echo mac; } > t && mv t a.txt; echo gen > Gen.swift; mkdir -p build; echo o > build/x.o' >/dev/null
sed -i '' '1s/^/LINUX: /' a.txt
"$B" pull --patch >/dev/null || fail "clean patch refused"
[ "$(head -1 a.txt)" = "LINUX: hello" ] && [ "$(tail -1 a.txt)" = mac ] && [ -f Gen.swift ] && [ ! -e build ] || fail "patch result"
pass "patch three-way merges and ignores build outputs"

"$B" sync >/dev/null; "$B" run --wait 20s -- sh -c 'echo MAC > top.txt' >/dev/null; echo LINUX > top.txt
expect_exit 1 "$B" pull --patch
[ "$(cat top.txt)" = LINUX ] || fail "conflicting patch wrote"
pass "conflicting patch is refused without writing"

"$B" run --wait 10s --sh -- 'mkdir -p build/App.app && echo bin > build/App.app/App' >/dev/null
"$B" pull build/App.app "$T/fetched" >/dev/null; [ -f "$T/fetched/App.app/App" ] || fail "artifact pull"
pass "artifacts are fetched only on request"

git -c user.email=t@t -c user.name=t commit -qam wip; git worktree add -q "$T/wt2" -b wt2
out=$(cd "$T/wt2" && "$B" --json sync)
[ "$(jq -r .seeded_from <<<"$out")" != null ] || fail "fresh worktree not seeded: $out"
pass "fresh worktree seeded from a sibling copy ($(jq .timing_ms.total <<<"$out") ms)"
j1=$("$B" --json run --wait 10s -- sh -c 'echo first-job-output' | jq -r .job.id)
"$B" prune >/dev/null                                  # saves logs, then cleans finished pueue tasks
"$B" run --wait 10s -- sh -c 'echo second-job-output' >/dev/null   # pueue reuses task numbers
out=$("$B" logs "$j1" 2>&1 || true)
grep -q first-job-output <<<"$out" && ! grep -q second-job-output <<<"$out" || fail "logs of a cleaned job: $out"
pass "logs survive pueue clean and never show another job's output"
echo "all e2e checks passed"
