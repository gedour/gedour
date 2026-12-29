import type { InboxItem, WatchEvent } from "@/types/api";

export type EventTone = "release" | "change" | "good" | "bad" | "neutral";
export type FoldableKind = "pr" | "mr" | "issue" | "discussion";

export interface FoldableKey {
  kind: FoldableKind;
  number: number;
  key: string;
}

export interface EventSummary {
  /** Short type label for the badge, e.g. "Published". */
  badge: string;
  tone: EventTone;
  /** Human sentence, e.g. "v1.24.0 published", "MR !12 merged". */
  text: string;
  /** Upstream page, when the event carries one. */
  url?: string;
}

const str = (v: unknown) => (typeof v === "string" ? v : v == null ? "" : JSON.stringify(v));

const REVIEW: Record<string, string> = {
  approved: "approved",
  changes_requested: "changes requested",
  review_required: "review required",
  none: "no review",
};
const CI: Record<string, string> = {
  success: "passing",
  failure: "failing",
  pending: "running",
  none: "none",
};

const GOOD = new Set(["approved", "success", "merged"]);
const BAD = new Set(["failure", "failed", "changes_requested", "canceled", "closed"]);

function tone(to: string): EventTone {
  if (GOOD.has(to)) return "good";
  if (BAD.has(to)) return "bad";
  return "change";
}

/** opened→closed reads "closed", closed→open(ed) "reopened". */
function transition(from: string, to: string): string {
  if ((to === "open" || to === "opened") && (from === "closed" || from === "locked")) {
    return "reopened";
  }
  return to === "open" ? "opened" : to;
}

interface Approvals {
  approved?: boolean;
  count?: number;
}

// GitHub's reaction kinds and their emoji, in GitHub's order (pkg/notify/message.go reactions).
const REACTIONS: [string, string][] = [
  ["+1", "👍"],
  ["-1", "👎"],
  ["laugh", "😄"],
  ["hooray", "🎉"],
  ["confused", "😕"],
  ["heart", "❤️"],
  ["rocket", "🚀"],
  ["eyes", "👀"],
];
const REACTED_ON: Record<string, string> = {
  "issue.reacted": "issue #",
  "pr.reacted": "PR #",
  "discussion.reacted": "discussion #",
};

function plural(n: number, word: string) {
  return `${n} ${word}${n === 1 ? "" : "s"}`;
}

/** The collector stops counting missed runs at 1000 (pkg/collect/schedules.go maxMissed). */
export function missedCount(n: number) {
  return n >= 1000 ? "1000+" : String(n);
}

/** GitHub's disabled_inactivity reads "inactivity" (pkg/notify/message.go disabledReason). */
const disabledReason = (state: string) => state.replace(/^disabled_/, "").replaceAll("_", " ");

/** An RFC 3339 payload time in UTC to the minute, anything else as is (pkg/notify/message.go when). */
function when(v: unknown): string {
  const s = str(v);
  const t = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$/.test(s)
    ? new Date(s)
    : null;
  return t && !Number.isNaN(t.getTime())
    ? `${t.toISOString().slice(0, 16).replace("T", " ")} UTC`
    : s;
}

/** Go's path.Base: the last element, "." for an empty path. */
function baseName(p: string): string {
  const t = p.replace(/\/+$/, "");
  if (t === "") return p ? "/" : ".";
  return t.slice(t.lastIndexOf("/") + 1);
}

