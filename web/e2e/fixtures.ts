import { expect, test as base, type Page, type Response } from "@playwright/test";

export const ALICE = { username: "alice", password: "alice", name: "Alice Liddell" };
export const BOB = { username: "bob", password: "bob", name: "Bob Builder" };
/** Holds no gedour client role: the realm's refused user. */
export const CAROL = { username: "carol", password: "carol", name: "Carol Nora" };
/** Disposable: admin.spec.ts purges it, so no other spec may sign in as dave. */
export const DAVE = { username: "dave", password: "dave", name: "Dave Purged" };
/** Holds the 2000 watches of rule-picker.spec.ts, kept out of alice's and bob's lists. */
export const ERIN = { username: "erin", password: "erin", name: "Erin Fleet" };

// Every test fails on a CSP violation on our origin (the provider's pages carry their own policy).
// Collected on the Node side so reloads and navigations cannot wipe them; the console listener is a
// second net for reports the event misses.
export const test = base.extend<{ cspViolations: string[] }>({
  cspViolations: [
    async ({ page, baseURL }, use) => {
      const violations = await watchCsp(page, baseURL);
      await use(violations);
      expect(violations).toEqual([]);
    },
    { auto: true },
  ],
});

/** Collects CSP violations on our origin for page; the fixture does it for `page`, call it for others. */
export async function watchCsp(page: Page, baseURL: string | undefined): Promise<string[]> {
  const origin = new URL(baseURL ?? "http://localhost").origin;
  const violations: string[] = [];
  await page.exposeFunction("reportCspViolation", (o: string, v: string) => {
    if (o === origin) violations.push(v);
  });
  await page.addInitScript(() => {
    document.addEventListener("securitypolicyviolation", (e) => {
      const w = window as unknown as { reportCspViolation: (o: string, v: string) => void };
      w.reportCspViolation(location.origin, `${e.violatedDirective} ${e.blockedURI}`);
    });
  });
  page.on("console", (msg) => {
    const from = msg.location().url;
    if (
      msg.type() === "error" &&
      /Content Security Policy/i.test(msg.text()) &&
      from.startsWith(origin)
    ) {
      violations.push(msg.text());
    }
  });
  return violations;
}

export { expect };

/** Fills the Keycloak login form the app redirected to, and waits to be back on the app. */
export async function signInAtProvider(page: Page, user: { username: string; password: string }) {
  await expect(page).toHaveURL(/\/realms\/gedour-test\/protocol\/openid-connect\/auth/);
  await page.getByRole("textbox", { name: "Username or email" }).fill(user.username);
  await page.getByRole("textbox", { name: "Password", exact: true }).fill(user.password);
  await page.getByRole("button", { name: /^sign in$/i }).click();
}

/** The full-screen sign-in gate (002-AC1); name is its heading, which depends on the reason. */
export const gate = (page: Page, name: string | RegExp = "Sign in to continue") =>
  page.getByRole("heading", { level: 1, name });

/** Clicks "Sign in" on the gate, then signs in at the provider. */
export async function signInFromGate(page: Page, user: { username: string; password: string }) {
  await expect(gate(page)).toBeVisible();
  await page.getByRole("link", { name: "Sign in" }).click();
  await signInAtProvider(page, user);
}

// Watches target the fake upstream that scripts/e2e.sh starts; e2e never polls the real forges.
export const UPSTREAM = process.env.E2E_UPSTREAM_URL ?? "http://127.0.0.1:18091";

/** The shared secret of the fake upstream's Talk bot (testupstream.TalkSecret). */
export const TALK_SECRET = "fake-talk-bot-shared-secret-0123456789abcdef";

/** Bob's seeded watch and rules (seed.setup.ts); 3 events in his inbox, the 2 with CVE ids high. */
export const SEED = {
  watch: "Seeded CLI releases",
  rule: "Seeded inbox rule",
  highRule: "Seeded CVE rule",
};

/** Calls the API as the page's user, with the session's CSRF token. */
export async function api(page: Page) {
  const { csrf_token } = await (await page.request.get("/api/v1/me")).json();
  return (method: string, path: string, data?: unknown) =>
    page.request.fetch(path, { method, data, headers: { "X-CSRF-Token": csrf_token } });
}

/** Stores a credential in its warning period, with a long note, and returns its id; the caller deletes it. */
export async function expiringCredential(page: Page, name: string) {
  const res = await (
    await api(page)
  )("POST", "/api/v1/credentials", {
    name,
    kind: "registry_basic",
    username: "robot",
    secret: "e2e-expiring-secret",
    expires_on: new Date(Date.now() + 3 * 86_400_000).toISOString().slice(0, 10),
    note: `https://registry.example.test/${"account/".repeat(12)}tokens\nPull only.`,
  });
  expect(res.status(), await res.text()).toBe(201);
  return ((await res.json()) as { id: string }).id;
}

/**
 * Clicks until the POST to a URL matching url is not a 429, and returns that response. A user's channel and
 * rule tests share one 10 s window, and several specs test as bob.
 */
