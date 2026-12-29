import { afterEach, describe, expect, it, vi } from "vitest";

import {
  connectInbox,
  foldInboxItems,
  groupByDay,
  groupFoldedByDay,
  reconnectDelay,
  resolveFocusKey,
  SESSION_CHECK_MS,
  STREAM_URL,
} from "@/lib/inbox";
import { event, FakeEventSource, inboxItem } from "@/test/routing";

const open = (url: string) => new FakeEventSource(url) as unknown as EventSource;

afterEach(() => {
  FakeEventSource.instances = [];
  vi.useRealTimers();
});

describe("groupByDay", () => {
  // 001-AC20: the inbox reads as Today, Yesterday, then dates, in the items' order.
  it("labels today, yesterday, this year's and older days", () => {
    const now = new Date(2026, 10, 4, 9, 0);
    const at = (d: Date) => d.toISOString();
    const items = [
      inboxItem(5, { created_at: at(new Date(2026, 10, 4, 8, 0)) }),
      inboxItem(4, { created_at: at(new Date(2026, 10, 4, 0, 5)) }),
      inboxItem(3, { created_at: at(new Date(2026, 10, 3, 23, 59)) }),
      inboxItem(2, { created_at: at(new Date(2026, 10, 1, 12, 0)) }),
      inboxItem(1, { created_at: at(new Date(2025, 11, 31, 12, 0)) }),
    ];
    const groups = groupByDay(items, now);
    expect(groups.map((g) => [g.label, g.items.map((i) => i.id)])).toEqual([
      ["Today", [5, 4]],
      ["Yesterday", [3]],
      ["Sun, Nov 1", [2]],
      ["Dec 31, 2025", [1]],
    ]);
    expect(groupByDay([])).toEqual([]);
  });
});

describe("foldInboxItems and groupFoldedByDay", () => {
  // 024-AC20: folds numbered items across days/pages at lead's position and day; keeps single and non-numbered standalone.
  it("folds same (watch, kind, number) items across days and leaves others standalone", () => {
    const now = new Date(2026, 10, 4, 12, 0);
    const at = (d: Date) => d.toISOString();
    const otherWatch = { id: "w2", name: "Other repo", kind: "github_repo" as const };
    const items = [
      // PR #42 on w1 (lead today)
      inboxItem(10, {
        created_at: at(new Date(2026, 10, 4, 11, 0)),
        event: event({
          id: 10,
          type: "pr.state_changed",
          payload: { number: 42, from: "open", to: "merged" },
        }),
      }),
      // Standalone release on w1 today
      inboxItem(9, { created_at: at(new Date(2026, 10, 4, 10, 0)) }),
      // PR #42 on w2 today (different watch -> separate single item)
      inboxItem(8, {
        watch: otherWatch,
        created_at: at(new Date(2026, 10, 4, 9, 0)),
        event: event({ id: 8, type: "pr.opened", payload: { number: 42, author: "bob" } }),
      }),
      // Issue #42 on w1 yesterday (same number, different kind -> separate)
      inboxItem(7, {
        created_at: at(new Date(2026, 10, 3, 18, 0)),
        event: event({ id: 7, type: "issue.opened", payload: { number: 42, author: "alice" } }),
      }),
      // Older PR #42 update on w1 from 2 days ago -> folds into stack at id=10 (Today)
      inboxItem(6, {
        created_at: at(new Date(2026, 10, 2, 12, 0)),
        event: event({ id: 6, type: "pr.opened", payload: { number: 42, author: "alice" } }),
      }),
    ];

    const groups = foldInboxItems(items);
    expect(
      groups.map((g) => ({
        key: g.key,
        stackKey: g.stackKey,
        lead: g.lead.id,
        ids: g.items.map((i) => i.id),
      })),
    ).toEqual([
      { key: "stack:w1-pr-42", stackKey: "w1-pr-42", lead: 10, ids: [10, 6] },
      { key: "item:9", stackKey: null, lead: 9, ids: [9] },
      { key: "item:8", stackKey: null, lead: 8, ids: [8] },
      { key: "item:7", stackKey: null, lead: 7, ids: [7] },
    ]);

    const days = groupFoldedByDay(groups, now);
    expect(days.map((d) => [d.label, d.groups.map((g) => g.key)])).toEqual([
      ["Today", ["stack:w1-pr-42", "item:9", "item:8"]],
      ["Yesterday", ["item:7"]],
    ]);
  });
});