export function summarizeEvent(e: WatchEvent): EventSummary {
  const p = e.payload;
  const url = typeof p.url === "string" && /^https?:\/\//.test(p.url) ? p.url : undefined;
  const from = str(p.from);
  const to = str(p.to);
  const pr = `PR #${str(p.number)}`;
  const mr = `MR !${str(p.iid)}`;
  const issue = `Issue #${str(p.number)}`;
  const discussion = `Discussion #${str(p.number)}`;
  const item = e.type.startsWith("discussion.") ? discussion : issue;
  const workflow = baseName(str(p.path));
  switch (e.type) {
    case "release.published":
      return {
        badge: "Published",
        tone: "release",
        text: `${str(p.tag)} published${p.prerelease ? " (pre-release)" : ""}`,
        url,
      };
    case "release.promoted":
      return { badge: "Promoted", tone: "release", text: `${str(p.tag)} promoted to release`, url };
    case "pr.state_changed":
    case "mr.state_changed": {
      const t = transition(from, to);
      return {
        badge: "State",
        tone: tone(t),
        text: `${e.type.startsWith("pr") ? pr : mr} ${t}`,
        url,
      };
    }
    case "pr.draft_changed":
    case "mr.draft_changed":
      return {
        badge: "Draft",
        tone: "change",
        text: `${e.type.startsWith("pr") ? pr : mr} ${p.to ? "converted to draft" : "marked ready for review"}`,
        url,
      };
    case "pr.review_changed":
      return {
        badge: "Review",
        tone: tone(to),
        text: `${pr} review: ${REVIEW[to] ?? to}`,
        url,
      };
    case "pr.ci_changed":
      return { badge: "CI", tone: tone(to), text: `${pr} CI ${CI[to] ?? to}`, url };
    case "pr.commented":
      return { badge: "Comment", tone: "change", text: `${pr} commented by ${str(p.author)}`, url };
    case "issue.opened":
      return {
        badge: "New issue",
        tone: "change",
        text: `${issue} opened by ${str(p.author)}`,
        url,
      };
    case "issue.state_changed":
    case "discussion.state_changed": {
      const t = transition(from, to);
      const reason = str(p.state_reason).replaceAll("_", " ");
      return {
        badge: "State",
        // Closed as completed (resolved for a discussion) is the happy ending; other reasons keep the closed tone.
        tone:
          t === "closed" && (p.state_reason === "completed" || p.state_reason === "resolved")
            ? "good"
            : tone(t),
        text: `${item} ${t}${t === "closed" && reason ? ` (${reason})` : ""}`,
        url,
      };
    }
    case "issue.labels_changed":
    case "discussion.labels_changed": {
      const labels = Array.isArray(p.to) ? p.to.map(str) : [];
      return {
        badge: "Labels",
        tone: "change",
        text: `${item} labels: ${labels.length ? labels.join(", ") : "none"}`,
        url,
      };
    }
    case "issue.commented":
      return {
        badge: "Comment",
        tone: "change",
        text: `${issue} commented by ${str(p.author)}`,
        url,
      };
    case "pr.opened":
      return { badge: "New PR", tone: "change", text: `${pr} opened by ${str(p.author)}`, url };
    case "mr.opened":
      return { badge: "New MR", tone: "change", text: `${mr} opened by ${str(p.author)}`, url };
    case "discussion.opened":
      return {
        badge: "New discussion",
        tone: "change",
        text: `${discussion} opened by ${str(p.author)}`,
        url,
      };
    case "advisory.published": {
      const tags = [str(p.cve_id), str(p.severity)].filter(Boolean).join(", ");
      return {
        badge: "Advisory",
        tone: "bad",
        text: `Advisory ${str(p.ghsa_id)}${tags ? ` (${tags})` : ""}`,
        url,
      };
    }
    case "advisory.cve_assigned":
      return {
        badge: "CVE assigned",
        tone: "bad",
        text: `${str(p.cve_id)} assigned to advisory ${str(p.ghsa_id)}`,
        url,
      };
    case "discussion.answer_changed":
      return {
        badge: "Answer",
        tone: to ? "good" : "change",
        text: `Answer ${to ? "chosen" : "removed"} on discussion #${str(p.number)}`,
        url,
      };
    case "discussion.commented":
      return {
        badge: "Comment",
        tone: "change",
        text: `${discussion} ${p.reply_to ? "reply" : "commented"} by ${str(p.author)}`,
        url,
      };
    case "issue.reacted":
    case "pr.reacted":
    case "discussion.reacted": {
      const added = (p.added ?? {}) as Record<string, number>;
      const rises = REACTIONS.filter(([k]) => (added[k] ?? 0) > 0).map(
        ([k, emoji]) => `+${added[k]} ${emoji}`,
      );
      const on = `${REACTED_ON[e.type]}${str(p.number)}`;
      return {
        badge: "Reactions",
        tone: "change",
        text: `${rises.join(" ")} on ${p.target === "comment" ? `a comment of ${on}` : on}`,
        url,
      };
    }
    case "mr.approval_changed": {
      const a = (p.to ?? {}) as Approvals;
      const count = plural(a.count ?? 0, "approval");
      return {
        badge: "Approval",
        tone: a.approved ? "good" : "change",
        text: a.approved ? `${mr} approved (${count})` : `${mr} not approved (${count})`,
        url,
      };
    }
    case "mr.pipeline_changed":
      return { badge: "Pipeline", tone: tone(to), text: `${mr} pipeline ${to}`, url };
    case "tag.created":
      return {
        badge: "New tag",
        tone: "release",
        text: `tag ${str(p.tag)} created${p.highest ? " (new highest)" : ""}`,
      };
    case "tag.removed":
      return { badge: "Removed", tone: "neutral", text: `tag ${str(p.tag)} removed` };
    case "schedule.disabled":
      return {
        badge: "Disabled",
        tone: "bad",
        text: `Scheduled workflow ${workflow} disabled (${disabledReason(str(p.state))})`,
        url,
      };
    case "schedule.enabled":
      return {
        badge: "Enabled",
        tone: "good",
        text: `Scheduled workflow ${workflow} enabled`,
        url,
      };
    case "schedule.stale": {
      const n = typeof p.missed === "number" ? Math.trunc(p.missed) : 0;
      const missed = n >= 1000 ? `${missedCount(n)} runs` : plural(n, "run");
      // The oldest missed time: the count may start after last_alive_at, at the workflow's last edit.
      const since = when(p.expected_at);
      return {
        badge: "Stale",
        tone: "bad",
        text: `${workflow} missed ${missed}${since ? ` since ${since}` : ""}`,
        url,
      };
    }
    case "schedule.recovered":
      return {
        badge: "Recovered",
        tone: "good",
        text: `Scheduled workflow ${workflow} runs again`,
        url,
      };
    case "schedule.reenabled":
      return {
        badge: "Re-enabled",
        tone: "good",
        text: `Scheduled workflow ${workflow} re-enabled after ${disabledReason(from)}`,
        url,
      };
    case "schedule.disable_soon": {
      // A warning turned on, or seen, after the cutoff: "turn off on" a past date would read wrong.
      const past = Date.parse(str(p.disable_at)) <= Date.parse(e.observed_at);
      return {
        badge: "Turning off",
        tone: "bad",
        text: past
          ? `Scheduled workflows of ${str(p.repo)} are past the 60-day cutoff since ${when(p.disable_at)}`
          : `Scheduled workflows of ${str(p.repo)} turn off on ${when(p.disable_at)} without a commit`,
        url,
      };
    }
    default:
      return { badge: e.type, tone: "neutral", text: e.type, url };
  }
}

