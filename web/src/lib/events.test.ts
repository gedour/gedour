import { describe, expect, it } from "vitest";

import { foldableItemKey, summarizeEvent, summarizeFoldedItem } from "@/lib/events";
import type { WatchEvent } from "@/types/api";

const ev = (type: string, payload: Record<string, unknown>): WatchEvent => ({
  id: 1,
  type,
  occurred_at: null,
  observed_at: "2026-11-04T00:00:00Z",
  payload,
});

const pr = { number: 12, title: "t", url: "https://github.com/a/b/pull/12" };
const wf = {
  workflow: "Mirror",
  path: ".github/workflows/nightly.yml",
  url: "https://github.com/o/r/blob/main/.github/workflows/nightly.yml",
};
const mr = { iid: 7, title: "t", url: "https://gitlab.com/a/b/-/merge_requests/7" };

describe("summarizeEvent", () => {
  it.each([
    [
      ev("release.published", { tag: "v1.24.0", url: "https://x/r" }),
      "Published",
      "v1.24.0 published",
      "release",
    ],
    [
      ev("release.published", { tag: "v2.0.0-rc.1", prerelease: true }),
      "Published",
      "v2.0.0-rc.1 published (pre-release)",
      "release",
    ],
    [
      ev("release.promoted", { tag: "v2.0.0" }),
      "Promoted",
      "v2.0.0 promoted to release",
      "release",
    ],
    [
      ev("pr.state_changed", { ...pr, from: "open", to: "merged" }),
      "State",
      "PR #12 merged",
      "good",
    ],
    [
      ev("pr.state_changed", { ...pr, from: "open", to: "closed" }),
      "State",
      "PR #12 closed",
      "bad",
    ],
    [
      ev("pr.state_changed", { ...pr, from: "closed", to: "open" }),
      "State",
      "PR #12 reopened",
      "change",
    ],
    [ev("pr.state_changed", { ...pr, from: "", to: "open" }), "State", "PR #12 opened", "change"],
    [
      ev("pr.draft_changed", { ...pr, from: true, to: false }),
      "Draft",
      "PR #12 marked ready for review",
      "change",
    ],
    [
      ev("pr.draft_changed", { ...pr, from: false, to: true }),
      "Draft",
      "PR #12 converted to draft",
      "change",
    ],
    [
      ev("pr.review_changed", { ...pr, from: "none", to: "changes_requested" }),
      "Review",
      "PR #12 review: changes requested",
      "bad",
    ],
    [
      ev("pr.review_changed", { ...pr, from: "none", to: "odd" }),
      "Review",
      "PR #12 review: odd",
      "change",
    ],
    [
      ev("pr.ci_changed", { ...pr, from: "pending", to: "success" }),
      "CI",
      "PR #12 CI passing",
      "good",
    ],
    [
      ev("pr.ci_changed", { ...pr, from: "pending", to: "weird" }),
      "CI",
      "PR #12 CI weird",
      "change",
    ],
    [
      ev("pr.commented", { ...pr, author: "bob", excerpt: "Looks good." }),
      "Comment",
      "PR #12 commented by bob",
      "change",
    ],
    // 008-AC12: the two new-item events, mirrored in pkg/notify/message.go.
    [
      ev("issue.opened", { ...pr, author: "alice", labels: ["bug"] }),
      "New issue",
      "Issue #12 opened by alice",
      "change",
    ],
    // 008-AC12: the github_issue events, mirrored in pkg/notify/message.go.
    [
      ev("issue.state_changed", { ...pr, from: "open", to: "closed", state_reason: "not_planned" }),
      "State",
      "Issue #12 closed (not planned)",
      "bad",
    ],
    [
      ev("issue.state_changed", { ...pr, from: "open", to: "closed", state_reason: "completed" }),
      "State",
      "Issue #12 closed (completed)",
      "good",
    ],
    [
      ev("issue.state_changed", { ...pr, from: "open", to: "closed", state_reason: "" }),
      "State",
      "Issue #12 closed",
      "bad",
    ],
    [
      ev("issue.state_changed", { ...pr, from: "closed", to: "closed", state_reason: "duplicate" }),
      "State",
      "Issue #12 closed (duplicate)",
      "bad",
    ],
    [
      ev("issue.state_changed", { ...pr, from: "closed", to: "closed", state_reason: "completed" }),
      "State",
      "Issue #12 closed (completed)",
      "good",
    ],
    // A server keeping the old reason on reopen: still a reopen, not a happy close.
    [
      ev("issue.state_changed", { ...pr, from: "closed", to: "open", state_reason: "completed" }),
      "State",
      "Issue #12 reopened",
      "change",
    ],
    [
      ev("issue.state_changed", { ...pr, from: "closed", to: "open", state_reason: "reopened" }),
      "State",
      "Issue #12 reopened",
      "change",
    ],
    [
      ev("issue.labels_changed", { ...pr, from: ["bug"], to: ["bug", "triage"] }),
      "Labels",
      "Issue #12 labels: bug, triage",
      "change",
    ],
    [
      ev("issue.labels_changed", { ...pr, from: ["bug"], to: [] }),
      "Labels",
      "Issue #12 labels: none",
      "change",
    ],
    [
      ev("issue.commented", { ...pr, author: "alice", excerpt: "Same here." }),
      "Comment",
      "Issue #12 commented by alice",
      "change",
    ],
    [
      ev("pr.opened", { ...pr, author: "alice", labels: [] }),
      "New PR",
      "PR #12 opened by alice",
      "change",
    ],
    // 024-AC13: mr.opened mirrors pkg/notify/message.go.
    [
      ev("mr.opened", { ...mr, iid: 12, author: "alice", labels: [] }),
      "New MR",
      "MR !12 opened by alice",
      "change",
    ],
    // 022-AC12: advisory summaries, mirrored in pkg/notify/message.go; empty CVE id or severity left out.
    [
      ev("advisory.published", { ghsa_id: "GHSA-a", cve_id: "CVE-2026-1234", severity: "high" }),
      "Advisory",
      "Advisory GHSA-a (CVE-2026-1234, high)",
      "bad",
    ],
    [
      ev("advisory.published", { ghsa_id: "GHSA-a", cve_id: "", severity: "critical" }),
      "Advisory",
      "Advisory GHSA-a (critical)",
      "bad",
    ],
    [
      ev("advisory.published", { ghsa_id: "GHSA-a", cve_id: "CVE-2026-1", severity: "" }),
      "Advisory",
      "Advisory GHSA-a (CVE-2026-1)",
      "bad",
    ],
    [
      ev("advisory.published", { ghsa_id: "GHSA-a", cve_id: "", severity: "" }),
      "Advisory",
      "Advisory GHSA-a",
      "bad",
    ],
    [
      ev("advisory.cve_assigned", { ghsa_id: "GHSA-a", cve_id: "CVE-2026-1234", severity: "high" }),
      "CVE assigned",
      "CVE-2026-1234 assigned to advisory GHSA-a",
      "bad",
    ],
    // 011-AC16: discussion.opened, mirrored in pkg/notify/message.go.
    [
      ev("discussion.opened", { ...pr, author: "alice", category: "Ideas", labels: [] }),
      "New discussion",
      "Discussion #12 opened by alice",
      "change",
    ],
    // 011-AC16: the github_discussion events, mirrored in pkg/notify/message.go.
    [
      ev("discussion.state_changed", {
        ...pr,
        from: "open",
        to: "closed",
        state_reason: "resolved",
      }),
      "State",
      "Discussion #12 closed (resolved)",
      "good",
    ],
    [
      ev("discussion.state_changed", {
        ...pr,
        from: "closed",
        to: "closed",
        state_reason: "outdated",
      }),
      "State",
      "Discussion #12 closed (outdated)",
      "bad",
    ],
    [
      ev("discussion.state_changed", {
        ...pr,
        from: "closed",
        to: "open",
        state_reason: "reopened",
      }),
      "State",
      "Discussion #12 reopened",
      "change",
    ],
    [
      ev("discussion.answer_changed", { ...pr, from: "", to: "https://x/1", chosen_by: "bob" }),
      "Answer",
      "Answer chosen on discussion #12",
      "good",
    ],
    [
      ev("discussion.answer_changed", { ...pr, from: "https://x/1", to: "", chosen_by: "" }),
      "Answer",
      "Answer removed on discussion #12",
      "change",
    ],
    [
      ev("discussion.labels_changed", { ...pr, from: [], to: ["question"] }),
      "Labels",
      "Discussion #12 labels: question",
      "change",
    ],
    [
      ev("discussion.commented", { ...pr, author: "alice", excerpt: "Try this." }),
      "Comment",
      "Discussion #12 commented by alice",
      "change",
    ],
    [
      ev("discussion.commented", {
        ...pr,
        author: "bob",
        excerpt: "Thanks!",
        reply_to: "https://x/1",
      }),
      "Comment",
      "Discussion #12 reply by bob",
      "change",
    ],
    // 011-AC16: the reacted events, rises in GitHub's order, mirrored in pkg/notify/message.go.
    [
      ev("issue.reacted", { ...pr, target: "item", added: { heart: 2 } }),
      "Reactions",
      "+2 ❤️ on issue #12",
      "change",
    ],
    [
      ev("pr.reacted", { ...pr, number: 7, target: "comment", added: { "+1": 1 } }),
      "Reactions",
      "+1 👍 on a comment of PR #7",
      "change",
    ],
    [
      ev("discussion.reacted", {
        ...pr,
        number: 3,
        target: "item",
        added: { rocket: 1, heart: 2, eyes: 0 },
      }),
      "Reactions",
      "+2 ❤️ +1 🚀 on discussion #3",
      "change",
    ],
    [
      ev("mr.state_changed", { ...mr, from: "opened", to: "merged" }),
      "State",
      "MR !7 merged",
      "good",
    ],
    [
      ev("mr.state_changed", { ...mr, from: "locked", to: "opened" }),
      "State",
      "MR !7 reopened",
      "change",
    ],
    [
      ev("mr.draft_changed", { ...mr, from: false, to: true }),
      "Draft",
      "MR !7 converted to draft",
      "change",
    ],
    [
      ev("mr.approval_changed", { ...mr, to: { approved: true, count: 2 } }),
      "Approval",
      "MR !7 approved (2 approvals)",
      "good",
    ],
    [
      ev("mr.approval_changed", { ...mr, to: { approved: false, count: 1 } }),
      "Approval",
      "MR !7 not approved (1 approval)",
      "change",
    ],
    [
      ev("mr.approval_changed", { ...mr }),
      "Approval",
      "MR !7 not approved (0 approvals)",
      "change",
    ],
    [
      ev("mr.pipeline_changed", { ...mr, from: "running", to: "failed" }),
      "Pipeline",
      "MR !7 pipeline failed",
      "bad",
    ],
    [
      ev("tag.created", { tag: "18.1", highest: true }),
      "New tag",
      "tag 18.1 created (new highest)",
      "release",
    ],
    [
      ev("tag.created", { tag: "18.1-alpine", highest: false }),
      "New tag",
      "tag 18.1-alpine created",
      "release",
    ],
    [ev("tag.removed", { tag: "10" }), "Removed", "tag 10 removed", "neutral"],
    // 019-AC11: the github_schedules events, mirrored in pkg/notify/message.go.
    [
      ev("schedule.disabled", { ...wf, state: "disabled_inactivity", last_alive_at: null }),
      "Disabled",
      "Scheduled workflow nightly.yml disabled (inactivity)",
      "bad",
    ],
    [
      ev("schedule.disabled", { ...wf, state: "disabled_manually" }),
      "Disabled",
      "Scheduled workflow nightly.yml disabled (manually)",
      "bad",
    ],
    [
      ev("schedule.enabled", { ...wf, state: "active" }),
      "Enabled",
      "Scheduled workflow nightly.yml enabled",
      "good",
    ],
    [
      ev("schedule.stale", {
        ...wf,
        missed: 3,
        last_alive_at: "2026-11-04T08:05:00Z",
        expected_at: "2026-11-04T09:00:00Z",
      }),
      "Stale",
      "nightly.yml missed 3 runs since 2026-11-04 09:00 UTC",
      "bad",
    ],
    // Edited at 12:00 after its 08:05 success: the count starts at 13:00, and so does "since".
    [
      ev("schedule.stale", {
        ...wf,
        missed: 3,
        last_alive_at: "2026-11-04T08:05:00Z",
        expected_at: "2026-11-04T13:00:00Z",
      }),
      "Stale",
      "nightly.yml missed 3 runs since 2026-11-04 13:00 UTC",
      "bad",
    ],
    [
      ev("schedule.stale", { ...wf, missed: 3, last_alive_at: "2026-11-04T08:05:00Z" }),
      "Stale",
      "nightly.yml missed 3 runs",
      "bad",
    ],
    [
      ev("schedule.stale", { ...wf, missed: 1, last_alive_at: null }),
      "Stale",
      "nightly.yml missed 1 run",
      "bad",
    ],
    // Go's path.Base and a missing count read the same as in pkg/notify/message.go.
    [
      ev("schedule.stale", {
        ...wf,
        missed: 336,
        last_alive_at: "2026-10-21T08:05:00Z",
        expected_at: "2026-10-21T09:00:00Z",
      }),
      "Stale",
      "nightly.yml missed 336 runs since 2026-10-21 09:00 UTC",
      "bad",
    ],
    [
      ev("schedule.stale", { ...wf, missed: 1000, last_alive_at: null }),
      "Stale",
      "nightly.yml missed 1000+ runs",
      "bad",
    ],
    [
      ev("schedule.stale", {
        ...wf,
        missed: 1000,
        last_alive_at: null,
        expected_at: "2026-01-01T00:01:00Z",
      }),
      "Stale",
      "nightly.yml missed 1000+ runs since 2026-01-01 00:01 UTC",
      "bad",
    ],
    [ev("schedule.stale", { path: "" }), "Stale", ". missed 0 runs", "bad"],
    [ev("schedule.enabled", { path: "/" }), "Enabled", "Scheduled workflow / enabled", "good"],
    [
      ev("schedule.recovered", wf),
      "Recovered",
      "Scheduled workflow nightly.yml runs again",
      "good",
    ],
    [
      ev("schedule.reenabled", { ...wf, from: "disabled_inactivity" }),
      "Re-enabled",
      "Scheduled workflow nightly.yml re-enabled after inactivity",
      "good",
    ],
    [
      ev("schedule.disable_soon", {
        repo: "o/r",
        last_activity_at: "2026-09-25T10:00:00Z",
        disable_at: "2026-11-24T10:00:00+01:00",
        workflows: [".github/workflows/nightly.yml"],
      }),
      "Turning off",
      "Scheduled workflows of o/r turn off on 2026-11-24 09:00 UTC without a commit",
      "bad",
    ],
    // Seen at and after the cutoff (ev's observed_at is 2026-11-04T00:00:00Z).
    [
      ev("schedule.disable_soon", { repo: "o/r", disable_at: "2026-11-04T01:00:00+01:00" }),
      "Turning off",
      "Scheduled workflows of o/r are past the 60-day cutoff since 2026-11-04 00:00 UTC",
      "bad",
    ],
    [
      ev("schedule.disable_soon", { repo: "o/r", disable_at: "2026-10-01T00:00:00Z" }),
      "Turning off",
      "Scheduled workflows of o/r are past the 60-day cutoff since 2026-10-01 00:00 UTC",
      "bad",
    ],
    [
      ev("schedule.disable_soon", { repo: "o/r", disable_at: "2026-11-04T00:00:01Z" }),
      "Turning off",
      "Scheduled workflows of o/r turn off on 2026-11-04 00:00 UTC without a commit",
      "bad",
    ],
    [
      ev("schedule.disable_soon", { repo: "o/r", disable_at: "soon" }),
      "Turning off",
      "Scheduled workflows of o/r turn off on soon without a commit",
      "bad",
    ],
    [ev("future.thing", { x: 1 }), "future.thing", "future.thing", "neutral"],
  ])("%#: %s", (e, badge, text, tone) => {
    const s = summarizeEvent(e);
    expect([s.badge, s.text, s.tone]).toEqual([badge, text, tone]);
  });

  it("links only http(s) upstream URLs", () => {
    expect(summarizeEvent(ev("pr.ci_changed", { ...pr, to: "success" })).url).toBe(pr.url);
    expect(
      summarizeEvent(ev("release.published", { tag: "v1", url: "javascript:alert(1)" })).url,
    ).toBeUndefined();
    expect(summarizeEvent(ev("tag.created", { tag: "1" })).url).toBeUndefined();
  });
});