export async function untilNotTooSoon(page: Page, url: RegExp, click: () => Promise<void>) {
  // Each caller gets the 40 s on top of its own budget, the default test timeout being 30 s.
  test.info().setTimeout(test.info().timeout + 40_000);
  let res: Response | undefined;
  await expect(async () => {
    const next = page.waitForResponse((r) => url.test(r.url()) && r.request().method() === "POST");
    await click();
    res = await next;
    expect(res.status()).not.toBe(429);
  }).toPass({ intervals: [1000], timeout: 40_000 });
  return res as Response;
}

/** Switches the fake upstream's global fixture set; only seed.setup.ts and activity.spec.ts may. */
export async function setFixture(page: Page, set: "a" | "b") {
  expect((await page.request.post(`${UPSTREAM}/_fixture/${set}`)).status()).toBe(204);
}

/** Picks one watch by name in the rule form's watch picker, "Selected watches" on. */
export async function pickWatch(page: Page, name: string) {
  await page.getByRole("radio", { name: /^Selected watches/ }).check();
  await page.getByRole("searchbox", { name: "Search" }).fill(name);
  // The checkbox's name is the watch's name, then its target.
  const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  await page
    .getByRole("list", { name: "Watches to pick" })
    .getByRole("checkbox", { name: new RegExp(`^${escaped} `) })
    .check();
}

/** Enters a rule filter until its preview reads "Valid filter"; a retry adds parentheses, so it is a new query, not a cached 429. */
export async function enterFilter(
  page: Page,
  filter: string,
  enter: (text: string, attempt: number) => Promise<void>,
) {
  let attempt = 0;
  // Parallel specs signed in as one user share its preview budget: a 429 shows "Could not check" until it refills.
  await expect(async () => {
    const text = "(".repeat(attempt) + filter + ")".repeat(attempt);
    await enter(text, attempt++);
    await expect(page.getByText("Valid filter")).toBeVisible({ timeout: 2000 });
  }).toPass({ timeout: 10_000 });
}

/** The fake push service's subscription keys (testupstream.PushP256DH, PushAuth): it decrypts what they get. */
export const PUSH_KEYS = {
  p256dh: "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4",
  auth: "BTBZMqHH6r4Tts7J_aSIgg",
};

/** Registers a push device for the page's user, at the fake push service; returns its name. */
export async function addDevice(page: Page, label: string) {
  const id = `${label.replace(/\W/g, "")}${Date.now().toString(36)}${Math.floor(Math.random() * 1e4)}`;
  const name = `${label} device ${id}`;
  const res = await (
    await api(page)
  )("POST", "/api/v1/push/devices", {
    endpoint: `${UPSTREAM}/push/${id}`,
    keys: PUSH_KEYS,
    name,
    user_agent: "Mozilla/5.0 (X11; Linux x86_64) e2e",
  });
  expect(res.status()).toBe(201);
  return name;
}

/** The advisory routeAdvisoryInbox serves: its summary is the button and panel name. */
export const ROUTED_ADVISORY = "Advisory GHSA-e2e0-a11y-375p (CVE-2026-1234, critical)";

/**
 * 022-AC16: serves the newest inbox item as an advisory.published with the widest rows the panel shows: a long
 * vector and package names, several vulnerabilities. In the browser only: the user's real inbox stays as it is.
 */
export async function routeAdvisoryInbox(page: Page) {
  await page.route("**/api/v1/inbox?*", async (route) => {
    const res = await route.fetch();
    const body = (await res.json()) as { items: { event: { type: string; payload: object } }[] };
    const first = body.items[0];
    if (first) {
      first.event.type = "advisory.published";
      first.event.payload = {
        ghsa_id: "GHSA-e2e0-a11y-375p",
        cve_id: "CVE-2026-1234",
        severity: "critical",
        summary: "Remote code execution through crafted session data in the example application",
        url: "https://github.com/example/app/security/advisories/GHSA-e2e0-a11y-375p",
        published_at: "2026-11-04T10:00:00Z",
        cvss_score: 9.8,
        cvss_vector:
          "CVSS:4.0/" + "AV:N/AC:L/AT:N/PR:N/UI:N/VC:H/VI:H/VA:H/SC:H/SI:H/SA:H/".repeat(6),
        cwes: ["CWE-502", "CWE-20", "CWE-400"],
        vulnerabilities: Array.from({ length: 5 }, (_, i) => ({
          package: `example.com/${"averyveryverylongmodulename".repeat(3)}/v${i}`,
          ecosystem: "go",
          vulnerable: `>= 1.${i}.0, < 1.${i}.4`,
          patched: i === 4 ? "" : `1.${i}.4`,
        })),
        body: "Session data is decoded with an unsafe deserializer.\n\n" + "y".repeat(4 << 10),
        cves: ["CVE-2026-1234", "CVE-2026-90004"],
      };
    }
    await route.fulfill({ response: res, json: body });
  });
}
