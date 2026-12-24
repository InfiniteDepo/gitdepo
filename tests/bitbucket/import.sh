#!/usr/bin/env bash
# Copyright 2026 The gitdepo contributors. All rights reserved.
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Imports the seeded Bitbucket test instance (start.sh, seed.py) into a fresh gitdepo and checks the result.
# Usage: import.sh GITDEPO_BINARY BITBUCKET_URL OUT_DIR [HTTP_PORT]
# OUT_DIR receives the import reports (report.txt, report.csv, rerun.txt, the JSON run reports) and the gitdepo log.
set -euo pipefail

bin=$(realpath "$1")
bitbucket=$2
out=$(realpath -m "$3")
port=${4:-3658}
here=$(dirname "$(realpath "$0")")
root=$(realpath "$here/../..") # templates and locales of a build without bindata
work=$(mktemp -d)
mkdir -p "$out"

# the seed wrote an access token of the Bitbucket admin; it only exists on the throwaway instance
token_file=$work/bitbucket-token
python3 -I "$here/seed.py" "$bitbucket" "$token_file"

cat > "$work/app.ini" << EOF
APP_NAME = gitdepo import test
RUN_MODE = prod
WORK_PATH = $work

[server]
HTTP_ADDR = 127.0.0.1
HTTP_PORT = $port
ROOT_URL = http://127.0.0.1:$port/
DISABLE_SSH = true
LFS_START_SERVER = false
INTERNAL_LISTENER_PATH = $work/internal.sock
STATIC_ROOT_PATH = $root

[database]
DB_TYPE = sqlite3
PATH = $work/gitdepo.db

[repository]
ROOT = $work/repositories

[security]
INSTALL_LOCK = true
SECRET_KEY = $("$bin" generate secret SECRET_KEY)

[service]
DISABLE_REGISTRATION = true

[mailer]
ENABLED = false

[migrations]
; the Bitbucket test instance runs on this machine, over plain HTTP
ALLOW_LOCALNETWORKS = true
ALLOW_UNENCRYPTED = true

[log]
MODE = file
LEVEL = Info
ROOT_PATH = $out
EOF
gd() { "$bin" --config "$work/app.ini" --work-path "$work" "$@"; }

gd migrate > /dev/null
gd admin user create --admin --username importer --password importer-test-pass --email importer@example.com --must-change-password=false > /dev/null
# alice and bob match their Bitbucket accounts (email); carol and dave don't exist, so --import-users creates them (the
# seeded token can list Bitbucket 10.2's users)
for u in alice bob; do
  gd admin user create --username "$u" --password "$u-test-pass" --email "$u@example.com" --must-change-password=false > /dev/null
done
api_token=$(gd admin user generate-access-token --username importer --token-name import --scopes write:organization --raw | tail -n 1)

"$bin" --config "$work/app.ini" --work-path "$work" web > "$out/web.log" 2>&1 &
web=$!
trap 'kill $web 2> /dev/null || true; rm -rf "$work"' EXIT
for _ in $(seq 60); do
  curl -sf "http://127.0.0.1:$port/api/healthz" > /dev/null && break
  sleep 1
done
api() { curl -sfS -H "Authorization: token $api_token" -H 'Content-Type: application/json' "$@"; }
api -X POST "http://127.0.0.1:$port/api/v1/orgs" -d '{"username": "imported"}' > /dev/null

# the import; the strategies, conditions and branch permissions gitdepo doesn't map must not fail it
status=0
gd admin bitbucket-import --server "$bitbucket" --org imported --doer importer --token-file "$token_file" \
  --skip-unmapped --import-users --csv "$out/report.csv" --report-dir "$out" > "$out/report.txt" || status=$?
cat "$out/report.txt"
[ "$status" = 0 ] || { echo "the import failed ($status)" >&2; exit 1; }

