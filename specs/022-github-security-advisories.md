# 022 - GitHub security advisories and a releases box on repository watches

**Status**: in progress
**Requested by**: babs
**Date**: 2026-12-24

## Problem

Some projects announce a fix with a release whose notes only say "This is a security release". The CVE ids,
severity and fixed versions are published as GitHub Security Advisories (GHSA) on the repository, not in the
notes. On a `github_repo` watch, release notes are the only source of `payload.cves` (004), so it stays empty
and a rule on CVEs or severity never fires for these projects.

A `github_repo` watch also always reads releases. A watch kept for new issues or PRs still spends one request
per run on releases and emits release events nobody asked for.

## Solution

A `github_repo` watch gets a fourth opt-in box, "security advisories". Each advisory published on the
repository after the first run with the box checked produces one `advisory.published` event carrying the GHSA id, the CVE id,
the severity, the CVSS score, the summary, the description and the fixed versions. An advisory published
without a CVE id that gets one later, while still in the window the watch reads, produces one
`advisory.cve_assigned` event. A rule can then read `event.payload.severity in ["critical", "high"]` or
`"CVE-2026-1234" in event.payload.cves`, the same field release events use.

Releases become a box too, "releases", checked by default. Unchecked, the watch makes no releases request and
emits no release events.

## Architecture

Question asked with this spec: merge every GitHub kind into one multi-factor `github` kind, or enrich
`github_repo`. Chosen by babs: A.

| Option | What it costs | What it buys |
|---|---|---|
| **A. Boxes on `github_repo`** (chosen) | One config field, one list call, one state list, two event types. The pattern of `new_issues` (008) and `new_discussions` (011). No migration. | Repository-level signals stay in one watch. |
| B. New `github_advisories` kind | Migration (kind CHECK), enums in API, rules, scripts, MCP, OpenAPI, web picker and form. | Its own schedule and a working ETag 304 (one list). A failing advisories call does not hold back release events. |
| C. One `github` kind for all five | Rename migration over rows and rule filter literals (008 precedent), broken API, MCP and script clients, every fixture and e2e spec. A `target` field (`repo`, `pr`, `issue`, `discussion`, `schedules`) in the config then carries what `kind` carries today. | Nothing a user can see. |

Why C is rejected:

- No field is common to all five states (`ReleaseState`, `PRState`, `IssueState`, `DiscussionState`,
  `SchedulesState`). One kind still needs a discriminator, so `kind` only moves into the config.
- Lifecycles differ. Single-item watches follow one PR, issue or discussion that ends. `github_schedules` is a
  `Deadman` kind and reports on its first run (019), the others baseline (001-AC8).
- Trust differs. `github_schedules` `auto_enable` writes upstream and binds repository and credential against
  API keys (019-AC16). Folding it into a box would put that guard on a field of a shared config.
- A filter `watch.kind == "github_pr"` reads cleanly today. After C it becomes
  `watch.kind == "github" && watch.config.target == "pr"`, and the 008 literal rewrite cannot produce that.

Why A over B: an advisory is one more "new item on a repository" list, with the same baseline, window and
due-now rules as issues and discussions. B buys a 304 and a separate schedule for a list that changes a few
times a year, and costs a sixth GitHub kind. If an advisories failure holding back release events becomes a
real problem, B stays open as a later spec. `github_schedules` stays a kind for the reasons under C.

## Scope

### Security advisories box

- `github_repo` config: `advisories`, boolean, default `false`, `omitempty` like `new_issues`.
- With the box checked, one extra call per run:
  `GET /repos/{repo}/security-advisories?state=published&sort=published&direction=desc&per_page=50`.
  It works without a token on public repositories (checked on github.com with this exact URL). Box off: no
  extra call.
- With the box checked, every list of the run is read unconditionally, the releases list included, as with
  the other boxes: a releases 304 would otherwise end the run before the advisories list.
