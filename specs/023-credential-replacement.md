# 023 - Credential replacement and expiry

**Status**: in progress
**Requested by**: babs
**Date**: 2026-12-24

## Problem

A token expires, or an organisation policy starts to refuse it. Its owner believes they must create a new
credential, then edit every watch that used the old one. gedour can already replace a secret in place
("Rotate secret" on Settings > Credentials), but nothing points there. The watch page names the credential
without a link, its error does not mention it, and the watch form's only link reads "Add a credential". After a
replacement, failing watches still wait out their backoff, up to 8 intervals: 8 hours on the default GitHub
schedule. A registry login whose username changes with its password cannot be replaced in place at all.

Nothing warns before a token expires either: gedour does not know the date, and the first sign is a failing watch.
Nor can the owner write down where the token came from or which permissions it needs, for the day they replace it.

## Solution

A failing watch links to the replacement of its credential. The user pastes the new secret once. Every watch
using the credential keeps its settings and history, and runs again at once with the new secret. The
Credentials page shows how many of those watches still have to run and how many fail, and updates by itself.
Once every watch has run and none fails, collection works with the new token. A registry
login can change its username in the same step.

A credential can carry an expiry date and a note, both optional. The user picks how many days before that date the
warning starts. From then on, gedour shows it on the credential and on the watches using it, and each digest message
the user receives starts with a line naming the credential and its date. If no digest has said so by the middle of
the warning period, gedour sends one message for the expiry alone. The date, the notice period and the note can be
edited at any time, and in the same step as the replacement.

## Scope

- `PUT /api/v1/credentials/{id}/secret` makes the credential's unpaused watches due now, in the same
  transaction, as "Run all" does for every watch.
- The same route accepts an optional `username`, for `registry_basic` only.
- Credentials carry two counts over the unpaused watches using them: `failing_count`, whose last run failed,
  and `pending_count`, which are due, running or held by a rate limit.
- A watch whose credential is swapped, attached or detached becomes due now, unless the call comes through an
  API key and a rate limit holds the watch.
- UI: "Rotate secret" becomes "Replace secret". The dialog opens from a link, `/settings/credentials?replace=<id>`,
  used by the watch page. The dialog says how many watches use the credential.
- Credentials carry three optional settings, on create and on a new `PATCH /api/v1/credentials/{id}`:
  - `expires_on`, a date the user types, with no time;
  - `expiry_warn_days`, 1 to 365, default 14: how many days before the date the warning starts;
  - `note`, plain text up to 1000 characters.
- `PUT .../secret` accepts the same three settings. Without `expires_on` the stored date is cleared, as it was the
  old secret's. Without the two others, they stay.
- Credentials return `expires_in_days`, computed by the server.
- UI: an "Edit" action for the three settings, the same fields in the create and replace dialogs, a warning
  badge on the Credentials page and next to the credential on the watch page.
- Digest messages (012) on Telegram, Nextcloud Talk, email and Web Push start with the owner's credentials in their
  warning period, or past their date, that at least one watch uses.
- An expiry reminder: one message with the expiry lines and no event, sent when no digest carried the line by the
  middle of the warning period.
- An account setting for the reminder: a time of day and a time zone, on the Settings page and on
  `PATCH /api/v1/me`. Until it is saved, 14:30 UTC.
- README: how to replace an expiring token, expiry dates and notes, and the new case of a key's edit under a rate limit.

## Out of scope

- Stored previous secrets, rollback, a versions table (see Decisions).
- Reading the expiry date from the forge. GitHub sends it in a response header, GitLab on a separate route,
  registries not at all.
- The expiry line in messages sent at once, and any expiry message to webhook and script channels: their payload
  is one event. A user with only such channels gets the badges.
- The reminder in the deliveries list: a delivery belongs to an event.
- A setting for the reminder's channels, and any other use of the account's time zone.
- Testing a secret before it is saved.
- Notifications when a watch starts failing. This deserves its own spec: it covers every cause of failure,
  and must group watches, or one dead token on 300 watches sends 300 messages.
- Any change to the MCP tools' inputs or outputs. Secrets still never cross MCP ([016](016-mcp-credentials.md)).
- Renaming a credential.
- The note in messages, over MCP or in the audit log.

## Acceptance criteria

### Replacement