# the report lists every repository as imported and everything gitdepo doesn't map
failed=0
expect() {
  if ! grep -qE "$1" "$out/report.txt"; then
    echo "::error::the report has no line matching: $1"
    failed=1
  fi
}
expect '^repository +created +PRJ/api -> imported/platform-team/api'
expect '^repository +created +OPS/deploy -> imported/operations/deploy'
expect '^pull_request +partial +PRJ/api #1 .*1 outdated inline comment\(s\), shown as outdated'
# mapped onto the branch rules, merge styles and commit statuses, with what was left out in the reason
expect '^default_reviewers +partial +PRJ/api default reviewers [0-9]+: from any branch to branch main: bob, carol, 1 approval\(s\) -> main .*: reviewers dropped: carol \(created by this run\)$'
expect '^default_reviewers +partial +PRJ default reviewers [0-9]+: from any branch to pattern release/\*: alice, dave, 0 approval\(s\) -> \{release/\*,\*\*/release/\*\} .*: reviewers dropped: dave \(created by this run\)$'
expect '^required_builds +created +PRJ/api required builds [0-9]+: ci-build on branch main -> main '
expect '^required_builds +skipped +PRJ/api required builds [0-9]+: release-build on branch release/1.0 .*: unmapped: the branch rule \{release/\*,\*\*/release/\*\} could match the same branches'
expect '^merge_strategies +partial +PRJ/api merge strategies no-ff, ff, rebase-no-ff, squash, squash-ff-only, default squash -> merge styles merge, rebase-merge, squash, default squash .*: unmapped: the merge strategy "ff" is not supported'
expect '^merge_strategies +partial +OPS/deploy merge strategies ff, rebase-ff-only, default rebase-ff-only \(from the project\) -> merge styles rebase, default rebase .*: unmapped: the merge strategy "ff" is not supported'
expect '^merge_checks +partial +PRJ/api merge checks: 1 approval\(s\), all reviewers approve, no "needs work", all tasks resolved -> branch rules main, hotfix/\*\*, \{release/\*,\*\*/release/\*\} .*"all reviewers approve" mapped to blocking on review requests'
expect '^build_statuses +created +PRJ/api build statuses -> imported/platform-team/api: 3 commit status\(es\)'
# a branch type of Bitbucket's default branching model, which PRJ/api keeps: a rule on its prefix, combined with the
# repository's other rules since it is a pattern
expect '^rule +partial +PRJ/api HOTFIX -> hotfix/\*\* on imported/platform-team/api: .*the branch type HOTFIX \(hotfix/\) of the branching model as it is now'
expect '^rule +partial +PRJ/api HOTFIX -> hotfix/\*\* on imported/platform-team/api: .*stricter than Bitbucket \(overlapping restrictions\)'
# --import-users: Bitbucket 10.2 lets the seeded personal token list its users but refuses their SSH keys (401): the
# users are matched or created, the keys skipped, and the import goes on
expect '^user +reused +alice -> alice: matched by email$'
expect '^user +reused +bob -> bob: matched by email$'
expect '^user +created +carol -> carol: created as a disabled placeholder: activate it, or merge it into the person'"'"'s account with admin bitbucket-merge-user$'
expect '^user +created +dave -> dave: created as a disabled placeholder: activate it, or merge it into the person'"'"'s account with admin bitbucket-merge-user$'
expect '^ssh_key +skipped +user SSH keys -> : the token has no admin rights in Bitbucket$'
if grep -E '^ssh_key +(created|planned|reused|failed)' "$out/report.txt"; then
  echo "::error::user SSH keys were imported"
  failed=1
fi
# carol and dave are disabled placeholders: inactive, sign-in prohibited
python3 -I - "$work/gitdepo.db" << 'EOF' || failed=1
import sqlite3, sys
rows = dict(sqlite3.connect(sys.argv[1]).execute(
    "SELECT lower_name, is_active = 0 AND prohibit_login = 1 FROM `user` WHERE lower_name IN ('carol', 'dave')").fetchall())
