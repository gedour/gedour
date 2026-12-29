import AxeBuilder from "@axe-core/playwright";
import type { Locator, Page } from "@playwright/test";

import { BOB_AUTH_FILE } from "./auth-file";
import { expect, test } from "./fixtures";

test.use({ storageState: BOB_AUTH_FILE });

const SHOTS = process.env.E2E_SHOTS_DIR;

interface MockItem {
  id: number;
  created_at: string;
  read_at: string | null;
  archived_at: string | null;
  priority: "normal" | "high";
  event: {
    id: number;
    type: string;
    occurred_at: string | null;
    observed_at: string;
    payload: Record<string, unknown>;
  };
  watch: { id: string; name: string; kind: string };
}

function makePRItem(
  id: number,
  watch: { id: string; name: string; kind: string },
  type: string,
  payload: Record<string, unknown>,
  over: Partial<MockItem> = {},
): MockItem {
  const at = new Date(Date.now() - (100 - id) * 60_000).toISOString();
  return {
    id,
    created_at: at,
    read_at: null,
    archived_at: null,
    priority: "normal",
    event: {
      id,
      type,
      occurred_at: at,
      observed_at: at,
      payload: { number: 42, url: "https://github.com/o/r/pull/42", ...payload },
    },
    watch,
    ...over,
  };
}

async function serveMockInbox(page: Page, items: MockItem[]) {
  const state = items.map((i) => ({ ...i }));
  const now = new Date().toISOString();
  await page.route("**/api/v1/inbox?*", (route) => {
    const url = new URL(route.request().url());
    const tab = url.searchParams.get("state");
    const list = state.filter((i) =>
      tab === "archived"
        ? Boolean(i.archived_at)
        : !i.archived_at && (tab !== "unread" || !i.read_at),
    );
    return route.fulfill({ json: { items: list } });
  });
  for (const [action, apply] of [
    ["read", (i: MockItem) => (i.read_at = now)],
    ["unread", (i: MockItem) => (i.read_at = null)],
    ["archive", (i: MockItem) => (i.archived_at = now)],
    ["unarchive", (i: MockItem) => (i.archived_at = null)],
  ] as const) {
    await page.route(`**/api/v1/inbox/${action}`, async (route) => {
      const { ids } = route.request().postDataJSON() as { ids: number[] };
      for (const i of state) if (ids.includes(i.id)) apply(i);
      const unread = state.filter((i) => !i.read_at && !i.archived_at).length;
      await route.fulfill({ json: { updated: ids.length, unread } });
    });
  }
}

async function violations(page: Page): Promise<string[]> {
  const { violations } = await new AxeBuilder({ page }).analyze();
  return violations
    .filter((v) => v.impact === "serious" || v.impact === "critical")
    .flatMap((v) => v.nodes.map((n) => `${v.id}: ${n.target.join(" ")} ${n.failureSummary}`));
}

async function boxesOverlap(a: Locator, b: Locator): Promise<boolean> {
  const ab = await a.boundingBox();
  const bb = await b.boundingBox();
  if (!ab || !bb) throw new Error("elements not laid out");
  return (
    ab.x < bb.x + bb.width &&
    ab.x + ab.width > bb.x &&
    ab.y < bb.y + bb.height &&
    ab.y + ab.height > bb.y
  );
}

