import { expect, test, type Route } from "@playwright/test";

test("an empty vault list settles and settings tabs load once", async ({
  page,
}) => {
  const requests: string[] = [];
  page.on("request", (request) =>
    requests.push(new URL(request.url()).pathname),
  );
  await page.route("**/api/vaults", (route) => route.fulfill({ json: [] }), {
    times: 2,
  });
  await page.route("**/api/tags", (route) => route.abort());
  const plugins = page.waitForResponse("**/api/admin/plugin-config");
  await page.goto("/#/settings/plugins");
  await plugins;
  await expect(page.getByTestId("section-enrich-plugins")).toBeVisible();
  const keys = page.waitForResponse("**/api/admin/keys?*");
  await page.getByRole("button", { name: "API Keys", exact: true }).click();
  await keys;
  await expect(page).toHaveURL(/#\/settings\/keys$/);
  for (const path of [
    "/api/auth/check",
    "/api/vaults",
    "/api/admin/plugins",
    "/api/admin/embed/status",
    "/api/admin/plugin-config",
    "/api/admin/keys",
  ]) {
    expect(
      requests.filter((p) => p === path),
      path,
    ).toHaveLength(1);
  }
  expect(requests).not.toContain("/logs");
});

test("sign-in starts live logs and merges events that overlap history", async ({
  page,
}) => {
  await page.context().clearCookies();
  const requests: string[] = [];
  page.on("request", (request) =>
    requests.push(new URL(request.url()).pathname),
  );
  const checked = page.waitForResponse("**/api/auth/check");
  await page.goto("/#/settings/keys");
  await checked;
  expect(requests).not.toContain("/api/admin/keys");
  expect(requests).not.toContain("/logs");
  expect(requests).not.toContain("/events");
  await page.locator("input[autocomplete=username]:visible").fill("root");
  await page.locator("input[autocomplete=current-password]").fill("password");
  await page.getByRole("button", { name: "Sign in" }).click();
  await expect(page.locator(".ws-dot.connected")).toBeVisible();
  await expect(page).toHaveURL(/#\/dashboard$/);

  const logs = page.locator("#log-container");
  const matches = logs.getByText(/path=\/api\/admin\/plugin-config/);
  const marker = "/api/admin/plugin-config";
  const history = Promise.withResolvers<Route>();
  await page.route("**/logs", history.resolve, { times: 1 });
  await page.locator(".sidebar-item").filter({ hasText: "Logs" }).click();
  const route = await history.promise;
  await page.request.get(marker);
  const snapshot = await route.fetch();
  const rows = await snapshot.json();
  const overlaps = rows.filter(
    (row: { attrs?: { path?: string } }) => row.attrs?.path === marker,
  );
  await page.request.get(marker);
  await expect(matches).toHaveCount(2);
  await route.fulfill({ response: snapshot });
  await expect(logs.getByText(/path=\/api\/vaults/).first()).toBeVisible();
  await expect(matches).toHaveCount(overlaps.length + 1);
  await page.request.get(marker);
  await expect(matches).toHaveCount(overlaps.length + 2);
  const closed = page.waitForEvent(
    "requestfailed",
    (request) => new URL(request.url()).pathname === "/events",
  );
  await page.getByTitle("Sign out").click();
  await page
    .locator(".modal-backdrop:visible")
    .getByRole("button", { name: "Sign out" })
    .click();
  await expect(page.getByRole("button", { name: "Sign in" })).toBeVisible();
  await closed;
  await expect(page.locator(".ws-dot.connected")).toHaveCount(0);
});

test("Logs shows history offline and catches up on reconnect", async ({
  page,
}) => {
  const retry = Promise.withResolvers<Route>();
  let attempts = 0;
  await page.route("**/events", (route) => {
    attempts++;
    if (attempts === 1) return route.abort();
    retry.resolve(route);
  });
  await page.goto("/#/logs");
  const logs = page.locator("#log-container");
  await expect(logs.getByText(/path=\/api\/vaults/).first()).toBeVisible();
  const matches = logs.getByText(/path=\/api\/admin\/plugins/);
  const before = await matches.count();
  await page.request.get("/api/admin/plugins");
  await (await retry.promise).continue();
  await expect(page.locator(".ws-dot.connected")).toBeVisible();
  await expect(matches).toHaveCount(before + 1);
  await page.request.get("/api/admin/plugins");
  await expect(matches).toHaveCount(before + 2);
  expect(attempts).toBe(2);
});