- An entry is kept only when its `state` is exactly `published`, it has a non-empty `ghsa_id` and a
  `published_at`. Any other entry (`draft`, `triage`, `closed`, a missing or unknown `state`) produces no event
  and is not stored. The `state` query asks GitHub for published entries, and the collector checks again: a
  maintainer's token also sees embargoed advisories, and a leak cannot be taken back.
- A kept entry with `withdrawn_at` set is stored but never fires `advisory.published` or
  `advisory.cve_assigned`.
- `cve_id` counts only when the whole value matches 004's id form (`CVE-[0-9]{4}-[0-9]+`, case-insensitive) and
  is at most 32 bytes. It is then uppercased. Any other value reads as empty everywhere: payload, state and
  `advisory.cve_assigned`.
- Event `advisory.published`, subject the GHSA id, `occurred_at` its `published_at`. Payload:
  - `ghsa_id`, `cve_id` (empty string when none), `summary`, `url` (GitHub's `html_url`), `published_at`.
  - `severity`: `critical`, `high`, `medium`, `low` (matched without case, stored lowercase), or empty for
    any other value.
  - `cvss_score` and `cvss_vector`: CVSS v4 when it is set, else v3. A version is set when its `score` is
    non-null and between 0 and 10, and its `vector_string` non-empty. Score `0` and vector empty when neither is set. The legacy
    top-level `cvss` field is not read.
  - `cwes`: CWE ids (`CWE-400`, from `cwes[].cwe_id`), in GitHub's order.
  - `vulnerabilities`: one entry per upstream `vulnerabilities[]` row, in GitHub's order: `package`
    (`package.name`), `ecosystem` (`package.ecosystem`), `vulnerable` (`vulnerable_version_range`), `patched` (`patched_versions`,
    the upstream string).
  - `body` and `cves` as in 004: `body` is the description, cut to 64 KiB through `parseNotes`; `cves` holds
    `cve_id` first when set, then the ids `parseNotes` finds in the description, deduplicated, 200 at most
    with `cve_id` counted. `cves` is empty only when neither source holds an id.
  - Lists are `[]` when empty, never null; null strings read as `""`.
  - Bounds: every string other than `body` is cut to 4 KiB on a UTF-8 boundary, `cwes` and `vulnerabilities`
    to their first 200 entries.
- Event `advisory.cve_assigned`, subject the GHSA id, no `occurred_at` (filters read its observed time): a
  stored advisory whose `cve_id` was empty and is now set. Payload: the `advisory.published` payload, read from
  this run's list. A replaced or removed CVE id updates the state and emits nothing.
- The repository state stores the kept advisories as `advisories`: GHSA id, `published_at` and `cve_id`,
  ordered by `published_at` newest first, then by GHSA id. With the box on and no kept entry, the state stores
  `advisories: []`.
- Baseline: the last stored state has no `advisories` key (the box was off at that run, or the watch was stored
  before this spec). The run then stores the list and emits nothing, as for `issues` (008).
- An empty stored list is a list, with no floor: the first advisory published after it fires.
- An advisory is new when its id is not stored and its `published_at` is not before the oldest stored one.
  An older advisory that slides back into the window after a deletion emits nothing.
- An advisory new in this run that already has its CVE id fires `advisory.published` only.
- Advisory events of one run go oldest first (stored order reversed), after the release, issue, PR and
  discussion events of the run.
- A late CVE id is seen only while the advisory stays among the 50 newest published: past that window, the
  assignment goes unreported.
- The description and the other payload fields stay out of `watch_states`; the run builds the events from
  its own list, as for `issue.opened`. An edit of the summary, severity or description alone changes no
  state.
- A failing advisories call fails the run like a failing issues call (008-AC8): no partial state, no events.
- Checking the box makes the watch due now, like `new_issues`. Toggling it is no retarget.
- Filters: `cvss_score` reads `0` on every event that does not carry it, like `cves` and `body` (004-AC4), so
  `event.payload.cvss_score >= 9` evaluates without error on release and issue events. The rule reference
  says that `cvss_score == 0` also matches those events, and that a filter on `vulnerabilities` or `cwes`
  checks `event.type` first.
- UI:
  - The `github_repo` form shows the box with its own hint, "Each run then reads the advisories too: 1 more
    request, GitHub allows 60 an hour without a token." (a distinct text, so the form does not merge it with
    the issues and PRs hint).
  - With the box on, the target summary is the bare repository name, like the other boxes.
  - The inbox panel shows `summary`, `severity`, `cve_id`, `cvss_score` and `cvss_vector` (both hidden when
    the vector is empty) and `cwes` (comma-separated, hidden when empty) as rows, `vulnerabilities` as one
    readable line per entry (never raw JSON), and `body` collapsed under the label "Description". Fields not
    named here keep the generic rows.