// 024-AC25: expanded and collapsed folded stacks and the detail panel pass axe a11y with unique DOM IDs.
for (const theme of ["light", "dark"] as const) {
  test.describe(`${theme} theme`, () => {
    test.use({ reducedMotion: "reduce" });
    test.beforeEach(async ({ page }) => {
      await page.addInitScript((t) => localStorage.setItem("gedour.theme", t), theme);
    });

    test("folded inbox stack passes axe a11y with unique DOM IDs", async ({ page }) => {
      const w = {
        id: "00000000-0000-4000-8000-000000000101",
        name: "cli/cli",
        kind: "github_repo",
      };
      await serveMockInbox(page, [
        makePRItem(12, w, "pr.state_changed", { from: "open", to: "merged" }),
        makePRItem(11, w, "pr.commented", { author: "bob" }, { priority: "high" }),
        makePRItem(10, w, "pr.opened", { author: "alice" }, { read_at: new Date().toISOString() }),
      ]);
      await page.goto("/inbox?state=all");
      const toggle = page.getByRole("button", { name: /^3 updates:/ });
      await expect(toggle).toBeVisible();
      expect(await violations(page)).toEqual([]);

      await toggle.click();
      await expect(toggle).toHaveAttribute("aria-expanded", "true");
      // Every DOM id must be unique even when the lead item appears as an expanded child row.
      const dupes = await page.evaluate(() => {
        const seen = new Set<string>();
        const dup: string[] = [];
        for (const el of document.querySelectorAll("[id]")) {
          if (seen.has(el.id)) dup.push(el.id);
          seen.add(el.id);
        }
        return dup;
      });
      expect(dupes).toEqual([]);
      expect(await violations(page)).toEqual([]);

      // Open detail panel on the stack.
      await page.locator(`#inbox-stack-${w.id}-pr-42`).click();
      await expect(page.getByRole("list", { name: "Updates (3)" })).toBeVisible();
      expect(await violations(page)).toEqual([]);
    });
  });
}

// 024-AC25: 375x667 mobile dialog for a 12-update stack keeps the title visible, Updates scrollable,
// and stack actions reachable with no horizontal overflow.
test.describe("375x667 mobile stack dialog", () => {
  test.use({ viewport: { width: 375, height: 667 }, hasTouch: true });

  test("12-update stack dialog keeps title visible and Updates scrollable", async ({ page }) => {
    const w = {
      id: "00000000-0000-4000-8000-000000000102",
      name: "acme-platform-infrastructure/very-long-service-repository-name",
      kind: "github_repo",
    };
    const items: MockItem[] = [
      makePRItem(22, w, "pr.state_changed", { from: "open", to: "merged" }),
      ...Array.from({ length: 10 }, (_, idx) =>
        makePRItem(21 - idx, w, "pr.commented", { author: `reviewer-${idx}` }),
      ),
      makePRItem(11, w, "pr.opened", { author: "alice" }),
    ];
    await serveMockInbox(page, items);
    await page.goto("/inbox?state=all");
    await expect(page.getByText("1 row (12 events)")).toBeVisible();

    const toggle = page.getByRole("button", { name: /^12 updates:/ });
    const toggleBox = await toggle.boundingBox();
    expect(toggleBox?.height).toBeGreaterThanOrEqual(24);
    expect((toggleBox?.x ?? 0) + (toggleBox?.width ?? 0)).toBeLessThanOrEqual(375);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(
      375,
    );

    if (SHOTS) await page.screenshot({ path: `${SHOTS}/024-375-stack.png` });

    await page.locator(`#inbox-stack-${w.id}-pr-42`).tap();
    const dialog = page.getByRole("dialog", { name: "PR #42 merged" });
    await expect(dialog).toBeVisible();

    // Title stays visible inside the 375x667 viewport because initial focus goes to aria-current="true".
    const title = dialog.getByRole("heading", { level: 2, name: "PR #42 merged" });
    const titleBox = await title.boundingBox();
    if (!titleBox) throw new Error("dialog title not laid out");
    expect(titleBox.y).toBeGreaterThanOrEqual(0);
    expect(titleBox.y + titleBox.height).toBeLessThanOrEqual(667);

    const updatesList = dialog.getByRole("list", { name: "Updates (12)" });
    await expect(updatesList).toBeVisible();
    await expect(updatesList.locator('button[aria-current="true"]')).toBeFocused();
    const scrollInfo = await updatesList.evaluate((el) => ({
      scrollHeight: el.scrollHeight,
      clientHeight: el.clientHeight,
    }));
    expect(scrollInfo.scrollHeight).toBeGreaterThan(scrollInfo.clientHeight);
    expect(scrollInfo.clientHeight).toBeLessThanOrEqual(200);

    const stackGroup = dialog.getByRole("group", { name: "Stack actions (12 updates)" });
    await expect(stackGroup.getByRole("button", { name: /^Mark all 12/ })).toBeVisible();
    await expect(stackGroup.getByRole("button", { name: "Archive all 12" })).toBeVisible();
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(
      375,
    );
    if (SHOTS) await page.screenshot({ path: `${SHOTS}/024-375-dialog-12.png` });
  });
});

