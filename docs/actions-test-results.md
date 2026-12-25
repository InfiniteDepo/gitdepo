# Actions test results

A job uploads JUnit XML test results with its own token; they appear in the **Tests** tab of the run (Actions → a run → Tests), failures first.

## Uploading

```yaml
      - run: go test ./... 2>&1 | go-junit-report > junit.xml
      - if: always()
        run: |
          curl --fail -X POST -H "Authorization: Bearer ${{ forgejo.token }}" \
            -H "Content-Type: application/xml" --data-binary @junit.xml \
            "${{ forgejo.server_url }}/api/v1/actions/run/test_results?name=junit.xml"
```

- Only the automatic job token is accepted, while the job runs; the results belong to that job. Other tokens get 403.
- Send `Content-Type: application/xml`: a form content type (curl's default for `--data-binary`) is read as a form.
- A file is at most 8 MiB and 10,000 test cases; a job uploads at most 50 files and 50,000 test cases. Parsing stops after 10 seconds and at 32 nested elements. Documents with a DTD (`<!DOCTYPE`) are refused, and no entity other than the XML ones is read. Refused files answer 422.
- JUnit roots `<testsuites>` and `<testsuite>` (nested suites too). A test is identified by its `classname` (or its suite's name) and its `name`. `<failure>` is *failed*, `<error>` *error*, `<skipped>` *skipped*; messages are cut to 1 KiB and stack traces to 16 KiB.

## Tests tab

- Shows the latest attempt of each job: totals, then the failed tests (with the message and stack trace), skipped and passed ones; filter by status and by test or suite name.
- **Flaky**: a test that both passed and failed on the same commit, in any run of the same workflow (for example a failure, then a passing rerun).
- Each test links to its history: its last 50 results in runs of the same workflow, with the commits it was flaky on.
- Who can see the run can see its results (Actions read). Deleting a run, by hand or by run retention, deletes its results.