if rows != {"carol": 1, "dave": 1}:
    print("::error::expected carol and dave as disabled placeholders:", rows)
    sys.exit(1)
EOF
user_keys=$(python3 -I -c 'import sqlite3, sys; print(sqlite3.connect(sys.argv[1]).execute("SELECT COUNT(*) FROM public_key WHERE type = 1").fetchone()[0])' "$work/gitdepo.db")
[ "$user_keys" = 0 ] || { echo "::error::expected no user SSH keys, found $user_keys"; failed=1; }
expect '^access_token +skipped +PRJ token ci-token .*unmapped'
expect '^repository +created +OPS/api-fork -> imported/operations/api-fork'
expect '^fork +created +OPS/api-fork forked from PRJ/api'
if grep -E '^(repository|project) +(failed|conflict)' "$out/report.txt"; then
  failed=1
fi

# the pull request under review: every reviewer state, the outdated comment (read from the database: the API shows
# neither the original author of an unmatched reviewer nor whether a comment is outdated)
python3 -I - "$work/gitdepo.db" << 'EOF' || failed=1
import sqlite3, sys
db = sqlite3.connect(sys.argv[1])
pr = """SELECT issue.id FROM issue JOIN repository ON repository.id = issue.repo_id
        WHERE repository.lower_name = 'api' AND repository.group_name = 'platform-team' AND issue.`index` = 1"""
states = {}
for who, typ in db.execute(f"""SELECT COALESCE(NULLIF(review.original_author, ''), `user`.lower_name), review.type FROM review
                                LEFT JOIN `user` ON `user`.id = review.reviewer_id WHERE review.issue_id = ({pr})"""):
    states.setdefault(who, set()).add(typ)
print("review types by reviewer (1 approve, 2 comment, 3 request changes, 4 review request):", states)
errors = [f"{who} {typ}" for who, typ in (("bob", 1), ("carol", 3), ("dave", 4)) if typ not in states.get(who, set())]
outdated = db.execute(f"SELECT tree_path FROM comment WHERE type = 21 AND invalidated = 1 AND issue_id = ({pr})").fetchall()
print("outdated code comments:", outdated)
if outdated != [("old.txt",)]:
    errors.append("the outdated comment on old.txt")
tasks = db.execute(f"""SELECT pull_task.content, pull_task.is_done, comment.content FROM pull_task
                       JOIN comment ON comment.id = pull_task.comment_id WHERE pull_task.issue_id = ({pr})""").fetchall()
print("tasks:", tasks)
if tasks != [("Add tests before merging.", 0, "Add tests before merging.")]:
    errors.append("the open task, made from its comment")
if errors:
    print("::error::missing in the imported pull request: " + ", ".join(errors))
    sys.exit(1)
EOF

# the pull request from alice's personal fork (not imported) has the fork's head commit, and OPS/api-fork is a fork of
# PRJ/api
python3 -I - "$work/gitdepo.db" "$work/repositories" "$bitbucket" "$token_file" << 'EOF' || failed=1
import json, sqlite3, subprocess, sys, urllib.request
db = sqlite3.connect(sys.argv[1])
token = open(sys.argv[4]).read().strip()
req = urllib.request.Request(f"{sys.argv[3]}/rest/api/1.0/projects/PRJ/repos/api/pull-requests?state=ALL&limit=100",
                             headers={"Authorization": "Bearer " + token})
fork_pr = [p for p in json.load(urllib.request.urlopen(req))["values"] if p["fromRef"]["repository"]["project"]["key"] == "~ALICE"][0]
repo = f"{sys.argv[2]}/imported/platform-team/api.git"
head = subprocess.run(["git", "-C", repo, "rev-parse", f"refs/pull/{fork_pr['id']}/head"], capture_output=True, text=True).stdout.strip()
print("fork pull request", fork_pr["id"], "head", head, "in Bitbucket", fork_pr["fromRef"]["latestCommit"])
errors = []
if head != fork_pr["fromRef"]["latestCommit"]:
    errors.append("the head of the pull request from a fork")
