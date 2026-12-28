import { test, expect } from "./fixtures/auth.js";
import { createAndSearchMemory } from "./fixtures/memories.js";

test("dashboard → create memory → search → settings persistence", async ({
  page,
}) => {
  await expect(page.getByTestId("stat-engram-count")).toBeVisible();
  await createAndSearchMemory(
    page,
    "smoke-test-concept",
    "Smoke test memory content.",
  );
  await page.locator(".sidebar-item").filter({ hasText: "Settings" }).click();
  await page.getByTestId("tab-plugins").click();
  const enrichSection = page.getByTestId("section-enrich-plugins");
  await expect(enrichSection).toBeVisible();
  await enrichSection.getByRole("button", { name: "Ollama" }).click();

  const modelInput = page.getByTestId("input-enrich-ollama-model");
  await expect(modelInput).toBeVisible();
  const isSelect = await modelInput.evaluate((el) => el.tagName === "SELECT");
  if (isSelect) {
    await modelInput.selectOption({ index: 0 });
  } else {
    await modelInput.fill("llama3.2");
  }

  const saved = page.waitForResponse(
    (response) =>
      response.request().method() === "PUT" &&
      new URL(response.url()).pathname === "/api/admin/plugin-config",
  );
  await page.getByTestId("btn-save-enrich").click();
  expect((await saved).ok()).toBe(true);
  await expect(page.locator(".toast.success").last()).toBeVisible();

  await page.reload();
  await page.locator(".app-layout").waitFor({ state: "visible" });

  const config = await page.request.get("/api/admin/plugin-config");
  expect((await config.json()).enrich_provider).toBe("ollama");
});