describe("resolveFocusKey", () => {
  // 024-AC24: row-keyed focus recovery across collapse, fold, shrink and deletion.
  it("preserves focus key when still present", () => {
    const prev = [
      { rowKey: "stack:s1", itemIds: [10, 8] },
      { rowKey: "item:5", itemIds: [5] },
    ];
    const next = [
      { rowKey: "stack:s1", itemIds: [10, 8] },
      { rowKey: "item:10", itemIds: [10] },
      { rowKey: "item:8", itemIds: [8] },
      { rowKey: "item:5", itemIds: [5] },
    ];
    expect(resolveFocusKey("item:5", prev, next)).toBe("item:5");
  });

  it("moves to parent stack on collapse, or remaining item on stack shrink", () => {
    const expanded = [
      { rowKey: "stack:s1", itemIds: [10, 8] },
      { rowKey: "item:10", itemIds: [10] },
      { rowKey: "item:8", itemIds: [8] },
      { rowKey: "item:5", itemIds: [5] },
    ];
    const collapsed = [
      { rowKey: "stack:s1", itemIds: [10, 8] },
      { rowKey: "item:5", itemIds: [5] },
    ];
    expect(resolveFocusKey("item:8", expanded, collapsed)).toBe("stack:s1");

    // 2-item stack shrinks to 1 item after item 10 is archived while stack row was focused.
    const shrunk = [
      { rowKey: "item:8", itemIds: [8] },
      { rowKey: "item:5", itemIds: [5] },
    ];
    expect(resolveFocusKey("stack:s1", collapsed, shrunk)).toBe("item:8");
  });

  it("moves to the next following rendered row, or last row, or null when empty", () => {
    const prev = [
      { rowKey: "stack:s1", itemIds: [10, 8] },
      { rowKey: "item:10", itemIds: [10] },
      { rowKey: "item:8", itemIds: [8] },
      { rowKey: "item:5", itemIds: [5] },
    ];
    // Child 10 archived -> stack shrinks to standalone 8 -> next following row is item:8.
    const after10 = [
      { rowKey: "item:8", itemIds: [8] },
      { rowKey: "item:5", itemIds: [5] },
    ];
    expect(resolveFocusKey("item:10", prev, after10)).toBe("item:8");
    // Child 8 archived when it was last in list -> falls back to last rendered row (item:10).
    expect(
      resolveFocusKey("item:8", prev.slice(0, 3), [{ rowKey: "item:10", itemIds: [10] }]),
    ).toBe("item:10");
    // Next following item folded into a new stack -> moves to that stack.
    expect(
      resolveFocusKey(
        "item:10",
        [
          { rowKey: "item:10", itemIds: [10] },
          { rowKey: "item:8", itemIds: [8] },
        ],
        [{ rowKey: "stack:s2", itemIds: [12, 8] }],
      ),
    ).toBe("stack:s2");
    expect(resolveFocusKey("item:5", prev, [])).toBeNull();
    expect(resolveFocusKey(null, prev, after10)).toBeNull();
  });
});

describe("connectInbox", () => {
  it("backs off 1 s doubling to 30 s", () => {
    expect([0, 1, 2, 4, 5, 9].map(reconnectDelay)).toEqual([1000, 2000, 4000, 16000, 30000, 30000]);
  });

  // 001-AC19: counts flow in; a drop refetches once; a refused stream is reopened with backoff.
  it("reports counts, drops once and reopens a closed stream", () => {
    vi.useFakeTimers();
    const h = { onCount: vi.fn(), onDrop: vi.fn(), onSessionCheck: vi.fn(), onSignedOut: vi.fn() };
    const stop = connectInbox(h, open);
    const first = FakeEventSource.last();
    expect(first.url).toBe(STREAM_URL);
    first.emit("inbox", { unread: 3 });
    expect(h.onCount).toHaveBeenLastCalledWith(3);

    // The browser retries a dropped stream itself: no second EventSource, one refetch.
    first.fail(false);
    first.fail(false);
    expect(h.onDrop).toHaveBeenCalledTimes(1);
    // 002-AC4: the first error checks the session at once, later ones within 30 s do not.
    expect(h.onSessionCheck).toHaveBeenCalledTimes(1);
    expect(FakeEventSource.instances).toHaveLength(1);

    // Refused (closed): reopened after 1 s, then 2 s.
    first.fail(true);
    vi.advanceTimersByTime(999);
    expect(FakeEventSource.instances).toHaveLength(1);
    vi.advanceTimersByTime(1);
    expect(FakeEventSource.instances).toHaveLength(2);
    FakeEventSource.last().fail(true);
    vi.advanceTimersByTime(1999);
    expect(FakeEventSource.instances).toHaveLength(2);
    vi.advanceTimersByTime(1);
    expect(FakeEventSource.instances).toHaveLength(3);
    expect(h.onSessionCheck).toHaveBeenCalledTimes(1);

    // A message resets both the drop flag and the backoff.
    const third = FakeEventSource.last();
    third.emit("inbox", { unread: 4 });
    third.fail(true);
    expect(h.onDrop).toHaveBeenCalledTimes(2);
    expect(h.onSessionCheck).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(1000);
    expect(FakeEventSource.instances).toHaveLength(4);

    stop();
    expect(FakeEventSource.last().readyState).toBe(2);
    FakeEventSource.last().fail(true);
    vi.advanceTimersByTime(60_000);
    expect(FakeEventSource.instances).toHaveLength(4);
    expect(h.onSessionCheck).toHaveBeenCalledTimes(1);
  });

  // 002-AC4: native retries (CONNECTING) never close; the session is still checked, once per 30 s.
  it("checks the session on any stream error, at most once per 30 s", () => {
    vi.useFakeTimers();
    const h = { onCount: vi.fn(), onDrop: vi.fn(), onSessionCheck: vi.fn(), onSignedOut: vi.fn() };
    connectInbox(h, open);
    const es = FakeEventSource.last();
    es.fail(false);
    expect(h.onSessionCheck).toHaveBeenCalledTimes(1);
    for (let i = 0; i < 10; i++) {
      vi.advanceTimersByTime(2_999);
      es.fail(false);
    }
    expect(h.onSessionCheck).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(10);
    es.fail(false);
    expect(h.onSessionCheck).toHaveBeenCalledTimes(2);
    vi.advanceTimersByTime(SESSION_CHECK_MS - 1);
    es.fail(true);
    expect(h.onSessionCheck).toHaveBeenCalledTimes(2);
    expect(FakeEventSource.instances).toHaveLength(1);
  });

  it("stops for good on sign-out", () => {
    vi.useFakeTimers();
    const h = { onCount: vi.fn(), onDrop: vi.fn(), onSessionCheck: vi.fn(), onSignedOut: vi.fn() };
    connectInbox(h, open);
    const es = FakeEventSource.last();
    es.emit("signed_out", {});
    expect(h.onSignedOut).toHaveBeenCalledOnce();
    es.fail(true);
    vi.advanceTimersByTime(60_000);
    expect(FakeEventSource.instances).toHaveLength(1);
  });
});