- Event summaries (`pkg/notify/message.go`, `web/src/lib/events.ts`), shown by channels and the UI:
  - `advisory.published`: "Advisory GHSA-xxxx-xxxx-xxxx (CVE-2026-1234, high)", with an empty CVE id or
    severity left out of the parentheses and the parentheses dropped when both are empty. UI badge "Advisory",
    tone `bad`.
  - `advisory.cve_assigned`: "CVE-2026-1234 assigned to advisory GHSA-xxxx-xxxx-xxxx". UI badge "CVE
    assigned", tone `bad`.
- Message detail (channels only; the UI has no detail line and shows the panel rows instead), one line:
  - `advisory.published`: `<advisory summary>. Fixed in 1.2.3, 1.3.4`, listing the distinct non-empty
    `patched` values in order, 5 at most then "and N more". "Fixed in" is omitted when there are none, and the
    leading `<advisory summary>. ` when the summary is empty.
  - `advisory.cve_assigned`: the advisory summary.

### Releases box

- `github_repo` config: `releases`, boolean, default `true`. Stored only when `false`.
- Unchecked: no releases request, no `release.published` or `release.promoted`, and the state has no
  `releases` key. Checked: as today, and the state keeps today's bytes (`"releases":null` when the repository
  has no release).
- Baseline: the last stored state has no `releases` key. Checking the box back then emits nothing for
  releases already out. A stored `"releases":null` or `"releases":[]` is an empty list: the repository's first
  release fires, as today, on `github_repo` and `gitlab_release` alike.
- The API refuses a `github_repo` config with `releases` off and `new_issues`, `new_prs`, `new_discussions` and
  `advisories` all off (400, field error): the watch would watch nothing. `include_prereleases` is no signal
  box, and unchecking `releases` keeps its value.
- Checking `releases` (stored `false` to absent) makes the watch due now, like `new_issues`. Toggling it is no
  retarget.
- With `releases` off, every list is read unconditionally (no 304 shortcut), as with a box on today.
- UI:
  - The box leads the `github_repo` boxes, after the repository field. It is checked on a new watch, after a pasted URL, and when editing a
    watch stored without the key; saving that edit leaves `releases` absent. Its hint: "Unchecked, each run
    makes 1 request less".
  - With releases off, the target summary is the bare repository name, and the activity tab, state view and
    current history row never say the upstream has no releases. Older history rows recorded with the box on
    keep their text: they report what that run observed. With the box checked again and no successful run
    yet, the views say releases were not watched at the last successful run, not that they are not watched.
- Rollback: an image from before this spec ignores `releases: false` and reads the absent key as an empty
  list, so its first run on such a watch fires `release.published` for up to 50 old releases. The README
  "Upgrading" section says so: before going back, check "releases" again on those watches and let one run
  succeed.

### Both boxes

- Both are part of the config like the 008 boxes: the owner toggles them from the UI or with a `manage` key
  when the target stays (016-AC8). A `manage` key can check the advisories box on a watch that holds a
  maintainer token; the `published` check above is then the only embargo guard.