- [ ] **AC1** Given an unpaused watch in error with a backoff in the future, when its credential's secret is replaced, then its `next_run_at` is now and its next run sends the new secret. Its config, states, events and `credential_id` are unchanged.
- [ ] **AC2** A healthy unpaused watch using the credential becomes due now too.
- [ ] **AC3** A paused watch keeps its `next_run_at` and stays paused, even with a run in progress.
- [ ] ~~**AC4** A watch held by a rate limit keeps its `next_run_at`.~~ Dropped in review: a person's action overrides the hold, as "Run all" and a session's edit do.
- [ ] **AC5** Given an unpaused watch with a run in progress that read the old secret, when the secret is replaced and that run then fails with a 401, then the watch is due at once, not after a backoff.
- [ ] **AC6** Watches using another credential, and other users' watches, keep their `next_run_at`.
- [ ] **AC7** If the replacement fails (404, 400), no watch is rescheduled.
- [ ] **AC8** On a watch that uses the credential, a replacement concurrent with an API key's retarget, a transfer or a purge ends without a deadlock retry (`testpg` fails the test on one). Each test fails when the credential is locked first. A watch attached between the two locks causes no deadlock either.
- [ ] **AC9** The `credential.secret_rotated` audit row still holds the metadata before and after, and neither secret. Credential audit rows do not hold `failing_count`, `pending_count` or `expires_in_days`.

### Username

- [ ] **AC10** On a `registry_basic` credential, a `username` sent with the secret replaces both in one call. When it is absent, the stored username stays.
- [ ] **AC11** A blank `username`, or a `username` on another kind, gets a 400 naming `body.username`, and changes nothing.

### Watch edit and count

- [ ] **AC12** Changing, attaching or detaching a watch's credential makes it due now. Sent with an API key while a rate limit holds the watch, it leaves `next_run_at` unchanged. Sending the `credential_id` the watch already has changes nothing.
- [ ] **AC13** `failing_count` counts the unpaused watches using the credential whose last run ended in `error`. `rate_limited` and paused watches do not count.
- [ ] **AC21** `pending_count` counts the unpaused watches using the credential that are due or running, or whose last run was `rate_limited`. Right after a replacement it equals the number of unpaused watches using the credential. It is 0 when the owner is disabled, as the worker runs none of their watches.
- [ ] **AC14** MCP `list_credentials` still returns exactly `id`, `name` and `kind`.

### Expiry date and note

- [ ] **AC22** A credential is created, and changed with `PATCH`, with any of `expires_on` (`YYYY-MM-DD`), `expiry_warn_days` and `note`, and returns them. In a `PATCH`, an absent field stays. An empty `expires_on` means no date on create, `PATCH` and replace, and an empty `note` clears it. A `PATCH` leaves the secret, username and watches unchanged.
- [ ] **AC23** A malformed `expires_on`, an `expiry_warn_days` outside 1 to 365, and a `note` over 1000 characters or holding a NUL byte each get a 400 naming the field, on every route that takes them. A past date is accepted. Another user's credential is a 404.
- [ ] **AC24** A replacement stores the `expires_on` sent with it, and clears the stored date when none is sent. It stores `expiry_warn_days` and `note` when sent, and keeps them when absent. If any field is refused, nothing changes: secret, settings and watches.
- [ ] **AC25** A `PATCH` writes a `credential.updated` audit row with the dates and days before and after. No audit row holds the text of a note. On an update or a replacement, `note_changed` says whether it changed.
- [ ] **AC26** `expires_in_days` is `expires_on` minus today, in UTC, whatever the database session's time zone, and null without a date. A credential is in its warning period when it is between 0 and `expiry_warn_days`, and expired when it is negative.

### Digest line

- [ ] **AC27** A digest sent to a channel of the credential's owner starts, under its header, with "Credential <name> expires in N days (YYYY-MM-DD)" for the credentials in their warning period or expired that a watch uses, within AC29 and AC30. It reads "in 1 day" on the day before, "expires today (YYYY-MM-DD)" on the day, then "expired on YYYY-MM-DD".
- [ ] **AC28** A credential outside its warning period, without a date, used by no watch, or owned by another user gets no line.
- [ ] **AC29** Credentials still to expire come first, soonest date first, then expired ones, latest date first; equal dates go by name, then id. After 3 lines, one more says "+N more credentials expiring" ("+1 more credential expiring"). A name is put on one line, cut to 60 characters, then escaped for the channel.
- [ ] **AC30** A digest over the channel's size limit keeps its expiry lines and cuts events. When no event fits, it still goes out with its header, the expiry lines and "+N more". A Web Push body holds the first line, then the "+N more" one if there are others, then the watch names.
- [ ] **AC31** A digest whose events were all read, archived or otherwise removed before rendering sends nothing, even with a credential expiring. Messages sent at once, grouped by poll or single, have no expiry line.
- [ ] **AC32** If the credentials cannot be read, the digest goes out without the lines and the error is logged.