function intVal(v: unknown): number {
  return typeof v === "number" && Number.isFinite(v) ? Math.trunc(v) : 0;
}

function reactionParts(p: Record<string, unknown>): string[] {
  const added =
    p.added && typeof p.added === "object" ? (p.added as Record<string, unknown>) : undefined;
  if (!added) return [];
  const parts: string[] = [];
  for (const [k, emoji] of REACTIONS) {
    const n = intVal(added[k]);
    if (n > 0) parts.push(`+${n} ${emoji}`);
  }
  return parts;
}

function reactionSum(p: Record<string, unknown>): number {
  const added =
    p.added && typeof p.added === "object" ? (p.added as Record<string, unknown>) : undefined;
  if (!added) return 0;
  let total = 0;
  for (const v of Object.values(added)) {
    const n = intVal(v);
    if (n > 0) total += n;
  }
  return total;
}

function foldableEvent(
  event: Pick<WatchEvent, "type" | "payload">,
): { kind: FoldableKind; number: number } | null {
  const dot = event.type.indexOf(".");
  if (dot <= 0 || dot === event.type.length - 1) return null;
  const prefix = event.type.slice(0, dot);
  let field: "number" | "iid";
  if (prefix === "pr" || prefix === "issue" || prefix === "discussion") {
    field = "number";
  } else if (prefix === "mr") {
    field = "iid";
  } else {
    return null;
  }
  const n = event.payload[field];
  if (typeof n !== "number" || !Number.isSafeInteger(n) || n <= 0) return null;
  return { kind: prefix, number: n };
}

/**
 * Returns the folding identity for numbered item events (pr/mr/issue/discussion), or null for
 * events that never fold. Mirrors pkg/notify/message.go FoldableItem.
 */
export function foldableItemKey(
  watchId: string,
  event: Pick<WatchEvent, "type" | "payload">,
): FoldableKey | null {
  const info = foldableEvent(event);
  if (!info) return null;
  return { kind: info.kind, number: info.number, key: `${watchId}-${info.kind}-${info.number}` };
}

function itemLabel(kind: FoldableKind, num: number): string {
  switch (kind) {
    case "pr":
      return `PR #${num}`;
    case "mr":
      return `MR !${num}`;
    case "issue":
      return `Issue #${num}`;
    case "discussion":
      return `Discussion #${num}`;
  }
}

