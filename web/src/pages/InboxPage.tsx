import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Archive,
  ArchiveRestore,
  CheckCheck,
  ChevronDown,
  ChevronRight,
  ExternalLink,
  Flag,
  Mail,
  MailOpen,
  Telescope,
  X,
  type LucideIcon,
} from "lucide-react";
import {
  Fragment,
  useEffect,
  useEffectEvent,
  useId,
  useRef,
  useState,
  type RefObject,
} from "react";
import { Link, useLocation, useSearchParams } from "react-router";

import { getWatch, inboxAction, listInbox, listRules, readWatchInbox } from "@/api/client";
import { EmptyState } from "@/components/EmptyState";
import { ErrorState } from "@/components/ErrorState";
import { PriorityBadge } from "@/components/PriorityBadge";
import { SelectionBar, SelectTile } from "@/components/Selection";
import { Timestamp } from "@/components/Timestamp";
import { Button } from "@/components/ui/button";
import { Dialog, DialogActions } from "@/components/ui/dialog";
import { KindIcon } from "@/components/WatchBits";
import { useToast } from "@/hooks/toast";
import { COUNT_KEY, LIST_KEY, useInboxCount, useInboxReadCount } from "@/hooks/useInbox";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { foldableItemKey, summarizeEvent, summarizeFoldedItem, TONE_CLASS } from "@/lib/events";
import {
  foldInboxItems,
  groupFoldedByDay,
  resolveFocusKey,
  type FocusRow,
  type InboxGroup,
} from "@/lib/inbox";
import { problemText } from "@/lib/problems";
import { formatAbsolute, formatRelative } from "@/lib/time";
import { cn } from "@/lib/utils";
import type { NavItem } from "@/nav";
import type { InboxAction, InboxItem, InboxState } from "@/types/api";

const TABS: { state: InboxState; label: string }[] = [
  { state: "unread", label: "Unread" },
  { state: "all", label: "All" },
  { state: "archived", label: "Archived" },
];

const EMPTY: Record<InboxState, { title: string; body: string } | null> = {
  unread: {
    title: "You are all caught up",
    body: "New changes land here as your watches see them.",
  },
  all: null,
  archived: { title: "Nothing archived", body: "Archive items (e) to keep this list short." },
};

// Server accepts at most 500 IDs per inbox action call.
const ACTION_CHUNK_SIZE = 500;

// Shortcuts must not fire while typing in a field (a checkbox or radio takes no text), nor inside a
// menu, an open dialog or the navigation drawer, which own their keys.
function ignoresShortcuts(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false;
  const typing =
    (target instanceof HTMLInputElement && !["checkbox", "radio"].includes(target.type)) ||
    ["TEXTAREA", "SELECT"].includes(target.tagName) ||
    target.isContentEditable;
  return typing || target.closest("[role=menu], dialog[open], #app-sidebar") !== null;
}

const rowId = (id: number) => `inbox-item-${id}`;
const stackRowId = (key: string) => `inbox-stack-${key}`;

// Only the 8-4-4-4-12 form this page writes is sent; other spellings, API-valid or not, are unknown.
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

// The defaults stay out of the URL: the bare /inbox is the Unread tab, every watch, every priority.
const filterParams = (state: InboxState, highOnly: boolean, watch: string) =>
  new URLSearchParams({
    ...(state !== "unread" && { state }),
    ...(highOnly && { priority: "high" }),
    ...(watch && { watch }),
  });

const now = () => new Date().toISOString();
const PATCH: Record<InboxAction, () => Partial<InboxItem>> = {
  read: () => ({ read_at: now() }),
  unread: () => ({ read_at: null, archived_at: null }),
  archive: () => ({ archived_at: now() }),
  unarchive: () => ({ archived_at: null }),
};

const inView = (it: InboxItem, state: InboxState) =>
  state === "archived"
    ? Boolean(it.archived_at)
    : !it.archived_at && (state === "all" || !it.read_at);

interface OpenedStack {
  key: string;
  items: InboxItem[];
}

function applyPatch(it: InboxItem, patches: Map<number, Partial<InboxItem>>): InboxItem {
  const p = patches.get(it.id);
  return p ? { ...it, ...p } : it;
}

/**
 * The listed items with pending actions applied, minus those that left the tab; the opened item and
 * its stack snapshot stay in place (newest first, by id like the server) while the detail panel shows.
 */
function visibleItems(
  fetched: InboxItem[],
  patches: Map<number, Partial<InboxItem>>,
  state: InboxState,
  opened: InboxItem | null,
  openedStack: OpenedStack | null,
): InboxItem[] {
  const retainedIds = new Set<number>();
  if (opened) retainedIds.add(opened.id);
  if (openedStack) {
    for (const it of openedStack.items) retainedIds.add(it.id);
  }
  const out = fetched
    .map((it) => applyPatch(it, patches))
    .filter((it) => retainedIds.has(it.id) || inView(it, state));
  const present = new Set(out.map((it) => it.id));
  const missing: InboxItem[] = [];
  if (openedStack) {
    for (const it of openedStack.items) {
      if (!present.has(it.id)) {
        present.add(it.id);
        missing.push(applyPatch(it, patches));
      }
    }
  }
  if (opened && !present.has(opened.id)) {
    present.add(opened.id);
    missing.push(applyPatch(opened, patches));
  }
  missing.sort((a, b) => b.id - a.id);
  for (const it of missing) {
    const at = out.findIndex((x) => x.id < it.id);
    out.splice(at < 0 ? out.length : at, 0, it);
  }
  return out;
}

type VisibleRow =
  | {
      rowKey: string;
      domId: string;
      kind: "stack";
      group: InboxGroup;
      itemIds: number[];
    }
  | {
      rowKey: string;
      domId: string;
      kind: "item";
      item: InboxItem;
      group: InboxGroup;
      itemIds: number[];
    };

// The side panel needs the lg layout's room; below it the detail is a dialog.
const WIDE_QUERY = "(min-width: 1024px)";

