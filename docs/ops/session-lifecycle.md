# Session cleanup and lifecycle diagnostics

Session idle TTL and async task execution timeout are separate controls. A successful task releases its operation guard; it does not close the browser. Session TTL defaults to 900 seconds, and successful browser use or live-view renewal refreshes that session's idle deadline. This change does not shorten TTL or change renewal behavior.

## Cleanup contract

- Each browser is registered before initialization reads session metadata or creates resources. Concurrent initialization shares that instance. Close cancels initialization and waits for it to hand off all partial resources before cleanup can succeed. Each browser has at most one cleanup worker at a time and a single owner of `Cmd.Wait`. A `Close` caller waits at most 10 seconds; concurrent calls share that attempt’s result.
- Chromium termination no longer blocks attempts to stop Xvfb, openbox, x11vnc and websockify. Desktop stop observes its deadline, escalates TERM to KILL, and signals remaining process groups even after the deadline expires. Completion requires both the direct child’s Wait result and disappearance of its process group, including descendants that outlive the group leader.
- Before destructive browser cleanup, session metadata is marked closing. Existing live-view tokens cannot renew or recreate it while cleanup completes or awaits an explicit retry. Profile ownership and files remain until deletion succeeds.
- Unconfirmed cleanup is an error. Explicit deletion returns `503 SESSION_CLOSE_FAILED`; expired cleanup logs `expiry_close_failed` and continues with other sessions. The browser remains unavailable for reuse and its metadata/profile are retained. There is no automatic retry after a failed cleanup attempt. A cleanup worker still completing after its caller timed out may finish normally. A later explicit DELETE starts a bounded recheck of retained resources; only confirmed cleanup permits metadata/profile deletion. Failed task stops and expiry cleanup keep ordinary operations blocked, while permitting this explicit deletion. An active, non-failed operation still rejects deletion with `SESSION_BUSY`.
- The image runs `/sbin/tini -- /app/browserd` as its entrypoint. Tini is PID 1 and reaps orphaned Chromium/crashpad descendants. Browserd still waits for children it directly started; it does not race init with a generic `waitpid(-1)` loop.
- Initialization cleanup and profile transfer propagate close failures instead of deleting the profile and reporting success.

The deadline prevents a stalled child from blocking all expired-session cleanup forever; it cannot force a process blocked in the kernel to exit. Such an unconfirmed exit is logged and retained, not reported as a successful release.

## Recovering a failed cleanup

Inspect lifecycle events for the session, then explicitly retry the existing deletion endpoint (substitute its runtime session ID):

```sh
curl -i -X DELETE 'http://127.0.0.1:7011/v1/sessions/<runtimeSessionId>'
```

A successful response confirms resource cleanup and profile deletion. `503 SESSION_CLOSE_FAILED` preserves the session and its quarantine; investigate the remaining process/cleanup error before trying again. Retrying deletion does not rerun a task, restart the browser, or make the quarantined session usable again. The original task's `TASK_STOP_FAILED` result remains unchanged.

## Lifecycle log fields

Lifecycle records use `msg="browser session lifecycle"` and `runtime_session_id` for correlation. They do not add navigation URLs, page titles/content, cookies, proxy credentials, fingerprint values or profile paths.

| Event | Evidence |
| --- | --- |
| `closing` | Session metadata fenced against further lookups and renewals |
| `created` | `ttl_sec`, `last_active_at`, `expires_at` |
| `renewed` | The same times plus a fixed internal `reason`, such as `navigate`, `issue_viewer`, or `serve_live_view` |
| `operation_started`, `operation_finished` | Operation name and elapsed time |
| `operation_rejected_busy`, `reap_skipped_busy` | The owning operation and `busy_since` |
| `expiry_claimed` | Actual TTL, last activity, expiry and scan time |
| `browser_started`, `desktop_process_started` | Session-to-process PID mapping |
| `devtools_ready`, `devtools_wait_failed` | Chrome startup elapsed time and 20-second budget; failure distinguishes cancellation, deadline and early process exit |
| `close_started`, `close_stage` | `chrome_kill`, `context_cancel`, `desktop_stop`, `proxy_stop`, `chrome_wait` |
| `desktop_process_stopped`, `close_completed`, `deleted` | Confirmed completion milestones |
| `desktop_process_stop_timeout`, `desktop_process_stop_failed`, `close_wait_timeout`, `close_failed`, `expiry_close_failed` | Where cleanup failed; failed expiry cleanup is quarantined |

Existing task submission/completion logs still identify the async task ID and terminal state. Join them by session ID and operation time. Do not equate the last async-task log with the last session renewal.

## Local verification (no publishing)

```sh
go test -race ./...
docker build --platform linux/amd64 -t browserd:session-cleanup-local .
python3 scripts/verify-session-cleanup.py \
  --image browserd:session-cleanup-local \
  --output /tmp/browserd-session-cleanup-check
```

The script creates only a disposable local container, with no external network or mounted volumes, using an empty in-memory profile store and `about:blank`. It checks three explicit closes, TTL expiry, checkpoint/commit, task-timeout cleanup, lifecycle log fields, and zero remaining child/zombie processes. It saves synthetic request logs and results, then removes its own container.

The Go regressions additionally inject a stalled process wait, verify the public 10-second Close bound, confirm that another session can be closed, and check failure retention and concurrency under the race detector. These tests do not simulate production kernel I/O stalls or production S3/proxy infrastructure.

