#!/usr/bin/env python3
# Copyright 2026 The gitdepo contributors. All rights reserved.
# SPDX-License-Identifier: GPL-3.0-or-later
"""Seed a throwaway Bitbucket Data Center 10.2 test instance through its REST API.

Usage: seed.py BASE_URL TOKEN_FILE

Creates users, a group, two projects with repositories, branches and tags, pull requests (open with general, inline,
outdated comments, a task and reviewers in every state; merged; declined), default reviewers, required builds, merge
checks, branch permissions, merge strategy configurations of a repository and of a project with ids gitdepo doesn't
map, build statuses, a webhook, a fork in another project, a pull request from a personal fork and a project access
token. Writes an access token of
the system admin to TOKEN_FILE for the importer.

The passwords below belong to the disposable instance the CI job starts and throws away; they protect nothing.
The instance runs with web sudo off (FEATURE_WEBSUDO=false). Bitbucket 10 refuses Basic authentication and its
login form, so each user signs in through the two-step verification endpoint, which a user without two-step
verification passes with the password alone.
"""

import http.cookiejar
import json
import os
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

BASE = sys.argv[1].rstrip("/")
TOKEN_FILE = sys.argv[2]

ADMIN = ("admin", "admin")
USERS = {  # name: (password, display name); every one is a reviewer or author below
    "alice": ("alice-test-pass", "Alice Author"),
    "bob": ("bob-test-pass", "Bob Approver"),
    "carol": ("carol-test-pass", "Carol Needswork"),
    "dave": ("dave-test-pass", "Dave Unapproved"),
}


class Session:
    def __init__(self, name, password):
        self.name = name
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
        self.call("POST", "/rest/tsv/1.0/authenticate", {"username": name, "password": password, "rememberMe": False, "targetUrl": ""})

    def call(self, method, path, body=None, ok=(200, 201, 204)):
        data = None if body is None else json.dumps(body).encode()
        req = urllib.request.Request(BASE + path, data=data, method=method)
        req.add_header("X-Atlassian-Token", "no-check")
        req.add_header("Accept", "application/json")
        if data is not None:
            req.add_header("Content-Type", "application/json")
        try:
            with self.opener.open(req) as resp:
                text = resp.read().decode()
                status = resp.status
        except urllib.error.HTTPError as e:
            text, status = e.read().decode(), e.code
        if status not in ok:
            sys.exit(f"{self.name}: {method} {path}: {status} {text[:500]}")
        return json.loads(text) if text else None


def q(**params):
    return "?" + urllib.parse.urlencode(params)


def review(session, prp, status):
    """Sets the reviewer status of the session's user on the pull request's current head. A push rescopes the pull
    request in the background, so a 409 (out of date) is retried."""
    for _ in range(30):
        head = session.call("GET", prp)["fromRef"]["latestCommit"]
        result = session.call("PUT", f"{prp}/participants/{session.name}", {
            "user": {"name": session.name}, "status": status, "lastReviewedCommit": head}, ok=(200, 409))
        if result.get("status") == status:
            return
        time.sleep(1)
    sys.exit(f"{session.name}: could not set {status} on {prp}")


def git(repo_dir, *args):
    subprocess.run(["git", "-C", repo_dir, *args], check=True, stdout=subprocess.DEVNULL)


def commit(repo_dir, files, message, delete=()):
    for name, content in files.items():
        path = os.path.join(repo_dir, name)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "w") as f:
            f.write(content)
        git(repo_dir, "add", name)
    for name in delete:
        git(repo_dir, "rm", "-q", name)
    git(repo_dir, "commit", "-q", "-m", message)


def push(repo_dir, token, url, *refspecs):
    git(repo_dir, "-c", f"http.extraHeader=Authorization: Bearer {token}", "push", "-q", url, *refspecs)