export function InboxPage({ item: nav }: { item: NavItem }) {
  const [params, setParams] = useSearchParams();
  // A notification's link must find its item even if already read elsewhere, so it opens All.
  const raw = params.get("state") ?? (params.has("event") ? "all" : null);
  const state: InboxState = raw === "all" || raw === "archived" ? raw : "unread";
  const highOnly = params.get("priority") === "high";
  const watch = params.get("watch") ?? "";
  const badWatch = watch !== "" && !UUID.test(watch);
  const query = useInfiniteQuery({
    queryKey: [...LIST_KEY, state, highOnly, watch],
    queryFn: ({ pageParam }) =>
      badWatch ? Promise.resolve({ items: [] }) : listInbox(state, pageParam, { highOnly, watch }),
    initialPageParam: "",
    getNextPageParam: (last) => last.next_cursor,
  });
  const unread = useInboxCount().data;
  const read = useInboxReadCount().data;
  const rules = useQuery({ queryKey: ["rules"], queryFn: listRules });
  const fetched = query.data?.pages.flatMap((p) => p.items) ?? [];
  // Asked even when a loaded item names the watch: reading them all can empty the list under the chip.
  const watched = useQuery({
    queryKey: ["watch", watch],
    queryFn: () => getWatch(watch),
    enabled: watch !== "" && !badWatch,
  });
  // Null while the watch is still being asked for.
  const watchName =
    fetched.find((i) => i.watch.id === watch)?.watch.name ??
    watched.data?.name ??
    (badWatch || watched.isError ? "Unknown watch" : null);
  const client = useQueryClient();
  const toast = useToast();
  const [selected, setSelected] = useState<Set<number>>(new Set());
  const [expanded, setExpanded] = useState<Set<string>>(new Set());
  const [focusKey, setFocusKey] = useState<string | null>(null);
  // The j/k cursor shows, and shortcuts act, only once a row was focused or j/k pressed: never on a row
  // the reader did not pick.
  const [cursor, setCursor] = useState(false);
  // The opened item and its stack snapshot: in Unread, reading drops them from fetched, and the panel must stay.
  const [opened, setOpened] = useState<InboxItem | null>(null);
  const [openedStack, setOpenedStack] = useState<OpenedStack | null>(null);
  // Actions shown before the server confirms them: a row leaves its tab at once, so the next one comes
  // under the pointer and a quick action can be repeated in place.
  const [patches, setPatches] = useState<Map<number, Partial<InboxItem>>>(new Map());

  // Any change of view, by a control or by history, starts afresh: a selection or an opened item from
  // another view must never ride along into a bulk action here.
  const view = `${state}/${highOnly}/${watch}`;
  const [shown, setShown] = useState(view);
  let curOpened = opened;
  let curOpenedStack = openedStack;
  let curExpanded = expanded;
  let curFocusKey = focusKey;
  let curCursor = cursor;
  if (shown !== view) {
    setShown(view);
    setSelected(new Set());
    setExpanded(new Set());
    setOpened(null);
    setOpenedStack(null);
    setFocusKey(null);
    setCursor(false);
    curOpened = null;
    curOpenedStack = null;
    curExpanded = new Set();
    curFocusKey = null;
    curCursor = false;
  }

  // Only when query.data changes (new fetch, SSE, Load more), sync the open-stack snapshot so live
  // arrivals and loaded pages join it without overwriting readWatch state from a stale query.data.
  const [syncedData, setSyncedData] = useState(query.data);
  if (syncedData !== query.data) {
    setSyncedData(query.data);
    if (curOpenedStack) {
      const byId = new Map<number, InboxItem>();
      for (const it of curOpenedStack.items) byId.set(it.id, it);
      let changed = false;
      for (const it of fetched) {
        const fk = foldableItemKey(it.watch.id, it.event);
        if (fk?.key !== curOpenedStack.key) continue;
        if (byId.get(it.id) !== it) {
          byId.set(it.id, it);
          changed = true;
        }
      }
      if (changed) {
        const nextItems = [...byId.values()].sort((a, b) => b.id - a.id);
        curOpenedStack = { key: curOpenedStack.key, items: nextItems };
        setOpenedStack(curOpenedStack);
        if (curOpened) {
          const refreshed = byId.get(curOpened.id);
          if (refreshed && refreshed !== curOpened) {
            curOpened = refreshed;
            setOpened(refreshed);
          }
        }
      }
    }
  }

  const items = visibleItems(fetched, patches, state, curOpened, curOpenedStack);
  const groups = foldInboxItems(items);
  const dayGroups = groupFoldedByDay(groups);
  const visibleRows: VisibleRow[] = [];
  for (const dg of dayGroups) {
    for (const g of dg.groups) {
      if (g.stackKey !== null) {
        visibleRows.push({
          rowKey: g.key,
          domId: stackRowId(g.stackKey),
          kind: "stack",
          group: g,
          itemIds: g.items.map((i) => i.id),
        });
        if (curExpanded.has(g.stackKey)) {
          for (const child of g.items) {
            visibleRows.push({
              rowKey: `item:${child.id}`,
              domId: rowId(child.id),
              kind: "item",
              item: child,
              group: g,
              itemIds: [child.id],
            });
          }
        }
      } else {
        visibleRows.push({
          rowKey: g.key,
          domId: rowId(g.lead.id),
          kind: "item",
          item: g.lead,
          group: g,
          itemIds: [g.lead.id],
        });
      }
    }
  }

  // Keep cursor on the same row key across expand/collapse, or recover when a focused row disappears.
  const rowSnapshot: FocusRow[] = visibleRows.map((r) => ({
    rowKey: r.rowKey,
    itemIds: r.itemIds,
  }));
  const rowSig = rowSnapshot.map((r) => `${r.rowKey}:${r.itemIds.join(".")}`).join("|");
  const [prevRowState, setPrevRowState] = useState<{ view: string; sig: string; rows: FocusRow[] }>(
    {
      view,
      sig: "",
      rows: [],
    },
  );
  if (prevRowState.view !== view || prevRowState.sig !== rowSig) {
    const resolved =
      curCursor && prevRowState.view === view
        ? resolveFocusKey(curFocusKey, prevRowState.rows, rowSnapshot)
        : curFocusKey;
    if (resolved !== curFocusKey) {
      setFocusKey(resolved);
      curFocusKey = resolved;
    }
    setPrevRowState({ view, sig: rowSig, rows: rowSnapshot });
  }

  const effectiveOpened = curOpened ? applyPatch(curOpened, patches) : null;
  const effectiveStackItems = curOpenedStack
    ? curOpenedStack.items.map((it) => applyPatch(it, patches))
    : [];

  const wide = useMediaQuery(WIDE_QUERY);
  const closeRef = useRef<HTMLButtonElement>(null);
  const currentUpdateRef = useRef<HTMLButtonElement>(null);
  const dialogOpen = Boolean(effectiveOpened) && !wide;
  // After the dialog's own effect opened it: a closed dialog's content cannot take focus.
  useEffect(() => {
    if (!dialogOpen) return;
    if (currentUpdateRef.current) currentUpdateRef.current.focus();
    else closeRef.current?.focus();
  }, [dialogOpen]);

  // Items new since the last render of this tab play the arrival animation.
  const ids = items.map((i) => i.id).join(",");
  const [seen, setSeen] = useState<{ view: string; ids: string } | null>(null);
  const [arrived, setArrived] = useState<Set<number>>(new Set());
  if (query.isSuccess && (seen?.view !== view || seen.ids !== ids)) {
    const before = seen?.view === view ? new Set(seen.ids.split(",").map(Number)) : null;
    setArrived(
      before ? new Set(items.filter((i) => !before.has(i.id)).map((i) => i.id)) : new Set(),
    );
    setSeen({ view, ids });
    // Selection follows the list: gone items drop out.
    setSelected((s) => new Set([...s].filter((id) => items.some((i) => i.id === id))));
  }

  // Counted here, not with isMutating(): actions settling in one tick would each still see the others.
  const inFlight = useRef(0);
  const dispatchChunks = (
    action: InboxAction,
    chunks: { ids: number[]; patch?: Partial<InboxItem> }[],
  ) => {
    inFlight.current++;
    void (async () => {
      let failedFrom = -1;
      let failErr: unknown = null;
      for (let i = 0; i < chunks.length; i++) {
        const c = chunks[i];
        if (!c) continue;
        try {
          await inboxAction(action, c.ids);
          if (c.patch) {
            const committed = c.patch;
            const idSet = new Set(c.ids);
            setOpened((o) => (o && idSet.has(o.id) ? { ...o, ...committed } : o));
            setOpenedStack((s) =>
              s && s.items.some((it) => idSet.has(it.id))
                ? {
                    ...s,
                    items: s.items.map((it) => (idSet.has(it.id) ? { ...it, ...committed } : it)),
                  }
                : s,
            );
          }
        } catch (err) {
          failedFrom = i;
          failErr = err;
          break;
        }
      }
      if (failedFrom >= 0) {
        const revertPatches = new Set(
          chunks
            .slice(failedFrom)
            .map((c) => c.patch)
            .filter((p): p is Partial<InboxItem> => p !== undefined),
        );
        if (revertPatches.size > 0) {
          setPatches((m) => new Map([...m].filter(([, p]) => !revertPatches.has(p))));
        }
        toast(`Could not update the inbox: ${problemText(failErr)}`, "error");
      }
      void client.invalidateQueries({ queryKey: COUNT_KEY });
      if (--inFlight.current > 0) return;
      await client.invalidateQueries({ queryKey: LIST_KEY });
      if (inFlight.current === 0) setPatches(new Map());
    })();
  };
  const run = (action: InboxAction, targetIds: number[]) => {
    if (targetIds.length === 0) return;
    const chunks: { ids: number[]; patch: Partial<InboxItem> }[] = [];
    for (let i = 0; i < targetIds.length; i += ACTION_CHUNK_SIZE) {
      chunks.push({ ids: targetIds.slice(i, i + ACTION_CHUNK_SIZE), patch: PATCH[action]() });
    }
    setPatches((m) => {
      const next = new Map(m);
      for (const c of chunks) {
        for (const id of c.ids) next.set(id, c.patch);
      }
      return next;
    });
    dispatchChunks(action, chunks);
  };

  // Server-side, loaded or not: no patch, the refetch shows it. 020-AC14, 020-AC16.
  const readWatch = useMutation({
    mutationFn: (w: InboxItem["watch"]) => readWatchInbox(w.id),
    onError: (err) => toast(`Could not update the inbox: ${problemText(err)}`, "error"),
    onSuccess: ({ updated }, w) => {
      const patch = PATCH.read();
      // The panel holds its own copy of the opened item and its stack snapshot.
      setOpened((o) =>
        o?.watch.id === w.id && !o.read_at && !o.archived_at ? { ...o, ...patch } : o,
      );
      setOpenedStack((s) =>
        s
          ? {
              ...s,
              items: s.items.map((it) =>
                it.watch.id === w.id && !it.read_at && !it.archived_at ? { ...it, ...patch } : it,
              ),
            }
          : null,
      );
      toast(
        updated === 0
          ? `Nothing unread from ${w.name}`
          : `${updated} item${updated === 1 ? "" : "s"} from ${w.name} marked read`,
      );
      // Returned: pending lasts until the list shows the reads, so a second click cannot beat it.
      return Promise.all([
        client.invalidateQueries({ queryKey: COUNT_KEY }),
        client.invalidateQueries({ queryKey: LIST_KEY }),
      ]);
    },
  });
  // None while one is out: a second click would toast a contradicting "Nothing unread".
  const readWatchOf = (w: InboxItem["watch"]) =>
    readWatch.isPending ? undefined : () => readWatch.mutate(w);
  const actOnOpened = (a: InboxAction) => {
    if (effectiveOpened) run(a, [effectiveOpened.id]);
  };
  const actOnOpenedStack = (a: InboxAction) => {
    if (effectiveStackItems.length > 0) {
      run(
        a,
        effectiveStackItems.map((i) => i.id),
      );
    }
  };
  const openStack = (g: InboxGroup) => {
    setOpened(g.lead);
    setOpenedStack(g.stackKey ? { key: g.stackKey, items: g.items } : null);
    const unreadIds = g.items.filter((i) => !i.read_at).map((i) => i.id);
    if (unreadIds.length > 0) run("read", unreadIds);
  };
  const openItem = (it: InboxItem, group?: InboxGroup) => {
    setOpened(it);
    if (group?.stackKey) {
      setOpenedStack({ key: group.stackKey, items: group.items });
    } else {
      const fk = foldableItemKey(it.watch.id, it.event);
      setOpenedStack(fk ? { key: fk.key, items: [it] } : null);
    }
    if (!it.read_at) run("read", [it.id]);
  };
  const selectUpdate = (u: InboxItem) => {
    setOpened(u);
    if (!u.read_at) run("read", [u.id]);
  };

  // A notification's link (/inbox?event=<id>, 010-AC13) opens that event's item once the list holds it.
  // Keyed by location: the same link followed again opens it again.
  // ponytail: only items of the loaded pages are found; an item API would reach older ones.
  const linked = Number(params.get("event")) || 0;
  const { key } = useLocation();
  const [link, setLink] = useState<{ key: string; event: number } | null>(null);
  // After the mount refetch: a cached list from an earlier visit lacks the event just pushed. A failed
  // refetch resolves too, against what is cached, so the link never hangs in the URL.
  if (linked && link?.key !== key && (query.isSuccess || query.isError) && !query.isFetching) {
    setLink({ key, event: linked });
    const hit = items.find((i) => i.event.id === linked);
    if (hit) {
      const hitGroup = groups.find((g) => g.items.some((i) => i.id === hit.id));
      const readHit = hit.read_at ? hit : { ...hit, ...PATCH.read() };
      setOpened(readHit);
      if (hitGroup?.stackKey) {
        const hitStackKey = hitGroup.stackKey;
        setOpenedStack({
          key: hitStackKey,
          items: hitGroup.items.map((i) => (i.id === hit.id ? readHit : i)),
        });
        if (hit.id !== hitGroup.lead.id) {
          setExpanded((prev) => new Set([...prev, hitStackKey]));
        }
      } else {
        const fk = foldableItemKey(hit.watch.id, hit.event);
        setOpenedStack(fk ? { key: fk.key, items: [readHit] } : null);
      }
    }
  }
  const dropLink = useEffectEvent(() => {
    const hit = items.find((i) => i.event.id === link?.event);
    // Not run(): the optimistic read state was applied above while rendering.
    if (hit && !hit.read_at) dispatchChunks("read", [{ ids: [hit.id] }]);
    if (!hit)
      toast(
        "That event is not among the inbox items loaded here: it may be archived or older.",
        "warning",
      );
    setParams(
      (p) => {
        p.delete("event");
        // Keep the tab the link opened, not the Unread default.
        if (!p.has("state")) p.set("state", "all");
        return p;
      },
      { replace: true },
    );
  });
  useEffect(() => {
    if (link) dropLink();
  }, [link]);

  const close = () => {
    const id = curOpened?.id;
    const sk = curOpenedStack?.key;
    setOpened(null);
    setOpenedStack(null);
    if (id !== undefined) {
      const target =
        document.getElementById(rowId(id)) ?? (sk ? document.getElementById(stackRowId(sk)) : null);
      target?.focus();
    }
  };
  const toggle = (id: number) =>
    setSelected((s) => {
      const next = new Set(s);
      if (!next.delete(id)) next.add(id);
      return next;
    });
  const toggleMany = (targetIds: number[]) =>
    setSelected((s) => {
      const next = new Set(s);
      const allSelected = targetIds.every((id) => next.has(id));
      for (const id of targetIds) {
        if (allSelected) next.delete(id);
        else next.add(id);
      }
      return next;
    });
  const toggleExpand = (stackKey: string) =>
    setExpanded((prev) => {
      const next = new Set(prev);
      if (!next.delete(stackKey)) next.add(stackKey);
      return next;
    });

  const moveTo = (i: number) => {
    const row = visibleRows[i];
    if (!row) return;
    setFocusKey(row.rowKey);
    setCursor(true);
    document.getElementById(row.domId)?.focus();
  };

  const onKey = useEffectEvent((e: KeyboardEvent) => {
    if (e.defaultPrevented || e.ctrlKey || e.metaKey || e.altKey || ignoresShortcuts(e.target)) {
      return;
    }
    const focusIdx = curCursor ? visibleRows.findIndex((r) => r.rowKey === curFocusKey) : -1;
    const focusedRow = focusIdx >= 0 ? visibleRows[focusIdx] : undefined;
    switch (e.key) {
      case "j":
        moveTo(focusIdx < 0 ? 0 : Math.min(focusIdx + 1, visibleRows.length - 1));
        break;
      case "k":
        moveTo(focusIdx < 0 ? 0 : Math.max(focusIdx - 1, 0));
        break;
      case "e":
        if (focusedRow) {
          if (focusedRow.kind === "stack") {
            const anyUnarchived = focusedRow.group.items.some((i) => !i.archived_at);
            run(anyUnarchived ? "archive" : "unarchive", focusedRow.itemIds);
          } else {
            run(focusedRow.item.archived_at ? "unarchive" : "archive", [focusedRow.item.id]);
          }
        }
        break;
      case "u":
        if (focusedRow) {
          if (focusedRow.kind === "stack") {
            const anyUnread = focusedRow.group.items.some((i) => !i.read_at);
            run(anyUnread ? "read" : "unread", focusedRow.itemIds);
          } else {
            run(focusedRow.item.read_at ? "unread" : "read", [focusedRow.item.id]);
          }
        }
        break;
      case "x":
        if (focusedRow) {
          if (focusedRow.kind === "stack") toggleMany(focusedRow.itemIds);
          else toggle(focusedRow.item.id);
        }
        break;
      case "Enter":
        if (focusedRow && e.target === document.body) {
          if (focusedRow.kind === "stack") openStack(focusedRow.group);
          else openItem(focusedRow.item, focusedRow.group);
        }
        return;
      case "Escape":
        if (effectiveOpened) close();
        return;
      default:
        return;
    }
    e.preventDefault();
  });
  useEffect(() => {
    const handler = (e: KeyboardEvent) => onKey(e);
    window.addEventListener("keydown", handler);
    return () => window.removeEventListener("keydown", handler);
  }, []);

  const show = (next: InboxState, nextHighOnly: boolean, nextWatch = watch) =>
    setParams(filterParams(next, nextHighOnly, nextWatch));

  const chosen = [...selected];
  const hasStack = groups.some((g) => g.stackKey !== null);
  const listCount = hasStack
    ? `${groups.length} ${groups.length === 1 ? "row" : "rows"} (${items.length} events)`
    : `${items.length} item${items.length === 1 ? "" : "s"}`;
  const empty = watch
    ? {
        title: `Nothing from ${watchName ?? "this watch"} here`,
        body: "Remove the filter to see every watch.",
      }
    : highOnly
      ? {
          title: "Nothing high priority here",
          body: "High priority rules bring their events here.",
        }
      : (EMPTY[state] ?? { title: nav.emptyTitle, body: nav.emptyBody });
  const tabsId = useId();

  return (
    <div className="mx-auto flex w-full max-w-6xl flex-col gap-6 px-5 py-8 md:px-10 md:py-12">
      <title>{unread ? `(${unread}) ${nav.label} – gedour` : `${nav.label} – gedour`}</title>
      <div className="flex flex-wrap items-end justify-between gap-4">
        <div className="flex flex-col gap-2">
          <h1 className="font-display text-3xl font-semibold tracking-tight">{nav.label}</h1>
          <p className="max-w-prose text-muted">
            Changes your rules let through, newest first.{" "}
            <span className="hidden text-xs md:inline">
              <kbd className="font-mono">j</kbd>/<kbd className="font-mono">k</kbd> move,{" "}
              <kbd className="font-mono">x</kbd> select, <kbd className="font-mono">u</kbd>{" "}
              read/unread, <kbd className="font-mono">e</kbd> archive.
            </span>
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <div
            role="group"
            aria-label="Show"
            id={tabsId}
            className="inline-flex h-9 rounded-md border border-line bg-surface p-0.5 shadow-xs"
          >
            {TABS.map((t) => (
              <button
                key={t.state}
                type="button"
                aria-pressed={state === t.state}
                aria-describedby={t.state === "all" && read ? `${tabsId}-read` : undefined}
                onClick={() => show(t.state, highOnly)}
                className={cn(
                  "inline-flex items-center gap-1.5 rounded px-3 text-sm font-medium whitespace-nowrap text-muted transition-colors hover:text-ink",
                  state === t.state && "bg-beacon-soft text-ink",
                )}
              >
                {t.label}
                {t.state === "unread" && unread ? (
                  <span className="rounded-full bg-beacon px-1.5 text-[11px] text-surface tabular-nums">
                    {unread}
                  </span>
                ) : null}
                {t.state === "all" && read ? (
                  <>
                    <span aria-hidden className="text-[11px] text-muted tabular-nums">
                      {read}
                    </span>
                    <span id={`${tabsId}-read`} hidden>
                      {read} read
                    </span>
                  </>
                ) : null}
              </button>
            ))}
          </div>
          <Button
            variant="outline"
            aria-pressed={highOnly}
            onClick={() => show(state, !highOnly)}
            className={cn(highOnly && "bg-beacon-soft hover:bg-beacon-soft")}
          >
            <Flag aria-hidden />
            High priority
          </Button>
          {watch && (
            <span className="inline-flex h-9 max-w-64 items-center gap-1 rounded-md border border-line bg-beacon-soft pl-3 text-sm font-medium shadow-xs">
              <span className="truncate" title={watchName ?? undefined}>
                {watchName ?? "Watch filter"}
              </span>
              <Button
                variant="ghost"
                size="icon"
                className="size-8"
                aria-label={watchName ? `Remove filter ${watchName}` : "Remove watch filter"}
                title="Remove filter"
                onClick={() => show(state, highOnly, "")}
              >
                <X aria-hidden />
              </Button>
            </span>
          )}
        </div>
      </div>

      {query.isError && !query.data ? (
        <ErrorState
          title="The inbox could not be loaded."
          error={query.error}
          onRetry={() => void query.refetch()}
        />
      ) : query.isPending ? (
        <ul aria-busy aria-label="Loading inbox" className="flex flex-col gap-2">
          {Array.from({ length: 5 }, (_, i) => (
            <li
              key={i}
              data-testid="inbox-skeleton"
              className="flex items-center gap-4 rounded-xl border border-line bg-surface px-4 py-3.5"
            >
              <span aria-hidden className="size-9 animate-pulse rounded-lg bg-line" />
              <span className="flex flex-1 flex-col gap-2">
                <span aria-hidden className="h-3.5 w-56 animate-pulse rounded bg-line" />
                <span aria-hidden className="h-3 w-32 animate-pulse rounded bg-line" />
              </span>
            </li>
          ))}
        </ul>
      ) : items.length === 0 ? (
        <EmptyState
          title={empty.title}
          body={empty.body}
          action={
            watch ? (
              <Button variant="outline" onClick={() => show(state, highOnly, "")}>
                Show all watches
              </Button>
            ) : state === "archived" ? undefined : rules.data?.length === 0 ? (
              <Button variant="outline" asChild>
                <Link to="/rules">
                  <Telescope aria-hidden />
                  Set up a rule
                </Link>
              </Button>
            ) : state === "unread" && !highOnly && read ? (
              <p className="text-sm text-muted">
                {read} read ·{" "}
                <button
                  type="button"
                  onClick={() => show("all", false)}
                  className="underline-offset-4 hover:text-ink hover:underline"
                >
                  View all
                </button>
              </p>
            ) : undefined
          }
        />
      ) : (
        <div
          className={cn(
            "grid items-start gap-4",
            effectiveOpened && wide && "grid-cols-[minmax(0,1fr)_minmax(18rem,24rem)]",
          )}
        >
          <div className="flex min-w-0 flex-col gap-3">
            <SelectionBar
              count={listCount}
              selected={selected.size}
              total={items.length}
              onSelect={(all) => setSelected(new Set(all ? items.map((i) => i.id) : []))}
            >
              <BulkButton icon={MailOpen} label="Mark read" onClick={() => run("read", chosen)} />
              <BulkButton icon={Mail} label="Mark unread" onClick={() => run("unread", chosen)} />
              {state === "archived" ? (
                <BulkButton
                  icon={ArchiveRestore}
                  label="Unarchive"
                  onClick={() => run("unarchive", chosen)}
                />
              ) : (
                <BulkButton icon={Archive} label="Archive" onClick={() => run("archive", chosen)} />
              )}
            </SelectionBar>
            {dayGroups.map((dg) => (
              <section key={dg.label} aria-label={dg.label} className="flex flex-col gap-1.5">
                <h2 className="px-1 text-xs font-semibold tracking-wide text-muted uppercase">
                  {dg.label}
                </h2>
                <ul
                  aria-label={`Inbox, ${dg.label}`}
                  className="@container/inbox overflow-hidden rounded-xl border border-line bg-surface"
                >
                  {dg.groups.map((g) => {
                    if (g.stackKey === null) {
                      const it = g.lead;
                      const rKey = g.key;
                      return (
                        <InboxRow
                          key={rKey}
                          item={it}
                          focused={curCursor && curFocusKey === rKey}
                          selected={selected.has(it.id)}
                          selecting={selected.size > 0}
                          active={it.id === effectiveOpened?.id}
                          arrived={arrived.has(it.id)}
                          onToggle={() => toggle(it.id)}
                          onOpen={() => openItem(it, g)}
                          onFocus={() => {
                            setFocusKey(rKey);
                            setCursor(true);
                          }}
                          onAction={(a) => run(a, [it.id])}
                          onReadWatch={readWatchOf(it.watch)}
                          filterTo={`?${filterParams(state, highOnly, it.watch.id)}`}
                        />
                      );
                    }
                    const sk = g.stackKey;
                    const isExpanded = curExpanded.has(sk);
                    const stackIds = g.items.map((i) => i.id);
                    const allSelected = stackIds.every((id) => selected.has(id));
                    const someSelected = !allSelected && stackIds.some((id) => selected.has(id));
                    const stackSelected: boolean | "mixed" = allSelected
                      ? true
                      : someSelected
                        ? "mixed"
                        : false;
                    return (
                      <Fragment key={g.key}>
                        <InboxStackRow
                          group={g}
                          stackKey={sk}
                          expanded={isExpanded}
                          focused={curCursor && curFocusKey === g.key}
                          selected={stackSelected}
                          selecting={selected.size > 0}
                          active={!isExpanded && g.items.some((i) => i.id === effectiveOpened?.id)}
                          arrived={g.items.some((i) => arrived.has(i.id))}
                          onToggle={() => toggleMany(stackIds)}
                          onExpandToggle={() => toggleExpand(sk)}
                          onOpen={() => openStack(g)}
                          onFocus={() => {
                            setFocusKey(g.key);
                            setCursor(true);
                          }}
                          onAction={(a) => run(a, stackIds)}
                          onReadWatch={readWatchOf(g.lead.watch)}
                          filterTo={`?${filterParams(state, highOnly, g.lead.watch.id)}`}
                        />
                        {isExpanded &&
                          g.items.map((child) => {
                            const cKey = `item:${child.id}`;
                            return (
                              <InboxChildRow
                                key={cKey}
                                item={child}
                                stackKey={sk}
                                focused={curCursor && curFocusKey === cKey}
                                selected={selected.has(child.id)}
                                selecting={selected.size > 0}
                                active={child.id === effectiveOpened?.id}
                                arrived={arrived.has(child.id)}
                                onToggle={() => toggle(child.id)}
                                onOpen={() => openItem(child, g)}
                                onFocus={() => {
                                  setFocusKey(cKey);
                                  setCursor(true);
                                }}
                                onAction={(a) => run(a, [child.id])}
                              />
                            );
                          })}
                      </Fragment>
                    );
                  })}
                </ul>
              </section>
            ))}
            {query.hasNextPage && (
              <Button
                variant="outline"
                className="self-center"
                disabled={query.isFetchingNextPage}
                onClick={() => void query.fetchNextPage()}
              >
                {query.isFetchingNextPage ? "Loading…" : "Load more"}
              </Button>
            )}
          </div>
          {effectiveOpened && wide && (
            <InboxPanel
              item={effectiveOpened}
              stackItems={effectiveStackItems}
              onClose={close}
              onAction={actOnOpened}
              onStackAction={actOnOpenedStack}
              onSelectUpdate={selectUpdate}
              onReadWatch={readWatchOf(effectiveOpened.watch)}
            />
          )}
        </div>
      )}
      {/* Narrow screens: a modal dialog, which traps focus and gives it back on close. */}
      <Dialog
        open={dialogOpen}
        title={effectiveOpened ? summarizeEvent(effectiveOpened.event).text : ""}
        onClose={close}
        className="w-[calc(100vw-1.5rem)]"
      >
        {effectiveOpened && !wide && (
          <>
            <DetailBody
              item={effectiveOpened}
              stackItems={effectiveStackItems}
              currentUpdateRef={currentUpdateRef}
              onAction={actOnOpened}
              onStackAction={actOnOpenedStack}
              onSelectUpdate={selectUpdate}
              onReadWatch={readWatchOf(effectiveOpened.watch)}
            />
            <DialogActions>
              <Button variant="ghost" ref={closeRef} onClick={close}>
                Close
              </Button>
            </DialogActions>
          </>
        )}
      </Dialog>
    </div>
  );
}

