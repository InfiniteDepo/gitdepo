# Actions test results

A job uploads JUnit XML test results with its own token; they appear in the **Tests** tab of the run (Actions → a run → Tests), failures first.

## Uploading

```yaml
      - run: go test ./... 2>&1 | go-junit-report > junit.xml
      - if: always()
        run: |
          curl --fail -X POST -H "Authorization: Bearer ${{ forgejo.token }}" \
            -H 'Content-Type: application/xml' --data-binary @junit.xml \
            "${{ forgejo.server_url }}/api/v1/actions/run/test_results?name=junit.xml"
```

- Only the automatic job token is accepted, while the job runs; the results belong to that job. Other tokens get 403.
- Send the file with `-H 'Content-Type: application/xml'`, never as `application/x-www-form-urlencoded` (curl's default for `--data-binary`): a form content type is read as a form and the file is lost (422).
- A file is at most 8 MiB and 10,000 test cases; a job uploads at most 50 files, 50,000 test cases and 50 MiB of failure messages and stack traces; a run (all its jobs and attempts) at most 200,000 test cases and 200 MiB of messages. A test's duration counts as at most 24 hours. Parsing stops after 10 seconds and at 32 nested elements. Documents with a DTD (`<!DOCTYPE`) are refused, and no entity other than the XML ones is read. Refused files answer 422.
- Test results are not counted in quotas yet.
- JUnit roots `<testsuites>` and `<testsuite>` (nested suites too). A test is identified by its job (the workflow job and its name with the matrix values), its `classname` (or its suite's name) and its `name`, so each matrix leg has its own tests. `<failure>` is *failed*, `<error>` *error*, `<skipped>` *skipped*; messages are cut to 1 KiB and stack traces to 16 KiB.

## Tests tab

- Shows the latest attempt of each job: totals, then the failed tests (with the message and stack trace), skipped and passed ones; filter by status and by test or suite name.
- **Flaky**: a test of a job that both passed and failed on the same commit, in any run of the same workflow (for example a failure, then a passing rerun). Runs of fork pull requests keep their results, but they don't count for flaky tests or history, so a fork can't mark the base repository's tests flaky.
- Each test links to its history: its last 50 results in runs of the same workflow (fork pull request runs left out), with the commits it was flaky on.
- Who can see the run can see its results (Actions read). Deleting a run, by hand or by run retention, deletes its results.