The review regressions cover an inherited output pipe timing out after its leader exits (cleanup still requires the entire process group to disappear), metadata fencing after failed deletion, closing during initialization, partial Chromium startup, a group leader exiting before an ignored-TERM descendant, late exit confirmation after a cleanup timeout, and explicit deletion after `TASK_STOP_FAILED`. Initialization is also protected from expiry by the existing operation guard.

## Concurrent use and resource budgets

- A profile has one active owner in a browserd process, including initialization and failed cleanup. Another create for that profile returns `409 PROFILE_IN_USE` with its runtime session ID. It never silently shares control with another caller. This local ownership check is not a distributed lease across browserd replicas.
- Profile saves upload immutable, content-addressed candidates under a Host-reserved operation directory. Host publishes the current path with a database compare-and-swap against the path and Cookie revision loaded by the session; conflicts return `409 PROFILE_VERSION_CONFLICT`. OSS PUT does not use conditional headers. A candidate upload is not a completed save until Host commits the pointer and receipt. See [profile publication](profile-publication.md).
- Creation is linked to the HTTP request while initialization is in progress. Cancellation stops startup and cleans its resources. A response whose delivery is unknown must not trigger blind recreation: a surviving owner is reported as a profile conflict. Idle TTL remains the safety net for an undetected disconnect after successful creation.
- Cold starts use one startup slot per service; existing browsers still execute independently. Resident admission uses the smallest of 16 browsers, the cgroup memory budget (128 MiB daemon reserve plus 768 MiB per browser), and the cgroup task budget (32 task reserve plus 112 tasks per browser). Linux threads count against `pids.max`. Finite budgets below a single reservation still admit at most one browser; these are conservative admission limits, not per-site peak-usage guarantees. On cgroup v2, 2 GiB/512 tasks admits 2 browsers and 4 GiB/512 admits 4. Missing or unlimited cgroup limits use the fixed ceiling. These defaults require production-equivalent workload sizing before rollout.
- `startup_queued` and `startup_admitted` logs separate cold-start waiting from browser execution. Queued startups count toward resident capacity and are cancellable. Full admission returns `503 BROWSER_CAPACITY_EXCEEDED` and retains no rejected session.
- View-only live-view token issuance is allowed while a task executes. Control handoff and page mutations retain exclusive admission. Busy responses for active tasks identify the task and its watch/cancel endpoints. Cancel must finish before transferring control; cancellation currently closes the affected browser.
- Successful close now also confirms Chromium's process group is gone, then removes its snapshot state. Only the immediately preceding snapshot generation (up to 4096 refs) is retained for stale-reference diagnostics. Older references fail as unknown; they never resolve to a current element by fallback.
- Active execution capacity is 4096 and is independent of completed results. Retained results are bounded by 4096 entries and 64 MiB; evicted results return `410 TASK_RESULT_EXPIRED`, while retrying the same request still returns the original task ID. Deduplication metadata has a separate 65536-entry, 24-hour limit; when full, new requests fail explicitly with `TASK_HISTORY_CAPACITY_EXCEEDED`. Expired identities follow the existing 24-hour retention contract; callers must not reuse request IDs for new actions.

The Portal companion change reuses the authorized remote-browser session DELETE endpoint: explicit close waits for release; failed release keeps the page open for retry. Native page exit sends a keepalive request, and pending initialization is aborted. A keepalive request is best effort and does not replace the server idle lease. Saving already closes the runtime, so page exit does not issue a second discard during or after save.

## Chrome startup readiness

Chrome gets a bounded 20 seconds to publish its DevTools endpoint after launch, matching chromedp's default startup budget. Request cancellation or explicit close interrupts the wait; an observed process exit fails immediately with its exit cause. Failed initialization follows the same confirmed process-group cleanup and capacity release path as other startup failures. This does not change session TTL, task deadlines, startup concurrency, or introduce retries.

A racing signal error does not retain capacity once both the process wait and whole-group disappearance have succeeded; failure to confirm either still preserves the failed cleanup state.

The previous five-second limit reproduced both CI failures (`TestClickExecutesAfterPageAndTargetChanges` and `TestBrowserTaskRealChromeBeyondThirtySecondsAndCancellation`) with Google Chrome 158.0.8127.88 on Ubuntu 26.04 under a shared 0.5-CPU container quota. Both original tests failed at about 5.2 seconds. Separate probes with the same flags and quota left Chrome running and observed normal DevTools readiness at 10.7–11.3 seconds. Uncontended probes took about 0.85 seconds; DBus warnings appeared in successful runs too. A further paired test held the quota at 0.5 CPU for the first 12 seconds, then restored 2 CPUs: the unchanged original tests failed with the old implementation, while the fixed implementation observed readiness at 11.1–11.3 seconds and passed both tests. Persistent extreme starvation can still exhaust the startup or subsequent CDP connection budgets and remains an explicit failure. This establishes premature startup termination under CPU contention; the failed hosted runners did not record enough CPU data to attribute their exact contention source.

The regression suite delays a real Chrome launch by six seconds and verifies usable sessions, long-running tasks, cancellation and close. Additional tests cover immediate process exit, an exhausted startup budget, request cancellation, stale endpoint files and complete process-group/capacity reclamation. No warm-up, retry, or test skip is used to make slow startup pass.

## Xvfb display allocation

Xvfb selects and claims an available display with `-displayfd`. Browserd waits up to five seconds for the ready notification before starting openbox, x11vnc, and Chromium on that display. An occupied display is left intact. Notification failure, cancellation, or timeout cleans up the processes started for the failed session. The Linux integration regression preoccupies display 613 and starts four desktop runtimes concurrently, verifying distinct displays and preservation of the preexisting X server.