function BulkButton({
  icon: Icon,
  label,
  onClick,
}: {
  icon: LucideIcon;
  label: string;
  onClick: () => void;
}) {
  return (
    <Button variant="ghost" size="sm" onClick={onClick}>
      <Icon aria-hidden />
      {label}
    </Button>
  );
}

function InboxRow({
  item,
  focused,
  selected,
  selecting,
  active,
  arrived,
  onToggle,
  onOpen,
  onFocus,
  onAction,
  onReadWatch,
  filterTo,
}: {
  item: InboxItem;
  focused: boolean;
  selected: boolean;
  selecting: boolean;
  active: boolean;
  arrived: boolean;
  onToggle: () => void;
  onOpen: () => void;
  onFocus: () => void;
  onAction: (a: InboxAction) => void;
  onReadWatch?: () => void;
  filterTo: string;
}) {
  const s = summarizeEvent(item.event);
  // Two watches can publish the same tag: control names carry the watch.
  const label = `${item.watch.name}: ${s.text}`;
  const unread = !item.read_at;
  const at = new Date(item.created_at);
  return (
    <li
      data-unread={unread}
      data-focused={focused}
      className={cn(
        "group relative flex items-center gap-3 border-b border-line px-3 py-2.5 last:border-0",
        unread ? "bg-surface" : "bg-bg/40",
        selected && "bg-beacon-soft/50",
        active && "bg-beacon-soft",
        focused && "shadow-[inset_3px_0_0_var(--beacon)]",
        arrived && "animate-arrive",
      )}
    >
      {/* Above the open button's hit area, like the watch link. */}
      <SelectTile
        label={label}
        selected={selected}
        selecting={selecting}
        onToggle={onToggle}
        className="z-10 size-9"
      >
        <KindIcon kind={item.watch.kind} className="size-9" />
      </SelectTile>
      {/* Container, not viewport, breakpoints: the detail panel narrows the list on wide screens. */}
      <span className="@container flex min-w-0 flex-1 flex-col gap-0.5">
        <span
          className={cn(
            "line-clamp-2 break-all @md:line-clamp-1 @md:break-words",
            unread ? "font-semibold text-ink" : "font-medium text-muted",
          )}
        >
          {/* A link cannot sit in a button: it stacks above the button's row-wide hit area instead. */}
          <Link
            to={filterTo}
            title={item.watch.name}
            aria-label={`Show only ${item.watch.name}`}
            // The padding takes the hit box to 24 px (WCAG 2.5.8) without growing the line.
            className="relative z-10 py-[3px] underline-offset-4 hover:underline focus-visible:underline"
          >
            {item.watch.name}
          </Link>
        </span>
        {/* Not positioned: its ::after covers the whole row, so a click anywhere but a control opens it. */}
        <button
          id={rowId(item.id)}
          type="button"
          onClick={onOpen}
          onFocus={onFocus}
          aria-current={active || undefined}
          aria-describedby={`${rowId(item.id)}-at`}
          className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-left text-sm text-muted outline-none after:absolute after:inset-0 focus-visible:after:outline-2 focus-visible:after:-outline-offset-2 focus-visible:after:outline-beacon @md:flex-nowrap"
        >
          <span className="sr-only">
            {unread && "Unread: "}
            {item.watch.name}{" "}
          </span>
          {/* Four lines when narrow: a long file name must not push the status out of sight. */}
          <span className="line-clamp-4 min-w-0 break-words @md:line-clamp-none @md:truncate">
            {s.text}
          </span>
          {item.priority === "high" && <PriorityBadge />}
        </button>
      </span>
      <time
        id={`${rowId(item.id)}-at`}
        dateTime={item.created_at}
        title={formatAbsolute(at)}
        className="shrink-0 text-xs text-muted tabular-nums"
      >
        {formatRelative(at)}
      </time>
      <span
        aria-hidden
        className={cn("size-2 shrink-0 rounded-full", unread ? "bg-beacon" : "bg-transparent")}
      />
      {/* Pinned to the row's right edge: the next row lands under the pointer at the same spot. */}
      <div
        role="group"
        aria-label={`Actions: ${label}`}
        className="absolute top-1/2 right-2 z-20 hidden -translate-y-1/2 items-center gap-0.5 rounded-md border border-line bg-surface p-0.5 shadow-xs group-hover:flex group-has-[:focus-visible]:flex"
      >
        <Button
          variant="ghost"
          size="icon"
          title={unread ? "Mark as read" : "Mark as unread"}
          aria-label={unread ? "Mark as read" : "Mark as unread"}
          onClick={() => onAction(unread ? "read" : "unread")}
        >
          {unread ? <MailOpen aria-hidden /> : <Mail aria-hidden />}
        </Button>
        <Button
          variant="ghost"
          size="icon"
          title={item.archived_at ? "Unarchive item" : "Archive item"}
          aria-label={item.archived_at ? "Unarchive item" : "Archive item"}
          onClick={() => onAction(item.archived_at ? "unarchive" : "archive")}
        >
          {item.archived_at ? <ArchiveRestore aria-hidden /> : <Archive aria-hidden />}
        </Button>
        <Button
          variant="ghost"
          size="icon"
          title={`Mark all from ${item.watch.name} read`}
          aria-label={`Mark all from ${item.watch.name} read`}
          // Under 28rem the panel or dialog carries the action: the row keeps its text.
          // Not disabled: that would drop the focus to <body>.
          className="@max-md/inbox:hidden aria-disabled:opacity-50"
          aria-disabled={!onReadWatch}
          onClick={onReadWatch}
        >
          <CheckCheck aria-hidden />
        </Button>
      </div>
    </li>
  );
}