### Expiry reminder

- [ ] **AC37** Given a credential used by a watch and not expired, when the time of AC40 has come and no message has warned of it since its secret, date or owner last changed, then one reminder goes out. All of this is checked again when the reminder is taken for sending.
- [ ] **AC38** A digest or a reminder accepted by its channel counts as a warning for every credential it covers, those behind "+N more" included. A failed one does not count. Neither does a Web Push retry that reaches no new device.
- [ ] **AC39** The reminder goes to the Telegram, Nextcloud Talk, email and Web Push channels of the owner's enabled digest rules. When there are none, it goes to such channels of all the owner's enabled rules. When there are none either, nothing is sent. Another user's channels never get it.
- [ ] **AC40** The reminder leaves at the owner's reminder time, in their zone, on the day half the warning period is left, rounded up. With 14 days, that is 7 days before the date. It leaves no later than 00:00 UTC on the expiry date, and at once if the credential becomes due after its time. A time skipped or repeated by a clock change follows the digest rule (012-AC2).
- [ ] **AC45** `GET /api/v1/me` returns `reminder` with `time` and `tz`, 14:30 and null until saved; a null `tz` means UTC. `PATCH /api/v1/me` changes them for the signed-in user only. A time that is not `HH:MM`, or an unknown zone, gets a 400 naming the field.
- [ ] **AC46** A saved change applies to every reminder not sent yet. It writes a `user.settings_updated` audit row with the values before and after. A purge resets both.
- [ ] **AC41** One accepted channel is enough: the reminder is not sent again. A Web Push channel accepts when at least one device does. When every channel fails, it is tried again each hour until the end of the expiry date, in UTC. A Talk channel paused after a 401, or with a delivery being sent, is skipped for that try.
- [ ] **AC42** Replacing the secret, changing the date or transferring the credential starts over: a new reminder may go out. Changing only the days or the note does not. A digest or a reminder being sent during one of these changes does not count as a warning for the new secret, date or owner.
- [ ] **AC43** Two worker replicas send one reminder, not two. After a crash between the send and its record, it may go out twice.
- [ ] **AC44** All of an owner's credentials due a reminder go out in one message per channel. It has "Credential expiry" as header ("gedour: Credential expiry" as mail subject), the lines of AC27, AC29 and AC30, no event, and a link to the Credentials page in place of the inbox link. A Web Push reminder opens that page and does not replace a digest notification. A disabled owner gets none.

### UI

- [ ] **AC33** The create and edit dialogs have an optional date, "Warn me N days before" (14 by default, shown once a date is set) and a note. The date's hint says that some forges refuse the token from 00:00 UTC on that date. The note's hint says it is not encrypted and must hold no secret.
- [ ] **AC34** The replace dialog has the same fields. The date starts empty, with the previous one shown as text when there was one. The days and the note start with their current values and can be edited. The secret, username and settings are saved together.
- [ ] **AC47** The Settings page has a reminder time and a time zone, with the zone list of the digest form. Until a zone is saved, the form suggests the browser's and says that reminders use UTC. The date field's hint names the reminder's day and time.
- [ ] **AC35** The Credentials page shows the date and the note. It and the watch page show a badge, "Expires in N days", "Expires in 1 day", "Expires today" or "Expired", in the warning period and after the date. The badge uses `expires_in_days`, not the browser's clock.
- [ ] **AC15** The page of a watch whose last run failed and that has a credential, paused or not, shows "Check or replace its credential", a link that opens the replace dialog of that credential. Without a credential there is no such link.
- [ ] **AC16** `/settings/credentials?replace=<id>` opens the dialog. An unknown id shows the page without a dialog. Closing the dialog removes the parameter.
- [ ] **AC17** The dialog says how many watches use the credential, and that those not paused run at once. For `registry_basic` it has a username field holding the current username.
- [ ] **AC18** The Credentials page shows "N failing" next to the watch count when `failing_count` is above 0, and "N waiting to run" when `pending_count` is above 0. After a replacement it takes the counts from the response, so it never shows those from before. While any `pending_count` is above 0, it refreshes every 5 s without a reload. A failed refresh keeps the last counts and tries again.
- [ ] **AC19** The watch form's credential hint says a stored secret can be replaced without editing watches, and links to the Credentials page.
- [ ] **AC20** README explains the replacement: create the new token, replace the secret, wait until the page shows no watch waiting and none failing, resume and check paused watches, then revoke the old token. It says that this proves collection only: a token refused when re-enabling a workflow does not make its watch fail, so check the new token's permissions too. It says that after a wrong secret GitHub may refuse the right one for a few minutes: wait, then "Run all". The README's list of a key's edits that wait under a rate limit names a new credential. `go test ./pkg/server -run TestDocs` is green.
- [ ] **AC36** README describes the date, the days, the note, the digest line, the reminder and its time setting, and says that everyone reading the channel sees the credential's name and date. Its API list names `PATCH` and the new `PUT` fields, and says that a `PUT` without `expires_on` clears the date. Its transfer entry and the transfer dialog say that the date and the note move with the credential. Its upgrade notes hold the data model section's rolling-update and rollback paragraphs.

