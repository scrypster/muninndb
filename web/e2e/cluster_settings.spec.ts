import type { Page } from "@playwright/test";
import { test, expect } from "./fixtures/auth.js";

const settingsURL = "/api/admin/cluster/settings";
const overviewURL = "/api/admin/cluster/overview";
const primary = {
  enabled: true,
  health: { status: "ok", role: "primary", is_leader: true, epoch: 1 },
  info: {
    node_id: "example-primary",
    cortex_id: "example-primary",
    epoch: 1,
    role: "primary",
    is_leader: true,
    fencing_token: 1,
    members: [
      { node_id: "example-primary", role: "primary", last_seq: 20000 },
      { node_id: "example-replica", role: "replica", last_seq: 20000 },
    ],
  },
  consistency: { score: 1, assessment: "excellent", node_scores: {} },
  join_token_ttl_seconds: 900,
  tls_configured: false,
  secret_configured: true,
};

async function openClusterSettings(page: Page) {
  await page.locator(".sidebar-item").filter({ hasText: "Cluster" }).click();
  await page
    .locator("button:not(.sidebar-item)")
    .filter({ hasText: /^\s*Settings\s*$/ })
    .click();
}

test("all four cluster settings persist through the admin API", async ({
  page,
}) => {
  const before = await page.request.get(settingsURL);
  expect(before.ok()).toBe(true);
  expect(await before.json()).toMatchObject({
    heartbeat_ms: expect.any(Number),
    sdown_beats: expect.any(Number),
    ccs_interval_seconds: expect.any(Number),
    reconcile_on_heal: expect.any(Boolean),
  });
  const data = {
    heartbeat_ms: 750,
    sdown_beats: 5,
    ccs_interval_seconds: 60,
    reconcile_on_heal: false,
  };
  const saved = await page.request.put(settingsURL, { data });
  expect(saved.ok()).toBe(true);
  expect(await saved.json()).toMatchObject({ saved: true });
  expect(await (await page.request.get(settingsURL)).json()).toMatchObject(
    data,
  );
});

test("Cluster Settings reads saved values and persists edits after reload", async ({
  page,
}) => {
  const overview = await page.request.get(overviewURL);
  expect(overview.ok()).toBe(true);
  if ((await overview.json()).enabled === false) {
    await page.route(overviewURL, (route) => route.fulfill({ json: primary }));
  }
  const seed = await page.request.put(settingsURL, {
    data: {
      heartbeat_ms: 1234,
      sdown_beats: 6,
      ccs_interval_seconds: 55,
      reconcile_on_heal: false,
    },
  });
  expect(seed.ok()).toBe(true);
  await openClusterSettings(page);
  const heartbeat = page.getByTestId("input-cluster-heartbeat-ms");
  const beats = page.getByTestId("input-cluster-sdown-beats");
  const interval = page.getByTestId("input-cluster-ccs-interval");
  const reconcile = page.getByTestId("toggle-cluster-reconcile-heal");
  await expect(heartbeat).toHaveValue("1234");
  await expect(beats).toHaveValue("6");
  await expect(interval).toHaveValue("55");
  await expect(reconcile).toHaveAttribute("aria-pressed", "false");
  await heartbeat.fill("850");
  await beats.fill("8");
  await interval.fill("35");
  await reconcile.click();
  await page.getByTestId("btn-save-cluster-settings").click();
  await expect(page.getByTestId("cluster-settings-saved-msg")).toBeVisible();
  await page.reload();
  await openClusterSettings(page);
  await expect(heartbeat).toHaveValue("850");
  await expect(beats).toHaveValue("8");
  await expect(interval).toHaveValue("35");
  await expect(reconcile).toHaveAttribute("aria-pressed", "true");
});

test("the cluster overview distinguishes a stopped replica, a failed refresh and standalone mode", async ({
  page,
}) => {
  await page.clock.install();
  let calls = 0;
  await page.route(overviewURL, (route) => {
    switch (++calls) {
      case 1:
        return route.fulfill({ json: primary });
      case 2:
        return route.fulfill({
          json: {
            ...primary,
            info: {
              ...primary.info,
              node_id: "example-replica",
              role: "replica",
              is_leader: false,
            },
            health: {
              status: "down",
              role: "replica",
              epoch: 1,
              reason: "Replica stopped replicating",
            },
          },
        });
      case 3:
        return route.fulfill({ status: 503 });
      default:
        return route.fulfill({ json: { enabled: false } });
    }
  });
  await page.locator(".sidebar-item").filter({ hasText: "Cluster" }).click();
  await expect(
    page.getByText("example-primary · Epoch 1 · Healthy"),
  ).toBeVisible();
  const row = page.getByRole("row").filter({ hasText: "example-replica" });
  await expect(row).toContainText("20000");
  await expect(row).not.toContainText("down");
  await page.clock.fastForward(5000);
  await expect(
    page.getByText(/example-replica .*Replica stopped replicating/),
  ).toBeVisible();
  await page.clock.fastForward(5000);
  await expect(page.getByText(/Cluster status unavailable/)).toBeVisible();
  const enable = page.getByRole("button", { name: "Enable Cluster Mode" });
  await expect(enable).toBeHidden();
  await page.clock.fastForward(5000);
  await expect(enable).toBeVisible();
  await page.clock.fastForward(30000);
  expect(calls).toBe(4);
});