forks = db.execute("""SELECT fork.is_fork, fork.fork_id = origin.id FROM repository fork, repository origin
                      WHERE fork.lower_name = 'api-fork' AND origin.lower_name = 'api' AND origin.group_name = 'platform-team'""").fetchall()
print("fork link:", forks)
if forks != [(1, 1)]:
    errors.append("the fork link of OPS/api-fork")
if errors:
    print("::error::not imported as expected: " + ", ".join(errors))
    sys.exit(1)
EOF

# the branch rule of main holds the default reviewers, the required build and the merge checks; the merge styles and
# the build statuses are the repository's
python3 -I - "$work/gitdepo.db" << 'EOF' || failed=1
import json, sqlite3, sys
db = sqlite3.connect(sys.argv[1])
repo = "SELECT id FROM repository WHERE lower_name = 'api' AND group_name = 'platform-team'"
errors = []
rule = db.execute(f"""SELECT id, enable_status_check, status_check_contexts, required_approvals, block_on_rejected_reviews,
                      block_on_incomplete_tasks, block_on_official_review_requests FROM protected_branch
                      WHERE repo_id = ({repo}) AND branch_name = 'main'""").fetchone()
print("rule main:", rule)
if not rule or rule[1:] != (1, '["ci-build"]', 1, 1, 1, 1):
    errors.append("the required build and merge checks on main")
else:
    approvals = db.execute("""SELECT approval_rule.required_count, `user`.lower_name FROM approval_rule, json_each(approval_rule.user_i_ds)
                              JOIN `user` ON `user`.id = json_each.value WHERE protected_branch_id = ? AND request_reviews = 1""", (rule[0],)).fetchall()
    print("default reviewers of main:", approvals)
    if approvals != [(1, "bob")]:
        errors.append("the default reviewers of main")
cfg = json.loads(db.execute(f"SELECT config FROM repo_unit WHERE repo_id = ({repo}) AND type = 3").fetchone()[0])
styles = sorted(k for k in ("AllowMerge", "AllowRebase", "AllowRebaseMerge", "AllowSquash", "AllowFastForwardOnly") if cfg.get(k))
print("merge styles:", styles, "default", cfg.get("DefaultMergeStyle"))
if styles != ["AllowMerge", "AllowRebaseMerge", "AllowSquash"] or cfg.get("DefaultMergeStyle") != "squash":
    errors.append("the merge styles")
statuses = sorted(db.execute(f"SELECT context, state FROM commit_status WHERE repo_id = ({repo})").fetchall())
print("commit statuses:", statuses)
if statuses != [("ci-build", "pending"), ("ci-build", "success"), ("lint", "failure")]:
    errors.append("the build statuses")
if errors:
    print("::error::not imported as expected: " + ", ".join(errors))
    sys.exit(1)
EOF

# a second run, as after an interruption, resumes: everything is reused, nothing is imported twice, and with
# --archive-source the imported Bitbucket repositories become read-only where Bitbucket allows it (the token has
# REPO_ADMIN; Bitbucket refuses to archive PRJ/api, which has an open pull request: a warning, not a failure)
# meanwhile in Bitbucket (a cutover): the open pull request "Add login" gets a new description and a comment; the
# second run reads it again and updates it in place
python3 -I - "$bitbucket" "$token_file" << 'EOF'
import json, sys, urllib.request
base, token = sys.argv[1].rstrip("/"), open(sys.argv[2]).read().strip()
def call(method, path, body=None):
    req = urllib.request.Request(base + path, method=method, data=None if body is None else json.dumps(body).encode(),
                                 headers={"Authorization": "Bearer " + token, "Content-Type": "application/json", "Accept": "application/json"})
    with urllib.request.urlopen(req) as resp:
        text = resp.read().decode()
        return json.loads(text) if text else None
