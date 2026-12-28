# 024 - Track opened PRs and MRs over time, and fold item updates in inbox and digests

**Status**: in progress
**Requested by**: babs
**Date**: 2026-12-28

## Problem

Single-item watches (`github_pr`, `gitlab_mr`) report closes, merges and reopens through `pr.state_changed` and `mr.state_changed`, while repository-level watches do not. A `github_repo` watch with `new_prs` only emits `pr.opened` and never tells the user when those pull requests close or merge. On GitLab, `gitlab_release` watches releases only and cannot follow merge requests at the project level at all.

At the same time, following an item's lifecycle produces several events for the same PR, MR, issue or discussion (opened, comments, CI or review changes, closed or merged). In the inbox, each event takes its own row even across days; in digests and grouped poll messages, each event takes its own bullet line, adding noise and wasting space under channel length caps.

## Solution

Rename `gitlab_release` to `gitlab_project`, with a `releases` box (on by default, matching `github_repo` in spec 022) and an opt-in `new_mrs` box. Both `github_repo` (`new_prs`) and `gitlab_project` (`new_mrs`) track pull requests and merge requests opened after the box is enabled: each new PR or MR emits `pr.opened` or `mr.opened`, and stays tracked over time so later closes, merges and reopens emit `pr.state_changed` or `mr.state_changed` in the exact shape single-item watches use. Pre-existing PRs and MRs (open or closed) are not tracked and emit nothing.

Updates for the same numbered item (PR, MR, issue or discussion) of the same watch fold together in two places:
- In digests and grouped poll messages, 2 or more events for one item condense onto a single bullet line (for example, `PR #42 opened by alice, merged`). When `read_on_open` is enabled on the channel, opening that folded link marks every unread event of that item up to that point as read.
- In the inbox UI, 2 or more loaded events for one item appear as one collapsible stack positioned at the newest update, displaying the same condensed summary as digests alongside an `N updates` toggle. Expanding reveals compact indented child rows; selecting, opening, reading or archiving the stack acts on all its loaded items at once, with stack-level actions also available in the detail panel and mobile dialog.

## Scope

### 1. Rename `gitlab_release` to `gitlab_project` and add project boxes

- Rename watch kind `gitlab_release` to `gitlab_project` everywhere: Go constants and config type, API enums (watches, rules, scripts, filter `watch.kind`), OpenAPI, web types, labels ("GitLab project"), URL recognition (`gitlab.com/<group>/<project>` and `/-/releases`), MCP, fixtures, README and e2e. No API alias for `gitlab_release` (same rule as spec 008).
- Migration (`00032_gitlab_project_kind.sql`, following 00015 and `AGENTS.md` lock order): rewrite literal `"gitlab_release"` (double, single and backtick quotes) to `"gitlab_project"` in `rules.filter`, drop `watches_kind_check`, update `watches.kind` to `gitlab_project`, then re-add `watches_kind_check` with `gitlab_project`. Down migration reverses all of it in the matching order.
- `gitlab_project` config gains:
  - `releases`: optional boolean, on when absent, stored only when `false` (matching `github_repo` in spec 022).
  - `new_mrs`: boolean, default `false`, `omitempty`.
  - Validation refuses a `gitlab_project` config with both `releases: false` and `new_mrs: false`.
  - Toggling `releases` or `new_mrs` is not a retarget; checking an unchecked box makes the watch due now (`boxChecked`).
- With `new_mrs` off and `releases` on, `gitlab_project` makes the same conditional `/releases` request as before. With `new_mrs` on, requests are unconditional, matching `github_repo`.
- Align `gitlab_project` UI helpers with `github_repo`:
  - `WatchFormPage` / `watchKinds.ts`: boxes labeled `"Report releases"` (checked by default) and `"Report merge requests"` (opt-in).
  - `StateHistory` in `web/src/components/WatchActivity.tsx`: apply `releasesGap` to `gitlab_project` as well as `github_repo`.
  - `targetSummary` in `web/src/lib/watchKinds.ts`: bare `<project>` when `new_mrs` is on or `releases` is false, `<project> releases` otherwise.
  - `upstreamPage` in `web/src/lib/watchKinds.ts`: `<base>/<project>` (matching `github_repo`'s `<web>/<repo>`).
- README Upgrading section notes: (a) user scripts comparing `watch.kind` to `"gitlab_release"` are not rewritten automatically (as in spec 008, also noted in release notes); (b) rollback of migration 32 follows the repo's manual down procedure (scale web and worker to 0, run migration 32's `Down` section by hand in `psql`, delete version 32 from `goose_db_version`, then deploy the older image; images v2.5.0+ baseline a missing `releases` list quietly via spec 022, while images older than v2.5.0 require re-enabling `releases` for one run first to avoid emitting up to 50 old releases).

### 2. Track opened PRs (`github_repo`) and MRs (`gitlab_project`) over time

- Add a `NeedsPrev` interface in `pkg/collect` (embedded by `Deadman`, implemented by `github_repo` and `gitlab_project`) so the worker loads the watch's last stored state into `Fetcher.Prev` and a safe pagination cutoff into `Fetcher.LastOKAt` without turning repo/project watches into `Deadman` kinds (their first run stays a quiet baseline, and `Fetcher.LastOKAt` stays out of `watch_states` so `state_hash` does not churn on idle runs).
  - `Fetcher.LastOKAt` is computed by the worker as `watches.last_run_at - RunTimeout` when `watches.last_status == "ok"` and `last_run_at != nil` (subtracting `RunTimeout` because `last_run_at` is stamped at run end, not start). When `last_status != "ok"` (after an `error`, `rate_limited`, or store failure, which all advance `watches.last_run_at`), it falls back to `watch_states.observed_at - RunTimeout` from the latest stored state (or `nil` if no prior state exists), so recovery never stops at a failed attempt's timestamp and never misses PRs/MRs from the outage window.