function foldClause(e: WatchEvent): string {
  const p = e.payload;
  const from = str(p.from);
  const to = str(p.to);
  switch (e.type) {
    case "pr.opened":
    case "mr.opened":
    case "issue.opened":
    case "discussion.opened":
      return `opened by ${str(p.author)}`;
    case "pr.state_changed":
    case "mr.state_changed":
      return transition(from, to);
    case "issue.state_changed":
    case "discussion.state_changed": {
      const t = transition(from, to);
      const r = str(p.state_reason);
      return t === "closed" && r !== "" ? `${t} (${r.replaceAll("_", " ")})` : t;
    }
    case "pr.draft_changed":
    case "mr.draft_changed":
      return p.to === true ? "converted to draft" : "marked ready for review";
    case "pr.review_changed":
      return `review: ${REVIEW[to] ?? to}`;
    case "pr.ci_changed":
      return `CI ${CI[to] ?? to}`;
    case "mr.approval_changed": {
      const a = (p.to && typeof p.to === "object" ? p.to : {}) as Approvals;
      const count = plural(intVal(a.count), "approval");
      return a.approved === true ? `approved (${count})` : `not approved (${count})`;
    }
    case "mr.pipeline_changed":
      return `pipeline ${to}`;
    case "issue.labels_changed":
    case "discussion.labels_changed": {
      const names = Array.isArray(p.to) ? p.to.map(str) : [];
      return names.length === 0 ? "labels (none)" : `labels (${names.join(", ")})`;
    }
    case "discussion.answer_changed":
      return to === "" ? "answer removed" : "answer chosen";
    default:
      return e.type;
  }
}

/**
 * Condenses a newest-first stack of events for one item into "<Item label> <clauses>", matching
 * pkg/notify/message.go summarizeFolded. Single-item input falls back to summarizeEvent().text.
 */
export function summarizeFoldedItem(items: Pick<InboxItem, "event">[]): string {
  const first = items[0];
  if (!first) return "";
  if (items.length === 1) return summarizeEvent(first.event).text;
  const info = foldableEvent(first.event);
  if (!info) return summarizeEvent(first.event).text;

  const byKey = new Map<string, number>();
  const clauses: { pos: number; text: string }[] = [];
  const set = (key: string, pos: number, text: string) => {
    const idx = byKey.get(key);
    if (idx !== undefined) {
      const existing = clauses[idx];
      if (existing) {
        existing.pos = pos;
        existing.text = text;
      }
      return;
    }
    byKey.set(key, clauses.length);
    clauses.push({ pos, text });
  };

  let comments = 0;
  let reacts = 0;
  let reactTotal = 0;
  // Match Go digests (ORDER BY e.observed_at, e.id); reverse first so ties keep oldest-first arrival order.
  const chrono = [...items].reverse().sort((a, b) => {
    const ta = Date.parse(a.event.observed_at);
    const tb = Date.parse(b.event.observed_at);
    if (!Number.isNaN(ta) && !Number.isNaN(tb) && ta !== tb) return ta - tb;
    if (a.event.observed_at !== b.event.observed_at) {
      return a.event.observed_at.localeCompare(b.event.observed_at);
    }
    return a.event.id - b.event.id;
  });
  for (let i = 0; i < chrono.length; i++) {
    const entry = chrono[i];
    if (!entry) continue;
    const e = entry.event;
    switch (e.type) {
      case "pr.commented":
      case "mr.commented":
      case "issue.commented":
      case "discussion.commented":
        comments++;
        if (comments === 1) {
          if (e.type === "discussion.commented" && str(e.payload.reply_to) !== "") {
            set("commented", i, `reply by ${str(e.payload.author)}`);
          } else {
            set("commented", i, `commented by ${str(e.payload.author)}`);
          }
        } else {
          set("commented", i, plural(comments, "comment"));
        }
        break;
      case "pr.reacted":
      case "mr.reacted":
      case "issue.reacted":
      case "discussion.reacted":
        reacts++;
        reactTotal += reactionSum(e.payload);
        if (reacts === 1) {
          const parts = reactionParts(e.payload);
          if (parts.length > 0) set("reacted", i, parts.join(" "));
          else if (reactTotal > 0) set("reacted", i, plural(reactTotal, "reaction"));
          else set("reacted", i, "reacted");
        } else {
          set("reacted", i, plural(reactTotal, "reaction"));
        }
        break;
      default:
        set(e.type, i, foldClause(e));
        break;
    }
  }
  clauses.sort((a, b) => a.pos - b.pos);
  return `${itemLabel(info.kind, info.number)} ${clauses.map((c) => c.text).join(", ")}`;
}

export const TONE_CLASS: Record<EventTone, string> = {
  release: "bg-beacon-soft text-ink ring-beacon/30",
  change: "bg-sky-500/10 text-sky-800 ring-sky-600/25 dark:text-sky-300",
  good: "bg-emerald-500/10 text-emerald-800 ring-emerald-600/25 dark:text-emerald-300",
  bad: "bg-rose-500/10 text-rose-800 ring-rose-600/25 dark:text-rose-300",
  neutral: "bg-line/60 text-muted ring-line",
};