prs = "/rest/api/1.0/projects/PRJ/repos/api/pull-requests"
pr = next(p for p in call("GET", prs + "?state=OPEN&limit=100")["values"] if p["title"] == "Add login")
call("PUT", f"{prs}/{pr['id']}", {"version": pr["version"], "title": pr["title"], "description": "Adds the login flow (v2).",
                                  "reviewers": [{"user": {"name": r["user"]["name"]}} for r in pr["reviewers"]]})
call("POST", f"{prs}/{pr['id']}/comments", {"text": "Added after the first run."})
EOF
count_pulls() { python3 -I -c 'import sqlite3, sys; print(sqlite3.connect(sys.argv[1]).execute("SELECT COUNT(*) FROM issue").fetchone()[0])' "$work/gitdepo.db"; }
pulls=$(count_pulls)
status=0
gd admin bitbucket-import --server "$bitbucket" --org imported --doer importer --token-file "$token_file" \
  --skip-unmapped --import-users --archive-source --report-dir "$out" > "$out/rerun.txt" || status=$?
cat "$out/rerun.txt"
[ "$status" = 0 ] || { echo "the second run failed ($status)" >&2; exit 1; }
for re in '^repository +reused +PRJ/api ' '^repository +reused +OPS/deploy ' '^archive +created +OPS/deploy ' \
  '^archive +skipped +PRJ/api .*Bitbucket refused to archive it \(status 403\): .*open pull request' '^fork +reused +OPS/api-fork ' \
  '^user +reused +carol -> carol: created by an earlier import$' '^user +reused +dave -> dave: created by an earlier import$' \
  '^ssh_key +skipped +user SSH keys -> : the token has no admin rights in Bitbucket$' \
  '^pull_requests +updated +PRJ/api -> imported/platform-team/api: 1 updated, 0 new$' \
  '^All 2 run\(s\)'; do
  grep -qE "$re" "$out/rerun.txt" || { echo "::error::the second run has no line matching: $re"; failed=1; }
done
if grep -E '^pull_requests +failed' "$out/rerun.txt"; then
  echo "::error::the second run failed to update pull requests"
  failed=1
fi
if grep -E '^(repository|project) +(created|resumed|failed|conflict)' "$out/rerun.txt"; then
  echo "::error::the second run imported something again"
  failed=1
fi
[ "$(count_pulls)" = "$pulls" ] || { echo "::error::the second run changed the number of pull requests"; failed=1; }
python3 -I - "$work/gitdepo.db" << 'EOF' || failed=1
import sqlite3, sys
db = sqlite3.connect(sys.argv[1])
issue = """SELECT issue.id FROM issue JOIN repository ON repository.id = issue.repo_id
           WHERE repository.lower_name = 'api' AND repository.group_name = 'platform-team' AND issue.name = 'Add login'"""
content = db.execute(f"SELECT content FROM issue WHERE id = ({issue})").fetchone()[0]
added = db.execute(f"SELECT COUNT(*) FROM comment WHERE issue_id = ({issue}) AND content = 'Added after the first run.'").fetchone()[0]
print("Add login after the second run:", repr(content), added)
if content != "Adds the login flow (v2)." or added != 1:
    print("::error::the second run didn't update 'Add login' in place")
    sys.exit(1)
EOF
[ "$(ls "$out"/bitbucket-import-imported-*.json | wc -l)" = 2 ] || { echo "::error::expected one JSON report per run"; failed=1; }
python3 -I - "$bitbucket" "$token_file" << 'EOF' || failed=1
import json, sys, urllib.request
token = open(sys.argv[2]).read().strip()
for path, want in (("OPS/repos/deploy", True), ("PRJ/repos/api", False)):
    req = urllib.request.Request(f"{sys.argv[1]}/rest/api/1.0/projects/{path}", headers={"Authorization": "Bearer " + token})
    if json.load(urllib.request.urlopen(req)).get("archived", False) != want:
        print(f"::error::{path} should {'' if want else 'not '}be archived in Bitbucket")
        sys.exit(1)
EOF
exit $failed
