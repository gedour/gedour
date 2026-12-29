import { createHmac, timingSafeEqual } from "node:crypto";

import type { Page } from "@playwright/test";

import {
  addDevice,
  api,
  expect,
  pickWatch,
  setFixture,
  TALK_SECRET,
  test,
  UPSTREAM,
} from "./fixtures";

// Both tests switch the fake upstream's fixture set, a global: they must not run side by side.
test.describe.configure({ mode: "serial" });

const MAILPIT = process.env.E2E_MAILPIT_URL ?? "http://127.0.0.1:18026";
const tag = () => `${Date.now().toString(36)}${Math.floor(Math.random() * 1e4)}`;

/** Selects every inbox row: one row's tile, then the bar's Select all. */
async function selectAll(page: Page) {
  await page
    .getByRole("checkbox", { name: /^Select: / })
    .first()
    .click();
  await page
    .getByRole("toolbar", { name: "Bulk actions" })
    .getByRole("button", { name: /^Select all / })
    .click();
}

// 001-AC7, 001-AC8, 001-AC12: the worker records a baseline, then after the upstream changes and
// "Run now", the timeline shows exactly the fixture's events.
test("the worker turns upstream changes into timeline events", async ({ page }) => {
  const t = tag();
  await page.goto("/watches");
  await setFixture(page, "a");
  const call = await api(page);
  const create = async (body: object) => {
    const res = await call("POST", "/api/v1/watches", { schedule: "1h", ...body });
    expect(res.status()).toBe(201);
    return (await res.json()).id as string;
  };
  const releases = await create({
    name: `CLI releases ${t}`,
    kind: "github_repo",
    config: { repo: "cli/cli", include_prereleases: true, api_url: UPSTREAM },
  });
  const tags = await create({
    name: `Postgres tags ${t}`,
    kind: "oci_tags",
    config: {
      registry: UPSTREAM.replace("http://", ""),
      repository: "library/postgres",
      tag_regex: "^\\d+(\\.\\d+)?$",
      semver_only: true,
    },
  });
  // Both baselines in: a new watch wakes the worker; the 500 ms safety poll backs it up.
  for (const id of [releases, tags]) {
    await expect
      .poll(async () => (await (await call("GET", `/api/v1/watches/${id}`)).json()).last_status, {
        timeout: 15_000,
      })
      .toBe("ok");
  }

  await page.goto(`/watches/${releases}`);
  const status = page.getByRole("region", { name: "Status" });
  await expect(status).toContainText("OK");
  await expect(page.getByText("No changes yet")).toBeVisible();
  await page.getByRole("tab", { name: "State" }).click();
  await expect(page.getByRole("table")).toContainText("v2.104.0-rc.1");

  await setFixture(page, "b");
  await page.getByRole("tab", { name: "Events" }).click();
  await status.getByRole("button", { name: "Run now" }).click();
  const events = page.getByRole("list", { name: "Events" });
  await expect(events).toBeVisible({ timeout: 15_000 });
  await expect(events.getByRole("listitem")).toHaveText([
    /v2\.105\.0 published/,
    /v2\.103\.3 published/,
    /v2\.104\.0-rc\.1 promoted to release/,
  ]);
  await expect(status.getByRole("button", { name: "Run now" })).toBeEnabled();

  // The registry watch goes through the token dance on the fake registry.
  expect((await call("POST", `/api/v1/watches/${tags}/run`)).status()).toBe(202);
  await page.goto(`/watches/${tags}`);
  await expect(async () => {
    await page.reload();
    await expect(page.getByRole("list", { name: "Events" }).getByRole("listitem")).toHaveText(
      [/tag 18\.1 created \(new highest\)/, /tag 17\.6 created(?! \(new highest)/],
      { timeout: 1000 },
    );
  }).toPass({ timeout: 15_000 });
  await page.getByRole("tab", { name: "State" }).click();
  await page.getByLabel("Search tags").fill("18");
  await expect(page.getByRole("list", { name: "Tags" }).getByRole("listitem")).toHaveText([
    "18.1",
    "18.0",
  ]);

  await page.goto("/watches");
  await page.getByLabel("Search").fill(t);
  await expect(page.getByRole("list", { name: "Watches" }).getByRole("listitem")).toHaveCount(2);
  await expect(page.getByRole("list", { name: "Watches" })).not.toContainText("Pending first run");
});

interface Received {
  endpoint: string;
  header: Record<string, string>;
  body: string;
}

// 001-AC13, 001-AC14, 001-AC15, 001-AC16, 001-AC19, 001-AC20: a rule with a filter sends a watch's
// new release to the inbox (live), a signed webhook, an email and a failing webhook that retries.
test("a rule routes upstream changes to the inbox and the channels", async ({ page }) => {
  const t = tag();
  await setFixture(page, "a");
  await page.goto("/inbox?state=all");
  const call = await api(page);
  // The counts below take alice's whole inbox, and a retry reruns the serial group: archive what earlier attempts left.
  const left = (await (await call("GET", "/api/v1/inbox?limit=200")).json()).items as {
    id: number;
  }[];
  if (left.length > 0) {
    const archived = await call("POST", "/api/v1/inbox/archive", { ids: left.map((i) => i.id) });
    expect(archived.ok()).toBe(true);
  }
  const res = await call("POST", "/api/v1/watches", {
    name: `Routed CLI ${t}`,
    kind: "github_repo",
    schedule: "1h",
    config: { repo: "cli/cli", include_prereleases: true, api_url: UPSTREAM },
  });
  expect(res.status()).toBe(201);
  const watch = (await res.json()) as { id: string; name: string };
  await expect
    .poll(
      async () => (await (await call("GET", `/api/v1/watches/${watch.id}`)).json()).last_status,
      {
        timeout: 15_000,
      },
    )
    .toBe("ok");

  // The webhook through the UI: its signing secret shows once.
  await page.goto("/channels");
  await page.getByRole("button", { name: "New channel" }).first().click();
  const dialog = page.getByRole("dialog", { name: "New channel" });
  await dialog.getByLabel("Name").fill(`Hook ${t}`);
  await dialog.getByLabel("URL").fill(`${UPSTREAM}/_hooks/ok-${t}`);
  await dialog.getByRole("button", { name: "Create channel" }).click();
  const signing = await dialog
    .getByTestId("signing-secret")
    .getByLabel("Signing secret")
    .inputValue();
  expect(signing.length).toBeGreaterThan(40);
  await dialog.getByRole("button", { name: "I have copied it" }).click();
  await expect(page.getByText(signing)).toHaveCount(0);

  const mailTo = `ops-${t}@e2e.test`;
  for (const body of [
    { name: `Mail ${t}`, type: "email", config: { to: [mailTo] } },
    { name: `Broken ${t}`, type: "webhook", config: { url: `${UPSTREAM}/_hooks/fail-${t}` } },
  ]) {
    expect((await call("POST", "/api/v1/channels", body)).status()).toBe(201);
  }

  // 001-AC13: a syntax error is shown with its position before anything is saved.
  await page.goto("/rules/new");
  await page.getByLabel("Name").fill(`Releases ${t}`);
  await pickWatch(page, watch.name);
  const expression = page.getByLabel("Expression");
  await expression.fill('event.type == "release.published" &&');
  await expect(page.getByRole("alert")).toContainText("(line 1, column");
  await expect(page.getByTestId("filter-marker")).toBeVisible();
  await expression.fill('event.type == "release.published"');
  await expect(page.getByText("Valid filter")).toBeVisible();
  for (const name of [`Hook ${t}`, `Mail ${t}`, `Broken ${t}`]) {
    await page.getByRole("checkbox", { name: new RegExp(name) }).check();
  }
  await page.getByRole("button", { name: "Create rule" }).click();
  await expect(page).toHaveURL(/\/rules$/);
  await expect(page.getByRole("list", { name: "Rules" })).toContainText(`Releases ${t}`);

  // 001-AC19: the inbox stays open (no reload) while the worker finds the change.
  await page.getByRole("link", { name: /^Inbox/ }).click();
  await expect(page.getByRole("heading", { level: 1, name: "Inbox" })).toBeVisible();
  await setFixture(page, "b");
  expect((await call("POST", `/api/v1/watches/${watch.id}/run`)).status()).toBe(202);
  // Routed (the worker and router polls take their time), then visible on the open page within 2 s.
  await expect
    .poll(
      async () => (await (await call("GET", "/api/v1/inbox?state=unread")).json()).items.length,
      {
        timeout: 15_000,
      },
    )
    .toBe(2);
  const today = page.getByRole("list", { name: "Inbox, Today" });
  await expect(today).toBeVisible({ timeout: 2000 });
  // Filtered: the promotion of the rc is not a release.published event.
  await expect(today.getByRole("listitem")).toHaveText(
    [/v2\.105\.0 published/, /v2\.103\.3 published/],
    { timeout: 2000 },
  );
  await expect(page.getByRole("link", { name: "Inbox, 2 unread" })).toBeVisible();

  // 001-AC16: the receiver verifies the signature over the raw body. 017-AC6: one call per event of the poll.
  let hooks: Received[] = [];
  await expect
    .poll(
      async () => {
        const all = (await (await page.request.get(`${UPSTREAM}/_received`)).json()) as Received[];
        hooks = all.filter((r) => r.endpoint === `ok-${t}`);
        return hooks.length;
      },
      { timeout: 15_000 },
    )
    .toBe(2);
  for (const h of hooks) {
    const want = Buffer.from(
      "sha256=" + createHmac("sha256", signing).update(h.body).digest("hex"),
    );
    expect(timingSafeEqual(Buffer.from(h.header["X-Gedour-Signature"] ?? ""), want)).toBe(true);
    expect(h.header["X-Gedour-Event"]).toBe("release.published");
    expect(JSON.parse(h.body).rule.name).toBe(`Releases ${t}`);
  }

  // 017-AC2, 017-AC13: the poll's two events reached mailpit as one mail, oldest first, its Inbox line the one
  // gedour link (GEDOUR_PUBLIC_URL is the e2e base URL).
  let mails: { ID: string; Subject: string }[] = [];
  await expect
    .poll(
      async () => {
        const { messages } = (await (
          await page.request.get(`${MAILPIT}/api/v1/messages?limit=200`)
        ).json()) as {
          messages: { ID: string; Subject: string; To: { Address: string }[] }[];
        };
        mails = messages.filter((m) => m.To.some((a) => a.Address === mailTo));
        return mails.map((m) => m.Subject);
      },
      { timeout: 15_000 },
    )
    .toEqual(["gedour: 2 new events"]);
  const mail = (await (
    await page.request.get(`${MAILPIT}/api/v1/message/${mails[0]?.ID}`)
  ).json()) as { Text: string };
  const inboxURL = `${new URL(page.url()).origin}/inbox`;
  const text = mail.Text.replace(/\r\n/g, "\n").trim();
  expect(text).toMatch(
    new RegExp(
      `^gedour: 2 new events\\n\\n${watch.name}\\n- v2\\.103\\.3 published: \\S+\\n- v2\\.105\\.0 published: \\S+\\n\\nInbox: ${inboxURL.replace(/\./g, "\\.")}$`,
    ),
  );
  expect(text.split(inboxURL)).toHaveLength(2);
  expect(text).not.toContain("Open in gedour");

  // 001-AC20: bulk read, then bulk archive.
  await selectAll(page);
  await page.getByRole("button", { name: "Mark read" }).click();
  await expect(page.getByRole("link", { name: /^Inbox, \d+ unread$/ })).toHaveCount(0);
  await expect(page.getByTestId("unread-badge")).toHaveCount(0);
  // Read rows left the Unread tab: archive them from All.
  await page.getByRole("button", { name: "All", exact: true }).click();
  await selectAll(page);
  await page.getByRole("button", { name: "Archive", exact: true }).click();
  await expect(page.getByRole("region", { name: "Nothing to read yet" })).toBeVisible();
  await page.getByRole("button", { name: "Archived" }).click();
  await expect(page.getByRole("list", { name: "Inbox, Today" })).toContainText(
    "v2.105.0 published",
  );

  // 001-AC15: the failing webhook's deliveries show the failure and the scheduled retry.
  await page.goto("/channels");
  await page.getByLabel("Channel", { exact: true }).selectOption({ label: `Broken ${t}` });
  const table = page.getByRole("table", { name: "Deliveries" });
  await expect(async () => {
    await expect(table.getByRole("row").filter({ hasText: "Retrying" })).toHaveCount(2, {
      timeout: 1000,
    });
  }).toPass({ timeout: 15_000 });
  const row = table.getByRole("row").filter({ hasText: "v2.105.0 published" });
  await expect(row).toContainText("1 / 5");
  await expect(row).toContainText("HTTP 500");
  await expect(row.getByRole("button", { name: "Retry" })).toBeVisible();
});

// 001-AC17: a script channel runs on routed events in the sandbox: its http.fetch reaches the
// (allowlisted) receiver and the delivery shows the script's logs. 017-AC6: one run per event of the poll.
test("a script channel runs its script on a routed event", async ({ page }) => {
  const t = tag();
  await setFixture(page, "a");
  await page.goto("/channels");
  const call = await api(page);
  const res = await call("POST", "/api/v1/watches", {
    name: `Scripted CLI ${t}`,
    kind: "github_repo",
    schedule: "1h",
    config: { repo: "cli/cli", include_prereleases: true, api_url: UPSTREAM },
  });
  expect(res.status()).toBe(201);
  const watch = (await res.json()) as { id: string; name: string };
  await expect
    .poll(
      async () => (await (await call("GET", `/api/v1/watches/${watch.id}`)).json()).last_status,
      { timeout: 15_000 },
    )
    .toBe("ok");
  const created = await call("POST", "/api/v1/scripts", {
    name: `Forward ${t}`,
    source: `function main(event, ctx) {
  log("forwarding", event.summary);
  const r = http.fetch("${UPSTREAM}/_hooks/script-${t}", {method: "POST", headers: {"Content-Type": "application/json"},
    body: JSON.stringify({text: ctx.watch.name + ": " + event.summary, rule: ctx.rule.name})});
  log("receiver", r.status);
}`,
  });
  expect(created.status()).toBe(201);

  // The channel through the UI.
  await page.reload();
  await page.getByRole("button", { name: "New channel" }).first().click();
  const dialog = page.getByRole("dialog", { name: "New channel" });
  await dialog.getByText("Script", { exact: true }).click();
  await dialog.getByLabel("Name").fill(`Scripted ${t}`);
  await dialog.getByRole("combobox", { name: "Script" }).selectOption({ label: `Forward ${t}` });
  await dialog.getByRole("button", { name: "Create channel" }).click();
  await expect(dialog).toBeHidden();
  const channels = (await (await call("GET", "/api/v1/channels")).json()).items as {
    id: string;
    name: string;
  }[];
  const channel = channels.find((c) => c.name === `Scripted ${t}`);
  expect(channel).toBeDefined();
  const rule = await call("POST", "/api/v1/rules", {
    name: `Scripted ${t}`,
    watch_id: watch.id,
    filter: 'event.type == "release.published"',
    channel_ids: [channel?.id],
  });
  expect(rule.status()).toBe(201);

  await setFixture(page, "b");
  expect((await call("POST", `/api/v1/watches/${watch.id}/run`)).status()).toBe(202);
  let got: Received[] = [];
  await expect
    .poll(
      async () => {
        const all = (await (await page.request.get(`${UPSTREAM}/_received`)).json()) as Received[];
        got = all.filter((r) => r.endpoint === `script-${t}`);
        return got.length;
      },
      { timeout: 20_000 },
    )
    .toBe(2);
  expect(got.map((r) => JSON.parse(r.body).text).sort()).toEqual([
    `${watch.name}: v2.103.3 published`,
    `${watch.name}: v2.105.0 published`,
  ]);
  expect(JSON.parse(got[0]?.body ?? "{}").rule).toBe(`Scripted ${t}`);

  await page.getByLabel("Channel", { exact: true }).selectOption({ label: `Scripted ${t}` });
  const table = page.getByRole("table", { name: "Deliveries" });
  await expect(async () => {
    await expect(table.getByRole("row").filter({ hasText: "Sent" })).toHaveCount(2, {
      timeout: 1000,
    });
  }).toPass({ timeout: 15_000 });
  const row = table.getByRole("row").filter({ hasText: "v2.105.0 published" });
  await row.getByText("Logs · 2 lines").click();
  await expect(row).toContainText("forwarding v2.105.0 published");
  await expect(row).toContainText("receiver 200");
});

// 003-AC2, 003-AC3: routed events reach Talk in a request the fake's signature check accepts; a wrong
// secret (401) and a missing room (404) end at once with the reason; a 429 stays scheduled for retry.
// 017-AC2, 017-AC5, 017-AC13: a poll's two events are one message per channel, ending with one inbox link; a second
// watch's poll is a message of its own.
test("a rule routes upstream changes to Nextcloud Talk", async ({ page }) => {
  const t = tag();
  await setFixture(page, "a");
  await page.goto("/channels");
  const call = await api(page);
  const watches: { id: string; name: string }[] = [];
  for (const name of [`Talk CLI ${t}`, `Talk CLI bis ${t}`]) {
    const res = await call("POST", "/api/v1/watches", {
      name,
      kind: "github_repo",
      schedule: "1h",
      config: { repo: "cli/cli", include_prereleases: true, api_url: UPSTREAM },
    });
    expect(res.status()).toBe(201);
    watches.push((await res.json()) as { id: string; name: string });
  }
  const [watch, other] = watches as [(typeof watches)[0], (typeof watches)[0]];
  for (const w of watches) {
    await expect
      .poll(async () => (await (await call("GET", `/api/v1/watches/${w.id}`)).json()).last_status, {
        timeout: 15_000,
      })
      .toBe("ok");
  }

  const channels: Record<string, string> = {};
  for (const [name, conversation, secret, silent] of [
    ["ok", `room${t}`, TALK_SECRET, true],
    ["badsecret", `wrong${t}`, "x".repeat(40), false],
    ["gone", `force404${t}`, TALK_SECRET, false],
    ["busy", `force429${t}`, TALK_SECRET, false],
  ] as const) {
    const created = await call("POST", "/api/v1/channels", {
      name: `Talk ${name} ${t}`,
      type: "nextcloud_talk",
      config: { url: `${UPSTREAM}/`, conversation, silent },
      secret,
    });
    expect(created.status()).toBe(201);
    channels[name] = (await created.json()).id;
  }
  const rule = await call("POST", "/api/v1/rules", {
    name: `Talk ${t}`,
    watch_id: watch.id,
    filter: 'event.type == "release.published"',
    channel_ids: Object.values(channels),
  });
  expect(rule.status()).toBe(201);
  // The other watch's poll reaches the wrong-secret channel only: once the first poll's 401 pauses it, the other waits.
  const otherRule = await call("POST", "/api/v1/rules", {
    name: `Talk bis ${t}`,
    watch_id: other.id,
    filter: 'event.type == "release.published"',
    channel_ids: [channels.badsecret],
  });
  expect(otherRule.status()).toBe(201);

  await setFixture(page, "b");
  for (const w of watches) {
    expect((await call("POST", `/api/v1/watches/${w.id}/run`)).status()).toBe(202);
  }
  let got: Received[] = [];
  await expect
    .poll(
      async () => {
        const all = (await (await page.request.get(`${UPSTREAM}/_received`)).json()) as Received[];
        got = all.filter((r) => r.endpoint === `talk-room${t}`);
        return got.length;
      },
      { timeout: 20_000 },
    )
    .toBe(1);
  const bodies = got.map(
    (r) => JSON.parse(r.body) as { message: string; referenceId: string; silent: boolean },
  );
  const inboxURL = `${new URL(page.url()).origin}/inbox`;
  expect(bodies[0]?.message).toMatch(
    new RegExp(
      `^\\*\\*2 new events\\*\\*\\n\\n\\*\\*${watch.name}\\*\\*\\n- \\[v2\\.103\\.3 published\\]\\(\\S+\\)\\n- \\[v2\\.105\\.0 published\\]\\(\\S+\\)\\n\\n\\[Open the inbox\\]\\(${inboxURL.replace(/\./g, "\\.")}\\)$`,
    ),
  );
  expect(bodies[0]?.message.split(inboxURL)).toHaveLength(2);
  got.forEach((r, i) => {
    const body = bodies[i];
    const random = r.header["X-Nextcloud-Talk-Bot-Random"] ?? "";
    expect(random).toMatch(/^[0-9a-f]{64}$/);
    expect(body?.referenceId).toMatch(/^[0-9a-f]{64}$/);
    expect(body?.silent).toBe(true);
    expect(r.header["X-Nextcloud-Talk-Bot-Signature"]).toBe(
      createHmac("sha256", TALK_SECRET)
        .update(random + body?.message)
        .digest("hex"),
    );
  });

  const deliveries = async (name: string) =>
    (await (await call("GET", `/api/v1/deliveries?channel_id=${channels[name]}`)).json()).items as {
      status: string;
      attempts: number;
      last_error: string | null;
    }[];
  for (const [name, status, reason] of [
    ["ok", "sent", null],
    ["gone", "dead", "HTTP 404"],
    ["busy", "failed", "HTTP 429"],
  ] as const) {
    // 017-AC1, 017-AC8: one outcome for the poll's two deliveries.
    await expect
      .poll(async () => (await deliveries(name)).map((d) => d.status), { timeout: 20_000 })
      .toEqual([status, status]);
    for (const d of await deliveries(name)) {
      expect(d.attempts).toBe(1);
      if (reason) expect(d.last_error).toContain(reason);
    }
  }
  // 003-AC8: the 401 pauses the channel: the other poll's deliveries wait without using an attempt.
  await expect
    .poll(async () => (await deliveries("badsecret")).map((d) => d.status).sort(), {
      timeout: 20_000,
    })
    .toEqual(["dead", "dead", "failed", "failed"]);
  const bad = await deliveries("badsecret");
  expect(bad.map((d) => d.attempts).sort()).toEqual([0, 0, 1, 1]);
  expect(bad.find((d) => d.status === "dead")?.last_error).toMatch(/: HTTP 401$/);
  for (const d of bad.filter((d) => d.status === "failed"))
    expect(d.last_error).toContain("paused");
  const refused = (await (await page.request.get(`${UPSTREAM}/_received`)).json()) as Received[];
  expect(refused.filter((r) => r.endpoint === `talk-wrong${t}-rejected`)).toHaveLength(1);

  // 003-AC3: the UI shows the permanent failure with its reason, no retry scheduled (the poll's two rows alike).
  await page.goto("/channels");
  await page.getByLabel("Channel", { exact: true }).selectOption({ label: `Talk badsecret ${t}` });
  const rows = page
    .getByRole("table", { name: "Deliveries" })
    .getByRole("row")
    .filter({ hasText: "1 / 5" });
  await expect(rows).toHaveCount(2);
  for (const row of await rows.all()) {
    await expect(row).toContainText("Failed");
    await expect(row).toContainText("HTTP 401");
    await expect(row).not.toContainText("Retrying");
    await expect(row.getByRole("button", { name: "Retry" })).toBeVisible();
  }
});

// 004-AC1, 004-AC4, 004-AC5, 004-AC7, 004-AC8: rules on payload.cves and on a pattern in payload.body each route the
// right fixture releases and nothing else, on both forges; the panel shows the ids and collapses the notes.
test("rules on release notes route the right releases", async ({ page }) => {
  const t = tag();
  await page.goto("/inbox");
  await setFixture(page, "a");
  const call = await api(page);
  const post = async (path: string, body: object) => {
    const res = await call("POST", path, body);
    expect(res.status(), await res.text()).toBe(201);
    return (await res.json()) as { id: string };
  };
  const watches = [
    await post("/api/v1/watches", {
      name: `Notes GitHub ${t}`,
      kind: "github_repo",
      schedule: "1h",
      config: { repo: "cli/cli", include_prereleases: true, api_url: UPSTREAM },
    }),
    await post("/api/v1/watches", {
      name: `Notes GitLab ${t}`,
      kind: "gitlab_project",
      schedule: "1h",
      config: { project: "gitlab-org/gitlab-runner", base_url: UPSTREAM },
    }),
  ];
  for (const { id } of watches) {
    await expect
      .poll(async () => (await (await call("GET", `/api/v1/watches/${id}`)).json()).last_status, {
        timeout: 15_000,
      })
      .toBe("ok");
  }
  const rules: Record<string, { filter: string; want: string[] }> = {
    any: {
      filter: "len(event.payload.cves) > 0",
      want: ["v19.3.5", "v19.3.8", "v2.103.3", "v2.105.0"],
    },
    one: { filter: '"CVE-2099-1234" in event.payload.cves', want: ["v2.103.3"] },
    breaking: {
      filter: 'event.payload.body matches "(?i)breaking.change"',
      want: ["v19.3.8", "v19.4.0", "v2.104.0-rc.1", "v2.105.0"],
    },
  };
  const ruleIds: string[] = [];
  for (const [name, r] of Object.entries(rules)) {
    const channel = await post("/api/v1/channels", {
      name: `${name} ${t}`,
      type: "webhook",
      config: { url: `${UPSTREAM}/_hooks/notes-${name}-${t}` },
    });
    for (const w of watches) {
      const rule = await post("/api/v1/rules", {
        name: `${name} ${w.id}`,
        watch_id: w.id,
        filter: r.filter,
        channel_ids: [channel.id],
      });
      ruleIds.push(rule.id);
    }
  }

  await setFixture(page, "b");
  for (const { id } of watches) {
    expect((await call("POST", `/api/v1/watches/${id}/run`)).status()).toBe(202);
  }
  const received = async (name: string) =>
    ((await (await page.request.get(`${UPSTREAM}/_received`)).json()) as Received[])
      .filter((r) => r.endpoint === `notes-${name}-${t}`)
      .map(
        (r) => JSON.parse(r.body).event.payload as { tag: string; body: string; cves: string[] },
      );
  for (const [name, r] of Object.entries(rules)) {
    await expect
      .poll(async () => (await received(name)).map((p) => p.tag).sort(), { timeout: 15_000 })
      .toEqual(r.want);
  }
  // 004-AC8: a webhook carries both fields.
  const cited = (await received("one"))[0];
  expect(cited?.cves).toEqual(["CVE-2099-1234", "CVE-2099-20871"]);
  expect(cited?.body).toContain("cve-2099-1234");

  // Only what a rule picked reached the inbox: not the routine release, not the one without notes.
  const inbox = (await (await call("GET", "/api/v1/inbox?state=all&limit=200")).json()).items as {
    event: { payload: { tag: string } };
    watch: { id: string };
  }[];
  expect(
    inbox
      .filter((i) => watches.some((w) => w.id === i.watch.id))
      .map((i) => i.event.payload.tag)
      .sort(),
  ).toEqual(["v19.3.5", "v19.3.8", "v19.4.0", "v2.103.3", "v2.104.0-rc.1", "v2.105.0"]);

  await setFixture(page, "a");
  await page.goto("/inbox?state=all");
  await page
    .getByRole("button", { name: /v2\.103\.3 published/ })
    .first()
    .click();
  const panel = page.getByRole("complementary", { name: "v2.103.3 published" });
  await expect(panel.getByRole("region", { name: "Details" })).toContainText(
    "CVE-2099-1234, CVE-2099-20871",
  );
  const notes = panel.locator("details");
  await expect(notes).not.toHaveAttribute("open");
  await expect(panel.getByText("## Security")).toBeHidden();
  await notes.getByText("Release notes").click();
  await expect(panel.getByText("## Security", { exact: false })).toBeVisible();

  // Alice's inbox is back as it was for a retry or a rerun.
  for (const id of ruleIds) await call("DELETE", `/api/v1/rules/${id}`);
  for (const { id } of watches) await call("DELETE", `/api/v1/watches/${id}`);
});

// 008-AC5, 008-AC6, 008-AC14, 011-AC2, 011-AC3, 022-AC2, 022-AC3, 022-AC11, 022-AC16: all boxes on, the baseline is
// quiet; fixture B's new issue, PR, discussion and advisories show in the timeline, a rule on the labels sends the
// issue, not the PR, a rule on the type the discussion, and a rule on the severity the new advisory.
test("a repository watch reports new issues, PRs, discussions and advisories", async ({ page }) => {
  const t = tag();
  await page.goto("/inbox");
  await setFixture(page, "a");
  const call = await api(page);
  // Paths of what this test created, deleted at the end whatever happens: rules first, watch last.
  const created: string[] = [];
  try {
    const res = await call("POST", "/api/v1/watches", {
      name: `Items ${t}`,
      kind: "github_repo",
      schedule: "1h",
      config: {
        repo: "cli/cli",
        include_prereleases: true,
        api_url: UPSTREAM,
        new_issues: true,
        new_prs: true,
        new_discussions: true,
        advisories: true,
      },
    });
    expect(res.status()).toBe(201);
    const { id } = (await res.json()) as { id: string };
    created.unshift(`/api/v1/watches/${id}`);
    await expect
      .poll(async () => (await (await call("GET", `/api/v1/watches/${id}`)).json()).last_status, {
        timeout: 15_000,
      })
      .toBe("ok");
    const rule = await call("POST", "/api/v1/rules", {
      name: `Bugs ${t}`,
      watch_id: id,
      filter: '"bug" in event.payload.labels',
    });
    expect(rule.status()).toBe(201);
    created.unshift(`/api/v1/rules/${((await rule.json()) as { id: string }).id}`);
    // 017-AC3, 017-AC12: the poll's one discussion goes to Talk alone, ending with its gedour link.
    const talk = await call("POST", "/api/v1/channels", {
      name: `Talk disc ${t}`,
      type: "nextcloud_talk",
      config: { url: `${UPSTREAM}/`, conversation: `disc${t}` },
      secret: TALK_SECRET,
    });
    expect(talk.status()).toBe(201);
    const talkId = ((await talk.json()) as { id: string }).id;
    created.unshift(`/api/v1/channels/${talkId}`);
    const discRule = await call("POST", "/api/v1/rules", {
      name: `Discussions ${t}`,
      watch_id: id,
      filter: 'event.type == "discussion.opened"',
      channel_ids: [talkId],
    });
    expect(discRule.status()).toBe(201);
    created.unshift(`/api/v1/rules/${((await discRule.json()) as { id: string }).id}`);

    // 022-AC9: the DoD rule, on the severity.
    const critical = await call("POST", "/api/v1/rules", {
      name: `Critical ${t}`,
      watch_id: id,
      filter: 'event.payload.severity == "critical"',
    });
    expect(critical.status()).toBe(201);
    created.unshift(`/api/v1/rules/${((await critical.json()) as { id: string }).id}`);

    await setFixture(page, "b");
    await page.goto(`/watches/${id}`);
    await expect(page.getByText("No changes yet")).toBeVisible();
    await page
      .getByRole("region", { name: "Status" })
      .getByRole("button", { name: "Run now" })
      .click();
    await expect(page.getByRole("list", { name: "Events" }).getByRole("listitem")).toHaveText(
      [
        /Advisory GHSA-f2f3-q4q5-w6w7 \(CVE-2026-1234, critical\)/,
        /CVE-2026-90002 assigned to advisory GHSA-j2j3-m4m5-r6r7/,
        /Discussion #9515 opened by alice-q/,
        /PR #9514 opened by dependabot\[bot\]/,
        /Issue #9513 opened by alice-q/,
        /v2\.105\.0 published/,
        /v2\.103\.3 published/,
        /v2\.104\.0-rc\.1 promoted to release/,
      ],
      { timeout: 15_000 },
    );

    const routed = async () =>
      (
        (await (await call("GET", "/api/v1/inbox?state=all&limit=200")).json()).items as {
          event: { type: string; payload: { number?: number; ghsa_id?: string } };
          watch: { id: string };
        }[]
      )
        .filter((i) => i.watch.id === id)
        .map((i) => `${i.event.type} ${i.event.payload.number ?? i.event.payload.ghsa_id}`)
        .sort();
    await expect
      .poll(routed, { timeout: 15_000 })
      .toEqual([
        "advisory.published GHSA-f2f3-q4q5-w6w7",
        "discussion.opened 9515",
        "issue.opened 9513",
      ]);
    const discussion = (
      (await (await call("GET", "/api/v1/inbox?state=all&limit=200")).json()).items as {
        event: { id: number; type: string };
        watch: { id: string };
      }[]
    ).find((i) => i.watch.id === id && i.event.type === "discussion.opened");
    let talked: Received[] = [];
    await expect
      .poll(
        async () => {
          const all = (await (
            await page.request.get(`${UPSTREAM}/_received`)
          ).json()) as Received[];
          talked = all.filter((r) => r.endpoint === `talk-disc${t}`);
          return talked.length;
        },
        { timeout: 15_000 },
      )
      .toBe(1);
    const lines = (JSON.parse(talked[0]?.body ?? "{}") as { message: string }).message.split("\n");
    expect(lines[0]).toBe(`**Items ${t}: Discussion #9515 opened by alice-q**`);
    expect(lines.at(-2)).toMatch(/^\[Open upstream\]\(\S+\)$/);
    expect(lines.at(-1)).toBe(
      `[Open in gedour](${new URL(page.url()).origin}/inbox?event=${discussion?.event.id})`,
    );
    await page.goto("/inbox?state=all");
    await page.getByRole("button", { name: /Issue #9513 opened by alice-q/ }).click();
    const panel = page.getByRole("complementary", { name: "Issue #9513 opened by alice-q" });
    await expect(panel.getByRole("region", { name: "Details" })).toContainText("bug, enhancement");
    // 022-AC16: the advisory's rows, its vulnerabilities as lines, its description collapsed.
    await page.getByRole("button", { name: /Advisory GHSA-f2f3-q4q5-w6w7/ }).click();
    const advisory = page.getByRole("complementary", {
      name: "Advisory GHSA-f2f3-q4q5-w6w7 (CVE-2026-1234, critical)",
    });
    const rows = advisory.getByRole("region", { name: "Details" });
    await expect(rows).toContainText("Remote code execution through crafted session data");
    await expect(rows).toContainText("CWE-502");
    // One line per entry: innerText keeps the line breaks toContainText would collapse.
    const vulns = rows
      .getByText("vulnerabilities", { exact: true })
      .locator("xpath=following-sibling::dd[1]");
    expect((await vulns.innerText()).split("\n")).toEqual([
      "example.com/app (go): < 1.2.3, patched in 1.2.3",
      "example.com/app (go): >= 1.3.0, < 1.3.4, patched in 1.3.4",
    ]);
    await expect(rows).not.toContainText("{");
    const description = advisory.locator("details");
    await expect(description).not.toHaveAttribute("open");
    await description.getByText("Description").click();
    await expect(advisory.getByText(/unsafe deserializer/)).toBeVisible();
  } finally {
    // Alice's inbox is back as it was for a retry or a rerun.
    await setFixture(page, "a");
    for (const path of created) {
      expect.soft((await call("DELETE", path)).ok(), path).toBe(true);
    }
  }
});

// 022-AC14, 022-AC16: releases off and new_issues on, fixtures A then B show the new issue and no release event,
// and the state view never says the upstream has no releases.
test("a repository watch with releases off reports issues only", async ({ page }) => {
  const t = tag();
  await page.goto("/inbox");
  await setFixture(page, "a");
  const call = await api(page);
  let path = "";
  try {
    const res = await call("POST", "/api/v1/watches", {
      // Not "No releases": the page check below must not match the watch's own name.
      name: `Issues only ${t}`,
      kind: "github_repo",
      schedule: "1h",
      config: { repo: "cli/cli", api_url: UPSTREAM, releases: false, new_issues: true },
    });
    expect(res.status()).toBe(201);
    const { id } = (await res.json()) as { id: string };
    path = `/api/v1/watches/${id}`;
    await expect
      .poll(async () => (await (await call("GET", path)).json()).last_status, { timeout: 15_000 })
      .toBe("ok");
    await setFixture(page, "b");
    await page.goto(`/watches/${id}`);
    await page
      .getByRole("region", { name: "Status" })
      .getByRole("button", { name: "Run now" })
      .click();
    await expect(page.getByRole("list", { name: "Events" }).getByRole("listitem")).toHaveText(
      [/Issue #9513 opened by alice-q/],
      { timeout: 15_000 },
    );
    const events = (await (await call("GET", `${path}/events`)).json()).items as { type: string }[];
    expect(events.map((e) => e.type)).toEqual(["issue.opened"]);
    await page.getByRole("tab", { name: "State" }).click();
    await expect(page.getByText("Releases are not watched.")).toBeVisible();
    await expect(page.getByRole("main")).not.toContainText(/no releases|0 releases/i);
  } finally {
    await setFixture(page, "a");
    if (path) expect.soft((await call("DELETE", path)).ok(), path).toBe(true);
  }
});

// 008-AC13, 008-AC9, 011-AC12: a pasted issue URL picks the GitHub issue kind, reactions box checked; the baseline
// is quiet, then fixture B's close (not planned), new label, new comment and reactions show in the timeline.
test("an issue watch reports a close, a comment and reactions", async ({ page }) => {
  const t = tag();
  await page.goto("/watches/new");
  await setFixture(page, "a");
  await page.getByLabel("Paste a URL").fill("https://github.com/cli/cli/issues/9400");
  await expect(page.getByText("Recognized: GitHub issue")).toBeVisible();
  await expect(page.getByRole("radio", { name: /GitHub issue/ })).toBeChecked();
  await expect(page.getByLabel("Repository", { exact: true })).toHaveValue("cli/cli");
  await expect(page.getByLabel("Issue number")).toHaveValue("9400");
  await page.getByLabel("API URL (optional)").fill(UPSTREAM);
  await page.getByRole("checkbox", { name: "Report reactions" }).check();
  await page.getByLabel("Name").fill(`Issue ${t}`);
  await page.getByRole("button", { name: "Create watch" }).click();
  await expect(page.getByRole("heading", { level: 1, name: `Issue ${t}` })).toBeVisible();
  const id = new URL(page.url()).pathname.split("/").pop() as string;
  const call = await api(page);
  await expect
    .poll(async () => (await (await call("GET", `/api/v1/watches/${id}`)).json()).last_status, {
      timeout: 15_000,
    })
    .toBe("ok");

  await setFixture(page, "b");
  await page.reload();
  await expect(page.getByText("No changes yet")).toBeVisible();
  await page
    .getByRole("region", { name: "Status" })
    .getByRole("button", { name: "Run now" })
    .click();
  await expect(page.getByRole("list", { name: "Events" }).getByRole("listitem")).toHaveText(
    [
      /\+1 👍 on a comment of issue #9400/,
      /\+2 ❤️ on issue #9400/,
      /Issue #9400 commented by maintainer/,
      /Issue #9400 labels: bug, wontfix/,
      /Issue #9400 closed \(not planned\)/,
    ],
    { timeout: 15_000 },
  );
  await page.getByRole("tab", { name: "State" }).click();
  await expect(page.getByRole("tabpanel")).toContainText("closed (not planned)");

  await setFixture(page, "a");
  await call("DELETE", `/api/v1/watches/${id}`);
});

// 011-AC10, 011-AC7: a pasted discussion URL picks the GitHub discussion kind; the baseline is quiet, then
// fixture B's close (resolved), chosen answer and reply show in the timeline.
test("a discussion watch reports a close and a reply", async ({ page }) => {
  const t = tag();
  await page.goto("/watches/new");
  await setFixture(page, "a");
  await page.getByLabel("Paste a URL").fill("https://github.com/cli/cli/discussions/9507");
  await expect(page.getByText("Recognized: GitHub discussion")).toBeVisible();
  await expect(page.getByRole("radio", { name: /GitHub discussion/ })).toBeChecked();
  await expect(page.getByLabel("Repository", { exact: true })).toHaveValue("cli/cli");
  await expect(page.getByLabel("Discussion number")).toHaveValue("9507");
  await page.getByLabel("API URL (optional)").fill(UPSTREAM);
  await page.getByLabel("Name").fill(`Discussion ${t}`);
  await page.getByRole("button", { name: "Create watch" }).click();
  await expect(page.getByRole("heading", { level: 1, name: `Discussion ${t}` })).toBeVisible();
  const id = new URL(page.url()).pathname.split("/").pop() as string;
  const call = await api(page);
  await expect
    .poll(async () => (await (await call("GET", `/api/v1/watches/${id}`)).json()).last_status, {
      timeout: 15_000,
    })
    .toBe("ok");

  await setFixture(page, "b");
  await page.reload();
  await expect(page.getByText("No changes yet")).toBeVisible();
  await page
    .getByRole("region", { name: "Status" })
    .getByRole("button", { name: "Run now" })
    .click();
  await expect(page.getByRole("list", { name: "Events" }).getByRole("listitem")).toHaveText(
    [
      /Discussion #9507 reply by maintainer/,
      /Answer chosen on discussion #9507/,
      /Discussion #9507 closed \(resolved\)/,
    ],
    { timeout: 15_000 },
  );
  await page.getByRole("tab", { name: "State" }).click();
  await expect(page.getByRole("tabpanel")).toContainText("closed (resolved)");

  await setFixture(page, "a");
  await call("DELETE", `/api/v1/watches/${id}`);
});

// 019-AC12, 019-AC11: a pasted Actions URL picks the scheduled workflows kind; its first run reports fixture A's
// disabled workflow, then fixture B's re-enabled one shows on top.
test("a scheduled workflows watch reports a disabled then enabled workflow", async ({ page }) => {
  const t = tag();
  await page.goto("/watches/new");
  await setFixture(page, "a");
  await page.getByLabel("Paste a URL").fill("https://github.com/acme/widgets/actions");
  await expect(page.getByText("Recognized: GitHub scheduled workflows")).toBeVisible();
  await expect(page.getByRole("radio", { name: /GitHub scheduled workflows/ })).toBeChecked();
  await expect(page.getByLabel("Repository", { exact: true })).toHaveValue("acme/widgets");
  await page.getByLabel("API URL (optional)").fill(UPSTREAM);
  await page.getByLabel("Name").fill(`Schedules ${t}`);
  await page.getByRole("button", { name: "Create watch" }).click();
  await expect(page.getByRole("heading", { level: 1, name: `Schedules ${t}` })).toBeVisible();
  const id = new URL(page.url()).pathname.split("/").pop() as string;
  const call = await api(page);
  await expect
    .poll(async () => (await (await call("GET", `/api/v1/watches/${id}`)).json()).last_status, {
      timeout: 15_000,
    })
    .toBe("ok");

  // Unlike other kinds, the first run reports what is already broken.
  await page.reload();
  const events = page.getByRole("list", { name: "Events" }).getByRole("listitem");
  await expect(events).toHaveText([/Scheduled workflow mirror\.yml disabled \(inactivity\)/]);

  await setFixture(page, "b");
  await page
    .getByRole("region", { name: "Status" })
    .getByRole("button", { name: "Run now" })
    .click();
  await expect(events).toHaveText(
    [
      /Scheduled workflow mirror\.yml enabled/,
      /Scheduled workflow mirror\.yml disabled \(inactivity\)/,
    ],
    { timeout: 15_000 },
  );
  await page.getByRole("tab", { name: "State" }).click();
  await expect(page.getByRole("tabpanel")).toContainText(".github/workflows/mirror.yml");

  await setFixture(page, "a");
  await call("DELETE", `/api/v1/watches/${id}`);
});

// 010-AC18: a rule targeting a Web Push channel pushes its routed events and each delivery is sent.
// 017-AC2, 017-AC18: the poll's two events are one notification, "2 new events" with the watch name, opening /inbox.
test("a rule routes upstream changes to Web Push", async ({ page }) => {
  const t = tag();
  await setFixture(page, "a");
  await page.goto("/channels");
  const call = await api(page);
  // Paths of what this test created, deleted at the end whatever happens: rule first, device last.
  const created: string[] = [];
  try {
    const res = await call("POST", "/api/v1/watches", {
      name: `Pushed CLI ${t}`,
      kind: "github_repo",
      schedule: "1h",
      config: { repo: "cli/cli", include_prereleases: true, api_url: UPSTREAM },
    });
    expect(res.status()).toBe(201);
    const watch = (await res.json()) as { id: string; name: string };
    created.unshift(`/api/v1/watches/${watch.id}`);
    await expect
      .poll(
        async () => (await (await call("GET", `/api/v1/watches/${watch.id}`)).json()).last_status,
        { timeout: 15_000 },
      )
      .toBe("ok");
    const device = await addDevice(page, `Activity ${t}`);
    const devices = (await (await call("GET", "/api/v1/push/devices")).json()).items as {
      id: string;
      name: string;
    }[];
    created.push(`/api/v1/push/devices/${devices.find((d) => d.name === device)?.id}`);
    const ch = await call("POST", "/api/v1/channels", {
      name: `Push ${t}`,
      type: "web_push",
      config: { devices: "all", silent: false },
    });
    expect(ch.status()).toBe(201);
    const channel = (await ch.json()) as { id: string };
    created.unshift(`/api/v1/channels/${channel.id}`);
    const rule = await call("POST", "/api/v1/rules", {
      name: `Pushed ${t}`,
      watch_id: watch.id,
      filter: 'event.type == "release.published"',
      channel_ids: [channel.id],
    });
    expect(rule.status()).toBe(201);
    created.unshift(`/api/v1/rules/${((await rule.json()) as { id: string }).id}`);

    await setFixture(page, "b");
    expect((await call("POST", `/api/v1/watches/${watch.id}/run`)).status()).toBe(202);
    await expect
      .poll(
        async () =>
          (
            (await (await call("GET", `/api/v1/deliveries?channel_id=${channel.id}`)).json())
              .items as { status: string }[]
          ).map((d) => d.status),
        { timeout: 20_000 },
      )
      .toEqual(["sent", "sent"]);
    const pushed = ((await (await page.request.get(`${UPSTREAM}/_received`)).json()) as Received[])
      .filter((r) => r.endpoint.startsWith("push-"))
      .map((r) => JSON.parse(r.body) as { title: string; body: string; url: string })
      .filter((m) => m.body === watch.name || m.title.startsWith(`${watch.name}: `));
    expect(pushed).toEqual([
      expect.objectContaining({ title: "2 new events", body: watch.name, url: "/inbox" }),
    ]);
  } finally {
    // Leaves alice as she was: the watch takes its events and inbox items with it.
    await setFixture(page, "a");
    for (const path of created) {
      expect.soft((await call("DELETE", path)).ok(), path).toBe(true);
    }
  }
});

// 024-AC7, 024-AC20, 024-AC21, 024-AC22: a github_repo watch with new_prs tracks PR #9514 from open to merge
// on the fake upstream and folds both events into one collapsible stack in the inbox.
test("a repo watch tracks PR open then merge and folds them in the inbox", async ({ page }) => {
  const t = tag();
  await page.goto("/inbox");
  await setFixture(page, "a");
  const call = await api(page);
  const created: string[] = [];
  try {
    const res = await call("POST", "/api/v1/watches", {
      name: `PR folding ${t}`,
      kind: "github_repo",
      schedule: "1h",
      config: { repo: "cli/cli", api_url: UPSTREAM, releases: false, new_prs: true },
    });
    expect(res.status()).toBe(201);
    const { id } = (await res.json()) as { id: string };
    created.unshift(`/api/v1/watches/${id}`);
    await expect
      .poll(async () => (await (await call("GET", `/api/v1/watches/${id}`)).json()).last_status, {
        timeout: 15_000,
      })
      .toBe("ok");

    const rule = await call("POST", "/api/v1/rules", {
      name: `PRs ${t}`,
      watch_id: id,
      filter: "",
    });
    expect(rule.status()).toBe(201);
    created.unshift(`/api/v1/rules/${((await rule.json()) as { id: string }).id}`);

    // Fixture B introduces PR #9514 (opened) while ignoring pre-existing PR #9512 (merged).
    await setFixture(page, "b");
    expect((await call("POST", `/api/v1/watches/${id}/run`)).status()).toBe(202);
    const inboxTypes = async () =>
      (
        (await (await call("GET", `/api/v1/inbox?state=all&watch=${id}`)).json()).items as {
          event: { type: string; payload: { number?: number } };
        }[]
      ).map((i) => `${i.event.type}#${i.event.payload.number}`);
    await expect.poll(inboxTypes, { timeout: 15_000 }).toEqual(["pr.opened#9514"]);

    // Merge PR #9514 on the fake upstream and run again: emits pr.state_changed.
    expect((await page.request.post(`${UPSTREAM}/_pulls/9514/merge`)).status()).toBe(204);
    expect((await call("POST", `/api/v1/watches/${id}/run`)).status()).toBe(202);
    await expect
      .poll(inboxTypes, { timeout: 15_000 })
      .toEqual(["pr.state_changed#9514", "pr.opened#9514"]);

    // The inbox folds both events into one stack row with "2 updates" and condensed summary.
    await page.goto(`/inbox?state=all&watch=${id}`);
    await expect(page.getByText("1 row (2 events)")).toBeVisible();
    const stackBtn = page.locator(`#inbox-stack-${id}-pr-9514`);
    await expect(stackBtn).toContainText("PR #9514 opened by dependabot[bot], merged");
    const toggle = page.getByRole("button", { name: /^2 updates:/ });
    await expect(toggle).toHaveAttribute("aria-expanded", "false");

    await toggle.click();
    await expect(toggle).toHaveAttribute("aria-expanded", "true");
    const list = page.getByRole("list", { name: "Inbox, Today" });
    await expect(list.getByRole("listitem")).toHaveCount(3);
    await expect(list).toContainText("PR #9514 merged");
    await expect(list).toContainText("PR #9514 opened by dependabot[bot]");
    await expect(page.getByRole("complementary", { name: /^PR #/ })).toHaveCount(0);

    await stackBtn.click();
    const panel = page.getByRole("complementary", { name: "PR #9514 merged" });
    await expect(panel.getByRole("list", { name: "Updates (2)" })).toBeVisible();
  } finally {
    await setFixture(page, "a");
    for (const path of created) {
      expect.soft((await call("DELETE", path)).ok(), path).toBe(true);
    }
  }
});
