import { foldableItemKey } from "@/lib/events";
import type { InboxItem } from "@/types/api";

export interface DayGroup {
  /** "Today", "Yesterday" or a date such as "Mon, Nov 2". */
  label: string;
  items: InboxItem[];
}

export interface InboxGroup {
  /** Stable row key: "stack:<stackKey>" for multi-item stacks, "item:<id>" otherwise. */
  key: string;
  /** Non-null only when 2+ loaded items share a foldable item key. */
  stackKey: string | null;
  lead: InboxItem;
  items: InboxItem[];
}

export interface FoldedDayGroup {
  label: string;
  groups: InboxGroup[];
}

export interface FocusRow {
  rowKey: string;
  itemIds: number[];
}

function dayKey(d: Date): string {
  return `${d.getFullYear()}-${d.getMonth()}-${d.getDate()}`;
}

function groupByLocalDay<T>(
  entries: T[],
  createdAt: (entry: T) => string,
  now: Date,
): { label: string; entries: T[] }[] {
  const today = dayKey(now);
  const y = new Date(now);
  y.setDate(y.getDate() - 1);
  const yesterday = dayKey(y);
  const dated = new Intl.DateTimeFormat("en", { weekday: "short", month: "short", day: "numeric" });
  const datedYear = new Intl.DateTimeFormat("en", { dateStyle: "medium" });
  const groups: { label: string; entries: T[] }[] = [];
  const byKey = new Map<string, { label: string; entries: T[] }>();
  for (const entry of entries) {
    const at = new Date(createdAt(entry));
    const key = dayKey(at);
    let g = byKey.get(key);
    if (!g) {
      let label: string;
      if (key === today) label = "Today";
      else if (key === yesterday) label = "Yesterday";
      else if (at.getFullYear() === now.getFullYear()) label = dated.format(at);
      else label = datedYear.format(at);
      g = { label, entries: [] };
      byKey.set(key, g);
      groups.push(g);
    }
    g.entries.push(entry);
  }
  return groups;
}

/** Groups items (newest first) by local arrival day, keeping their order. */
export function groupByDay(items: InboxItem[], now: Date = new Date()): DayGroup[] {
  return groupByLocalDay(items, (it) => it.created_at, now).map(({ label, entries }) => ({
    label,
    items: entries,
  }));
}

/**
 * Folds loaded items (newest first, across days and pages) sharing a numbered-item key into
 * collapsible stacks positioned at their lead (newest) item.
 */
export function foldInboxItems(items: InboxItem[]): InboxGroup[] {
  const raw: { rawStackKey: string | null; lead: InboxItem; items: InboxItem[] }[] = [];
  const byStackKey = new Map<
    string,
    { rawStackKey: string | null; lead: InboxItem; items: InboxItem[] }
  >();
  for (const it of items) {
    const fk = foldableItemKey(it.watch.id, it.event);
    if (!fk) {
      raw.push({ rawStackKey: null, lead: it, items: [it] });
      continue;
    }
    const existing = byStackKey.get(fk.key);
    if (existing) {
      existing.items.push(it);
    } else {
      const entry = { rawStackKey: fk.key, lead: it, items: [it] };
      byStackKey.set(fk.key, entry);
      raw.push(entry);
    }
  }
  return raw.map((entry) => {
    const { lead } = entry;
    if (entry.rawStackKey && entry.items.length >= 2) {
      return {
        key: `stack:${entry.rawStackKey}`,
        stackKey: entry.rawStackKey,
        lead,
        items: entry.items,
      };
    }
    return {
      key: `item:${lead.id}`,
      stackKey: null,
      lead,
      items: entry.items,
    };
  });
}

/** Groups folded inbox rows by the local arrival day of each group's lead item. */
export function groupFoldedByDay(groups: InboxGroup[], now: Date = new Date()): FoldedDayGroup[] {
  return groupByLocalDay(groups, (g) => g.lead.created_at, now).map(({ label, entries }) => ({
    label,
    groups: entries,
  }));
}