## Phases

### Phase 1 - API
- Work: `rotateSecret` locks the caller's watches using the credential, by id, then the credential. It writes
  the secret and the optional username, then reschedules the watches it locked, by id, and no other.
  `failing_count` and `pending_count` in `credentialSelect`, kept out of the audit. `updateWatch` makes a watch due on
  a credential change. `make openapi`.
- **Covers**: AC1, AC2, AC3, AC5, AC6, AC7, AC8, AC9, AC10, AC11, AC12, AC13, AC14, AC21
- **Data model impact**: none
- **DoD**: `go test ./pkg/watch ./pkg/worker ./pkg/server ./pkg/mcpserver` and `make lint` green.

### Phase 2 - UI and docs
- Work: `ReplaceDialog` from `RotateDialog`, driven by the `replace` query parameter; link in the watch status
  card; both counts and the refresh; watch form hint; README. The fake upstream refuses a marked secret with a 401.
- **Covers**: AC15, AC16, AC17, AC18, AC19, AC20
- **Data model impact**: none
- **DoD**: `make test`, `make lint` and `make e2e` green, with an e2e that goes from a watch refused by the fake upstream, through the replacement, to a watch that is OK.

### Phase 3 - Expiry and note, API and digest
- Work: migration; the fields on create, `PATCH` and `PUT .../secret`; `expires_in_days`; an audit form of the
  credential without the note and the counts; the expiry lines in `digestStyle.render` and `PushDigestPayload`,
  read by `deliverDigest`. Once a digest is accepted, a separate statement records the warning: it locks the
  credentials by id, and skips one whose owner, secret nonce or date is no longer the one read. `moveCredential`
  clears both reminder columns. `make openapi`.
- **Covers**: AC22, AC23, AC24, AC25, AC26, AC27, AC28, AC29, AC30, AC31, AC32, AC38
- **Data model impact**: the `credentials` and `users` columns below
- **DoD**: `make test` and `make lint` green; the migration applies up and down on a fresh database.

### Phase 4 - Expiry reminder
- Work: `reminder` on `get-me` and a new `PATCH /api/v1/me`; `make openapi`. A loop in the worker role, once a minute.
  Under an advisory lock, one transaction reads the credentials AC37 allows, computes each time with the digest's
  `wallTime`, takes the due ones in id order and moves `expiry_notice_at` one hour ahead. The channels are then sent
  to in parallel, all within 5 minutes, and the warning is recorded as in phase 3. A stored zone that no longer loads
  counts as UTC and is logged.