function InboxStackRow({
  group,
  stackKey,
  expanded,
  focused,
  selected,
  selecting,
  active,
  arrived,
  onToggle,
  onExpandToggle,
  onOpen,
  onFocus,
  onAction,
  onReadWatch,
  filterTo,
}: {
  group: InboxGroup;
  stackKey: string;
  expanded: boolean;
  focused: boolean;
  selected: boolean | "mixed";
  selecting: boolean;
  active: boolean;
  arrived: boolean;
  onToggle: () => void;
  onExpandToggle: () => void;
  onOpen: () => void;
  onFocus: () => void;
  onAction: (a: InboxAction) => void;
  onReadWatch?: () => void;
  filterTo: string;
}) {
  const { lead, items } = group;
  const count = items.length;
  const summary = summarizeFoldedItem(items);
  const label = `${lead.watch.name}: ${summary}`;
  const anyUnread = items.some((i) => !i.read_at);
  const anyUnarchived = items.some((i) => !i.archived_at);
  const anyHigh = items.some((i) => i.priority === "high");
  const at = new Date(lead.created_at);
  const domId = stackRowId(stackKey);
  return (
    <li
      data-unread={anyUnread}
      data-focused={focused}
      data-stack={stackKey}
      className={cn(
        "group relative flex items-center gap-3 border-b border-line px-3 py-2.5 last:border-0",
        anyUnread ? "bg-surface" : "bg-bg/40",
        selected === true && "bg-beacon-soft/50",
        selected === "mixed" && "bg-beacon-soft/25",
        active && "bg-beacon-soft",
        focused && "shadow-[inset_3px_0_0_var(--beacon)]",
        arrived && "animate-arrive",
      )}
    >
      <SelectTile
        label={label}
        selected={selected}
        selecting={selecting}
        onToggle={onToggle}
        className="z-10 size-9"
      >
        <KindIcon kind={lead.watch.kind} className="size-9" />
      </SelectTile>
      <span className="@container flex min-w-0 flex-1 flex-col gap-0.5">
        {/* pr-12 clears the 3-button hover bar when @md/inbox shows all three actions. */}
        <span className="flex flex-wrap items-center gap-x-2 gap-y-0.5 @md:flex-nowrap @md/inbox:pr-12">
          <span
            className={cn(
              "line-clamp-2 min-w-0 break-all @md:line-clamp-1 @md:break-words",
              anyUnread ? "font-semibold text-ink" : "font-medium text-muted",
            )}
          >
            <Link
              to={filterTo}
              title={lead.watch.name}
              aria-label={`Show only ${lead.watch.name}`}
              className="relative z-10 py-[3px] underline-offset-4 hover:underline focus-visible:underline"
            >
              {lead.watch.name}
            </Link>
          </span>
          <button
            type="button"
            aria-expanded={expanded}
            aria-label={`${count} updates: ${label}`}
            onClick={onExpandToggle}
            className="relative z-10 inline-flex min-h-6 shrink-0 items-center gap-1 rounded-full border border-line bg-bg px-2 py-0.5 text-xs font-medium whitespace-nowrap text-muted transition-colors hover:border-beacon/50 hover:text-ink focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-beacon"
          >
            {expanded ? (
              <ChevronDown aria-hidden className="size-3.5" />
            ) : (
              <ChevronRight aria-hidden className="size-3.5" />
            )}
            <span className="tabular-nums">{count} updates</span>
          </button>
        </span>
        <button
          id={domId}
          type="button"
          onClick={onOpen}
          onFocus={onFocus}
          aria-current={active || undefined}
          aria-describedby={`${domId}-at`}
          className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-left text-sm text-muted outline-none after:absolute after:inset-0 focus-visible:after:outline-2 focus-visible:after:-outline-offset-2 focus-visible:after:outline-beacon @md:flex-nowrap"
        >
          <span className="sr-only">
            {anyUnread && "Unread: "}
            {lead.watch.name}{" "}
          </span>
          <span className="line-clamp-4 min-w-0 break-words @md:line-clamp-2">{summary}</span>
          {anyHigh && <PriorityBadge />}
        </button>
      </span>
      <time
        id={`${domId}-at`}
        dateTime={lead.created_at}
        title={formatAbsolute(at)}
        className="shrink-0 text-xs text-muted tabular-nums"
      >
        {formatRelative(at)}
      </time>
      <span
        aria-hidden
        className={cn("size-2 shrink-0 rounded-full", anyUnread ? "bg-beacon" : "bg-transparent")}
      />
      <div
        role="group"
        aria-label={`Actions: ${label}`}
        className="absolute top-1/2 right-2 z-20 hidden -translate-y-1/2 items-center gap-0.5 rounded-md border border-line bg-surface p-0.5 shadow-xs group-hover:flex group-has-[:focus-visible]:flex"
      >
        <Button
          variant="ghost"
          size="icon"
          title={anyUnread ? `Mark ${count} as read` : `Mark ${count} as unread`}
          aria-label={anyUnread ? `Mark ${count} as read` : `Mark ${count} as unread`}
          onClick={() => onAction(anyUnread ? "read" : "unread")}
        >
          {anyUnread ? <MailOpen aria-hidden /> : <Mail aria-hidden />}
        </Button>
        <Button
          variant="ghost"
          size="icon"
          title={anyUnarchived ? `Archive ${count} items` : `Unarchive ${count} items`}
          aria-label={anyUnarchived ? `Archive ${count} items` : `Unarchive ${count} items`}
          onClick={() => onAction(anyUnarchived ? "archive" : "unarchive")}
        >
          {anyUnarchived ? <Archive aria-hidden /> : <ArchiveRestore aria-hidden />}
        </Button>
        <Button
          variant="ghost"
          size="icon"
          title={`Mark all from ${lead.watch.name} read`}
          aria-label={`Mark all from ${lead.watch.name} read`}
          className="@max-md/inbox:hidden aria-disabled:opacity-50"
          aria-disabled={!onReadWatch}
          onClick={onReadWatch}
        >
          <CheckCheck aria-hidden />
        </Button>
      </div>
    </li>
  );
}

