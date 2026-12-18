import { runAndWriteHistoricalImportLifecycleDiagnostic } from "./historical-import-scale-helper.mjs";
import { loadSessionCostHostFixtures } from "./host-test-fixtures.mjs";

const { test, expect } = await loadSessionCostHostFixtures();

test.describe.serial("Session Cost synthetic import lifecycle diagnostic", () => {
  test("captures process state around resumed 105k-claim publication", async ({
    testPage,
    apiClient,
    seedData,
    backend,
  }) => {
    test.setTimeout(600_000);
    await runAndWriteHistoricalImportLifecycleDiagnostic({ testPage, apiClient, seedData, backend, expect });
  });
});
