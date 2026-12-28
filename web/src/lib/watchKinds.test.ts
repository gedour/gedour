import { describe, expect, it } from "vitest";

import {
  credentialHost,
  credentialLabel,
  describeSchedule,
  fromConfig,
  kindInfo,
  targetSummary,
  toConfig,
  upstreamPage,
} from "@/lib/watchKinds";

describe("toConfig / fromConfig", () => {
  it("sends only the kind's fields, trimmed, numbers as numbers, blanks left out", () => {
    const values = { repo: " golang/go ", number: "12", api_url: "", project: "x/y", extra: "z" };
    expect(toConfig("github_pr", values)).toEqual({
      repo: "golang/go",
      number: 12,
      reactions: false,
    });
    expect(toConfig("github_repo", values)).toEqual({
      repo: "golang/go",
      include_prereleases: false,
      new_issues: false,
      new_prs: false,
      new_discussions: false,
      advisories: false,
    });
    // 019-AC12: the select sends its value, numbers as numbers, the box always.
    expect(
      toConfig("github_schedules", {
        repo: "a/b",
        alive_on: "completed",
        missed_runs: "3",
        warn_days: "0",
      }),
    ).toEqual({
      repo: "a/b",
      alive_on: "completed",
      missed_runs: 3,
      warn_days: 0,
      auto_enable: false,
    });
    expect(toConfig("oci_tags", { repository: "postgres", semver_only: true })).toEqual({
      repository: "postgres",
      semver_only: true,
    });
  });

  // 008-AC15: the two boxes survive a load and a save; a config stored without them reads unchecked.
  it("round-trips the new-items boxes", () => {
    const stored = { repo: "a/b", include_prereleases: false, new_prs: true, api_url: "https://x" };
    expect(toConfig("github_repo", fromConfig(stored))).toEqual({
      ...stored,
      new_issues: false,
      new_discussions: false,
      advisories: false,
    });
    expect(toConfig("github_repo", fromConfig({ repo: "a/b" }))).toMatchObject({
      new_issues: false,
      new_prs: false,
    });
  });

  // 022-AC16, 024-AC4: the releases box is sent only when unchecked, so a config stored without it saves without it.
  it("sends releases only when unchecked", () => {
    expect(toConfig("github_repo", fromConfig({ repo: "a/b" }))).not.toHaveProperty("releases");
    expect(toConfig("github_repo", { repo: "a/b", releases: true })).not.toHaveProperty("releases");
    expect(toConfig("github_repo", { repo: "a/b", releases: false })).toMatchObject({
      releases: false,
    });
    expect(toConfig("github_repo", fromConfig({ repo: "a/b", releases: false }))).toMatchObject({
      releases: false,
    });
    expect(toConfig("gitlab_project", fromConfig({ project: "g/p" }))).toEqual({
      project: "g/p",
      new_mrs: false,
    });
    expect(toConfig("gitlab_project", { project: "g/p", releases: false, new_mrs: true })).toEqual({
      project: "g/p",
      releases: false,
      new_mrs: true,
    });
  });

  it("reads a stored config back into form values", () => {
    expect(fromConfig({ repo: "a/b", number: 3, include_prereleases: true, x: null })).toEqual({
      repo: "a/b",
      number: "3",
      include_prereleases: true,
      x: "",
    });
  });
});

describe("targetSummary", () => {
  it.each([
    ["github_repo", { repo: "golang/go" }, "golang/go releases"],
    // 008: a box on, the watch follows more than releases.
    ["github_repo", { repo: "golang/go", new_issues: false, new_prs: false }, "golang/go releases"],
    ["github_repo", { repo: "golang/go", new_issues: true }, "golang/go"],
    ["github_repo", { repo: "golang/go", new_prs: true }, "golang/go"],
    // 011: the discussions box alone too.
    ["github_repo", { repo: "golang/go", new_discussions: true }, "golang/go"],
    // 022-AC16: releases off, the watch follows other lists only.
    ["github_repo", { repo: "golang/go", releases: false, new_issues: true }, "golang/go"],
    // 022-AC16: the advisories box alone too.
    ["github_repo", { repo: "golang/go", advisories: true }, "golang/go"],
    ["github_pr", { repo: "golang/go", number: 5 }, "golang/go #5"],
    ["github_issue", { repo: "cli/cli", number: 9400 }, "cli/cli #9400"],
    ["github_discussion", { repo: "cli/cli", number: 9507 }, "cli/cli #9507"],
    ["github_schedules", { repo: "acme/widgets", missed_runs: 3 }, "acme/widgets schedules"],
    // 024-AC4: bare project when releases is off or new_mrs is on, "<project> releases" otherwise.
    ["gitlab_project", { project: "a/b" }, "a/b releases"],
    ["gitlab_project", { project: "a/b", new_mrs: false }, "a/b releases"],
    ["gitlab_project", { project: "a/b", new_mrs: true }, "a/b"],
    ["gitlab_project", { project: "a/b", releases: false, new_mrs: true }, "a/b"],
    ["gitlab_project", { project: "a/b", releases: false }, "a/b"],
    ["gitlab_mr", { project: "a/b", iid: 9 }, "a/b !9"],
    ["oci_tags", { registry: "docker.io", repository: "library/postgres" }, "postgres tags"],
    ["oci_tags", { registry: "docker.io", repository: "bitnami/redis" }, "bitnami/redis tags"],
    ["oci_tags", { repository: "library/redis" }, "redis tags"],
    ["oci_tags", { registry: "ghcr.io", repository: "org/img" }, "ghcr.io/org/img tags"],
  ] as const)("%s %j", (kind, config, want) => {
    expect(targetSummary({ kind, config })).toBe(want);
  });

  it("labels kinds and credentials", () => {
    expect(kindInfo("gitlab_mr").credential).toBe("gitlab_token");
    expect(kindInfo("gitlab_project").label).toBe("GitLab project");
    expect(kindInfo("nope" as "oci_tags").kind).toBe("github_repo");
    expect(kindInfo("github_repo").blurb).toBe(
      "Releases, new issues, PRs, discussions and security advisories of a repository",
    );
    expect(credentialLabel("registry_basic")).toBe("Registry login");
    expect(credentialLabel("x" as "github_token")).toBe("x");
  });
});