describe("foldableItemKey", () => {
  // 024-AC20: numbered pr/mr/issue/discussion events produce deterministic DOM-safe keys; others stay null.
  it("extracts keys for pr, mr, issue and discussion events", () => {
    expect(foldableItemKey("w1", ev("pr.opened", { number: 42 }))).toEqual({
      kind: "pr",
      number: 42,
      key: "w1-pr-42",
    });
    expect(foldableItemKey("w1", ev("mr.state_changed", { iid: 12 }))).toEqual({
      kind: "mr",
      number: 12,
      key: "w1-mr-12",
    });
    expect(foldableItemKey("w2", ev("issue.commented", { number: 7 }))).toEqual({
      kind: "issue",
      number: 7,
      key: "w2-issue-7",
    });
    expect(foldableItemKey("w2", ev("discussion.answer_changed", { number: 3 }))).toEqual({
      kind: "discussion",
      number: 3,
      key: "w2-discussion-3",
    });
  });

  it("rejects non-numbered events and invalid numbers", () => {
    for (const e of [
      ev("release.published", { tag: "v1.0.0", number: 1 }),
      ev("advisory.published", { ghsa_id: "GHSA-1", number: 1 }),
      ev("tag.created", { tag: "18.1" }),
      ev("schedule.stale", { path: "nightly.yml" }),
      ev("gedour.test", { message: "hi" }),
      ev("pr", { number: 1 }),
      ev("pr.", { number: 1 }),
      ev("pr.opened", {}),
      ev("pr.opened", { number: 0 }),
      ev("pr.opened", { number: -5 }),
      ev("pr.opened", { number: 1.5 }),
      ev("pr.opened", { number: "42" }),
      ev("pr.opened", { number: Number.MAX_SAFE_INTEGER + 1 }),
      ev("mr.opened", { number: 12 }),
      ev("mr.opened", { iid: 0 }),
    ]) {
      expect(foldableItemKey("w1", e)).toBeNull();
    }
  });
});

