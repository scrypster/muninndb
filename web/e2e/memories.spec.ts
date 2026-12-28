import { test } from "./fixtures/auth.js";
import { createAndSearchMemory } from "./fixtures/memories.js";

test("create a memory, list it and find it in search", async ({ page }) => {
  await createAndSearchMemory(
    page,
    "playwright-test-concept",
    "This memory was written by the Playwright E2E test suite.",
  );
});