// 024-AC25: long watch name at 375 px & 1024 px and ~35-char watch name at 1280 px with panel open
// have zero overlap with the hover action bar and keep the >= 24 px toggle clickable.
test.describe("watch name layout and hover clearance", () => {
  test.use({ hasTouch: false });

  test("long and medium watch names never overlap hover actions and keep toggle clickable", async ({
    page,
  }) => {
    const longWatch = {
      id: "00000000-0000-4000-8000-000000000103",
      name: "acme-platform-infrastructure/very-long-service-repository-name",
      kind: "github_repo",
    };
    const medWatch = {
      id: "00000000-0000-4000-8000-000000000104",
      name: "acme-platform/core-api-service-prod",
      kind: "github_repo",
    };
    await serveMockInbox(page, [
      makePRItem(30, longWatch, "pr.state_changed", { from: "open", to: "merged" }),
      makePRItem(29, longWatch, "pr.opened", { author: "alice" }),
      makePRItem(28, medWatch, "pr.state_changed", { number: 7, from: "open", to: "merged" }),
      makePRItem(27, medWatch, "pr.opened", { number: 7, author: "bob" }),
    ]);

    // 375 px: long watch name wraps cleanly with >= 24 px toggle and zero horizontal scroll.
    await page.setViewportSize({ width: 375, height: 667 });
    await page.goto("/inbox?state=all");
    const longToggle = page.getByRole("button", {
      name: new RegExp(`^2 updates: ${longWatch.name}:`),
    });
    await expect(longToggle).toBeVisible();
    expect((await longToggle.boundingBox())?.height).toBeGreaterThanOrEqual(24);
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(
      375,
    );
    await longToggle.click();
    await expect(longToggle).toHaveAttribute("aria-expanded", "true");
    await longToggle.click();

    // 1024 px: long watch name with hover bar open -> zero overlap, toggle >= 24 px and clickable.
    await page.setViewportSize({ width: 1024, height: 720 });
    const longRow = page.locator(`li[data-stack="${longWatch.id}-pr-42"]`);
    await longRow.hover();
    const longHover = longRow.getByRole("group", { name: /^Actions:/ });
    await expect(longHover).toBeVisible();
    expect((await longToggle.boundingBox())?.height).toBeGreaterThanOrEqual(24);
    expect(await boxesOverlap(longToggle, longHover)).toBe(false);
    await longToggle.click();
    await expect(longToggle).toHaveAttribute("aria-expanded", "true");
    await longToggle.click();

    // 1280 px with side panel open: ~35-char watch name with hover bar open -> zero overlap, toggle clickable.
    await page.setViewportSize({ width: 1280, height: 720 });
    await page.locator(`#inbox-stack-${longWatch.id}-pr-42`).click();
    await expect(page.getByRole("complementary", { name: "PR #42 merged" })).toBeVisible();
    const medRow = page.locator(`li[data-stack="${medWatch.id}-pr-7"]`);
    const medToggle = medRow.getByRole("button", {
      name: new RegExp(`^2 updates: ${medWatch.name}:`),
    });
    await medRow.hover();
    const medHover = medRow.getByRole("group", { name: /^Actions:/ });
    await expect(medHover).toBeVisible();
    expect((await medToggle.boundingBox())?.height).toBeGreaterThanOrEqual(24);
    expect(await boxesOverlap(medToggle, medHover)).toBe(false);
    if (SHOTS) await page.screenshot({ path: `${SHOTS}/024-1280-panel-hover.png` });
    await medToggle.click();
    await expect(medToggle).toHaveAttribute("aria-expanded", "true");
  });
});