function InboxChildRow({
  item,
  stackKey,
  focused,
  selected,
  selecting,
  active,
  arrived,
  onToggle,
  onOpen,
  onFocus,
  onAction,
}: {
  item: InboxItem;
  stackKey: string;
  focused: boolean;
  selected: boolean;
  selecting: boolean;
  active: boolean;
  arrived: boolean;
  onToggle: () => void;
  onOpen: () => void;
  onFocus: () => void;
  onAction: (a: InboxAction) => void;
}) {
  const s = summarizeEvent(item.event);
  const label = `${item.watch.name}: ${s.text}`;
  const unread = !item.read_at;
  const at = new Date(item.created_at);
  return (
    <li
      data-unread={unread}
      data-focused={focused}
      data-child-of={stackKey}
      className={cn(
        "group relative flex min-h-11 items-center gap-3 border-b border-line bg-bg/30 py-1.5 pr-3 pl-10 last:border-0",
        selected && "bg-beacon-soft/50",
        active && "bg-beacon-soft",
        focused && "shadow-[inset_3px_0_0_var(--beacon)]",
        arrived && "animate-arrive",
      )}
    >
      <SelectTile
        label={label}
        selected={selected}
        selecting={selecting}
        alwaysVisible
        onToggle={onToggle}
        className="z-10 size-6"
      />
      <button
        id={rowId(item.id)}
        type="button"
        onClick={onOpen}
        onFocus={onFocus}
        aria-current={active || undefined}
        aria-describedby={`${rowId(item.id)}-at`}
        className="@container flex min-w-0 flex-1 flex-wrap items-center gap-x-2 gap-y-1 text-left text-sm outline-none after:absolute after:inset-0 focus-visible:after:outline-2 focus-visible:after:-outline-offset-2 focus-visible:after:outline-beacon @md:flex-nowrap"
      >
        <span className="sr-only">
          {unread && "Unread: "}
          {item.watch.name}{" "}
        </span>
        <span
          className={cn(
            "line-clamp-3 min-w-0 break-words @md:line-clamp-none @md:truncate",
            unread ? "font-medium text-ink" : "text-muted",
          )}
        >
          {s.text}
        </span>
        {item.priority === "high" && <PriorityBadge />}
      </button>
      <time
        id={`${rowId(item.id)}-at`}
        dateTime={item.created_at}
        title={formatAbsolute(at)}
        className="shrink-0 text-xs text-muted tabular-nums"
      >
        {formatRelative(at)}
      </time>
      <span
        aria-hidden
        className={cn("size-2 shrink-0 rounded-full", unread ? "bg-beacon" : "bg-transparent")}
      />
      <div
        role="group"
        aria-label={`Actions: ${label}`}
        className="absolute top-1/2 right-2 z-20 hidden -translate-y-1/2 items-center gap-0.5 rounded-md border border-line bg-surface p-0.5 shadow-xs group-hover:flex group-has-[:focus-visible]:flex"
      >
        <Button
          variant="ghost"
          size="icon"
          className="size-7"
          title={unread ? "Mark as read" : "Mark as unread"}
          aria-label={unread ? "Mark as read" : "Mark as unread"}
          onClick={() => onAction(unread ? "read" : "unread")}
        >
          {unread ? <MailOpen aria-hidden /> : <Mail aria-hidden />}
        </Button>
        <Button
          variant="ghost"
          size="icon"
          className="size-7"
          title={item.archived_at ? "Unarchive item" : "Archive item"}
          aria-label={item.archived_at ? "Unarchive item" : "Archive item"}
          onClick={() => onAction(item.archived_at ? "unarchive" : "archive")}
        >
          {item.archived_at ? <ArchiveRestore aria-hidden /> : <Archive aria-hidden />}
        </Button>
      </div>
    </li>
  );
}