describe("summarizeFoldedItem", () => {
  const wrap = (...events: WatchEvent[]) => events.map((event) => ({ event }));

  // 024-AC20: parity with pkg/notify/message.go summarizeFolded (input is newest first).
  it("handles empty, single-item and non-foldable fallbacks", () => {
    expect(summarizeFoldedItem([])).toBe("");
    expect(summarizeFoldedItem(wrap(ev("pr.opened", { ...pr, author: "alice" })))).toBe(
      "PR #12 opened by alice",
    );
    expect(
      summarizeFoldedItem(
        wrap(ev("release.published", { tag: "v2" }), ev("release.published", { tag: "v1" })),
      ),
    ).toBe("v2 published");
  });

  it("condenses PR lifecycle in chronological order of each facet's latest occurrence", () => {
    // Newest first: merged -> CI passing -> commented by bob -> CI failing -> opened by alice.
    const items = wrap(
      ev("pr.state_changed", { ...pr, number: 42, from: "open", to: "merged" }),
      ev("pr.ci_changed", { ...pr, number: 42, from: "failure", to: "success" }),
      ev("pr.commented", { ...pr, number: 42, author: "bob" }),
      ev("pr.ci_changed", { ...pr, number: 42, from: "pending", to: "failure" }),
      ev("pr.opened", { ...pr, number: 42, author: "alice" }),
    );
    expect(summarizeFoldedItem(items)).toBe(
      "PR #42 opened by alice, commented by bob, CI passing, merged",
    );
  });

  it("condenses draft, review, unknown CI/review and fallback clauses", () => {
    const items = wrap(
      ev("pr.custom", { ...pr, number: 9 }),
      ev("pr.review_changed", { ...pr, number: 9, from: "none", to: "changes_requested" }),
      ev("pr.draft_changed", { ...pr, number: 9, from: false, to: true }),
      ev("pr.draft_changed", { ...pr, number: 9, from: true, to: false }),
      ev("pr.ci_changed", { ...pr, number: 9, from: "none", to: "weird" }),
    );
    expect(summarizeFoldedItem(items)).toBe(
      "PR #9 CI weird, converted to draft, review: changes requested, pr.custom",
    );
    const ready = wrap(
      ev("pr.draft_changed", { ...pr, number: 9, from: true, to: false }),
      ev("pr.review_changed", { ...pr, number: 9, from: "none", to: "odd" }),
    );
    expect(summarizeFoldedItem(ready)).toBe("PR #9 review: odd, marked ready for review");
  });

  it("condenses GitLab MR clauses matching Go digest output", () => {
    const items = wrap(
      ev("mr.state_changed", { ...mr, iid: 12, from: "opened", to: "merged" }),
      ev("mr.pipeline_changed", { ...mr, iid: 12, from: "running", to: "success" }),
      ev("mr.approval_changed", { ...mr, iid: 12, to: { approved: true, count: 1 } }),
      ev("mr.approval_changed", { ...mr, iid: 12, to: { approved: false, count: 0 } }),
      ev("mr.opened", { ...mr, iid: 12, author: "bob" }),
    );
    expect(summarizeFoldedItem(items)).toBe(
      "MR !12 opened by bob, approved (1 approval), pipeline success, merged",
    );

    const notApproved = wrap(
      ev("mr.state_changed", { ...mr, iid: 12, from: "locked", to: "opened" }),
      ev("mr.approval_changed", { ...mr, iid: 12, to: { approved: false, count: 2 } }),
      ev("mr.draft_changed", { ...mr, iid: 12, from: true, to: false }),
    );
    expect(summarizeFoldedItem(notApproved)).toBe(
      "MR !12 marked ready for review, not approved (2 approvals), reopened",
    );
  });

  it("condenses issue labels, state reasons, comments and reactions", () => {
    const items = wrap(
      ev("issue.state_changed", {
        ...pr,
        number: 5,
        from: "open",
        to: "closed",
        state_reason: "not_planned",
      }),
      ev("issue.labels_changed", { ...pr, number: 5, from: [], to: ["bug", "triage"] }),
      ev("issue.commented", { ...pr, number: 5, author: "carol" }),
      ev("issue.commented", { ...pr, number: 5, author: "bob" }),
      ev("issue.reacted", { ...pr, number: 5, added: { rocket: 1, heart: 2 } }),
      ev("issue.reacted", { ...pr, number: 5, added: { "+1": 2 } }),
      ev("issue.opened", { ...pr, number: 5, author: "alice" }),
    );
    expect(summarizeFoldedItem(items)).toBe(
      "Issue #5 opened by alice, 5 reactions, 2 comments, labels (bug, triage), closed (not planned)",
    );

    const emptyLabels = wrap(
      ev("issue.state_changed", { ...pr, number: 5, from: "closed", to: "open" }),
      ev("issue.labels_changed", { ...pr, number: 5, from: ["bug"], to: [] }),
      ev("issue.reacted", { ...pr, number: 5, added: { heart: 2, rocket: 1 } }),
    );
    expect(summarizeFoldedItem(emptyLabels)).toBe("Issue #5 +2 ❤️ +1 🚀, labels (none), reopened");
  });

  it("condenses discussion answers, replies and edge reaction payloads", () => {
    const items = wrap(
      ev("discussion.answer_changed", { ...pr, number: 8, from: "", to: "https://x/1" }),
      ev("discussion.commented", { ...pr, number: 8, author: "bob", reply_to: "https://x/1" }),
      ev("discussion.reacted", { ...pr, number: 8, added: { custom: 2 } }),
      ev("discussion.opened", { ...pr, number: 8, author: "alice" }),
    );
    expect(summarizeFoldedItem(items)).toBe(
      "Discussion #8 opened by alice, 2 reactions, reply by bob, answer chosen",
    );

    const removed = wrap(
      ev("discussion.answer_changed", { ...pr, number: 8, from: "https://x/1", to: "" }),
      ev("discussion.reacted", { ...pr, number: 8, added: {} }),
    );
    expect(summarizeFoldedItem(removed)).toBe("Discussion #8 reacted, answer removed");
  });

  // 024-AC20: chronological order follows event.observed_at then event.id (matching digests) even if an older event arrived later in the inbox.
  it("orders folded clauses by event chronology rather than inbox arrival order", () => {
    const olderClosed: WatchEvent = {
      ...ev("pr.state_changed", { ...pr, number: 12, from: "open", to: "closed" }),
      id: 100,
      observed_at: "2026-11-04T10:00:00Z",
    };
    const newerReopened: WatchEvent = {
      ...ev("pr.state_changed", { ...pr, number: 12, from: "closed", to: "open" }),
      id: 101,
      observed_at: "2026-11-04T10:05:00Z",
    };
    // Older event arrived later (first in newest-first inbox list); summary must still report reopened.
    expect(summarizeFoldedItem(wrap(olderClosed, newerReopened))).toBe("PR #12 reopened");

    // Same observed_at breaks ties by event.id ascending.
    const tieMerged: WatchEvent = {
      ...ev("pr.state_changed", { ...pr, number: 12, from: "open", to: "merged" }),
      id: 102,
      observed_at: "2026-11-04T10:05:00Z",
    };
    expect(summarizeFoldedItem(wrap(newerReopened, tieMerged))).toBe("PR #12 merged");
  });
});