- State tracking (`TrackedItems` on `ReleaseState`, stored under `tracked_prs` for GitHub and `tracked_mrs` for GitLab, omitted when the box is off; legacy `prs` is no longer written once `tracked_prs` is stored):
  - `since`: timestamp watermark (max `updated_at` seen at baseline, omitted when the repo/project had 0 PRs/MRs at baseline).
  - `floor_number`: highest PR number or MR IID seen at baseline, raised only when an entry is evicted from `items` (`max(floor_number, evicted.number)`). Not raised when a new PR/MR is added, so an out-of-order opening (`#101` seen after `#102`) stays eligible.
  - `items`: sorted list (by number ascending) of `{number, state}` entries for PRs/MRs opened since baseline.
  - Bounded at 500 entries per watch (`maxTracked = 500`). When `len(items) > 500`, evict only entries that were neither added nor state-changed in the current run (so `Diff(old, cur)` never loses a transition): unchanged `merged` oldest-number first, then unchanged `closed` oldest-number first, then unchanged `open`/`opened`/`locked` oldest-number first. Each eviction raises `floor_number` to at least the evicted number, so an evicted entry never re-emits `opened`.
- Requests per run when the box is on:
  - `github_repo` (`new_prs`): `GET /repos/{repo}/pulls?state=all&sort=updated&direction=desc&per_page=100`. When `new_issues` is off, this replaces the `/issues` call. When both `new_issues` and `new_prs` are on, `/issues?state=all&sort=created&direction=desc&per_page=50` serves `new_issues` and `/pulls` serves `new_prs`.
  - `gitlab_project` (`new_mrs`): `GET {base}/api/v4/projects/{project}/merge_requests?state=all&order_by=updated_at&sort=desc&per_page=100`.
  - Pagination: baseline reads 1 page (`per_page=100`). Subsequent runs follow `Link: rel="next"` (GitHub) or `X-Next-Page` (GitLab) while the page returned 100 entries, the oldest `updated_at` on the page is at or after `Fetcher.LastOKAt` (when non-nil), and fewer than 5 pages have been read (`maxTrackedPages = 5`, up to 500 updated PRs/MRs per poll; residual limit if more than 500 PRs/MRs update between two polls is documented in README). Duplicate numbers across adjacent pages keep the newest copy (first seen).
  - Fine-grained GitHub tokens on private repositories need `Pull requests: read` for `new_prs` (replacing `/issues`); documented in the `github_repo` form hint and README (boxes and Upgrading sections).
  - Form labels and hints: rename `github_repo`'s `"Report new pull requests"` checkbox to `"Report pull requests"` (matching `gitlab_project`'s `"Report merge requests"`), with its own distinct hint (so `WatchFormPage` no longer merges it with `"Report new issues"`) explaining that it tracks opens, closes, merges and reopens of PRs opened after enabling, needs `Pull requests: read` on fine-grained private tokens, and makes 1 to 5 requests per run. Give `gitlab_project`'s `"Report merge requests"` checkbox its own hint explaining that it tracks opens, closes, merges and reopens of MRs opened after enabling and makes 1 to 5 requests per run (without GitHub permission text). Update existing tests referencing the old label (`WatchFormPage.test.tsx`, `web/e2e/a11y.spec.ts`).
- Baseline and upgrade rules:
  - First run with the box checked (no `tracked_prs`/`tracked_mrs` and no non-empty legacy `prs` in previous state): stores `since`, `floor_number` and `items: []`, emits nothing. Pre-existing PRs/MRs (whether open or closed) are not added to `items`.
  - Upgrade of an existing `github_repo` watch that stores a non-empty legacy `prs` list (`len(prs) > 0`) and no `tracked_prs`: seeds `floor_number = max(prs)` with `since = nil` and `items = []`, then runs normal update detection so PRs with `number > max(prs)` opened across the upgrade emit `pr.opened` and enter `items`, while pre-existing PRs stay untracked. If legacy `prs` is stored empty (`[]`), treat it as a quiet first-run baseline (`since` and `floor_number` from `/pulls`, 0 events).
  - Turning the box off drops `tracked_prs`/`tracked_mrs` from state; checking it again after a successful run with the box off starts a fresh baseline.
- Detection on subsequent runs:
  - For each PR/MR in the fetched pages:
    - If `number` is already in `prev.items`: update its state (`open`/`closed`/`merged` on GitHub via `merged_at != nil`; `opened`/`closed`/`merged`/`locked` on GitLab). When the state changed, emit `pr.state_changed` or `mr.state_changed` with payload `{number/iid, title, url, from, to}` (exact shape of `github_pr`/`gitlab_mr`, no `body`/`cves`) and `occurred_at` set to `merged_at` (when merged) or `closed_at` (when closed).
    - Else if `number > prev.floor_number` and (`prev.since == nil` or `created_at >= prev.since`): add `{number, state}` to `items`, and emit `pr.opened` or `mr.opened` with payload `{number/iid, title, author, labels, url, created_at}` (no `body`/`cves`) and `occurred_at = created_at`. If the item is already `closed`, `merged` or `locked` on the poll that first sees it, also emit `pr.state_changed` or `mr.state_changed` (`from: "open"` or `"opened"`, `to: state`) right after `opened`.
    - Otherwise (older pre-existing or evicted PR/MR): ignore.
