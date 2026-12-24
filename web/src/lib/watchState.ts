import type { WatchKind } from "@/types/api";

// Mirrors of the collectors' normalized states (pkg/collect): the API types them as unknown.
export interface Release {
  tag: string;
  name: string;
  prerelease: boolean;
  draft: boolean;
  published_at: string | null;
  url: string;
}
export interface ReleaseState {
  /** Absent with the releases box off (022). */
  releases?: Release[] | null;
}
export interface PRState {
  number: number;
  state: string;
  draft: boolean;
  title: string;
  review_decision: string;
  ci: string;
  head_sha: string;
  url: string;
}
export interface IssueState {
  number: number;
  state: string;
  state_reason: string;
  title: string;
  labels: string[] | null;
  url: string;
}
export interface DiscussionState extends IssueState {
  category: string;
  answer_url: string;
}
export interface MRState {
  iid: number;
  state: string;
  draft: boolean;
  title: string;
  approvals: { approved: boolean; count: number };
  pipeline: string;
  sha: string;
  url: string;
}
export interface ScheduledWorkflow {
  name: string;
  path: string;
  state: string;
  url: string;
  last_alive_at: string | null;
  stale: boolean;
  missed?: number;
}
export interface SchedulesState {
  workflows: ScheduledWorkflow[] | null;
  /** Set with warn_days on a public repository: last commit + 60 days. */
  disable_at?: string;
  disable_soon?: boolean;
}
export interface TagState {
  tags: string[] | null;
  count: number;
  highest: string;
}

/**
 * How the current state's releases read against today's config, when the box moved since its run (022): "off" once
 * unchecked, "last-run" once checked again before a run; null when the state's releases stand.
 */
export function releasesGap(
  state: unknown,
  config: Record<string, unknown>,
): "off" | "last-run" | null {
  if (config.releases === false) return "off";
  if (state && typeof state === "object" && !("releases" in state)) return "last-run";
  return null;
}

/** One line describing a stored state, for the history list. */
export function stateLine(kind: WatchKind, state: unknown): string {
  if (!state || typeof state !== "object") return "empty";
  switch (kind) {
    case "github_repo":
    case "gitlab_release": {
      // No key: the releases box is off, which says nothing of the upstream (022).
      if (!("releases" in state)) return "releases not watched";
      const rs = (state as ReleaseState).releases ?? [];
      const latest = rs.find((r) => !r.draft);
      return `${rs.length} release${rs.length === 1 ? "" : "s"}${latest ? `, latest ${latest.tag}` : ""}`;
    }
    case "github_pr": {
      const s = state as PRState;
      return `${s.state}${s.draft ? " (draft)" : ""} · review ${s.review_decision.replaceAll("_", " ")} · CI ${s.ci}`;
    }
    case "github_issue":
    case "github_discussion": {
      const s = state as IssueState;
      const labels = s.labels ?? [];
      return `${issueStateText(s)}${labels.length ? ` · ${labels.join(", ")}` : ""}`;
    }
    case "github_schedules": {
      const ws = (state as SchedulesState).workflows ?? [];
      const disabled = ws.filter((w) => w.state !== "active").length;
      const stale = ws.filter((w) => w.stale).length;
      const problems = [disabled && `${disabled} disabled`, stale && `${stale} stale`].filter(
        Boolean,
      );
      return `${ws.length} scheduled workflow${ws.length === 1 ? "" : "s"} · ${problems.length ? problems.join(" · ") : "all healthy"}`;
    }
    case "gitlab_mr": {
      const s = state as MRState;
      return `${s.state}${s.draft ? " (draft)" : ""} · ${s.approvals.approved ? "approved" : "not approved"} · pipeline ${s.pipeline}`;
    }
    case "oci_tags": {
      const s = state as TagState;
      return `${s.count} tag${s.count === 1 ? "" : "s"}${s.highest ? `, highest ${s.highest}` : ""}`;
    }
  }
}

/** "open", "closed" or "closed (not planned)": GitHub sets a reason on reopen too, only a close shows it. */
export function issueStateText(s: Pick<IssueState, "state" | "state_reason">): string {
  return s.state === "closed" && s.state_reason
    ? `closed (${s.state_reason.replaceAll("_", " ")})`
    : s.state;
}