def main():
    admin = Session(*ADMIN)
    for name, (password, display) in USERS.items():
        admin.call("POST", "/rest/api/1.0/admin/users" + q(name=name, password=password, displayName=display,
                                                            emailAddress=f"{name}@example.com", addToDefaultGroup="true"))
    admin.call("POST", "/rest/api/1.0/admin/groups" + q(name="developers"))
    admin.call("POST", "/rest/api/1.0/admin/groups/add-users", {"group": "developers", "users": ["bob", "carol"]})
    token = admin.call("PUT", "/rest/access-tokens/1.0/users/admin",
                       {"name": "gitdepo-import", "permissions": ["PROJECT_ADMIN", "REPO_ADMIN"]})["token"]
    with open(TOKEN_FILE, "w") as f:
        f.write(token)
    ids = {u: admin.call("GET", f"/rest/api/1.0/users/{u}")["id"] for u in USERS}

    # projects, grants and repositories
    admin.call("POST", "/rest/api/1.0/projects", {"key": "PRJ", "name": "Platform Team", "description": "Seeded for the import test"})
    admin.call("POST", "/rest/api/1.0/projects", {"key": "OPS", "name": "Operations"})
    admin.call("PUT", "/rest/api/1.0/projects/PRJ/permissions/groups" + q(permission="PROJECT_WRITE", name="developers"))
    admin.call("PUT", "/rest/api/1.0/projects/PRJ/permissions/users" + q(permission="PROJECT_READ", name="dave"))
    for key, slug in (("PRJ", "api"), ("OPS", "deploy")):
        admin.call("POST", f"/rest/api/1.0/projects/{key}/repos", {"name": slug, "scmId": "git", "defaultBranch": "main"})
    api = "/rest/api/1.0/projects/PRJ/repos/api"
    admin.call("PUT", api + "/permissions/users" + q(permission="REPO_WRITE", name="alice"))
    admin.call("PUT", api + "/permissions/users" + q(permission="REPO_WRITE", name="bob"))
    admin.call("PUT", "/rest/api/1.0/projects/PRJ/permissions/users" + q(permission="PROJECT_WRITE", name="alice"))

    # content: main, feature branches, an annotated and a lightweight tag
    work = tempfile.mkdtemp()
    for key, slug in (("PRJ", "api"), ("OPS", "deploy")):
        d = os.path.join(work, slug)
        subprocess.run(["git", "init", "-q", "-b", "main", d], check=True)
        git(d, "config", "user.name", "Seed")
        git(d, "config", "user.email", "admin@example.com")
        commit(d, {"README.md": f"# {slug}\n", "old.txt": "line one\nline two\n", "src/app.py": "print('hello')\nprint('world')\n"}, "Initial commit")
        git(d, "tag", "-a", "v1.0", "-m", "Release 1.0")
        git(d, "tag", "v1.0-light")
        url = f"{BASE}/scm/{key.lower()}/{slug}.git"
        if slug == "api":
            git(d, "checkout", "-q", "-b", "release/1.0")
            git(d, "checkout", "-q", "-b", "feature/login", "main")
            commit(d, {"src/app.py": "print('hello')\nprint('login')\n", "old.txt": "line one\nline 2\n"}, "Add login")
            git(d, "checkout", "-q", "-b", "feature/docs", "main")
            commit(d, {"docs/guide.md": "# Guide\n"}, "Add a guide")
            git(d, "checkout", "-q", "-b", "feature/abandoned", "main")
            commit(d, {"tmp.txt": "abandoned\n"}, "Abandoned work")
            git(d, "checkout", "-q", "main")
            push(d, token, url, "main", "release/1.0", "feature/login", "feature/docs", "feature/abandoned", "--tags")
        else:
            push(d, token, url, "main", "--tags")

    # the pull request under review: reviewers in every state, comments of every kind
    alice = Session("alice", USERS["alice"][0])
    reviewers = [{"user": {"name": u}} for u in ("bob", "carol", "dave")]
    pr = alice.call("POST", api + "/pull-requests", {
        "title": "Add login", "description": "Adds the login flow.",
        "fromRef": {"id": "refs/heads/feature/login"}, "toRef": {"id": "refs/heads/main"}, "reviewers": reviewers})
    prp = f"{api}/pull-requests/{pr['id']}"
    bob, carol = Session("bob", USERS["bob"][0]), Session("carol", USERS["carol"][0])
    general = bob.call("POST", prp + "/comments", {"text": "Looks good overall."})
    alice.call("POST", prp + "/comments", {"text": "Thanks!", "parent": {"id": general["id"]}})
    inline = carol.call("POST", prp + "/comments", {"text": "Rename this output.", "anchor": {
        "path": "src/app.py", "line": 2, "lineType": "ADDED", "fileType": "TO", "diffType": "EFFECTIVE"}})
    alice.call("POST", prp + "/comments", {"text": "Done in the next commit.", "parent": {"id": inline["id"]}})
    carol.call("POST", prp + "/comments", {"text": "Why change this line?", "anchor": {
        "path": "old.txt", "line": 2, "lineType": "ADDED", "fileType": "TO", "diffType": "EFFECTIVE"}})
    carol.call("POST", prp + "/comments", {"text": "Add tests before merging.", "severity": "BLOCKER"})
    # a new commit removes the line of the second inline comment: Bitbucket marks it outdated (orphaned)
    d = os.path.join(work, "api")
    git(d, "checkout", "-q", "feature/login")
    commit(d, {}, "Drop old.txt", delete=("old.txt",))
    push(d, token, f"{BASE}/scm/prj/api.git", "feature/login")
    review(bob, prp, "APPROVED")
    review(carol, prp, "NEEDS_WORK")
    # dave stays UNAPPROVED

    # a merged and a declined pull request
    merged = alice.call("POST", api + "/pull-requests", {
        "title": "Add a guide", "fromRef": {"id": "refs/heads/feature/docs"}, "toRef": {"id": "refs/heads/main"}, "reviewers": [{"user": {"name": "bob"}}]})
    review(bob, f"{api}/pull-requests/{merged['id']}", "APPROVED")
    merged = admin.call("GET", f"{api}/pull-requests/{merged['id']}")
    admin.call("POST", f"{api}/pull-requests/{merged['id']}/merge" + q(version=merged["version"]), {})
    declined = alice.call("POST", api + "/pull-requests", {
        "title": "Abandoned work", "fromRef": {"id": "refs/heads/feature/abandoned"}, "toRef": {"id": "refs/heads/main"}})
    alice.call("POST", f"{api}/pull-requests/{declined['id']}/decline" + q(version=declined["version"]), {})

    # repository settings: default reviewers, required builds, branch permissions, merge strategies, a webhook
    any_ref = {"id": "ANY_REF_MATCHER_ID", "type": {"id": "ANY_REF"}}
    main_branch = {"id": "refs/heads/main", "type": {"id": "BRANCH"}}
    admin.call("POST", "/rest/default-reviewers/1.0/projects/PRJ/repos/api/condition", {
        "reviewers": [{"id": ids["bob"]}, {"id": ids["carol"]}], "sourceMatcher": any_ref, "targetMatcher": main_branch, "requiredApprovals": 1})
    admin.call("POST", "/rest/default-reviewers/1.0/projects/PRJ/condition", {
        "reviewers": [{"id": ids["alice"]}, {"id": ids["dave"]}], "sourceMatcher": any_ref,
        "targetMatcher": {"id": "release/*", "type": {"id": "PATTERN"}}, "requiredApprovals": 0})
    admin.call("POST", "/rest/required-builds/latest/projects/PRJ/repos/api/condition", {
        "buildParentKeys": ["ci-build"], "refMatcher": main_branch})
    # release/1.0 is also a release/* branch, whose rule gitdepo would no longer apply to it: reported, not mapped
    admin.call("POST", "/rest/required-builds/latest/projects/PRJ/repos/api/condition", {
        "buildParentKeys": ["release-build"], "refMatcher": {"id": "refs/heads/release/1.0", "type": {"id": "BRANCH"}}})
    restrictions = "/rest/branch-permissions/2.0/projects/PRJ/repos/api/restrictions"
    admin.call("POST", restrictions, {"type": "fast-forward-only", "matcher": main_branch, "users": [], "groups": []})
    admin.call("POST", restrictions, {"type": "no-deletes", "matcher": main_branch, "users": [], "groups": []})
    admin.call("POST", restrictions, {"type": "pull-request-only", "matcher": main_branch, "users": ["alice"], "groups": []})
    admin.call("POST", restrictions, {"type": "read-only", "matcher": {"id": "release/*", "type": {"id": "PATTERN"}}, "users": [], "groups": ["developers"]})
    admin.call("POST", restrictions, {"type": "no-deletes", "matcher": {"id": "HOTFIX", "type": {"id": "MODEL_CATEGORY"}}, "users": [], "groups": []})
    admin.call("POST", "/rest/branch-permissions/2.0/projects/OPS/restrictions", {"type": "no-deletes", "matcher": main_branch, "users": [], "groups": []})
    admin.call("POST", api + "/settings/pull-requests", {
        "requiredApprovers": 1, "requiredAllApprovers": True, "needsWork": True, "requiredAllTasksComplete": True, "mergeConfig": {
        "defaultStrategy": {"id": "squash"},
        "strategies": [{"id": s} for s in ("no-ff", "squash", "ff", "squash-ff-only", "rebase-no-ff")]}})
    # OPS/deploy inherits its project's merge strategies
    admin.call("POST", "/rest/api/1.0/projects/OPS/settings/pull-requests/git", {"mergeConfig": {
        "defaultStrategy": {"id": "rebase-ff-only"}, "strategies": [{"id": "rebase-ff-only"}, {"id": "ff"}]}})
    # build statuses of the main branch and of the open pull request's head
    main_head = admin.call("GET", api + "/branches/default")["latestCommit"]
    pr_head = admin.call("GET", prp)["fromRef"]["latestCommit"]
    for sha, key, state in ((main_head, "ci-build", "SUCCESSFUL"), (main_head, "lint", "FAILED"), (pr_head, "ci-build", "INPROGRESS")):
        admin.call("POST", f"{api}/commits/{sha}/builds", {"key": key, "state": state, "name": key, "url": f"https://ci.example.com/{key}/{sha[:8]}"})
    admin.call("POST", api + "/webhooks", {"name": "ci", "url": "https://ci.example.com/hook", "active": True,
                                           "events": ["repo:refs_changed", "pr:opened", "pr:merged"]})
    # forks: OPS/api-fork of PRJ/api (both imported: a fork link), and alice's personal fork with a pull request into
    # PRJ/api (not imported: its head comes with PRJ/api's refs/pull-requests/<id>/from), and a project access token
    # (reported as unmapped, never copied)
    admin.call("POST", api, {"name": "api-fork", "project": {"key": "OPS"}})
    alice.call("POST", api, {"name": "api"})
    git(d, "checkout", "-q", "-b", "feature/fork", "main")
    commit(d, {"fork.txt": "from a fork\n"}, "Work in a fork")
    alice_token = alice.call("PUT", "/rest/access-tokens/1.0/users/alice", {"name": "fork-push", "permissions": ["REPO_WRITE"]})["token"]
    push(d, alice_token, f"{BASE}/scm/~alice/api.git", "feature/fork")
    fork_pr = alice.call("POST", api + "/pull-requests", {
        "title": "From a fork",
        "fromRef": {"id": "refs/heads/feature/fork", "repository": {"slug": "api", "project": {"key": "~ALICE"}}},
        "toRef": {"id": "refs/heads/main", "repository": {"slug": "api", "project": {"key": "PRJ"}}}})
    admin.call("PUT", "/rest/access-tokens/1.0/projects/PRJ", {"name": "ci-token", "permissions": ["PROJECT_READ"]})
    print(f"seeded {BASE}: projects PRJ and OPS, pull requests {pr['id']}, {merged['id']}, {declined['id']} and {fork_pr['id']} (from a fork)")


main()