- Event enrichment and dedup keys:
  - `Subject` for repo/project `pr.state_changed` and `mr.state_changed` includes the number/IID and transition (`<n>:<from>><to>`, e.g. `42:open>merged`), so two PRs/MRs transitioning identically in one poll produce distinct `dedup_key`s in `insertEvents`.
  - `Fetcher` carries run metadata for both `opened` and `state_changed` events of a number (not a single `map[int]Event`), so `WithItems` enriches both `pr.opened` and `pr.state_changed` when a PR opens and closes/merges in the same poll.
  - Switch `WithNotes` in `pkg/collect/github.go` from a deny-list to an allowlist of `release.*` types (`release.published`, `release.promoted`), so `pr.state_changed`, `mr.opened` and `mr.state_changed` never receive release `body` or `cves` even when a tag shares a numeric name.
- Events of one run keep deterministic order: releases, then issues/PRs/MRs/discussions ordered by number (with `opened` before `state_changed` for the same number), then advisories.
- A failing `/pulls` or `/merge_requests` call (on any page) fails the whole run (no partial state, no events), matching 008-AC8.
- Message summaries (`pkg/notify/message.go` and `web/src/lib/events.ts`) add `mr.opened` ("MR !12 opened by alice").
- Fake upstream (`internal/testupstream`) adds `/repos/{o}/{r}/pulls` and `/api/v4/projects/{p}/merge_requests` fixtures (`a` and `b`); README and rule filter reference updated.

### 3. Fold item updates in digests and grouped poll messages

- Foldable item key: `(watch_id, item_kind, number)` where `item_kind` is `pr`, `mr`, `issue` or `discussion` (the prefix before `.` of `event.type`) and `number` is a positive integer from `payload.number` (or `payload.iid` for `mr.*`). Events without a foldable key (`release.*`, `advisory.*`, `tag.*`, `schedule.*`, `gedour.test`) never fold.
- Inside each watch group in `pkg/notify/digest.go`, deliveries sharing a foldable item key fold into one bullet positioned where that item's oldest delivery in the group sits.
- One delivery for an item keeps today's exact single-event summary (no change).
- Two or more deliveries for an item condense into `<Item label> <clauses>`, where `<Item label>` is `PR #<n>`, `MR !<iid>`, `Issue #<n>` or `Discussion #<n>`, and `<clauses>` is a comma-separated summary ordered chronologically by each clause's latest occurrence:

| Event type | Folded clause | Collapse rule |
|---|---|---|
| `*.opened` | `opened by <author>` | kept when present |
| `pr.state_changed`, `mr.state_changed` | `merged` / `closed` / `reopened` / `opened` / `locked` | latest transition only |
| `issue.state_changed`, `discussion.state_changed` | `closed (<reason>)` / `closed` / `reopened` | latest transition only |
| `pr.draft_changed`, `mr.draft_changed` | `converted to draft` / `marked ready for review` | latest only |
| `pr.review_changed` | `review: <decision>` | latest only |
| `pr.ci_changed` | `CI <status>` | latest only |
| `mr.approval_changed` | `approved (N approvals)` / `not approved (N approvals)` | latest only |
| `mr.pipeline_changed` | `pipeline <status>` | latest only |
| `issue.labels_changed`, `discussion.labels_changed` | `labels (a, b)` or `labels (none)` | latest only; parentheses avoid ambiguity with clause commas |
| `discussion.answer_changed` | `answer chosen` / `answer removed` | latest only |
| `*.commented` | 1 event: `commented by <author>` (or `reply by <author>` for discussion reply); 2+ events: `N comments` | count of comment events |
| `*.reacted` | 1 event: short emoji counts (`+1 👍`, `+2 ❤️ +1 🚀`); 2+ events: `N reactions` | sum of values in `payload.added` across all `*.reacted` events in the fold |

- Header count (`N unread events` / `N new events`) and truncation (`+N more`) count underlying deliveries, while `st.maxItems` (1000 in `MailDigest`) counts rendered bullets: track `bullets` and `listedDeliveries` separately, stop when `bullets == st.maxItems` or adding the next bullet exceeds `st.limit`, and emit `+N more` only when `len(ds) - listedDeliveries > 0`.
- Folded bullet URL: the lead (newest) event's upstream URL in the fold, used identically for plain links and `read_on_open` links (single rule, no extra query).
- `read_on_open` (spec 021) for folded bullets:
  - Single-event links stay `<eventID>.<owner>.<tag>`.
  - Folded links (2+ events) use `<leadEventID>f.<owner>.<tag>` signed by the same HMAC key (`leadEventID` is the newest event ID in the fold).
  - `POST /api/v1/open` verifies the `f` marker, returns `leadEventID`'s linkable upstream URL, and marks read every unread inbox item of `owner` (archived items included, matching 021-AC8) belonging to the same `(watch_id, item_kind, number/iid)` with `event_id <= leadEventID`. Future events (`event_id > leadEventID`) are untouched. An `f` added without a valid signature fails HMAC verification with 404.
- Applies to all digestable channels (`telegram`, `nextcloud_talk`, `email`) for both scheduled digests (012) and grouped poll messages (017). Web Push digest payload continues to list watch names and total event count.

### 4. Fold item updates in the inbox UI