- **Covers**: AC37, AC39, AC40, AC41, AC42, AC43, AC44, AC45, AC46
- **Data model impact**: none (phase 3's migration covers it)
- **DoD**: `make test` and `make lint` green, with a controlled clock and a two-replica test for AC43.

### Phase 5 - Expiry and note, UI and docs
- Work: dialogs, badges, reminder settings, transfer dialog, README.
- **Covers**: AC33, AC34, AC35, AC36, AC47
- **Data model impact**: none
- **DoD**: `make test`, `make lint` and `make e2e` green, with the a11y and 375 px specs covering the new dialog.

## Data model impact (summary)

Two additive migrations, one per table so that neither locks both, with no backfill. On `credentials`:

- `expires_on date`, null without a date.
- `expiry_warn_days smallint NOT NULL DEFAULT 14`, checked between 1 and 365.
- `note text NOT NULL DEFAULT ''`, checked at 1000 characters.
- `expiry_warned_at timestamptz`, when a digest or a reminder first warned of it; cleared by a new secret, date or owner.
- `expiry_notice_at timestamptz`, no reminder try before this time; cleared with it.

On `users`:

- `reminder_at text NOT NULL DEFAULT '14:30'`, checked as `HH:MM`.
- `reminder_tz text`, null until saved, read as UTC.

Rolling update: replace secrets once it is over. A pod of the previous version answers 400 to the new fields and 405 to
`PATCH`. A replacement it accepts keeps the old date and reruns no watch, so the page shows none waiting: use "Run all".
Its digests have no expiry line. A page or a script of the previous version that replaces a secret on a new pod
clears the date.

Rollback: deploy the older image first, then run the `Down` sections of both by hand, the later first, and delete their versions
from `goose_db_version`. They erase dates, days, notes and reminder settings.

## Open questions

- [x] Expiry dates: added, typed by the user, with a choice of when the warning starts and a line in digests. (babs, 2026-12-24)
- [x] Settings can be edited during a replacement. (babs, 2026-12-24)
- [x] A reminder at half the warning period when no digest gave the warning, at a time and in a zone the user sets. (babs, 2026-12-24)

## Decisions

- No stored previous secret, unanimous in the design council. An expired or refused token has nothing to roll back to. A
  wrong paste is fixed by pasting the right one. Keeping old secrets adds live secrets to protect and purge. The
  audit log already records who replaced a secret and when, with the last 4 characters before and after for
  secrets of 16 characters or more.
- No test before saving, unanimous. A credential has no host, so when no watch uses it a test needs a target the user
  names, which is a new way to send a secret out. A generic call would not prove access to the watched repositories, and a forge
  outage would block replacing a leaked token. The rerun is the test, on the real targets.
- Healthy watches rerun too. Replacing a token before it expires is the normal case, and without a rerun nothing
  shows whether the old one can be revoked. A fine-grained token can also miss a single repository, which one
  sample watch would not show. The cost is a burst of requests, the same as "Run all" on these watches. After a
  wrong secret, GitHub may refuse all of that user's logins for a while
  ([docs](https://docs.github.com/en/rest/authentication/authenticating-to-the-rest-api)): the README says so.
- `pending_count` exists because `failing_count` alone reads 0 right after a replacement, before any run, and the
  user would revoke a working token. It is computed from `next_run_at` and `last_status`, with no new column.
- No staggering: "Run all" already makes every watch due in one statement, and the worker's concurrency bounds
  the runs.
- A rate limit does not hold the rerun: only a session can replace a secret, and a session's edit already
  overrides the hold. A fresh 429 sets it again.
- A run in progress may hold the old secret. No version counter is needed: `scheduleNext` keeps a `next_run_at`
  moved during the run, so the watch runs again. The exception is a run that ends on a 429: it waits for the limit's
  reset, one hour at most, and stays in `pending_count` meanwhile. "Run now" skips the wait.
- `consecutive_failures` and `last_error` stay until a run succeeds: the replacement proves nothing by itself.
- `http_cache` stays: a 304 is still an answer the forge gave to the new secret.
- Lock order is watches by id, then the credential, as in `AGENTS.md`. Today's route locks the credential first.
  Adding the watch update after that could deadlock against an API key's retarget, a transfer or a purge, which
  hold the watch and wait for the credential. Updating only the watches locked first avoids the same
  deadlock on a watch attached meanwhile.
- No per-watch audit row: `credential.secret_rotated` is the one user action. The action name and the
  operation ID do not change, so old audit rows and clients still match.
- A watch attached or resumed while a replacement commits may run once with the old secret. It then waits out its backoff, up
  to 8 intervals if it was already failing. "Run now" skips the wait. If the old secret still works, that watch counts
  as fine without having tried the new one, until its next run. Accepted.
- A credential change on a watch makes it due (AC12), although the request is about not editing watches: it is one
  more condition in `updateWatch`, and removes the same wait.
- The date is typed, not read from the forge: one way that works for every kind, and no write from the worker.
- A date without a time, in UTC: forges show a day, and the warning counts days. GitLab refuses a token from
  00:00 UTC on its date, so watches may already fail on the day marked "expires today".
- The number of days belongs to the credential: a yearly token and a weekly one need different notice.
- The line repeats in every digest until the secret or the date changes: a warning shown once is easy to miss.
- The digest line shows the credential's name and date to everyone who reads the channel. The owner chose the channel,
  and event lines already name their private watches there.
- The expiry lines come first, so a cut digest keeps them.
- Replacing a secret clears the date unless a new one is given. A stale date would warn about a token that is gone, or
  reassure about one that is not.
- A note is on the credential, for what the owner needs on replacement day: the page that issues the token, the
  permissions it needs, who to ask. It is stored in clear, so the form says to keep secrets out. The audit log is
  append-only, so a secret pasted there by mistake could not be erased: it never holds the text.
- A transferred watch takes its credential along, date and note included: the new owner needs both.
- The reminder is not a row in `deliveries`: each one belongs to an event, and the inbox, retries and grouping rely
  on it. Two columns on the credential hold its state instead.
- The reminder goes out once, and one accepted channel is enough. It is a safety net for quiet weeks, not a second
  digest, and retrying one failed channel would need a state per channel.
- A time the user sets, not the next digest time: a weekly digest could fall days later, even after the token stops
  working. 14:30 by default lets a morning digest go first. A digest later that day may repeat the line, as every
  digest does.
- The setting belongs to the account, not to each credential: it says when the user wants to be disturbed. It moves the
  hour only. Days are still counted in UTC, as forges do.
- The zone is not read from the browser without a save: a visit from abroad would move the reminders.
- Without a digest rule, any of the owner's channels may show the credential's name, as digest lines do.
- "+N more" counts as a warning: it tells the user to look. Tracking names per channel would send several reminders
  when many credentials expire together.
- A 401 on a Talk reminder does not pause the channel, as the pause is read from `deliveries`. That is one more failed
  request an hour for each credential at most, and one for all those that became due together, against Nextcloud's
  limit of 10 in 30 minutes. A delivery may also start during a reminder. Accepted.

## Logged deviations

- [exotic] A Web Push body may lose its expiry line when watch names hold thousands of characters that JSON escapes:
  `fitPush` cuts raw text by the escaped excess. Other names keep it.
- [exotic] `PATCH` with `"expires_on": null` keeps the date, although the response writes null for none. The API document
  says that an empty string clears it, and the response shows the date kept.
- [exotic] A `localtime` zone file, where the system has one, passes as a time zone and means the server's. The digest
  schedule accepts it too.
- [speculative] One pass sends 8 reminders at a time whatever the channel type, within 5 minutes. Behind a Telegram API that
  hangs, the channels left wait for the try an hour later. To revisit past some twenty Telegram channels.
- [exotic] An e2e test that computes a date just before 00:00 UTC and reads the page just after fails. The Go tests with dates
  relative to today share this.
- [exotic] During a rolling update, a new page answered by an old pod shows "Expires in undefined days" and the Settings page
  fails to render. A reload after the update fixes both.
- [exotic] During a rolling update, a transfer served by a pod of the previous version does not clear `expiry_warned_at`, so
  the new owner may get no reminder (badges and digest lines still show).
- [exotic] `purgeSteps` deletes `credentials` without an `ORDER BY id` pre-lock; purging a disabled account with 2+ expiring
  credentials at the exact moment an in-flight digest from before disable commits `recordWarned` can deadlock (`purgeUser`
  retries once via `db.InTx`).
- [exotic] `ReplaceForm` has no `key={credential.id}`, so changing `?replace=<idA>` directly to `?replace=<idB>` without
  closing the dialog keeps `idA`'s form state (no UI link navigates between two open replace dialogs).
- [style] `rotateSecret` runs `UPDATE watches ... WHERE id = ANY($1)` even when no unpaused watch uses the credential, firing
  `watches_work_notify` for zero rows.
- [exotic] If a user postpones their reminder time while a claimed reminder waits behind the 8-slot semaphore (a 5-minute
  window at most), `stillDue` skips it, but `claim` already moved `expiry_notice_at` an hour ahead and `PATCH /me` does not
  clear it, so the reminder can leave up to an hour after the new time.
- [test] `stillDue`'s `x.Date == c.Date` filter and multi-channel pass behaviour (ignoring `expiry_warned_at` across channels
  of one pass) were verified by hand during review rather than added as separate cases in `TestReminderCheckedAfterWait`.
- [style] `claim` still sorts each owner's slice with `comparePressing` before `pass` passes it to `stillDue`, which ignores
  the input order and sorts its own result.