// Payload lists of names, shown comma-separated and hidden when empty.
const LISTS = new Set(["cves", "labels"]);

// Advisory fields advisoryRows shows first (it sets their order); the other fields keep the generic rows.
const ADVISORY_ROWS = new Set([
  "summary",
  "severity",
  "cve_id",
  "cvss_score",
  "cvss_vector",
  "cwes",
  "vulnerabilities",
]);

const text = (v: unknown) => (typeof v === "string" ? v : v == null ? "" : JSON.stringify(v));

/** One affected package: "example.com/app (go): < 1.2.3, patched in 1.2.3". */
function vulnerabilityLine(v: unknown): string {
  const r = (v ?? {}) as Record<string, unknown>;
  const head = [text(r.package), text(r.ecosystem) && `(${text(r.ecosystem)})`]
    .filter(Boolean)
    .join(" ");
  const fix = text(r.patched) ? `patched in ${text(r.patched)}` : "no patch";
  const tail = [text(r.vulnerable), fix].filter(Boolean).join(", ");
  return head ? `${head}: ${tail}` : tail;
}

function advisoryRows(p: Record<string, unknown>): [string, string][] {
  const rows: [string, string][] = [
    ["summary", text(p.summary)],
    ["severity", text(p.severity)],
    ["cve_id", text(p.cve_id)],
  ];
  if (text(p.cvss_vector) !== "") {
    rows.push(["cvss_score", text(p.cvss_score)], ["cvss_vector", text(p.cvss_vector)]);
  }
  if (Array.isArray(p.cwes) && p.cwes.length > 0) rows.push(["cwes", p.cwes.map(text).join(", ")]);
  if (Array.isArray(p.vulnerabilities) && p.vulnerabilities.length > 0) {
    rows.push(["vulnerabilities", p.vulnerabilities.map(vulnerabilityLine).join("\n")]);
  }
  return rows;
}