- Pure folding helper in `web/src/lib/inbox.ts` groups loaded `InboxItem[]` across pages and days by `(watch.id, item_kind, number/iid)` for `pr.*`, `mr.*`, `issue.*`, `discussion.*`. Non-numbered items stay standalone.
- Shared condensed summary helper in `web/src/lib/events.ts` (`summarizeFoldedItem`, mirroring section 3's Go clause table and collapse rules) produces the one-line summary for a multi-item stack so collapsed inbox rows match digests and grouped poll messages (e.g. `PR #42 opened by alice, merged`).
- Each folded group sits at its newest item's position and day group (`groupByDay` runs on the lead items of folded groups).
- Single-item groups render identically to today's `InboxRow`.
- Multi-item groups (2+ loaded items) render as a collapsible stack row:
  - Keeps `InboxRow`'s anatomy (watch filter link, condensed summary, lead item's timestamp, High priority badge if any loaded item in the stack has `priority === "high"`, unread styling if any loaded item in the stack is unread), with no tone badge in the list row. Stack rows clamp the condensed summary to 2 lines (`@md:line-clamp-2`) instead of single-line `@md:truncate`, so the latest clause at the end of a long summary is not clipped.
  - Places the expand/collapse button (`N updates` pill + chevron, `aria-expanded`, `min-h-6` for a 24 px WCAG 2.5.8 target, `relative z-10`, `aria-label="N updates: <watch>: <summary>"`, keyed by `(watch.id, item_kind, number/iid)`) as a sibling of the truncated watch name `<span>` (`min-w-0`) inside a flex header (`flex flex-wrap items-center gap-x-2 @md:flex-nowrap @md/inbox:pr-12`, outside the row's open `<button>` for valid HTML), with the hover actions bar at `z-20`, so long and medium watch names never clip the button at 375 px or overlap hover actions from 375 to 1440 px (with or without the side panel open).
  - Clicking the `N updates` button toggles compact indented sibling child `<li>` rows (all N loaded events of the stack, lead included, newest first, `bg-bg/30`, `min-h-11`, omitting the repeated `KindIcon` and watch name link so only the single event summary, optional `PriorityBadge`, timestamp, unread dot, always-visible bordered selection checkbox >= 24 px, and compact individual hover actions `size-7` for read/unread and archive/unarchive show, without repeating `Mark all from <watch> read`) without opening the detail panel or marking anything read.
  - DOM IDs and focus: stack rows use `inbox-stack-<key>` (and `-at`), while standalone items and expanded child rows keep `inbox-item-<id>` (and `-at`), preventing duplicate IDs when the lead also appears as an expanded child. Closing the detail panel (`Escape` / `Close`) returns focus to `inbox-item-<id>` if rendered, else falls back to `inbox-stack-<key>`.
  - Clicking the stack row opens the lead item in the detail panel and marks all loaded unread items in the stack read.
  - `InboxPage` keeps a snapshot of the opened stack's `InboxItem[]` objects (updated by `run` patches and `readWatch`, just like `opened` today). Only when `query.data` changes (new fetch, SSE or `Load more`), the snapshot absorbs absent `id`s sharing the same stack key and refreshes existing `id`s present in the new `query.data` (never overwriting snapshot state from a stale `query.data` on a `readWatch` re-render); `visibleItems` reinserts retained snapshot items (sorted `id` descending) while the detail panel stays open, so clicking a stack in `Unread` keeps its children (including items absorbed from live arrivals or `Load more` and then marked read individually or via `Mark all from <watch> read`) even after `LIST_KEY` refetches without them, and the row, `"Updates (N)"` list and stack actions stay in lockstep.
  - At the top of `DetailBody` (directly under `DetailHeader` in the desktop side panel, and directly under the native `Dialog` title on narrow screens), when the opened stack has 2+ loaded items, render a bounded scrollable `"Updates (N)"` section (`max-h-48 overflow-y-auto`, before metadata and payload/notes) listing all loaded updates newest first with `aria-current="true"` on the inspected event. Clicking an entry opens that single event in the panel (marking it read if unread). When opening a stack in the narrow-screen `Dialog`, initial focus goes to the `aria-current="true"` entry of `"Updates (N)"` instead of `Close`, so the dialog title and top of the list stay visible on 375x667 screens.
  - Action labels, polarity and scope (where N is all loaded items in the stack; polarity follows `u`/`e`: if any loaded item is unread -> read action, else unread; if any loaded item is unarchived -> archive action, else unarchive):
    - Stack row hover quick actions use count-aware labels (`Mark N as read` / `Mark N as unread`, `Archive N items` / `Unarchive N items`) and act on all loaded item IDs in the stack.
    - In `DetailBody` for a multi-item stack, place the two stack-level action buttons (`Mark all N read` / `Mark all N unread`, `Archive all N` / `Unarchive all N`) in a dedicated `role="group"` inside the `"Updates (N)"` section header so their scope is distinct and touch/375 px users can act on the whole loaded stack in one tap. The bottom action bar keeps the single-event actions (`Open upstream`, `Open watch`, `Mark read`/`unread`, `Archive`/`Unarchive`) alongside `Mark all from <watch> read` (which keeps acting on the whole watch server-side).
  - Selection and `SelectionBar`:
    - `SelectTile` accepts `selected: boolean | "mixed"`: renders `<Check>` when `true`, `<Minus>` with distinct indeterminate styling and `aria-checked="mixed"` when `"mixed"` (whether the stack is expanded or collapsed, including after collapsing a partial selection or `Load more`), and unchecked when `false`. Toggling a stack checkbox selects all loaded IDs of the stack unless all are already selected, in which case it deselects them all.
    - Whenever at least one multi-item stack (2+ loaded items, collapsed or expanded) exists, `SelectionBar`'s idle count reads `R row(s) (E events)` (`1 row (E events)` singular, `R rows (E events)` plural), where `R` is the count of top-level rows (stacks plus standalone items, excluding expanded child rows); when no multi-item stack exists, it keeps today's `E item(s)` text. `selected` and `total` continue to count underlying loaded events.
    - When a stack or bulk action targets more than 500 IDs, the client sends sequential batches of at most 500 IDs to `POST /api/v1/inbox/{action}`; on partial failure, succeeded chunks keep their updates, failed chunks revert their optimistic patches, and the error toast appears.
  - Keyboard navigation (`j`/`k`, `x`, `u`, `e`, `Enter`, `Escape`) tracks focus by row key (`stack:<key>` or `item:<id>`) rather than numeric index, so expanding or collapsing a stack above the cursor never shifts it onto another row; collapsing a stack around a focused child moves focus to its stack row. When the focused key disappears (after `e` or `u` removes the row from `Unread`, or when an `item:<id>` folds into a stack or a stack shrinks to one item), the cursor moves to the row now holding that item (its stack, or the remaining single item), else to the first row that followed it in the previous visible order and is still rendered (same key, or the row now holding that item), else to the last row, preserving repeated `e` / `u` triage across standalone rows, collapsed stacks and expanded stacks. Expanded child rows support individual open, select, quick actions and shortcuts. On a stack row, `u` marks all loaded items read if any loaded item is unread, else marks all loaded items unread; `e` archives all loaded items if any is unarchived, else unarchives all.
  - Deep link `/inbox?event=<id>` finds `<id>` inside a folded stack, expands the stack if `<id>` is not the lead item, and opens `<id>`.
  - Clicking "Load more" merges older updates from the new page into any already-loaded stack for the same item.

## Out of scope

- Tracking close/reopen of issues on `github_repo` (`new_issues` stays opened-only).
- Tracking pre-existing open PRs or MRs that were already open before the box was enabled.
- Rewriting user scripts that compare `watch.kind` to `"gitlab_release"` (stated in README Upgrading, as in spec 008).
- GitLab project-level issues or discussions.
- Webhook and script channels (they still receive one raw event per delivery).
- Server-side grouped inbox API or changing the `GET /api/v1/inbox` response shape (keeps MCP `list_inbox` and existing cursors intact).
- A user setting to disable folding.

## Acceptance criteria

- [ ] **AC1** After migration `00032_gitlab_project_kind.sql`, every former `gitlab_release` watch has kind `gitlab_project`, keeps its config, states and events, and its next run emits nothing new; the down migration restores `gitlab_release`.
- [ ] **AC2** A saved rule filter `watch.kind == "gitlab_release"` (double, single or backtick quoted) reads `"gitlab_project"` after the migration and still routes that watch's events.
- [ ] **AC3** The API refuses `kind: "gitlab_release"` with 400 listing the valid kinds; `git grep gitlab_release -- ':!pkg/db/migrations' ':!specs' ':!README.md'` returns nothing (migration tests split the literal as in `pkg/db/kind_rename_test.go`, and `README.md` mentions it only in its Upgrading note).
- [ ] **AC4** A `gitlab_project` watch accepts `releases: false` when `new_mrs: true`, refuses both boxes off with a 400 naming `body.config.releases`, makes the same conditional `/releases` request as before when `releases` is omitted and `new_mrs` is false, and in the UI renders `"releases not watched"` (`releasesGap`) when `releases: false`, bare `<project>` summary when `releases: false` or `new_mrs: true`, and `<base>/<project>` upstream URL for every `gitlab_project` watch.
- [ ] **AC5** Pasting `https://gitlab.com/group/project` or `https://gitlab.com/group/project/-/releases` in the watch form picks `gitlab_project`; the `gitlab_project` form shows `"Report releases"` (checked by default) and `"Report merge requests"` (with its own hint explaining open/close/merge/reopen tracking after enabling and 1 to 5 requests per run), and `github_repo` renames `"Report new pull requests"` to `"Report pull requests"` with its own hint separate from `"Report new issues"` explaining open/close/merge/reopen tracking after enabling, `Pull requests: read`, and 1 to 5 requests per run.
- [ ] **AC6** On `github_repo` with `new_prs: true`, the first run baselines `tracked_prs` (`since`, `floor_number`, empty `items`) in 1 page (`per_page=100`) and emits nothing; a pre-existing PR (open or closed before baseline) that later closes or merges emits nothing.
- [ ] **AC7** On `github_repo` with `new_prs: true`, a PR opened after baseline emits `pr.opened` (exact payload, no `body`/`cves`) and enters `tracked_prs`; when it later closes, merges or reopens (even past 50 newer PRs, or when discovered out-of-order after a higher-numbered PR), it emits `pr.state_changed` (`{number, title, url, from, to}`, no `body`/`cves`); two PRs closing/merging in the same poll both insert distinct events through the worker (`<n>:<from>><to>` subject).
- [ ] **AC8** On `github_repo` with `new_prs: true`, a PR opened and already merged (or closed) within one poll interval emits `pr.opened` followed by `pr.state_changed` (`open -> merged` or `open -> closed`), both enriched with full payloads.
- [ ] **AC9** Upgrading a pre-024 `github_repo` watch with a non-empty `prs` list emits `pr.opened` for PRs with `number > max(prs)` opened during the upgrade, tracks them going forward, and emits nothing for pre-existing PRs; upgrading one with an empty `prs: []` baselines quietly (0 events, `since` and `floor_number` recorded).
- [ ] **AC10** On `github_repo`, `new_prs: true` with `new_issues: false` calls `/pulls?state=all&sort=updated&direction=desc&per_page=100` (and no `/issues`), following `Link: rel="next"` while the oldest `updated_at` on the page is `>= LastOKAt` up to 5 pages (verified with >100 updated PRs across 2 pages, including recovery after an `error` or `rate_limited` run that advanced `watches.last_run_at`); with both boxes on, it calls both endpoints; a failure on any `/pulls` page fails the run with no partial state and no events.
- [ ] **AC11** On `gitlab_project` with `new_mrs: true`, baseline, new MR opening (`mr.opened` with `{iid, title, author, labels, url, created_at}`, no `body`/`cves`), close/merge/reopen (`mr.state_changed` with `{iid, title, url, from, to}`, no `body`/`cves`), 2 MRs closing in one poll, same-poll open+merge, multi-page `X-Next-Page` pagination (including recovery after an `error` or `rate_limited` run), out-of-order late MR admission, pre-existing MR silence, and upstream failure behaviour mirror AC6-AC8 and AC10.
- [ ] **AC12** `tracked_prs` and `tracked_mrs` stay capped at 500 unchanged entries (evicting unchanged `merged` first, then unchanged `closed`, then unchanged open, lowest number first); a PR merging while the watch is at the 500 cap still emits `pr.state_changed` in that run before being eligible for eviction on the next run; an evicted entry that later gets updated never re-emits `opened`.
- [ ] **AC13** `mr.opened` renders as `"MR !12 opened by alice"` in Telegram, Nextcloud Talk, email and the UI.
- [ ] **AC14** In a Telegram, Nextcloud Talk or email digest (and grouped poll message), 2 or more events for the same `(watch, item_kind, number)` fold into one bullet placed at the item's oldest event position, keeping the item prefix once (e.g. `PR #42 opened by alice, merged`; `MR !12 opened by bob, approved (1 approval), merged`).
- [ ] **AC15** Inside a folded digest bullet, repeated updates of the same facet keep only the latest value (e.g. `ci_changed` failure then success reads `CI passing`, `labels_changed` reads `labels (a, b)`), 2+ comments collapse to `N comments`, and 2+ `*.reacted` events collapse to `N reactions` (sum of `payload.added`).
- [ ] **AC16** Events for different items of the same watch, events for the same item number on two different watches, single-event items, and non-numbered events (`release.*`, `advisory.*`, `tag.*`, `schedule.*`) do not fold and stay byte-identical to today.
- [ ] **AC17** When a digest with folded items hits a channel byte/char limit or `MailDigest`'s 1000-bullet cap, bullets stop at `maxItems` without overshooting, `+N more` counts exact omitted underlying deliveries (and is omitted when 0), and the header count reports total underlying deliveries.
- [ ] **AC18** With `read_on_open` enabled on a channel, a folded digest bullet links to `/r#<leadEventID>f.<owner>.<tag>`; calling `POST /api/v1/open` with it returns `leadEventID`'s upstream URL (matching the plain bullet URL) and marks read every unread inbox item of `owner` (archived items included) for that `(watch, item_kind, number)` with `event_id <= leadEventID`, leaving newer events and other items untouched.
- [ ] **AC19** Forging the `f` flag onto a single-event `/r` link (or tampering with a folded `/r` link) returns 404 and marks nothing read.
- [ ] **AC20** In the inbox UI, 2 or more loaded items sharing `(watch.id, item_kind, number/iid)` (even across different days or pages) fold into one collapsible stack positioned at the newest item's day and slot, displaying the condensed summary matching digests clamped to 2 lines (`@md:line-clamp-2`), an `N updates` toggle (`min-h-6` >= 24 px, `aria-expanded`, `aria-label="N updates: <watch>: <summary>"`, sibling of the truncated watch name in `@md/inbox:pr-12` flex header with hover bar `z-20` so long and medium watch names never clip or overlap, keyed by `(watch.id, item_kind, number/iid)`), High priority badge if any loaded child is high, unread styling if any loaded child is unread, and `R row(s) (E events)` in `SelectionBar` (where `R` counts top-level rows, collapsed or expanded); single items and non-numbered events render unchanged.
- [ ] **AC21** Clicking the `N updates` toggle expands or collapses compact indented child rows (`min-h-11`, all N events lead included, distinct DOM IDs `inbox-stack-<key>` vs `inbox-item-<id>`, without repeating `KindIcon` or watch name, always-visible >= 24 px child checkbox, `size-7` individual hover actions) without opening the detail panel or marking anything read.
- [ ] **AC22** Clicking a folded stack row in the `Unread` (or `All`) tab opens the lead item in the detail panel or mobile `Dialog` with a bounded scrollable `"Updates (N)"` list (`max-h-48 overflow-y-auto`) at the top of `DetailBody` (under `DetailHeader` in the panel, under the dialog title on narrow screens, with mobile dialog initial focus on the `aria-current="true"` entry so the title stays visible at 375x667), retaining all loaded updates (including items absorbed on `query.data` change from live arrivals or `Load more` and then marked read by click or `Mark all from <watch> read`) after an `Unread` refetch drops them from `fetched`, marking an unread entry read when clicked in `"Updates (N)"`, and marking all loaded unread items in the stack read on stack open.
- [ ] **AC23** Selecting a folded stack's checkbox selects/deselects all its loaded item IDs (`SelectTile` renders `<Minus>` and `aria-checked="mixed"` for partial selections whether expanded or collapsed, including after `Load more`); stack row quick actions show count-aware labels (`Mark N as read`, `Archive N items`) following `u`/`e` polarity and act on all loaded IDs (chunked in sequential batches of 500 when >500 IDs, reverting only failed chunks on partial error); in `DetailBody`, the `"Updates (N)"` header carries the stack-level `role="group"` actions (`Mark all N read`/`unread`, `Archive all N`/`Unarchive all N`) separate from the bottom single-event actions and the watch-wide `Mark all from <watch> read`; acting on an expanded child row acts on that event alone.
- [ ] **AC24** Keyboard navigation (`j`/`k`, `x`, `u`, `e`, `Enter`, `Escape`) tracks focus by row key (expanding/collapsing a stack above the cursor keeps the cursor on the same row; collapsing around a focused child focuses the stack; when a focused key disappears, focus moves to the row still holding that item, else to the first row that followed it in the previous visible order and is still rendered, else to the last row, verified with repeated `jj e e` and `jj u u` in `Unread` plus `e e` from a child of an expanded 2-item and 3-item stack; `Escape` falls back to `inbox-stack-<key>` when the inspected child is not rendered) and works across collapsed stacks (`u` marks read when any loaded child is unread, else unread; `e` archives when any is unarchived, else unarchives) and expanded child rows; `/inbox?event=<id>` opens a non-lead event inside a stack and expands its stack.
- [ ] **AC25** Inbox folding passes axe a11y (including unique DOM IDs on expanded stacks), 375x667 mobile layout (including a 10+ update stack verifying the dialog title stays visible and actions stay reachable, a long watch name at 375 px and 1024 px plus a ~35-char watch name at 1280 px with the side panel open showing zero hover overlap, and >= 24 px toggle height), and CSP e2e checks.

## Phases

### Phase 1 - Rename `gitlab_release` to `gitlab_project` and project boxes
- Work: migration `00032_gitlab_project_kind.sql` (up and down, `rules` then drop CHECK then `watches` then add CHECK), kind rename across Go, API, MCP, OpenAPI (`make openapi`), web (`watchKinds`, `watchUrl`, `watchState`, `WatchActivity`, `WatchFormPage`), fixtures, README (including Upgrading and rollback notes) and e2e; add `releases` and `new_mrs` config fields and validation on `gitlab_project`.
- **Covers**: AC1, AC2, AC3, AC4, AC5
- **Data model impact**: `watches.kind` CHECK constraint and rows; `rules.filter` literal rewrite (`00032_gitlab_project_kind.sql`).
- **DoD**: migration up, down, up tested on seeded DB; `make test`, `make coverage`, `make lint`, `make e2e` green; AC3 `git grep` returns nothing.

### Phase 2 - Track opened PRs and MRs over time
- Work: `NeedsPrev` collector interface and worker wiring (`Fetcher.Prev`, `Fetcher.LastOKAt` from `last_run_at - RunTimeout` on `ok` else `watch_states.observed_at - RunTimeout`); `TrackedItems` state (`since`, `floor_number`, `items`), baseline, legacy `prs` upgrade (empty vs non-empty), safe eviction preserving current-run transitions and diffing in `pkg/collect/github.go` and `pkg/collect/gitlab.go`; paginated `/pulls?sort=updated&per_page=100` and `/merge_requests?order_by=updated_at&per_page=100` fetches; `<n>:<from>><to>` subjects, dual-event `Fetcher` enrichment, and `WithNotes` `release.*` allowlist; `mr.opened` summaries in Go and web; `"Report pull requests"` label and distinct hints (open/close/merge/reopen tracking, 1-5 requests/run; `Pull requests: read` on `github_repo` only) on `github_repo` and `gitlab_project` (updating `WatchFormPage.test.tsx` and `web/e2e/a11y.spec.ts`); fake upstream fixtures (`a`/`b`) and README/rule reference.
- **Covers**: AC5, AC6, AC7, AC8, AC9, AC10, AC11, AC12, AC13
- **Data model impact**: none (stored in `watch_states.state` JSONB).
- **DoD**: `make test`, `make coverage`, `make lint`, `pre-commit run --all-files` green; collector, fixture and worker tests cover AC6-AC13.

### Phase 3 - Fold item updates in digests, grouped polls and read-on-open
- Work: item key extraction and clause condensation table in `pkg/notify/digest.go` and `pkg/notify/message.go`; separate bullet and delivery counters under truncation (`maxItems` + byte/char caps); unified lead-event URL and `f`-flagged HMAC `/r` links in `pkg/notify/open.go` and multi-item read-on-open query in `pkg/route/inbox.go`; tests covering Telegram, Talk, email, grouped polls and `read_on_open`.
- **Covers**: AC14, AC15, AC16, AC17, AC18, AC19
- **Data model impact**: none.
- **DoD**: `make test`, `make coverage`, `make lint`, `pre-commit run --all-files` green; `pkg/notify` and `pkg/route` tests cover AC14-AC19.

### Phase 4 - Fold item updates in the inbox UI
- Work: `foldInboxItems` helper in `web/src/lib/inbox.ts` and `summarizeFoldedItem` in `web/src/lib/events.ts` (parity with Go digest condensation); `SelectTile` `mixed` state (`<Minus>` icon) in `web/src/components/Selection.tsx`; collapsible stack rows (`inbox-stack-<key>`, `@md:line-clamp-2`, sibling `min-h-6` `N updates` toggle in `@md/inbox:pr-12` header, hover bar `z-20`), compact indented child rows (`min-h-11`, visible >= 24 px checkbox, `size-7` hover actions), count-aware hover labels, `R row(s) (E events)` `SelectionBar` count, 500-ID chunked bulk actions, open-stack snapshot synced on `query.data` change (absorbing absent `id`s without clobbering `readWatch`) in `Unread`, row-keyed keyboard cursor with next-surviving-row fallback (`j`/`k`, `x`, `u`, `e`, `Enter`, `Escape`), bounded scrollable `"Updates (N)"` (`max-h-48`) at top of `DetailBody` with header `role="group"` stack actions and mobile dialog initial focus on `aria-current="true"`, and deep-link expansion in `web/src/pages/InboxPage.tsx`; vitest coverage in `inbox.test.ts`, `events.test.ts` and `InboxPage.test.tsx`; Playwright e2e spec verifying PR open+merge tracking + inbox folding + long/medium watch names (375/1024/1280 px panel open) + 10+ update 375x667 dialog + a11y + CSP.
- **Covers**: AC20, AC21, AC22, AC23, AC24, AC25
- **Data model impact**: none.
- **DoD**: `make test`, `make coverage`, `make lint`, `make e2e`, `pre-commit run --all-files` green; screenshots at 1280 px and 375 px verified.

## Data model impact (summary)

One migration (`00032_gitlab_project_kind.sql`): renames `gitlab_release` to `gitlab_project` in `rules.filter` (literal matches), `watches_kind_check`, and `watches.kind`. PR/MR tracking state (`tracked_prs`, `tracked_mrs`) lives inside `watch_states.state` JSONB, bounded at 500 unchanged entries per watch. No new tables or columns for folding or read-on-open.

## Open questions

- [ ] None.

## Decisions

- Rename `gitlab_release` to `gitlab_project` with no API alias, following spec 008's precedent for `github_repo`.
- Track only PRs and MRs opened after enabling the box (not pre-existing open PRs/MRs), matching "suivre celles qui sont ouvertes dans la duree, pas toutes les PR existantes". Baseline records `since` (max `updated_at`) and `floor_number` with an empty tracked set.
- Reuse `pr.state_changed` and `mr.state_changed` with the exact payload shape of `github_pr` and `gitlab_mr`, so existing rules, filters, summaries and folding work uniformly; use `<n>:<from>><to>` as `Subject` so two items changing state in one poll never collide on `dedup_key`.
- Cap tracked items at 500 unchanged entries per watch (evicting unchanged `merged` first, then unchanged `closed`, then unchanged open, lowest number first, while preserving current-run transitions for `Diff`) so `watch_states` stays bounded while open PRs stay tracked for months.
- Paginate `/pulls` and `/merge_requests` at `per_page=100` back to `Fetcher.LastOKAt` (`last_run_at - RunTimeout` on `ok`, else `watch_states.observed_at - RunTimeout`, capped at 5 pages) and keep `floor_number` fixed at baseline/eviction watermark so busy repositories do not miss openings or closes, including after `error`/`rate_limited` runs, and out-of-order late PRs stay eligible.
- Fold all numbered items (`pr.*`, `mr.*`, `issue.*`, `discussion.*`) of the same watch in both digests/grouped polls and the inbox UI.
- Fold the inbox client-side over loaded pages rather than changing `GET /api/v1/inbox` pagination, preserving cursor stability and MCP `list_inbox` compatibility.
- Use `leadEventID`'s upstream URL for both plain folded bullets and signed `f`-flagged `/r` links (`<leadEventID>f.<owner>.<tag>`), keeping links compact under Telegram's 4096-byte and Nextcloud Talk's 31000-char message caps with no extra lookup query.
- Keep digest bullets compact without repeating PR/MR titles (matching specs 012 and 017), while using the same condensed clause summary on collapsed inbox stack rows so inbox and digests read identically.

## Logged deviations

- Phase 2 `L1` (`test`): GitLab 5-page cap, malformed `X-Next-Page`, and cross-host `Link` via `githubTrackedPRs` not duplicated in `tracked_test.go` (pagination cap mirrors GitHub; `relLink` cross-host guard already covered in `pkg/collect/http_test.go`).
- Phase 2 `L2` (`exotic`): `githubTrackedPRs` reads `r.header.Get("Link")` (single header line), matching pre-existing `pkg/collect/oci.go:78` and `pkg/collect/schedules.go:363`.
- Phase 3 `L1` (`speculative`): `s.open` reads `e.payload` as a whole for both single and folded links (only runs on user clicks to `/r`, bounded by `MaxNotes`).
- Phase 3 `L2` (`test`): `TestReadOnOpenFoldedDeliveries` drives scheduled digests through `Deliverer`; grouped polls share `SendDigest` (`pkg/route/digest.go:382`) and are covered in `TestReadOnOpenFoldedDigest`.
- Phase 4 `L1` (`exotic`): `selectUpdate` receives an item from `effectiveStackItems` (with optimistic `patches` applied); if both a mutation and the follow-up `LIST_KEY` refetch fail simultaneously, `opened` retains the optimistic fields until the panel closes.