describe("upstreamPage", () => {
  it.each([
    ["github_repo", { repo: "o/r", api_url: "https://api.github.com" }, "https://github.com/o/r"],
    [
      "github_pr",
      { repo: "o/r", number: 7, api_url: "https://ghe.example.com/api/v3" },
      "https://ghe.example.com/o/r/pull/7",
    ],
    [
      "github_repo",
      { repo: "o/r", api_url: "https://api.acme.ghe.com" },
      "https://acme.ghe.com/o/r",
    ],
    [
      "github_issue",
      { repo: "o/r", number: 3, api_url: "https://api.github.com" },
      "https://github.com/o/r/issues/3",
    ],
    [
      "github_discussion",
      { repo: "o/r", number: 5, api_url: "https://api.github.com" },
      "https://github.com/o/r/discussions/5",
    ],
    [
      "github_schedules",
      { repo: "o/r", api_url: "https://api.github.com" },
      "https://github.com/o/r/actions",
    ],
    // 024-AC4: every gitlab_project watch links to <base>/<project>.
    [
      "gitlab_project",
      { project: "g/p", base_url: "https://gitlab.com" },
      "https://gitlab.com/g/p",
    ],
    [
      "gitlab_project",
      { project: "g/s/p", base_url: "https://git.example.com", new_mrs: true },
      "https://git.example.com/g/s/p",
    ],
    [
      "gitlab_mr",
      { project: "g/s/p", iid: 4, base_url: "https://git.example.com" },
      "https://git.example.com/g/s/p/-/merge_requests/4",
    ],
    [
      "oci_tags",
      { registry: "docker.io", repository: "library/postgres" },
      "https://hub.docker.com/_/postgres",
    ],
    [
      "oci_tags",
      { registry: "docker.io", repository: "bitnami/redis" },
      "https://hub.docker.com/r/bitnami/redis",
    ],
    ["oci_tags", { registry: "quay.io", repository: "a/b" }, "https://quay.io/repository/a/b"],
    ["oci_tags", { registry: "ghcr.io", repository: "a/b" }, "https://ghcr.io/a/b"],
    ["oci_tags", { registry: "registry.example.com:5000", repository: "a/b" }, null],
    ["gitlab_project", { project: "g/p", base_url: "javascript:alert(1)//" }, null],
  ] as const)("%s %j", (kind, config, want) => {
    expect(upstreamPage({ kind, config })).toBe(want);
  });
});

describe("describeSchedule", () => {
  it.each([
    ["15m", "Every 15 minutes"],
    ["1h", "Every 1 hour"],
    ["1h30m", "Every 1 hour 30 minutes"],
    [" 0 9 * * * ", "Every day at 09:00"],
    ["30 18 * * 1-5", "At 18:30 on weekdays"],
    ["0 10 * * 0,6", "At 10:00 on weekends"],
    ["0 8 * * 1,3", "At 08:00 on Monday, Wednesday"],
    ["0 8 * * 7", "At 08:00 on Sunday"],
    ["*/10 * * * *", "Every 10 minutes"],
    ["5 * * * *", "Every hour at minute 5"],
    ["0 6 1 * *", "At 06:00 on day 1 of every month"],
  ])("%j", (raw, want) => {
    expect(describeSchedule(raw)).toBe(want);
  });

  it.each([
    "",
    "soon",
    "0 9 * * mon-fri",
    "0 9 * 1 *",
    "0 9 1 * 1",
    "@daily",
    "*/5 9 * * *",
    "61 * * * *",
    "0 24 * * *",
    "0 9 32 * *",
  ])("cannot phrase %j", (raw) => {
    expect(describeSchedule(raw)).toBeNull();
  });
});

describe("credentialHost", () => {
  it.each([
    ["github_repo", {}, "api.github.com"],
    ["github_pr", { api_url: " https://ghe.example.com:8443/api/v3 " }, "ghe.example.com:8443"],
    ["github_schedules", {}, "api.github.com"],
    ["gitlab_mr", {}, "gitlab.com"],
    ["gitlab_project", { base_url: "https://git.example.com" }, "git.example.com"],
    ["gitlab_project", { base_url: "not a url" }, "not a url"],
    ["oci_tags", {}, "docker.io"],
    ["oci_tags", { registry: "GHCR.io" }, "ghcr.io"],
    ["oci_tags", { registry: "index.docker.io" }, "docker.io"],
    ["oci_tags", { registry: "Registry-1.Docker.io" }, "docker.io"],
    ["oci_tags", { registry: "registry.hub.docker.com" }, "docker.io"],
  ] as const)("%s %j", (kind, values, want) => {
    expect(credentialHost(kind, values)).toBe(want);
  });
});
