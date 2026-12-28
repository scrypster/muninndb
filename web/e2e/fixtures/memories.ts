import { expect, type Page } from "@playwright/test";

export async function createAndSearchMemory(
  page: Page,
  concept: string,
  content: string,
) {
  await page.locator(".sidebar-item").filter({ hasText: "Memories" }).click();
  await page.getByTestId("btn-new-memory").click();
  await page.getByTestId("input-concept").fill(concept);
  await page.getByTestId("input-content").fill(content);
  const created = page.waitForResponse(
    (response) =>
      response.request().method() === "POST" &&
      new URL(response.url()).pathname === "/api/engrams",
  );
  await page.getByTestId("btn-create-memory").click();
  const { id } = await (await created).json();
  expect(id).toBeTruthy();
  await expect(page.getByTestId("input-concept")).toBeHidden();
  const first = page.getByTestId("memory-item").first();
  await expect(first).toContainText(concept);

  await expect
    .poll(async () => {
      const response = await page.request.post("/api/activate?vault=default", {
        data: { context: [concept], max_results: 20, read_only: true },
      });
      expect(response.ok()).toBe(true);
      return (await response.json()).activations?.[0]?.id;
    })
    .toBe(id);

  const search = page.getByTestId("input-search");
  await search.fill(concept);
  const results = page.waitForResponse("**/api/activate?*");
  await search.press("Enter");
  expect((await (await results).json()).activations?.[0]?.id).toBe(id);
  await expect(first).toContainText(concept);
}