- Fake upstream fixtures a/b for the advisories list, holding in each a `draft`, a `closed` and a no-`state`
  entry, one advisory that gets its CVE id in b, one new published advisory in b, and one advisory with several
  `vulnerabilities` rows; README (fine-grained token permission for private repositories: "Repository security
  advisories: read", from GitHub's documentation, not checked on a private repository) and rule reference.

## Out of scope

- Other edits after publication: severity or score change, summary or description edit, withdrawal after
  the advisory was reported. Each needs fields the state does not store; a later spec if asked.
- Events for a replaced or removed CVE id: the state tracks the change, but no event reports it (see
  Decisions).
- Adding advisory CVEs to `release.published` events. Advisories are often published after the release run,
  and matching `patched` versions to tags is a guess. A rule on both event types covers it.
- The global advisory database (`GET /advisories`) and Dependabot alerts.
- Draft, triage and closed advisories.
- Merging GitHub kinds (see Architecture).
- A releases box on `gitlab_release`.
- GitHub Enterprise Server: the endpoint was checked on github.com only.
- GitLab security advisories.

## Acceptance criteria

- [ ] **AC1** A `github_repo` watch with `releases` on and `advisories` off makes exactly the requests it made
  before this spec, and its events and stored state do not change.
- [ ] **AC2** With `advisories` on, an advisory published between two runs produces one `advisory.published`
  with the payload above and `occurred_at` its `published_at`, also when the releases list is unchanged and
  would answer 304 to a conditional request; a second unchanged run emits nothing.
- [ ] **AC3** A run whose last stored state has no `advisories` key (box just checked after a run with it off,
  or a state stored before this spec) emits no `advisory.published`; checking the box makes the watch due now.
  A box unchecked then checked again with no successful run in between keeps the stored list, and an advisory
  published meanwhile fires. With the box on, a repository with no published advisory stores
  `advisories: []`, and its first advisory published after that fires.
- [ ] **AC4** An entry whose `state` is not exactly `published` (`draft`, `triage`, `closed`, missing), or that
  has no `ghsa_id` or no `published_at`, produces no event and is not stored, on the first run and on later
  runs. A kept entry with `withdrawn_at` set is stored and fires nothing.
- [ ] **AC5** An advisory that reappears in the window with a `published_at` older than the oldest stored
  emits nothing. Two advisories with the same `published_at`, returned in either order, store the same state.
- [ ] **AC6** A failing advisories call fails the run with no partial state and no events, release events of
  the same run included.
- [ ] **AC7** `cvss_score` and `cvss_vector` read v4 when its score is non-null and within 0 to 10 and its vector
  non-empty, else v3 under the same test, else `0` and `""`; a version with a null or out-of-range score, or a
  `0.0` score and a null vector, is not set. An unknown or mixed-case severity reads as empty or lowercase.
- [ ] **AC8** `payload.cves` holds `cve_id` first, then the other ids of the description, deduplicated, 200 at
  most with `cve_id` counted; an advisory with no `cve_id` whose description cites a CVE lists that id; one with
  neither has `cve_id: ""` and `cves: []`. A lower-case `cve_id` is uppercased, an invalid or over-32-byte one
  reads as empty. `body` is cut to 64 KiB as in 004-AC2. `cwes` and `vulnerabilities` are `[]` when upstream
  sends null or nothing; strings over 4 KiB and lists over 200 entries are cut.
- [ ] **AC9** The filters `event.payload.severity == "critical"`, `"CVE-2026-1234" in event.payload.cves` and
  `event.payload.cvss_score >= 9` are accepted by the rule API and route a matching fixture advisory; the filter
  `event.payload.cvss_score >= 9 || "CVE-2026-1234" in event.payload.cves` routes a release event whose notes
  cite that CVE, without a `rule_eval_failed` log.
- [ ] **AC10** Release events of the same run keep the `body` and `cves` of their notes: the advisory
  payload does not leak into them, and theirs does not overwrite the advisory's.
- [ ] **AC11** A stored advisory with no CVE id that has one in the next run produces one
  `advisory.cve_assigned` without `occurred_at` and with `cves` starting with the new id; the run after emits
  nothing. A replaced or removed CVE id emits nothing. An advisory new in the run with its CVE id produces
  `advisory.published` only; an edit of the summary or severity alone emits nothing.
- [ ] **AC12** Telegram, email, Talk and the UI show the summaries above for both events, an empty CVE id or
  severity left out, with the UI badges and tones above. Telegram, email and Talk show the details above:
  distinct patched versions, 5 at most then "and N more", "Fixed in" omitted when none.
- [ ] **AC13** With `releases` on (default) and the other boxes as before, a watch makes the requests it made
  before this spec, its stored state keeps today's bytes, and its stored config does not change when saved
  unchanged. A `gitlab_release` state keeps today's bytes too, `"releases":null` included.
- [ ] **AC14** With `releases` off, the run makes no releases request, emits no release events and stores no
  `releases` key; the API refuses `releases` off with the four other boxes off, with a field error and a 400,
  and keeps `include_prereleases` when `releases` is unchecked.
- [ ] **AC15** Checking `releases` back makes the watch due now; when the last stored state has no `releases`
  key, that run emits no `release.published` for releases already out, and a release published after it fires. A state stored as
  `"releases":null` before this spec fires `release.published` for the repository's first release, on
  `github_repo` and `gitlab_release`.
- [ ] **AC16** The form shows the releases box checked on a new watch, after a pasted URL and when editing a
  watch stored without the key (saving leaves the key absent), and the advisories box, each with its fixed
  hint. With releases off or advisories on, the target summary is the bare repository name, and with releases
  off neither the state view nor the current history row says the upstream has no releases (older rows keep
  their text); checked again with no successful run yet, both say releases were not watched at the last
  successful run. The inbox panel shows the advisory rows, `summary` included
  (CVSS rows hidden when unscored), and a readable `vulnerabilities` list. a11y, 375 px and CSP e2e checks
  pass on the `github_repo` form and the panel.

## Phases

### Phase 1 - Security advisories box
- Work: config field and validation, list call (unconditional reads), normalization (published allowlist,
  `cve_id` check, CVSS v4 then v3, CVE merge, bounds), state list and order, diff (`advisory.published`,
  `advisory.cve_assigned`) and run events, `WithNotes` skips advisory events, `cvss_score` filter default,
  summaries, form box and hint, target summary, inbox panel rows, fixtures a/b, `make openapi`, README, rule
  reference.
- **Covers**: AC1, AC2, AC3, AC4, AC5, AC6, AC7, AC8, AC9, AC10, AC11, AC12, AC16 (advisories box and panel)
- **Data model impact**: none (config and state are JSON).
- **DoD**: `make coverage` and `make lint` green; `make e2e` green with a rule on
  `event.payload.severity` routing a fixture `advisory.published` to the inbox.

### Phase 2 - Releases box
- Work: config field (stored only when off), "nothing to watch" validation, skip the releases call, absent
  key as baseline in the diff (`null` and `[]` stay empty lists), due now on check, form box default and hint,
  target summary and state views with releases off, fixtures, `make openapi`, README (with the rollback
  note).
- **Covers**: AC13, AC14, AC15, AC16 (releases box and views)
- **Data model impact**: none (config and state are JSON).
- **DoD**: `make coverage`, `make lint` and `make e2e` green; an e2e `github_repo` watch with releases off
  and `new_issues` on shows `issue.opened` and no release event from fixtures a/b.

## Data model impact (summary)

None. Repository states with the advisories box on grow by up to 50 entries (GHSA id, date, CVE id). Each
advisory event payload holds up to about 64 KiB of description plus bounded metadata. States with releases off
hold no `releases` key.

## Open questions

- [ ] None.

## Decisions

- Option A over B and C, chosen by babs.
- Edits after publication out of scope except a CVE id assigned later, chosen by babs: it is the edit that
  changes what a rule on `payload.cves` sees. Only empty to set fires; a replaced or removed id is rare and
  would need its own wording.
- Releases box in this spec, chosen by babs.
- Window of 50, sorted by publication date. In a 50-advisory sample of a large public repository, batches
  reached 17 on one day, and the 50 spanned about five months. Past 50 published between two runs, the oldest
  go unreported (same ceiling as issues), and a late CVE id is seen for about that long.
- `published_at` floor rather than an id floor: GHSA ids carry no order. Ties are broken by GHSA id so the
  state hash stays stable.
- An allowlist on `state` in the collector, on top of the query: the query alone trusts GitHub to honour it,
  and a denylist would let `closed` or an unknown state through.
- `body` and `cves` reuse 004's names and limits, so one rule on `event.payload.cves` covers releases and
  advisories.
- `cvss_score` gets a filter default of `0`, like `cves` and `body`: the same watch emits release and issue
  events, and a bare `cvss_score >= 9` would fail on each of them. The lists stay without a default; the rule
  reference asks for an `event.type` check first.
- CVSS v4 then v3 only: in a 50-advisory sample of a large public repository, the legacy `cvss` field was set
  only when v3 was, with the same value.
- Description cut at 64 KiB through `parseNotes`, the 004 function, rather than a new cap. Other strings and
  lists get the filter's own bounds (4 KiB, 200 entries) at collection, so stored payloads stay bounded too.
- The advisory summary goes in the message detail, not its summary line: the summary line is the email subject,
  and free text such as release names already goes in the detail. The detail is one line (`oneLine`), hence the
  `. ` separator.
- No rollback marker for `releases: false`: an old image cannot read one, and the README note covers the rare
  downgrade.
- `advisory.cve_assigned` has no `occurred_at`: `published_at` would date it weeks back, and filters on recent
  events would drop it.
- The advisories box needs no credential: published advisories of a public repository are public. A credential
  on the watch is used as for the other boxes.
- Box authz follows 016-AC8 (a `manage` key toggles a box when the target stays), not a session-only rule:
  008's session-only rule was amended by 016.
- `releases` is stored only when off, not as `releases: true` on every config: writing it into existing configs
  would count an unchanged save as a config change, dropping the cached ETags and rewriting the stored config.
- The releases baseline keys on an absent key, not on null: today's states store `"releases":null` for a
  repository without releases, and reading that as a baseline would swallow its first release.

## Logged deviations

- AC1 and AC13 overlap (releases on, advisories off: same requests and state), `style`: they map to different
  phases and each guards its own box.
- Phase 1 code council, logged:
  - 4 KiB cut sites other than `summary` and `package` have no test of their own, `test`: one cut function
    serves all of them.
  - No test asserts that an edit of the summary or severity alone emits nothing, `test`: it holds because the
    state stores three fields only.
  - A GHSA id carrying NUL is stored stripped but keyed unstripped, so it never fires, `exotic`: only a
    non-GitHub `api_url` sends one.
  - The inbox panel's advisory row keys are listed twice (set and ordered list), `style`.
  - Duplicate GHSA ids in one answer keep two list entries and one event, `exotic`: only a hostile upstream
    sends that, against its own watch.
  - The issues, discussions and releases lists decode without the advisories list's bounds, `pre-existing`.
  - `HTTPError` puts the first bytes of an error answer in `last_error` for every collector, `pre-existing`.
- Phase 2 code council, logged:
  - `targetSummary` does not read `releases === false` itself, `speculative`: the API refuses a config with
    nothing to watch, so another box is always on and the summary is already the bare repository name.
  - `rule-live-test.spec.ts` fails intermittently on 429 from the shared 10 s rule-test window,
    `pre-existing`: it failed 2 of 3 runs on the base commit with the same runner.