/**
 * Picks the next focused row key when focusKey disappears from the rendered list:
 * a row still holding one of its items, else the first following row still rendered, else the last row.
 */
export function resolveFocusKey(
  focusKey: string | null,
  prevRows: FocusRow[],
  nextRows: FocusRow[],
): string | null {
  if (nextRows.length === 0 || focusKey === null) return null;
  const nextByKey = new Map(nextRows.map((r) => [r.rowKey, r]));
  if (nextByKey.has(focusKey)) return focusKey;

  const rowForItem = (id: number): FocusRow | undefined =>
    nextRows.find((r) => r.rowKey === `item:${id}`) ?? nextRows.find((r) => r.itemIds.includes(id));

  const prevIdx = prevRows.findIndex((r) => r.rowKey === focusKey);
  const prevRow = prevIdx >= 0 ? prevRows[prevIdx] : undefined;
  if (prevRow) {
    for (const id of prevRow.itemIds) {
      const holder = rowForItem(id);
      if (holder) return holder.rowKey;
    }
    for (let i = prevIdx + 1; i < prevRows.length; i++) {
      const cand = prevRows[i];
      if (!cand) continue;
      if (nextByKey.has(cand.rowKey)) return cand.rowKey;
      for (const id of cand.itemIds) {
        const holder = rowForItem(id);
        if (holder) return holder.rowKey;
      }
    }
  }
  return nextRows.at(-1)?.rowKey ?? null;
}

/** Wait before the n-th reconnect attempt (from 0): 1 s doubling up to 30 s. */
export function reconnectDelay(attempt: number): number {
  return Math.min(1000 * 2 ** attempt, 30_000);
}

export interface StreamHandlers {
  /** The unread count, on connect and on every change. */
  onCount: (unread: number) => void;
  /** The stream dropped (once per drop): refetch, something may have arrived meanwhile. */
  onDrop: () => void;
  /** Any stream error may be the session ending: check it (002-AC4); throttled to SESSION_CHECK_MS. */
  onSessionCheck: () => void;
  /** The session ended while streaming. */
  onSignedOut: () => void;
}

export const STREAM_URL = "/api/v1/inbox/stream";

// The browser's own retries keep erroring every few seconds while a session is gone or the server down.
export const SESSION_CHECK_MS = 30_000;

// EventSource.CLOSED as a literal: this module also loads where the global is missing (jsdom).
const CLOSED = 2;

/**
 * Follows the inbox stream: the browser reconnects a dropped stream by itself; a refused one
 * (429, 5xx) is closed for good, so it is reopened here with backoff. Returns the disconnect function.
 */
export function connectInbox(
  h: StreamHandlers,
  open: (url: string) => EventSource = (url) => new EventSource(url),
): () => void {
  let es: EventSource | null = null;
  let attempt = 0;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let stopped = false;
  let dropped = false;
  let lastCheck = -Infinity;
  const connect = () => {
    es = open(STREAM_URL);
    es.addEventListener("inbox", (e) => {
      attempt = 0;
      dropped = false;
      const { unread } = JSON.parse((e as MessageEvent<string>).data) as { unread: number };
      h.onCount(unread);
    });
    es.addEventListener("signed_out", () => {
      stopped = true;
      es?.close();
      h.onSignedOut();
    });
    es.onerror = () => {
      if (!dropped) h.onDrop();
      dropped = true;
      // Native retries stay CONNECTING and may never reach CLOSED: check on any error, not on refusals.
      if (!stopped && Date.now() - lastCheck >= SESSION_CHECK_MS) {
        lastCheck = Date.now();
        h.onSessionCheck();
      }
      if (es?.readyState !== CLOSED || stopped) return;
      timer = setTimeout(connect, reconnectDelay(attempt++));
    };
  };
  connect();
  return () => {
    stopped = true;
    clearTimeout(timer);
    es?.close();
  };
}
