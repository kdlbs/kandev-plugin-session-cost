import { runHistoricalImportControlDiagnostic } from "./historical-import-scale-helper.mjs";
import { loadSessionCostHostFixtures } from "./host-test-fixtures.mjs";

const { test, expect } = await loadSessionCostHostFixtures();

test.describe.serial("Session Cost installed control diagnostic", () => {
  test("captures post-failure status and ownership publication state", async ({
    testPage,
    apiClient,
    seedData,
    backend,
  }) => {
    test.setTimeout(180_000);
    await runHistoricalImportControlDiagnostic({ testPage, apiClient, seedData, backend, expect });
  });
});