function payloadRows(type: string, payload: Record<string, unknown>): [string, string][] {
  const advisory = type.startsWith("advisory.");
  const generic = Object.entries(payload)
    .filter(
      ([k, v]) =>
        k !== "url" &&
        k !== "body" &&
        !(LISTS.has(k) && isEmptyList(v)) &&
        !(advisory && ADVISORY_ROWS.has(k)),
    )
    .map(([k, v]): [string, string] => [
      k,
      LISTS.has(k) && Array.isArray(v) ? v.join(", ") : text(v),
    ]);
  return advisory ? [...advisoryRows(payload), ...generic] : generic;
}

const isEmptyList = (v: unknown) => Array.isArray(v) && v.length === 0;

function InboxPanel({
  item,
  stackItems,
  onClose,
  onAction,
  onStackAction,
  onSelectUpdate,
  onReadWatch,
}: {
  item: InboxItem;
  stackItems: InboxItem[];
  onClose: () => void;
  onAction: (a: InboxAction) => void;
  onStackAction: (a: InboxAction) => void;
  onSelectUpdate: (u: InboxItem) => void;
  onReadWatch?: () => void;
}) {
  const titleId = useId();
  return (
    <aside
      aria-labelledby={titleId}
      className="sticky top-[calc(var(--shell-top)+1rem)] flex max-h-[calc(100dvh-var(--shell-top)-2rem)] flex-col gap-4 overflow-y-auto rounded-xl border border-line bg-surface p-5"
    >
      <div className="flex items-start gap-3">
        <h2 id={titleId} className="sr-only">
          {summarizeEvent(item.event).text}
        </h2>
        <div className="flex-1">
          <DetailHeader item={item} />
        </div>
        <Button variant="ghost" size="icon" aria-label="Close details" onClick={onClose}>
          <X aria-hidden />
        </Button>
      </div>
      <DetailBody
        item={item}
        stackItems={stackItems}
        onAction={onAction}
        onStackAction={onStackAction}
        onSelectUpdate={onSelectUpdate}
        onReadWatch={onReadWatch}
      />
    </aside>
  );
}

