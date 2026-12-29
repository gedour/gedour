import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, onTestFinished, vi } from "vitest";

import { mockApi } from "@/test/api";
import { renderApp } from "@/test/render";
import { lastCall, pending, problem, watch } from "@/test/watches";
import type { StateSnapshot, Watch, WatchEvent } from "@/types/api";

const event = (id: number, type: string, payload: Record<string, unknown>): WatchEvent => ({
  id,
  type,
  occurred_at: id % 2 ? "2026-11-03T10:00:00Z" : null,
  observed_at: "2026-11-03T10:05:00Z",
  payload,
});

const snapshot = (id: number, state: unknown): StateSnapshot => ({
  id,
  observed_at: "2026-11-03T10:05:00Z",
  state,
});

function routes(w: Watch, extra: Record<string, unknown> = {}) {
  return {
    [`/api/v1/watches/${w.id}`]: w,
    [`/api/v1/watches/${w.id}/events`]: { items: [] },
    [`/api/v1/watches/${w.id}/states`]: { items: [] },
    ...extra,
  };
}

describe("StatusCard", () => {
  it("shows a pending first run", async () => {
    mockApi(routes(watch()));
    renderApp("/watches/w1");
    const card = await screen.findByRole("region", { name: "Status" });
    expect(card).toHaveTextContent("Pending first run");
    expect(card).toHaveTextContent("Last runNever");
    expect(await screen.findByText("Waiting for the first run")).toBeInTheDocument();
  });

  it("shows an error with its expandable message and the failure count", async () => {
    const long =
      "GET https://api.github.com/repos/a/b/releases: HTTP 502: Bad gateway\nretry later";
    mockApi(
      routes(
        watch({
          last_status: "error",
          last_error: long,
          consecutive_failures: 3,
          last_run_at: "2026-11-03T10:00:00Z",
        }),
      ),
    );
    renderApp("/watches/w1");
    const card = await screen.findByRole("region", { name: "Status" });
    expect(card).toHaveTextContent("Error");
    expect(card).toHaveTextContent("3 failures in a row");
    const summary = within(card).getByText(/HTTP 502: Bad gateway$/);
    await userEvent.click(summary);
    expect(within(card).getByText(/retry later/)).toBeVisible();
    expect(screen.getByText("No changes yet")).toBeInTheDocument();
  });

  // 023-AC15: a failed run points to its credential's replacement, paused or not.
  it.each([
    ["failing", { last_status: "error", credential_id: "c 1" }, true],
    ["failing and paused", { last_status: "error", credential_id: "c 1", paused: true }, true],
    ["failing without a credential", { last_status: "error", credential_id: null }, false],
    ["rate limited", { last_status: "rate_limited", credential_id: "c 1" }, false],
  ] as const)("links a %s watch to its credential: %s", async (_name, over, linked) => {
    mockApi(
      routes(watch({ ...over, last_error: "HTTP 401: Bad credentials" }), {
        "/api/v1/credentials": { items: [] },
      }),
    );
    renderApp("/watches/w1");
    const card = await screen.findByRole("region", { name: "Status" });
    expect(card).toHaveTextContent("HTTP 401: Bad credentials");
    const link = within(card).queryByRole("link", { name: "Check or replace its credential" });
    if (linked) expect(link).toHaveAttribute("href", "/settings/credentials?replace=c%201");
    else expect(link).toBeNull();
  });

  it("labels a rate-limit message and a paused watch", async () => {
    mockApi(
      routes(
        watch({
          paused: true,
          last_status: "rate_limited",
          last_error: "rate limited by https://api.github.com until 2026-11-04T13:00:00Z",
        }),
      ),
    );
    renderApp("/watches/w1");
    const card = await screen.findByRole("region", { name: "Status" });
    expect(card).toHaveTextContent("Message");
    expect(card).toHaveTextContent("Next runPaused");
    const run = within(card).getByRole("button", { name: "Run now" });
    expect(run).toBeDisabled();
    expect(run).toHaveAttribute("title", "Resume the watch to run it");
  });

  // Run now: scheduling, then running until the watch's last run moves, then refreshed events.
  it("runs now and waits for the run", async () => {
    let calls = 0;
    let release: () => void = () => {};
    const done = new Promise<void>((r) => (release = r));
    const before = watch({ last_status: "ok", last_run_at: "2026-11-03T10:00:00Z" });
    const after = { ...before, last_run_at: "2026-11-04T10:00:00Z" };
    let events: WatchEvent[] = [];
    const fn = mockApi(
      routes(before, {
        "/api/v1/watches/w1": () => {
          calls++;
          return Response.json(calls > 2 ? after : before);
        },
        "/api/v1/watches/w1/run": async () => {
          await done;
          return Response.json(before, { status: 202 });
        },
        "/api/v1/watches/w1/events": () => Response.json({ items: events }),
      }),
    );
    renderApp("/watches/w1");
    const button = await screen.findByRole("button", { name: "Run now" });
    await userEvent.click(button);
    expect(await screen.findByRole("button", { name: "Scheduling…" })).toBeDisabled();
    events = [event(1, "release.published", { tag: "v9" })];
    release();
    expect(await screen.findByText("Run of Go releases scheduled")).toBeInTheDocument();
    expect(await screen.findByText("v9 published", {}, { timeout: 4000 })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Run now" })).toBeEnabled();
    expect(lastCall(fn, "/api/v1/watches/w1/run", "POST")).toBeDefined();
  });

  // A leased watch reads as running and is polled until its run lands, then the timeline refreshes.
  it("shows a run in flight and refreshes when it lands", async () => {
    let calls = 0;
    const busy = watch({ running: true, last_status: "ok", last_run_at: "2026-11-03T10:00:00Z" });
    const done = { ...busy, running: false, last_run_at: "2026-11-04T10:00:00Z" };
    mockApi(
      routes(busy, {
        "/api/v1/watches/w1": () => Response.json(++calls > 1 ? done : busy),
        "/api/v1/watches/w1/events": () =>
          Response.json({ items: calls > 1 ? [event(1, "tag.created", { tag: "2.0" })] : [] }),
      }),
    );
    renderApp("/watches/w1");
    const card = await screen.findByRole("region", { name: "Status" });
    expect(card).toHaveTextContent("Next runrunning now");
    expect(within(card).getByRole("button", { name: "Running…" })).toBeDisabled();
    expect(await screen.findByText("tag 2.0 created", {}, { timeout: 4000 })).toBeInTheDocument();
    expect(within(card).getByRole("button", { name: "Run now" })).toBeEnabled();
  });

  // The "waiting for the run" timer is replaced by a new run-now and cleared on unmount.
  it("clears its run timer", async () => {
    const set = vi.spyOn(globalThis, "setTimeout");
    const clear = vi.spyOn(globalThis, "clearTimeout");
    let calls = 0;
    const base = watch({ last_status: "ok", last_run_at: "2026-11-03T10:00:00Z" });
    mockApi(
      routes(base, {
        // Each refetch reports a newer run, so the button comes back at once.
        "/api/v1/watches/w1": () =>
          Response.json({ ...base, last_run_at: `2026-11-04T10:00:0${calls++}Z` }),
        "/api/v1/watches/w1/run": () => Response.json(base, { status: 202 }),
      }),
    );
    const view = renderApp("/watches/w1");
    const timers = () =>
      set.mock.calls.flatMap((c, i) => (c[1] === 90_000 ? [set.mock.results[i]?.value] : []));
    await userEvent.click(await screen.findByRole("button", { name: "Run now" }));
    await waitFor(() => expect(timers()).toHaveLength(1));
    await userEvent.click(await screen.findByRole("button", { name: "Run now" }));
    await waitFor(() => expect(timers()).toHaveLength(2));
    expect(clear).toHaveBeenCalledWith(timers()[0]);
    view.unmount();
    expect(clear).toHaveBeenCalledWith(timers()[1]);
  });

  it("reports a refused run", async () => {
    mockApi(
      routes(watch(), {
        "/api/v1/watches/w1/run": () => problem(409, "the watch is paused: resume it to run it"),
      }),
    );
    renderApp("/watches/w1");
    await userEvent.click(await screen.findByRole("button", { name: "Run now" }));
    expect(
      await screen.findByText(/Could not run the watch: the watch is paused/),
    ).toBeInTheDocument();
  });
});

describe("EventsTimeline", () => {
  it("lists events newest first with links and loads more", async () => {
    const fn = mockApi(
      routes(watch({ last_run_at: "2026-11-03T10:00:00Z" }), {
        "/api/v1/watches/w1/events": (url: URL) =>
          Response.json(
            url.searchParams.get("cursor")
              ? { items: [event(1, "tag.removed", { tag: "10" })] }
              : {
                  items: [
                    event(3, "release.published", {
                      tag: "v1.24.0",
                      url: "https://github.com/x/y/releases/tag/v1.24.0",
                    }),
                    event(2, "mr.state_changed", { iid: 12, from: "opened", to: "merged" }),
                  ],
                  next_cursor: "2",
                },
          ),
      }),
    );
    renderApp("/watches/w1");
    const list = await screen.findByRole("list", { name: "Events" });
    const items = within(list).getAllByRole("listitem");
    expect(items[0]).toHaveTextContent("Publishedv1.24.0 published");
    expect(items[1]).toHaveTextContent("MR !12 merged");
    expect(
      within(items[0] as HTMLElement).getByRole("link", {
        name: "Open v1.24.0 published upstream",
      }),
    ).toHaveAttribute("href", "https://github.com/x/y/releases/tag/v1.24.0");
    expect(within(items[0] as HTMLElement).getByRole("time")).toHaveAttribute(
      "dateTime",
      "2026-11-03T10:00:00Z",
    );
    expect(within(items[1] as HTMLElement).getByRole("time")).toHaveAttribute(
      "dateTime",
      "2026-11-03T10:05:00Z",
    );
    await userEvent.click(screen.getByRole("button", { name: "Load more" }));
    expect(await within(list).findByText("tag 10 removed")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Load more" })).not.toBeInTheDocument();
    expect(lastCall(fn, "/api/v1/watches/w1/events")?.url.searchParams.get("cursor")).toBe("2");
  });

  it("shows loading and error states", async () => {
    mockApi(routes(watch(), { "/api/v1/watches/w1/events": pending }));
    const first = renderApp("/watches/w1");
    expect(await screen.findByLabelText("Loading events")).toBeInTheDocument();
    first.unmount();

    mockApi(
      routes(watch(), { "/api/v1/watches/w1/events": () => new Response("", { status: 500 }) }),
    );
    renderApp("/watches/w1");
    expect(await screen.findByText("Events could not be loaded.")).toBeInTheDocument();
  });
});

async function openState() {
  await userEvent.click(await screen.findByRole("tab", { name: "State" }));
}

describe("StatePanel", () => {
  it("renders releases and the history", async () => {
    mockApi(
      routes(watch(), {
        "/api/v1/watches/w1/states": {
          items: [
            snapshot(2, {
              releases: [
                {
                  tag: "v2.0.0",
                  name: "Two",
                  prerelease: false,
                  draft: true,
                  published_at: null,
                  url: "",
                },
                {
                  tag: "v1.1.0-rc.1",
                  name: "RC",
                  prerelease: true,
                  draft: false,
                  published_at: "2026-11-01T00:00:00Z",
                  url: "https://github.com/x/y/releases/tag/v1.1.0-rc.1",
                },
              ],
            }),
            snapshot(1, { releases: null }),
          ],
        },
      }),
    );
    renderApp("/watches/w1");
    await openState();
    const table = await screen.findByRole("table");
    expect(table).toHaveTextContent("v2.0.0draft");
    expect(table).toHaveTextContent("v1.1.0-rc.1pre-release");
    expect(within(table).getByRole("link", { name: "v1.1.0-rc.1" })).toHaveAttribute(
      "target",
      "_blank",
    );
    const history = screen.getByRole("list", { name: "State history" });
    expect(within(history).getAllByRole("listitem")[0]).toHaveTextContent(
      "2 releases, latest v1.1.0-rc.1current",
    );
    expect(within(history).getAllByRole("listitem")[1]).toHaveTextContent("0 releases");
  });

  // 022-AC16: with releases off the state has no releases key: no view says the upstream has none.
  it("never says there are no releases when the box is off", async () => {
    mockApi(
      routes(watch({ config: { repo: "x/y", releases: false, new_issues: true } }), {
        "/api/v1/watches/w1/states": {
          items: [snapshot(2, { issues: [3, 2] }), snapshot(1, { issues: [2] })],
        },
      }),
    );
    renderApp("/watches/w1");
    await openState();
    const history = await screen.findByRole("list", { name: "State history" });
    expect(within(history).getAllByRole("listitem")[0]).toHaveTextContent("releases not watched");
    expect(screen.getByText("Releases are not watched.")).toBeInTheDocument();
    expect(document.body).not.toHaveTextContent(/no releases|0 releases/i);
  });

  // 022-AC16: just unchecked, the last state still lists releases: the current view and history row follow the
  // config, an older row keeps what its run saw.
  it("says releases are not watched before the next run", async () => {
    mockApi(
      routes(watch({ config: { repo: "x/y", releases: false, new_issues: true } }), {
        "/api/v1/watches/w1/states": {
          items: [snapshot(2, { releases: null, issues: [2] }), snapshot(1, { releases: null })],
        },
      }),
    );
    renderApp("/watches/w1");
    await openState();
    expect(await screen.findByText("Releases are not watched.")).toBeInTheDocument();
    expect(screen.queryByText("No releases upstream.")).not.toBeInTheDocument();
    const rows = within(screen.getByRole("list", { name: "State history" })).getAllByRole(
      "listitem",
    );
    expect(rows[0]).toHaveTextContent("releases not watchedcurrent");
    expect(rows[0]).not.toHaveTextContent("0 releases");
    expect(rows[1]).toHaveTextContent("0 releases");
  });

  // 022-AC16: checked again, no run yet: the last state has no releases key, which says nothing of now.
  it("says releases were not watched at the last successful run once checked again", async () => {
    mockApi(
      routes(watch({ config: { repo: "x/y", new_issues: true } }), {
        "/api/v1/watches/w1/states": { items: [snapshot(1, { issues: [2] })] },
      }),
    );
    renderApp("/watches/w1");
    await openState();
    expect(
      await screen.findByText("Releases were not watched at the last successful run."),
    ).toBeInTheDocument();
    expect(screen.queryByText("Releases are not watched.")).not.toBeInTheDocument();
    const rows = within(screen.getByRole("list", { name: "State history" })).getAllByRole(
      "listitem",
    );
    expect(rows[0]).toHaveTextContent("releases not watched at the last successful runcurrent");
  });

  // 024-AC4: gitlab_project applies releasesGap in both StateView and StateHistory.
  it("shows releases not watched on gitlab_project when releases is off", async () => {
    mockApi(
      routes(
        watch({
          kind: "gitlab_project",
          config: {
            project: "g/p",
            base_url: "https://gitlab.com",
            releases: false,
            new_mrs: true,
          },
        }),
        {
          "/api/v1/watches/w1/states": {
            items: [snapshot(2, { releases: null }), snapshot(1, { releases: null })],
          },
        },
      ),
    );
    renderApp("/watches/w1");
    await openState();
    expect(await screen.findByText("Releases are not watched.")).toBeInTheDocument();
    const rows = within(screen.getByRole("list", { name: "State history" })).getAllByRole(
      "listitem",
    );
    expect(rows[0]).toHaveTextContent("releases not watchedcurrent");
    expect(rows[1]).toHaveTextContent("0 releases");
  });

  it("renders a PR and an MR summary", async () => {
    mockApi(
      routes(watch({ kind: "github_pr" }), {
        "/api/v1/watches/w1/states": {
          items: [
            snapshot(1, {
              number: 12,
              state: "open",
              draft: true,
              title: "Fix it",
              review_decision: "changes_requested",
              ci: "failure",
              head_sha: "0123456789abcdef",
              url: "https://github.com/a/b/pull/12",
            }),
          ],
        },
      }),
    );
    const first = renderApp("/watches/w1");
    await openState();
    expect(await screen.findByRole("link", { name: "Fix it" })).toBeInTheDocument();
    const panel = screen.getByRole("tabpanel");
    expect(panel).toHaveTextContent("open (draft)");
    expect(panel).toHaveTextContent("changes requested");
    expect(panel).toHaveTextContent("0123456789ab");
    // 022-AC16: a PR state has no releases key; only a repository watch reads that as releases not watched.
    expect(panel).not.toHaveTextContent(/releases not watched/i);
    first.unmount();

    mockApi(
      routes(watch({ kind: "gitlab_mr" }), {
        "/api/v1/watches/w1/states": {
          items: [
            snapshot(1, {
              iid: 7,
              state: "merged",
              draft: false,
              title: "Ship",
              approvals: { approved: true, count: 2 },
              pipeline: "success",
              sha: "fedcba9876543210",
              url: "",
            }),
          ],
        },
      }),
    );
    renderApp("/watches/w1");
    await openState();
    const mr = await screen.findByRole("tabpanel");
    await waitFor(() => expect(mr).toHaveTextContent("approved · 2"));
    expect(mr).toHaveTextContent("!7Ship");
    expect(within(mr).queryByRole("link", { name: "Ship" })).not.toBeInTheDocument();
  });

  it("renders an issue summary", async () => {
    mockApi(
      routes(watch({ kind: "github_issue" }), {
        "/api/v1/watches/w1/states": {
          items: [
            snapshot(1, {
              number: 9400,
              state: "closed",
              state_reason: "not_planned",
              title: "Exits 0",
              labels: ["bug", "wontfix"],
              url: "https://github.com/cli/cli/issues/9400",
              comments: [],
            }),
          ],
        },
      }),
    );
    renderApp("/watches/w1");
    await openState();
    expect(await screen.findByRole("link", { name: "Exits 0" })).toBeInTheDocument();
    const panel = screen.getByRole("tabpanel");
    expect(panel).toHaveTextContent("#9400");
    expect(panel).toHaveTextContent("closed (not planned)");
    expect(panel).toHaveTextContent("bugwontfix");
  });

  // 019-AC11: each scheduled workflow with its state, staleness and last proof of life.
  it("renders the scheduled workflows of a repository", async () => {
    mockApi(
      routes(watch({ kind: "github_schedules" }), {
        "/api/v1/watches/w1/states": {
          items: [
            snapshot(1, {
              workflows: [
                {
                  name: "Mirror",
                  path: ".github/workflows/mirror.yml",
                  state: "disabled_inactivity",
                  url: "https://github.com/acme/widgets/blob/main/.github/workflows/mirror.yml",
                  last_alive_at: "2026-01-01T03:00:31Z",
                  stale: false,
                },
                {
                  name: "Nightly",
                  path: ".github/workflows/nightly.yml",
                  state: "active",
                  url: "javascript:alert(1)",
                  last_alive_at: null,
                  stale: true,
                  missed: 3,
                },
                // The collector stops counting at 1000.
                {
                  name: "Minutely",
                  path: ".github/workflows/minutely.yml",
                  state: "active",
                  url: "",
                  last_alive_at: null,
                  stale: true,
                  missed: 1000,
                },
                // A stale entry stored without its count still reads stale.
                {
                  name: "Weekly",
                  path: ".github/workflows/weekly.yml",
                  state: "active",
                  url: "",
                  last_alive_at: null,
                  stale: true,
                },
              ],
              unscheduled: {},
            }),
          ],
        },
      }),
    );
    renderApp("/watches/w1");
    await openState();
    expect(await screen.findByRole("link", { name: "Mirror" })).toHaveAttribute(
      "href",
      "https://github.com/acme/widgets/blob/main/.github/workflows/mirror.yml",
    );
    expect(screen.queryByRole("link", { name: "Nightly" })).not.toBeInTheDocument();
    const panel = screen.getByRole("tabpanel");
    expect(panel).toHaveTextContent("disabled inactivity");
    expect(panel).toHaveTextContent("stale, 3 missed");
    expect(screen.getByText(".github/workflows/minutely.yml").closest("tr")).toHaveTextContent(
      "stale, 1000+ missed",
    );
    expect(panel).toHaveTextContent(".github/workflows/nightly.yml");
    const weekly = screen.getByText(".github/workflows/weekly.yml").closest("tr");
    expect(weekly).toHaveTextContent("stale");
    expect(weekly).not.toHaveTextContent("missed");
  });

  // 019-AC13: the predicted cutoff, flagged once inside the warning window.
  it.each([
    ["active, in the window", "active", true, "soon"],
    ["active, before the window", "active", false, ""],
    ["no active workflow", "disabled_inactivity", true, null],
  ] as const)("shows the predicted cutoff: %s", async (_, state, soon, flag) => {
    // Pinned so the past/future wording and the relative date read the same clock.
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-11-03T10:05:00Z"));
    onTestFinished(() => {
      vi.useRealTimers();
    });
    // snapshot() observes at 2026-11-03T10:05:00Z.
    const disableAt = "2026-11-09T10:05:00Z";
    mockApi(
      routes(watch({ kind: "github_schedules" }), {
        "/api/v1/watches/w1/states": {
          items: [
            snapshot(1, {
              workflows: [
                {
                  name: "Nightly",
                  path: ".github/workflows/nightly.yml",
                  state,
                  url: "",
                  last_alive_at: null,
                  stale: false,
                },
              ],
              unscheduled: {},
              repo: "acme/widgets",
              private: false,
              last_activity_at: "2026-09-11T12:00:00Z",
              disable_at: disableAt,
              disable_soon: soon,
            }),
          ],
        },
      }),
    );
    renderApp("/watches/w1");
    await openState();
    await screen.findByText(".github/workflows/nightly.yml");
    if (flag === null) {
      expect(screen.queryByText(/GitHub turns these schedules off/)).not.toBeInTheDocument();
      return;
    }
    const line = screen.getByText(/GitHub turns these schedules off/);
    expect(line).toHaveTextContent(/without a new commit/i);
    expect(within(line).getByRole("time")).toHaveAttribute("datetime", disableAt);
    if (flag) expect(line).toHaveTextContent(/soon$/);
    else expect(line).not.toHaveTextContent("soon");
  });

  // A cutoff already behind now reads as past, not as a coming turn-off. Now, not the state's observed_at
  // (2026-11-03T10:05:00Z): a state observed before the cutoff, viewed after it, reads as past.
  it.each([
    ["three days before", "2026-10-31T10:05:00Z", "2026-11-03T10:05:00Z"],
    ["right when", "2026-11-03T10:05:00Z", "2026-11-03T10:05:00Z"],
    ["after the observed state", "2026-11-04T10:05:00Z", "2026-11-05T10:05:00Z"],
  ])("says the cutoff passed %s now", async (_, disableAt, now) => {
    // Pinned so the past/future wording and the relative date read the same clock.
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date(now));
    onTestFinished(() => {
      vi.useRealTimers();
    });
    mockApi(
      routes(watch({ kind: "github_schedules" }), {
        "/api/v1/watches/w1/states": {
          items: [
            snapshot(1, {
              workflows: [
                {
                  name: "Nightly",
                  path: ".github/workflows/nightly.yml",
                  state: "active",
                  url: "",
                  last_alive_at: null,
                  stale: false,
                },
              ],
              unscheduled: {},
              disable_at: disableAt,
              disable_soon: true,
            }),
          ],
        },
      }),
    );
    renderApp("/watches/w1");
    await openState();
    const line = await screen.findByText(/Past GitHub's 60-day cutoff/);
    expect(within(line).getByRole("time")).toHaveAttribute("datetime", disableAt);
    expect(screen.queryByText(/turns these schedules off/)).not.toBeInTheDocument();
    expect(line).not.toHaveTextContent("soon");
  });

  it("says when a repository has no scheduled workflow", async () => {
    mockApi(
      routes(watch({ kind: "github_schedules" }), {
        "/api/v1/watches/w1/states": { items: [snapshot(1, { workflows: null, unscheduled: {} })] },
      }),
    );
    renderApp("/watches/w1");
    await openState();
    expect(
      await screen.findByText("No scheduled workflow in this repository."),
    ).toBeInTheDocument();
  });

  it("renders a discussion summary with its category and answer", async () => {
    mockApi(
      routes(watch({ kind: "github_discussion" }), {
        "/api/v1/watches/w1/states": {
          items: [
            snapshot(1, {
              number: 9507,
              state: "closed",
              state_reason: "resolved",
              title: "Default repo?",
              category: "Q&A",
              labels: [],
              answer_url: "https://github.com/cli/cli/discussions/9507#discussioncomment-1",
              url: "https://github.com/cli/cli/discussions/9507",
              comments: [],
            }),
          ],
        },
      }),
    );
    renderApp("/watches/w1");
    await openState();
    expect(await screen.findByRole("link", { name: "Default repo?" })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "chosen" })).toHaveAttribute(
      "href",
      "https://github.com/cli/cli/discussions/9507#discussioncomment-1",
    );
    const panel = screen.getByRole("tabpanel");
    expect(panel).toHaveTextContent("closed (resolved)");
    expect(panel).toHaveTextContent("Q&A");
  });

  // An upstream answer URL that is not http(s) never becomes a link.
  it("renders a discussion answer with an odd scheme as text", async () => {
    mockApi(
      routes(watch({ kind: "github_discussion" }), {
        "/api/v1/watches/w1/states": {
          items: [
            snapshot(1, {
              number: 1,
              state: "open",
              state_reason: "",
              title: "T",
              category: "General",
              labels: null,
              answer_url: "javascript:alert(1)",
              url: "https://x/1",
              comments: [],
            }),
          ],
        },
      }),
    );
    renderApp("/watches/w1");
    await openState();
    expect(await screen.findByRole("link", { name: "T" })).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "chosen" })).not.toBeInTheDocument();
    expect(screen.getByRole("tabpanel")).toHaveTextContent("chosen");
  });

  // 001-AC12: the tag list is searchable and marks the highest semver.
  it("renders tags with search", async () => {
    const tags = Array.from({ length: 320 }, (_, i) => `1.${i}`);
    mockApi(
      routes(watch({ kind: "oci_tags" }), {
        "/api/v1/watches/w1/states": {
          items: [snapshot(1, { tags, count: 320, highest: "1.319" })],
        },
      }),
    );
    renderApp("/watches/w1");
    await openState();
    const list = await screen.findByRole("list", { name: "Tags" });
    expect(within(list).getAllByRole("listitem")).toHaveLength(300);
    expect(within(list).getAllByRole("listitem")[0]).toHaveTextContent("1.319");
    expect(screen.getByText("20 more; narrow the search to see them.")).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText("Search tags"), "1.31");
    expect(
      within(list)
        .getAllByRole("listitem")
        .map((li) => li.textContent),
    ).toEqual([
      "1.319",
      "1.318",
      "1.317",
      "1.316",
      "1.315",
      "1.314",
      "1.313",
      "1.312",
      "1.311",
      "1.310",
      "1.31",
    ]);
    await userEvent.type(screen.getByLabelText("Search tags"), "zzz");
    expect(screen.getByText("No tag matches “1.31zzz”.")).toBeInTheDocument();
  });

  it("shows empty, loading and error states", async () => {
    mockApi(routes(watch()));
    const a = renderApp("/watches/w1");
    await openState();
    expect(await screen.findByText("No state recorded yet")).toBeInTheDocument();
    a.unmount();

    mockApi(routes(watch(), { "/api/v1/watches/w1/states": pending }));
    const b = renderApp("/watches/w1");
    await openState();
    expect(await screen.findByLabelText("Loading state")).toBeInTheDocument();
    b.unmount();

    mockApi(
      routes(watch(), { "/api/v1/watches/w1/states": () => new Response("", { status: 500 }) }),
    );
    renderApp("/watches/w1");
    await openState();
    expect(await screen.findByText("The state could not be loaded.")).toBeInTheDocument();
  });
});

// 004-AC7: the timeline summarizes a release, it does not print its notes.
describe("WatchActivity with release notes", () => {
  it("keeps the notes off the timeline", async () => {
    const w = watch();
    mockApi({
      ...routes(w),
      [`/api/v1/watches/${w.id}/events`]: {
        items: [
          event(1, "release.published", { tag: "v1", body: "NOTES-TEXT", cves: ["CVE-2026-1"] }),
        ],
      },
    });
    renderApp(`/watches/${w.id}`);
    expect(await screen.findByText(/v1 published/)).toBeVisible();
    expect(screen.queryByText(/NOTES-TEXT/)).not.toBeInTheDocument();
    expect(screen.queryByText(/CVE-2026-1/)).not.toBeInTheDocument();
  });
});
