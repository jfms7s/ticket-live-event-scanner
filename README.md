# ticket-live-event-scanner

Watches ticketline.pt for new events and posts each one to a Telegram chat, tracks whether the notification was delivered, and serves a small web dashboard with a manual retry. It is one Go service, `cmd/web-ui-api`, with no message broker: a long-running process that scrapes ticketline.pt every hour and sends the weekly digest on Sunday evening (unless `DIGEST_ENABLED=false`), queues a notification for each new session and for a known one whose date moved or that left its hub page (see "Change alerts"), and delivers them (Telegram messages and calendar-invite emails, with retries; a channel without its credentials is disabled, not fatal), serves the API and the dashboard, and keeps all state in a SQLite file (WAL) on a volume, plus a React frontend in `web/frontend`, built into the `web-ui-api` binary (`go:embed`) and served by it at `/`, same origin as `/api`. Images are built and pushed to GHCR when a `v*` tag is pushed (or the workflow is run by hand from `main`, which pushes `:<sha>`), and only after the checks below pass. Tag a commit that is already on `main`: the workflow's first job (`.github/scripts/release-gate.sh`) refuses a tag on any other commit, and a manual run from any other branch or a tag, before anything is built.

## Deploying

- **Locally:** `docker compose up --build`, set up as described at the top of `docker-compose.yml`.
- **On a cluster:** the Helm chart [`ticket-live-event-scanner-helm`](https://github.com/jfms7s/helm-charts/tree/main/charts/ticket-live-event-scanner-helm). Render it with `helm template`, or install it. A fresh install needs `database.sqlite.allowEmpty: true` for its first start, because an empty database is otherwise refused.
- **Images:** pushing a `v*` tag builds `ghcr.io/jfms7s/ticket-live-event-scanner-web-ui-api` for amd64 and arm64, tagged with the release. There is no `latest` tag, so set the chart's `webUiApi.image.tag` to a release. Merging to `main` pushes nothing.
- **One replica only:** the pod owns the SQLite file on its volume.

## Change alerts

Each hourly run also compares the hub cards with the stored sessions, at no extra requests. Only events that are not removed from the dashboard are compared. A false or repeated alert on the shared channel costs more than a missed or late one, so every doubt says nothing.

A run is **complete** when every watched hub page could be read and every card on them had a readable ID. A new session whose own page fails doesn't make a run incomplete.

- **Date moved:** `📅 Date moved: Title`, `8 Nov 2026 → 15 Nov 2026`, venue and link.
  - Cards carry the day only, so a change of time alone is not seen; the stored time of day is kept.
  - The session's own hub page decides its date. If that page failed or doesn't list the session, nothing changes. Once a complete run shows it has left its own page and another watched page lists it, that page becomes its own.
  - The first comparison of a session (including the first run after the upgrade) is saved without an alert. So is a date taken on changing hubs when the pages had shown it with different dates, or when it had changed hubs before.
  - Nothing is said when either date is missing or unreadable, when the card stands for several dates, or when the date is past.
  - There is no limit on the number of date alerts in a run.
  - A card without a readable ID is logged as a `WARN`: while one is there, nothing is ever announced as gone.
- **No longer listed:** `⚠️ No longer listed: Title (was 8 Nov 2026)`, "It may be cancelled or moved." (plus "You have a ticket." when purchased) and link.
  - The session must be missing from every complete run for at least 24 hours and at least 3 such runs, and be dated tomorrow or later. So a cancellation is announced a day after it disappears at the earliest, and never for a session that is today or tomorrow when it disappears.
  - An incomplete run doesn't count. Listing the session again, on any run, starts the wait from zero, also after it was announced.
  - A session counts only once its date has been compared with a card, so one that disappeared before the upgrade is never announced.
  - Only sessions whose own hub page is watched are counted: pausing a watch announces nothing. A row stored before hubs were recorded learns its hub the next time a page lists it.
  - With more than 5 sessions missing from one hub when one would be announced, it is taken as a site change: all of them are recorded as gone without an alert, an `ERROR` is logged, and they stay quiet unless they are listed again.
- **Queued alerts:** an alert that is no longer true (the session is listed again, or a newer date move replaces it) or whose event was removed on the dashboard is deleted unsent, so it shows nowhere as failed. A replacing date alert starts from the last date people were told; a date moved back before then says nothing.
- The history is the `event_changes` table. A change is saved in one transaction with the new date and the queued alert, so a retried or concurrent run announces it once; a run that ran out of time still saves what it saw. Delivery is the same as for any notification (retries; a crash right after a send can repeat it). A change that lands while its predecessor is being sent does not stop that send.
- The dashboard shows the latest Telegram notification of an event, change alerts included. **Retry** sends the latest change alert again if it has not been sent; otherwise it announces the event, as before.

## Weekly digest and its catch-up

The digest goes to the shared Telegram channel once per digest week, at Sunday 19:00 Europe/Lisbon (the wall-clock time is kept across daylight saving changes). The `digests` table holds one row per week claimed, keyed by ISO week (`2026-W45`, Monday to Sunday in Lisbon). A second post to the shared channel is the costly failure and a missed digest the cheap one, so every doubt is settled by not posting.

- **When it is checked:** at start-up and at the top of every hour, by one goroutine (`digest.SendIfDue`, via `job.DigestIfDue`). The 19:00 tick on Sunday is the scheduled send.
- **The digest week** at any moment is the ISO week of the latest Sunday 19:00 Lisbon. A digest is due when the table has no row for that week or a later one. Rows for a week after the current ISO week (a wrong clock, a manual insert) are ignored, with a warning logged once per process, so they cannot silence the digest for good.
- **Catch-up window:** a Sunday missed because the pod was down or restarting is sent at the next start or hourly tick until Monday 19:00 Lisbon, 24 hours after the slot. The late message is headed with the missed week (`week of 2 – 8 Nov`) and lists what is upcoming as of when it is sent. A longer miss is skipped and logged once per process: a catch-up later in the week would land shortly before the next regular digest with nearly the same content. Only the latest week is ever considered; older ones are dropped.
- **First deployment:** an install with no row at all sends no catch-up for a week that is already over. It sends only on a Sunday evening itself (19:00 to midnight); started on a Wednesday, its first digest is the next Sunday's.
- **Claim before posting:** the week's row is written before the post, and the primary key lets only one claimant win, so a `--digest-once` beside the server, a restart or a retry finds the row and posts nothing. If the row cannot be written (a full disk, a read-only volume), nothing is posted. The process also remembers the weeks it has handled, so it never posts a week twice even if the row disappears.
- **Failures:** a post Telegram refused (its own `ok=false` answer, with a status below 500, or a 429) releases the claim, so it is tried up to three times 30 seconds apart and then again at each later tick inside the window. A post whose outcome is unknown (a timeout, a dropped connection, any 5xx reply, a non-2xx reply that is not Telegram's `ok=false` JSON, a 2xx reply that cannot be parsed, a shutdown mid-post) keeps the claim and is not posted again: a 502 or 504 from Telegram's front end or a proxy does not say whether the message went out. If a refused post's claim cannot be released, that week's digest is skipped, with an ERROR in the log.
- **`--digest-once`** posts the digest of the ISO week it runs in and takes that week's slot: neither a catch-up for the week before nor that Sunday's digest is sent afterwards. It does not see a catch-up already sent: on a Monday, the catch-up records the week before (the missed Sunday's), while `--digest-once` records the current week, so running it after a catch-up (the same Monday, say) posts a second digest to the channel.
- `DIGEST_ENABLED=false` turns all of this off; with the Telegram channel disabled nothing is sent.

## Rate limit on mutating routes

The API has no authentication yet, so the routes that change state are rate-limited in memory: `POST /api/events/{id}/retrigger`, `PATCH /api/events/{id}/purchased`, `DELETE /api/events/{id}`, `POST /api/watches` and `PATCH /api/watches/{slug}`. Reads (`GET`) are never limited.

- **Per client:** 30 requests at once, refilled at 30 per minute, shared by all mutating routes. The dashboard sends one request per click, so this only bites a script.
- **Per route, on the routes that make the server send or fetch:** `POST /api/events/{id}/retrigger` (a Telegram message), `PATCH /api/events/{id}/purchased` (ticking it queues an invite email) and `POST /api/watches` (one more hub scraped every hour). Each has 300 at once, refilled at 300 per minute, shared by every client: ten times one client's budget, so two or three addresses cannot use it up. `DELETE /api/events/{id}` and `PATCH /api/watches/{slug}` only write the database and have no shared budget. A request its own client budget refuses takes nothing from the route's, and a refused request adds no client to the limiter.
- **The trade-off:** the route budget protects ticketline.pt and the notifier from a flood spread over many addresses, at the cost that such a flood (at least ten addresses, each at its own limit) can block that route for everyone until it stops. The other routes stay open to every client within its own budget.
- Past either budget the API answers `429` with `Retry-After` (seconds) and a JSON error.
- **Client address:** the connection's peer, unless the peer is inside `TRUSTED_PROXY_CIDRS` (comma-separated CIDRs, e.g. `10.42.0.0/16`; default empty, trust none). From a trusted proxy the client is the nearest address in `X-Forwarded-For` that is not itself a trusted proxy, so entries a client writes to the left of it are ignored; an entry may carry a port (`192.0.2.1:5678`, `[2001:db8::1]:443`) or brackets. IPv6 clients share a budget per `/64`. A value that is not a CIDR, or a prefix of length 0 (`0.0.0.0/0`, `::/0`, which would let any client choose its own address), stops the process at start-up.
- **Behind an ingress, set `TRUSTED_PROXY_CIDRS`.** Without it every client shares the ingress's one budget, so one client can block everyone's writes, and the process logs a WARNING at start-up. On k3s that is the pod range, `10.42.0.0/16` by default, where Traefik runs. Any pod in the range can then name a client, so let only the ingress and this namespace reach the pod (a NetworkPolicy).
- The limiter remembers at most 10,000 client addresses. It forgets one that has been idle long enough for its bucket to refill (a minute; the sweep runs at most once a minute). At the cap, a new address replaces the fullest of 8 remembered ones taken in Go's randomised map order, so a flood of new addresses does not scan the whole table, and a client that is out of budget is kept as long as the sample holds a fuller one (it is only forgotten if all 8 are out of budget too). The budgets live in `internal/webui/api/ratelimit.go` and reset when the pod restarts.

## Watch limit and hub timeout

Every enabled watch costs a hub fetch plus a detail fetch per new session each hourly run, each after the request delay, so the scraper bounds both how many hubs it scrapes and how long one hub may take:

- **At most 20 enabled watches** (`maxEnabledWatches` in `internal/webui/api/watches_handlers.go`). Past it, `POST /api/watches` and a `PATCH /api/watches/{slug}` that re-enables a watch answer `409` with `{"error": "at most 20 hub pages can be watched at once: disable one first"}`, and the dashboard shows that message. It is a 409, not the rate limit's 429: waiting does not lift it, disabling a watch does. Disabled watches do not count, renaming never does, and the count and the insert or update share one SQLite transaction, so concurrent requests cannot pass the cap. Hubs seeded from `TICKETLINE_HUB_PAGES` are not refused, and an install already past the cap keeps its watches: only adding or re-enabling one is refused until enough are disabled.
- **At most three minutes per hub, and no more than its share of the run** (`hubTimeout`, `hubBudgetFloor` and `hubBudget` in `internal/scraper/discovery/`). The run has 15 minutes, which 20 hubs at three minutes each would overrun, so as each hub starts it gets the run's remaining time split evenly over the hubs still to scrape, capped at three minutes and never under 30 seconds (the run's own deadline still applies). With 20 hubs that is 45 seconds each if every hub hangs, and a hub that finishes early leaves its unused time to the ones after it, so slow hubs at the front of the list cannot starve the rest. A hub that runs past its budget is abandoned, logged and recorded in the run log as a failed hub with the budget it had (`hub page <id> timed out after 45s`), and the run goes on to the next one. A hub stopped because the whole run ended is not labelled a hub timeout.

## Database backup

All the app's state is the one SQLite file at `DATABASE_PATH`. Losing it, or going back to an old copy, loses the rows that say which sessions were already announced, and the shared Telegram channel gets them again.

- **Off unless `BACKUP_DIR` is set.** It must be an absolute path; the directory is created (mode 0700) if need be. A `BACKUP_DIR` that is not an absolute path, or holds a NUL byte, is logged as an `ERROR` at start-up and backups stay off; the rest of the app runs.
- **When:** every day at 03:30 UTC, between two hourly scrapes, and at start-up when the newest backup is more than a day old or there is none. A pod that never lives until 03:30 is still backed up, and one that restarts often does not push the older copies out. `--scrape-once` and `--digest-once` never back up.
- **How:** `VACUUM INTO` writes one consistent snapshot to `<name>-<UTC time>.db.tmp` (mode 0600), which is synced and then renamed to `<name>-<UTC time>.db`, where `<name>` is the database file's name without its extension: `/data/ticket-scanner.db` gives `ticket-scanner-20261207T033000Z.db`. The path is a bound SQL parameter, never part of the SQL text. The database is in WAL mode, so the copy is a reader and the API and the scraper go on writing while it runs.
- **Kept:** the newest 7 (`Keep` in `internal/backup/backup.go`). A run deletes only older files named exactly `<name>-<UTC time>.db`; anything else in the directory is left alone. A `.tmp` file left by a run that died is removed at the next run, and a run that fails removes its own (never one it did not create).
- **Names stamped in the future:** a backup whose name is more than a day after the current time (written once while the clock was ahead) is not taken as the newest backup, does not count toward the 7 and is never deleted, so it cannot hide a stale backup or push the real ones out. Each run logs a `WARNING backup: …` naming such files; remove them by hand.
- **Failures** (directory missing or not writable, disk full) are logged as `ERROR backup failed after …` and tried again the next day; they never stop the app or the other schedulers.
- **Health:** `/metrics` serves `ticket_scanner_last_backup_timestamp_seconds`, the time in the newest backup's name. It is absent when backups are off or none exists yet, so alert on it being absent or more than two days old. The time is read from `BACKUP_DIR` once at start-up and then updated by each backup written; a scrape never reads the directory, so a hung NFS mount cannot block `/metrics`. Backups deleted by hand are still reported until the next restart.
- **Put `BACKUP_DIR` on a different volume.** A copy on the volume that holds `DATABASE_PATH` covers a corrupted file or a bad write, not losing the volume, and it fills the same disk. The production Helm chart lives in a separate repo and does not mount a backup volume or set `BACKUP_DIR` yet: that needs a second volume (or an NFS path) mounted at `BACKUP_DIR` and the variable set.

## Restoring a backup

1. **Stop the app,** so nothing has the database open: `kubectl -n ticket-scanner scale deployment/web-ui-api --replicas=0` (or the production chart's equivalent), and wait for the pod to go.
2. **Copy the backup back** over `DATABASE_PATH` from a pod or job that mounts both volumes, e.g. `mv /data/ticket-scanner.db /data/ticket-scanner.db.old` (keep it until the restore is checked; it also holds this week's digest row, see below), then `cp /backups/ticket-scanner-20261207T033000Z.db /data/ticket-scanner.db`.
3. **If the restore falls in a digest catch-up window,** record the week's digest now (see "The weekly digest can be posted again" below).
4. **Delete the `-wal` and `-shm` files** beside it (`/data/ticket-scanner.db-wal`, `/data/ticket-scanner.db-shm`). They belong to the database you replaced, and SQLite would apply that write-ahead log to the restored file.
5. **Give the file to the app's user.** The app runs as uid and gid 1000 (`USER 1000:1000` in `cmd/web-ui-api/Dockerfile`) and backups are mode 0600, so a file copied in by a root debug pod is one the app cannot open: `chown 1000:1000 /data/ticket-scanner.db && chmod 600 /data/ticket-scanner.db`. Do this after any `sqlite3` step above, and check with `ls -ln /data` that nothing in `/data` is left owned by root. (Running the restore pod with `runAsUser: 1000` and `runAsGroup: 1000` gets the owner right from the start; the `chmod` is still worth doing.)
6. **Start the app** again (`--replicas=1`). The restored file is not empty, so `DATABASE_ALLOW_EMPTY` is not needed.
7. **Check it took.** `kubectl -n ticket-scanner logs deploy/web-ui-api` shows `Starting HTTP server on …` and no `Failed to open the database` (a file the app cannot read stops it with that line, and the pod restarts in a loop) nor `readonly database`. Then `kubectl -n ticket-scanner port-forward deploy/web-ui-api 8080:8080` and `curl -s localhost:8080/metrics | grep run_log_up` gives `ticket_scanner_run_log_up 1`: the run log is read from the database. The dashboard lists the events the backup held. Delete `/data/ticket-scanner.db.old` once you are sure.

Everything that happened after the backup was taken is lost, and some of it is sent again:

- **Sessions first found after the backup are announced again.** The first scrape after the restart does not find them in the database and treats those still listed on ticketline.pt as new, so the shared channel gets each one a second time. With daily backups that is at most a day's worth.
- **Date moves and removals seen after the backup can be announced again:** moves by the first scrape, removals after their usual wait.
- **Notifications still queued or retrying when the backup was taken are sent again,** even those delivered since (Telegram messages and calendar-invite emails).
- **The weekly digest can be posted again.** Each week's digest is recorded as a row in the `digests` table (see "Weekly digest and its catch-up"). A restore between Sunday 19:00 and Monday 19:00 Lisbon of a backup taken before that Sunday's 19:00 has no row for the week, so the app treats the digest as missed and posts it to the shared channel a second time as a catch-up. To avoid it, do one of:
  - restore after Monday 19:00 Lisbon, when the catch-up window is over;
  - before starting the app (step 3), copy the row from the database you moved aside, or insert it by hand. The key is the ISO week (Lisbon) of that Sunday, e.g. `2026-W49` for Sunday 6 December 2026 (`date -d 2026-12-06 +%G-W%V`); `sent_at` is a UTC time. With the `sqlite3` shell (not in the app's image: use e.g. an `alpine` pod and `apk add sqlite`): `sqlite3 /data/ticket-scanner.db "INSERT INTO digests (week, sent_at) VALUES ('2026-W49', '2026-12-06T19:00:00Z') ON CONFLICT (week) DO NOTHING;"`. `sqlite3 /data/ticket-scanner.db.old "SELECT * FROM digests ORDER BY week DESC LIMIT 1;"` shows the row the replaced database had;
  - or start the app with `DIGEST_ENABLED=false` until Monday 19:00 Lisbon has passed, then set it back.
- **Changes made in the dashboard since the backup are undone:** watches added, disabled or renamed, events ticked as purchased or deleted.

## Local checks

These are the commands `.github/workflows/test.yml` runs, from the repo root.

Go (`go.mod` asks for Go 1.25; `-race` needs cgo):

```bash
test -z "$(gofmt -l .)"
go vet ./...
go test -count=1 -race ./...
```

Frontend (Node 24, the same major as `cmd/web-ui-api/Dockerfile`; Vite 8 needs Node >= 20.19):

```bash
cd web/frontend
npm ci
npm test
npm run build
```

Scripts (the release gate; the tests build throwaway git repos in a temp directory):

```bash
shellcheck .github/scripts/*.sh
bash .github/scripts/release-gate.test.sh
```

## Mutation testing

[Gremlins](https://gremlins.dev) v0.7.0 mutates the Go code and checks that the tests notice. Config: `.gremlins.yaml`.

- **Scope:** every Go package except `cmd/` (the entry point) and `web/frontend/` (the `go:embed` stub). `exclude-files` takes regexes matched against paths from the module root, not globs. The scope is written in three places that must stay in sync: `.gremlins.yaml`, the `paths:` list and the changed-files filter in `.github/workflows/mutation.yml`.
- **Run it locally** (Gremlins 0.7.0 needs Go 1.27 to build; `GOTOOLCHAIN=auto` fetches it):

  ```bash
  GOTOOLCHAIN=auto go install github.com/go-gremlins/gremlins/cmd/gremlins@v0.7.0
  mkdir -p ~/.cache/mutation-tmp
  TMPDIR=~/.cache/mutation-tmp gremlins unleash --output gremlins.json
  ```

  `gremlins unleash --dry-run` lists the mutants without running them. If coverage fails with `go: no such tool "covdata"`, the Go toolchain that `go.mod` selected was downloaded as a module and lacks that tool (seen with go1.26.0); run with a later patch release, e.g. `GOTOOLCHAIN=go1.26.11`.
- **Score:** Gremlins' *efficacy*, KILLED / (KILLED + LIVED). Timed-out, not-covered and not-viable mutants are left out of it; *mutant coverage* (KILLED + LIVED over all mutants) is printed beside it. Each mutant runs only its own package's tests (`go test <pkg>`), so code that is covered only by another package's tests (e.g. the `ListEvents` status filter in `internal/webui/repository`, tested only through the `internal/webui/api` handlers) counts as covered but cannot be killed.
- **Baseline** (2026-12-05, `5ca08b9`): efficacy **85.67%**, mutant coverage 91.41%. 692 mutants: 538 killed, 90 lived, 5 timed out, 59 not covered, 0 not viable. About 13 minutes locally with 2 workers.
- **Threshold:** `threshold.efficacy: 80` in `.gremlins.yaml` (baseline rounded down, minus 5). Below it, `gremlins unleash` exits non-zero.
- **Timeouts:** `timeout-coefficient: 3`, so a mutant's `go test` is stopped after three times the unmutated coverage run and counts as TIMED OUT. The scheduler loop (`internal/schedule`) and the delivery poller (`internal/deliver`) can spin forever when a loop condition is mutated; this is what stops them.
- **CI:** `.github/workflows/mutation.yml`, never a required check. The full run is weekly (Monday 03:17 UTC) and on `workflow_dispatch`, and fails below the threshold. On pull requests that touch an in-scope Go file, `gremlins unleash --diff` mutates only the changed lines and reports without failing the PR; a PR that changes only `.gremlins.yaml` or the workflow gets a `--dry-run` config check instead.
- **Report:** `gremlins.json` (git-ignored) locally; in CI the `mutation-report` artifact (14 days). Survivors worth a test are tracked outside the repo.
- **Equivalent mutants:** mark the line with a `//nomutant:<type>` directive and the reason, e.g. `if n > max { //nomutant:conditionals-boundary n == max behaves the same`. The colon form survives `gofmt`; `//nomutant:all` suppresses every mutator, and the directive on its own line above a function or statement covers all of it. Suppressed mutants show as SKIPPED. To drop a whole file, add it to `exclude-files` with a comment.