function DetailHeader({ item }: { item: InboxItem }) {
  const s = summarizeEvent(item.event);
  return (
    <div className="flex items-start gap-3">
      <KindIcon kind={item.watch.kind} />
      <div className="flex min-w-0 flex-1 flex-col gap-1">
        <span
          className={cn("w-fit rounded px-1.5 py-px text-xs ring-1 ring-inset", TONE_CLASS[s.tone])}
        >
          {s.badge}
        </span>
        <p aria-hidden className="font-display text-lg leading-snug font-semibold break-words">
          {s.text}
        </p>
      </div>
    </div>
  );
}

function DetailBody({
  item,
  stackItems,
  currentUpdateRef,
  onAction,
  onStackAction,
  onSelectUpdate,
  onReadWatch,
}: {
  item: InboxItem;
  stackItems: InboxItem[];
  currentUpdateRef?: RefObject<HTMLButtonElement | null>;
  onAction: (a: InboxAction) => void;
  onStackAction: (a: InboxAction) => void;
  onSelectUpdate: (u: InboxItem) => void;
  onReadWatch?: () => void;
}) {
  const s = summarizeEvent(item.event);
  const rows = payloadRows(item.event.type, item.event.payload);
  const notes = item.event.payload.body;
  const n = stackItems.length;
  const anyUnread = stackItems.some((i) => !i.read_at);
  const anyUnarchived = stackItems.some((i) => !i.archived_at);
  return (
    <div className="flex flex-col gap-4">
      {n >= 2 && (
        <section
          aria-label={`Updates (${n})`}
          className="flex flex-col gap-2 rounded-lg border border-line bg-bg/50 p-3"
        >
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h3 className="text-xs font-semibold tracking-wide text-muted uppercase">
              Updates ({n})
            </h3>
            <div
              role="group"
              aria-label={`Stack actions (${n} updates)`}
              className="flex flex-wrap items-center gap-1"
            >
              <Button
                variant="outline"
                size="sm"
                onClick={() => onStackAction(anyUnread ? "read" : "unread")}
              >
                {anyUnread ? <MailOpen aria-hidden /> : <Mail aria-hidden />}
                {anyUnread ? `Mark all ${n} read` : `Mark all ${n} unread`}
              </Button>
              <Button
                variant="outline"
                size="sm"
                onClick={() => onStackAction(anyUnarchived ? "archive" : "unarchive")}
              >
                {anyUnarchived ? <Archive aria-hidden /> : <ArchiveRestore aria-hidden />}
                {anyUnarchived ? `Archive all ${n}` : `Unarchive all ${n}`}
              </Button>
            </div>
          </div>
          <ul
            aria-label={`Updates (${n})`}
            className="flex max-h-48 flex-col divide-y divide-line overflow-y-auto rounded-md border border-line bg-surface"
          >
            {stackItems.map((u) => {
              const us = summarizeEvent(u.event);
              const uUnread = !u.read_at;
              const uAt = new Date(u.created_at);
              const current = u.id === item.id;
              return (
                <li key={u.id}>
                  <button
                    ref={current ? currentUpdateRef : undefined}
                    type="button"
                    aria-current={current || undefined}
                    onClick={() => onSelectUpdate(u)}
                    className={cn(
                      "flex w-full items-center gap-2 px-2.5 py-2 text-left text-xs transition-colors hover:bg-line/40 focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-beacon",
                      current && "bg-beacon-soft font-medium text-ink",
                      !current && (uUnread ? "text-ink" : "text-muted"),
                    )}
                  >
                    <span
                      aria-hidden
                      className={cn(
                        "size-1.5 shrink-0 rounded-full",
                        uUnread ? "bg-beacon" : "bg-transparent",
                      )}
                    />
                    <span className="min-w-0 flex-1 truncate">{us.text}</span>
                    <time
                      dateTime={u.created_at}
                      title={formatAbsolute(uAt)}
                      className="shrink-0 text-[11px] text-muted tabular-nums"
                    >
                      {formatRelative(uAt)}
                    </time>
                  </button>
                </li>
              );
            })}
          </ul>
        </section>
      )}
      {item.priority === "high" && <PriorityBadge />}
      <dl className="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-2 text-sm">
        <dt className="text-muted">Watch</dt>
        <dd className="min-w-0 truncate">
          <Link
            to={`/watches/${item.watch.id}`}
            className="font-medium underline-offset-4 hover:underline"
          >
            {item.watch.name}
          </Link>
        </dd>
        <dt className="text-muted">Event</dt>
        <dd className="font-mono text-xs">{item.event.type}</dd>
        <dt className="text-muted">Arrived</dt>
        <dd>
          <Timestamp at={item.created_at} />
        </dd>
        {item.event.occurred_at && (
          <>
            <dt className="text-muted">Upstream</dt>
            <dd>
              <Timestamp at={item.event.occurred_at} />
            </dd>
          </>
        )}
      </dl>
      {rows.length > 0 && (
        <section aria-label="Details" className="rounded-lg bg-bg p-3">
          <dl className="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1.5 text-xs">
            {rows.map(([k, v]) => (
              <div key={k} className="contents">
                <dt className="font-mono text-muted">{k}</dt>
                <dd
                  className={cn(
                    "min-w-0 font-mono break-words",
                    k === "vulnerabilities" && "whitespace-pre-line",
                  )}
                >
                  {v}
                </dd>
              </div>
            ))}
          </dl>
        </section>
      )}
      {typeof notes === "string" && notes !== "" && (
        // Keyed by item: a disclosure opened on one item starts closed on the next.
        <details key={item.id} className="rounded-lg bg-bg p-3 text-xs">
          <summary className="cursor-pointer text-muted">
            {item.event.type.startsWith("advisory.") ? "Description" : "Release notes"}
          </summary>
          <pre className="mt-2 font-mono break-words whitespace-pre-wrap">{notes}</pre>
        </details>
      )}
      <div className="flex flex-wrap gap-2">
        {s.url && (
          <Button variant="primary" asChild>
            <a href={s.url} target="_blank" rel="noreferrer noopener">
              <ExternalLink aria-hidden />
              Open upstream
            </a>
          </Button>
        )}
        <Button variant="outline" asChild>
          <Link to={`/watches/${item.watch.id}`}>
            <Telescope aria-hidden />
            Open watch
          </Link>
        </Button>
        <Button variant="outline" onClick={() => onAction(item.read_at ? "unread" : "read")}>
          {item.read_at ? <Mail aria-hidden /> : <MailOpen aria-hidden />}
          {item.read_at ? "Mark unread" : "Mark read"}
        </Button>
        <Button
          variant="outline"
          onClick={() => onAction(item.archived_at ? "unarchive" : "archive")}
        >
          {item.archived_at ? <ArchiveRestore aria-hidden /> : <Archive aria-hidden />}
          {item.archived_at ? "Unarchive" : "Archive"}
        </Button>
        <Button
          variant="outline"
          className="max-w-full aria-disabled:opacity-50"
          title={`Mark all from ${item.watch.name} read`}
          aria-disabled={!onReadWatch}
          onClick={onReadWatch}
        >
          <CheckCheck aria-hidden />
          <span className="min-w-0 truncate">Mark all from {item.watch.name} read</span>
        </Button>
      </div>
    </div>
  );
}
