import fs from "node:fs";
import path from "node:path";
import { randomUUID } from "node:crypto";
import { fileURLToPath, pathToFileURL } from "node:url";
import { createCodexRolloutFixture } from "./codex-rollout-fixture.mjs";
import { installSessionCostPackage } from "./host-action-smoke-helper.mjs";

const hostRoot = process.env.KANDEV_HOST_ROOT || fileURLToPath(new URL("../../kandev", import.meta.url));
const pluginId = "kandev-session-cost";
const secondWorkspaceName = "Historical import queue fixture";
const renamedWorkspaceName = "Renamed historical import workspace";
const sqlite = process.getBuiltinModule("node:sqlite");
if (!sqlite) throw new Error("Historical import fixtures require the Node.js SQLite builtin");
const { DatabaseSync } = sqlite;

function assignSyntheticCodexSessionId(backend, sessionId) {
  const database = new DatabaseSync(path.join(backend.tmpDir, "kandev.db"));
  try {
    database.exec("PRAGMA busy_timeout = 5000");
    const row = database.prepare("SELECT metadata FROM task_sessions WHERE id = ?").get(sessionId);
    if (!row) throw new Error("Historical import fixture could not locate its disposable task session");
    let metadata;
    try {
      metadata = JSON.parse(row.metadata || "{}");
    } catch {
      metadata = {};
    }
    metadata.acp = metadata.acp && typeof metadata.acp === "object" ? metadata.acp : {};
    const transcriptId = randomUUID();
    metadata.acp.session_id = transcriptId;
    const result = database.prepare("UPDATE task_sessions SET metadata = ? WHERE id = ?").run(JSON.stringify(metadata), sessionId);
    if (Number(result.changes) !== 1) throw new Error("Historical import fixture could not update its disposable task session");
    return transcriptId;
  } finally {
    database.close();
  }
}

async function waitForSessionMetadataReady(apiClient, sessionId, expect, complete) {
  const readyStates = complete
    ? new Set(["IDLE", "WAITING_FOR_INPUT"])
    : new Set(["CREATED", "IDLE", "WAITING_FOR_INPUT"]);
  let session;
  await expect.poll(async () => {
    const response = await apiClient.rawRequest("GET", `/api/v1/task-sessions/${sessionId}`);
    if (!response.ok) return false;
    const payload = await response.json();
    session = payload.session;
    const state = session?.state;
    const preparedButUnstarted = !complete && state === "CREATED";
    return Boolean(readyStates.has(state) && (preparedButUnstarted || session?.metadata?.acp?.session_id));
  }, {
    timeout: 30_000,
    intervals: [250, 500, 1000],
    message: "Wait for stable metadata on the task session",
  }).toBe(true);
  return session;
}

async function waitForACPTranscriptId(apiClient, sessionId, expected, expect) {
  let transcriptId = "";
  await expect.poll(async () => {
    const response = await apiClient.rawRequest("GET", `/api/v1/task-sessions/${sessionId}`);
    if (!response.ok) return "";
    const payload = await response.json();
    transcriptId = payload.session?.metadata?.acp?.session_id || "";
    return transcriptId;
  }, {
    timeout: 30_000,
    intervals: [250, 500, 1000],
    message: "Wait for the synthetic transcript assignment to persist",
  }).toBe(expected);
  return transcriptId;
}

async function createSession({ apiClient, testPage, backend, workspaceId, workflowId, startStepId, repositoryId, seedData, title, expect, complete = true }) {
  const task = await apiClient.createTaskWithAgent(workspaceId, title, seedData.agentProfileId, {
    workflow_id: workflowId,
    workflow_step_id: startStepId,
    repository_ids: [repositoryId],
    executor_profile_id: seedData.worktreeExecutorProfileId,
    start_agent: false,
    prepare_session: true,
  });
  const sessions = await apiClient.listTaskSessions(task.id);
  const primary = sessions.sessions.find((session) => session.is_primary);
  if (!primary) throw new Error(`Historical import fixture did not prepare a session for ${title}`);

  if (!complete) {
    expect(["CREATED", "STARTING", "RUNNING", "IDLE", "WAITING_FOR_INPUT"]).toContain(primary.state);
  } else {
    await completeSession(testPage, task.id, expect);
  }
  await waitForSessionMetadataReady(apiClient, primary.id, expect, complete);
  const transcriptId = assignSyntheticCodexSessionId(backend, primary.id);
  expect(await waitForACPTranscriptId(apiClient, primary.id, transcriptId, expect)).toBe(transcriptId);

  return {
    task,
    sessionId: primary.id,
    transcriptId,
  };
}

async function completeSession(testPage, taskId, expect) {
  await testPage.goto(`/t/${taskId}`);
  const { SessionPage } = await import(pathToFileURL(path.join(hostRoot, "apps/web/e2e/pages/session-page.ts")).href);
  const sessionPage = new SessionPage(testPage);
  await sessionPage.waitForLoad();
  await sessionPage.sendMessageViaButton("/slow 1s");
  await expect(sessionPage.chat.getByText("Slow response complete after 1s.", { exact: false })).toBeVisible({ timeout: 60_000 });
}

async function configure(apiClient, collect, interval, expect) {
  const response = await apiClient.rawRequest("PATCH", `/api/plugins/${pluginId}`, {
    config: {
      command: "",
      collect_statistics: collect,
      collection_interval_minutes: interval,
    },
  });
  expect(response.status, await response.clone().text()).toBe(200);
}

async function readImportStatus(apiClient, workspaceId) {
  const response = await apiClient.rawRequest("POST", `/api/plugins/${pluginId}/actions/historical-import-status`, {
    workspaceId,
    body: {},
  });
  if (!response.ok) return undefined;
  return response.json();
}

async function waitForImportStatus(apiClient, workspaceId, status, expect, timeout = 120_000) {
  let state;
  await expect.poll(async () => {
    state = await readImportStatus(apiClient, workspaceId);
    return state?.status;
  }, { timeout, intervals: [250, 500, 1000], message: `Wait for ${workspaceId} import to become ${status}` }).toBe(status);
  return state;
}

async function waitForCollectedCoverage(apiClient, workspaceId, expect, timeout = 100_000) {
  let state;
  try {
    await expect.poll(async () => {
      state = await readImportStatus(apiClient, workspaceId);
      return Boolean(state?.collection_started_at && state?.collected_ranges?.length);
    }, {
      timeout,
      intervals: [500, 1000, 2000, 5000],
      message: "Wait for scheduled collection to record a source date",
    }).toBe(true);
  } catch (error) {
    throw new Error(`${String(error)}\nCoverage status summary: ${JSON.stringify({
      status: state?.status,
      collection_setting_known: state?.collection_setting_known,
      collection_enabled: state?.collection_enabled,
      has_collection_started_at: Boolean(state?.collection_started_at),
      collected_range_count: state?.collected_ranges?.length ?? 0,
      last_collected: Boolean(state?.reconciliation?.last_collected_at),
      reconciliation_status: state?.reconciliation?.status,
    })}`);
  }
  return state;
}

async function waitForReconciliation(apiClient, workspaceId, expectedStatus, expect, timeout = 120_000) {
  let state;
  await expect.poll(async () => {
    state = await readImportStatus(apiClient, workspaceId);
    return state?.reconciliation?.status;
  }, {
    timeout,
    intervals: [250, 500, 1000, 2000],
    message: `Wait for reconciliation to become ${expectedStatus}`,
  }).toBe(expectedStatus);
  return state;
}

async function readUsageTargetRecord(usage, testPage, workspaceId, taskId, sessionId, expect) {
  const page = await usage.usageFixture(testPage, workspaceId, { operation: "targets" });
  expect(page.Preparing).toBe(false);
  return (page.Targets ?? []).find((target) => target.TaskID === taskId && target.SessionID === sessionId);
}

function sourceReaderPid(backendPid) {
  if (!backendPid || process.platform !== "linux") return undefined;
  const pending = [backendPid];
  const visited = new Set();
  while (pending.length > 0) {
    const parent = pending.pop();
    if (!parent || visited.has(parent)) continue;
    visited.add(parent);
    let children = [];
    try {
      children = fs
        .readFileSync(`/proc/${parent}/task/${parent}/children`, "utf8")
        .trim()
        .split(/\s+/)
        .filter(Boolean)
        .map(Number);
    } catch {
      continue;
    }
    for (const child of children) {
      try {
        const executable = path.basename(fs.readlinkSync(`/proc/${child}/exe`)).replace(/ \(deleted\)$/, "");
        if (executable === "session-cost-source-reader") return child;
      } catch {
        // A child can exit while the process tree is being inspected.
      }
      pending.push(child);
    }
  }
  return undefined;
}

async function suspendEmbeddedSourceReader(backend, expect) {
  if (process.platform !== "linux") return undefined;
  let suspendedPid;
  await expect
    .poll(
      async () => {
        const candidate = sourceReaderPid(backend.pid());
        if (!candidate) return false;
        try {
          process.kill(candidate, "SIGSTOP");
          suspendedPid = candidate;
          return true;
        } catch {
          return false;
        }
      },
      { timeout: 30_000, intervals: [1, 2, 5, 10], message: "Wait for the embedded source reader to start" },
    )
    .toBe(true);
  return {
    resume() {
      if (!suspendedPid) return;
      try {
        const executable = path.basename(fs.readlinkSync(`/proc/${suspendedPid}/exe`)).replace(/ \(deleted\)$/, "");
        if (executable === "session-cost-source-reader") process.kill(suspendedPid, "SIGCONT");
      } catch {
        // The backend restart may already have stopped the reader process.
      }
      suspendedPid = undefined;
    },
  };
}

export async function runHistoricalImportSmoke({ testPage, apiClient, seedData, backend, expect, touch, prCapture }) {
  const packagePath = process.env.SESSION_COST_PACKAGE_PATH;
  if (!packagePath || process.env.SESSION_COST_EXPECT_ACTION !== "1") {
    throw new Error("Historical import smoke requires the rebuilt package and SESSION_COST_EXPECT_ACTION=1.");
  }
  const fixture = createCodexRolloutFixture();

  let installed = false;
  let firstTask;
  let skippedTask;
  let secondTask;
  let secondWorkspace;
  let fixturePluginInstalled = false;
  let firstRolloutPath;

  try {
    await backend.restart(fixture.environment(backend.tmpDir));
    const seedWorkspace = (await apiClient.listWorkspaces()).workspaces.find(
      (workspace) => workspace.id === seedData.workspaceId,
    );
    if (!seedWorkspace) throw new Error("Historical import fixture could not read its starting workspace label");
    await installSessionCostPackage(testPage, packagePath, expect);
    installed = true;
    await configure(apiClient, false, 60, expect);

    firstTask = await createSession({
      apiClient,
      testPage,
      backend,
      workspaceId: seedData.workspaceId,
      workflowId: seedData.workflowId,
      startStepId: seedData.startStepId,
      repositoryId: seedData.repositoryId,
      seedData,
      title: "Historical import session",
      expect,
      complete: false,
    });
    skippedTask = await createSession({
      apiClient,
      testPage,
      backend,
      workspaceId: seedData.workspaceId,
      workflowId: seedData.workflowId,
      startStepId: seedData.startStepId,
      repositoryId: seedData.repositoryId,
      seedData,
      title: "Historical import with unsafe attribution",
      expect,
    });
    const legacy = await apiClient.rawRequest("POST", `/api/v1/e2e/usage-history/${seedData.workspaceId}/adopt-legacy-session`, {
      session_id: firstTask.sessionId,
    });
    expect(legacy.status, await legacy.clone().text()).toBe(200);
    const legacyState = await legacy.json();
    expect(legacyState).toMatchObject({
      status: "adopted",
      source_scope_status: "eligible",
      has_transcript_id: true,
    });
    secondWorkspace = await apiClient.createWorkspace(secondWorkspaceName);
    await apiClient.updateWorkspace(secondWorkspace.id, { name: renamedWorkspaceName });
    const secondWorkflow = await apiClient.createWorkflow(secondWorkspace.id, "Historical import workflow", "simple");
    const secondSteps = await apiClient.listWorkflowSteps(secondWorkflow.id);
    const secondStartStep = secondSteps.steps.find((step) => step.is_start_step) ?? secondSteps.steps[0];
    const secondRepository = await apiClient.createRepository(
      secondWorkspace.id,
      path.join(backend.tmpDir, "repos", "e2e-repo"),
    );
    secondTask = await createSession({
      apiClient,
      testPage,
      backend,
      workspaceId: secondWorkspace.id,
      workflowId: secondWorkflow.id,
      startStepId: secondStartStep.id,
      repositoryId: secondRepository.id,
      seedData,
      title: "Queued historical import source revoked after discovery",
      expect,
    });
    firstRolloutPath = fixture.writeRollout(firstTask.transcriptId);
    fixture.writeRollout(secondTask.transcriptId, { paddingBytes: 64 * 1024 * 1024 });
    expect(firstTask.transcriptId === secondTask.transcriptId).toBe(false);
    const secondLegacy = await apiClient.rawRequest("POST", `/api/v1/e2e/usage-history/${secondWorkspace.id}/adopt-legacy-session`, {
      session_id: secondTask.sessionId,
    });
    expect(secondLegacy.status, await secondLegacy.clone().text()).toBe(200);
    const secondLegacyState = await secondLegacy.json();
    expect(secondLegacyState).toMatchObject({
      status: "adopted",
      source_scope_status: "eligible",
      has_transcript_id: true,
    });

    const unsafe = await apiClient.rawRequest("POST", `/api/v1/e2e/usage-history/${seedData.workspaceId}/mark-legacy-session-unsafe`, {
      session_id: skippedTask.sessionId,
    });
    expect(unsafe.status, await unsafe.clone().text()).toBe(200);

    const usage = await import(pathToFileURL(path.join(hostRoot, "apps/web/e2e/helpers/usage-history.ts")).href);
    const fixturePlugin = await import(
      pathToFileURL(path.join(hostRoot, "apps/web/e2e/helpers/plugin-fixture.ts")).href
    );
    await fixturePlugin.installFixturePlugin(testPage);
    fixturePluginInstalled = true;
    await usage.usageTarget(testPage, seedData.workspaceId, firstTask.task.id, firstTask.sessionId);
    const targetBeforeImport = await readUsageTargetRecord(
      usage,
      testPage,
      seedData.workspaceId,
      firstTask.task.id,
      firstTask.sessionId,
      expect,
    );
    expect(targetBeforeImport?.SourceScopeStatus).toBe("eligible");

    await testPage.goto(`/settings/plugins/${pluginId}`);
    const card = testPage.getByTestId("historical-import-settings");
    await expect(card).toBeVisible({ timeout: 30_000 });
    await expect(card).toContainText("Turn on automatic tracking and save changes to import past usage.");
    await expect(card.getByRole("button", { name: "Import disabled", exact: true })).toBeDisabled();
    const workspacePicker = card.getByRole("combobox", { name: "Workspace", exact: true });
    await expect(workspacePicker).toBeVisible();
    const selectWorkspace = async (label) => {
      await workspacePicker.click();
      await testPage.getByRole("option", { name: label, exact: true }).click();
    };

    await testPage.locator("#plugin-config-collection_interval_minutes").fill("1");
    await testPage.locator("#plugin-config-collect_statistics").click();
    await testPage.getByRole("button", { name: /^Save( changes)?$/i }).first().click();
    await expect(card.getByRole("button", { name: "Import past usage", exact: true })).toBeEnabled({ timeout: 30000 });
    await expect(card).toContainText("Kandev database");
    await expect(card.getByRole("link", { name: /Open Stats/ })).toHaveAttribute("href", /stats\/token-usage/);
    if (process.env.SESSION_COST_SMOKE_ARTIFACT_DIR) {
      await card.screenshot({path: path.join(process.env.SESSION_COST_SMOKE_ARTIFACT_DIR, touch ? "phone-settings.png" : "desktop-settings.png")});
    }
    let preImportStatus = await waitForCollectedCoverage(apiClient, seedData.workspaceId, expect);
    expect(preImportStatus).toMatchObject({
      status: "not_started",
      collection_setting_known: true,
      collection_enabled: true,
    });
    expect(preImportStatus.imported_ranges ?? []).toEqual([]);
    expect(preImportStatus.coverage_gaps ?? []).toEqual([]);
    expect(preImportStatus.reconciliation).toMatchObject({
      status: "idle",
      last_collected_at: expect.any(String),
    });
    expect(preImportStatus.collection_started_at).toMatch(/^\d{4}-\d{2}-\d{2}$/);
    expect(preImportStatus.collected_ranges.length).toBeGreaterThan(0);
    await testPage.reload();
    await expect(card).toBeVisible();
    await selectWorkspace(seedWorkspace.name);
    await expect(workspacePicker).toContainText(seedWorkspace.name);
    await expect(card).toContainText("Collecting since");
    await expect(card).toContainText("Last sync");
    await expect(card).toContainText("Earlier history not imported.");
    await expect(card.getByTestId("usage-reconcile-now")).toBeEnabled();
    await expect(card.getByTestId("usage-reconcile-rebuild")).toBeEnabled();
    if (prCapture?.capturing) {
      const { waitForFiniteAnimations } = await import(
        pathToFileURL(path.join(hostRoot, "apps/web/e2e/helpers/pr-capture.ts")).href
      );
      await waitForFiniteAnimations(card);
      await prCapture.screenshot(touch ? "phone-reconciliation-optional" : "desktop-reconciliation-optional", {
        caption: touch ? "Collected coverage before import on a phone" : "Collected coverage before import on desktop",
      });
    }

    const origin = new URL(testPage.url()).origin;
    await testPage.context().addCookies([{ name: "kandev_locale", value: "pt-pt", url: origin }]);
    await testPage.reload();
    const localizedCard = testPage.getByTestId("historical-import-settings");
    await expect(testPage.locator("html")).toHaveAttribute("lang", "pt-pt");
    await expect(localizedCard).toContainText("A recolher desde");
    await expect(localizedCard.getByRole("button", { name: "Procurar nova utilização", exact: true })).toBeEnabled();
    await testPage.context().addCookies([{ name: "kandev_locale", value: "en", url: origin }]);
    await testPage.reload();
    await expect(card.getByRole("button", { name: "Import past usage", exact: true })).toBeVisible();

    const unavailableRolloutPath = `${firstRolloutPath}.temporarily-unavailable`;
    fs.renameSync(firstRolloutPath, unavailableRolloutPath);
    const firstReconcileResponses = [];
    const captureFirstReconcileResponse = (response) => {
      if (new URL(response.url()).pathname.endsWith("/actions/usage-reconcile-now")) {
        firstReconcileResponses.push(response.status());
      }
    };
    testPage.on("response", captureFirstReconcileResponse);
    await card.getByTestId("usage-reconcile-now").click();
    await expect.poll(() => firstReconcileResponses.length, { timeout: 15_000 }).toBe(1);
    testPage.off("response", captureFirstReconcileResponse);
    expect(firstReconcileResponses[0]).toBe(202);
    const failedReconciliation = await waitForReconciliation(apiClient, seedData.workspaceId, "failed", expect);
    expect(failedReconciliation.reconciliation.last_attempt_at).toBeTruthy();
    expect(failedReconciliation.reconciliation.last_success_at).toBeFalsy();
    expect(failedReconciliation.coverage_gaps).toEqual(preImportStatus.collected_ranges);
    await expect(card.getByTestId("usage-reconciliation-status")).toContainText("Reconciliation failed. Try again.");
    await expect(card.getByTestId("usage-coverage-gaps")).toContainText("missing");
    if (prCapture?.capturing) {
      const { waitForFiniteAnimations } = await import(
        pathToFileURL(path.join(hostRoot, "apps/web/e2e/helpers/pr-capture.ts")).href
      );
      await waitForFiniteAnimations(card);
      await prCapture.screenshot(touch ? "phone-reconciliation-gaps" : "desktop-reconciliation-gaps", {
        caption: touch ? "A missing source date is shown on a phone" : "A missing source date is shown on desktop",
      });
    }
    fs.renameSync(unavailableRolloutPath, firstRolloutPath);
    await card.getByTestId("usage-reconcile-now").click();
    const successfulReconciliation = await waitForReconciliation(apiClient, seedData.workspaceId, "completed", expect);
    expect(successfulReconciliation.reconciliation.last_attempt_at).toBeTruthy();
    expect(successfulReconciliation.reconciliation.last_success_at).toBeTruthy();
    expect(successfulReconciliation.coverage_gaps ?? []).toEqual([]);
    await expect(card).toContainText("Last checked");
    await expect(card).toContainText("Last successful check");
    await expect(card.getByRole("button", { name: "Import past usage", exact: true })).toBeVisible();

    await workspacePicker.click();
    await expect(testPage.getByRole("option", { name: renamedWorkspaceName, exact: true })).toBeVisible();
    await testPage.keyboard.press("Escape");
    await workspacePicker.focus();
    await expect(workspacePicker).toBeFocused();
    await workspacePicker.press("Tab");
    await expect(card.getByRole("button", { name: "Import past usage", exact: true })).toBeFocused();

    await selectWorkspace(renamedWorkspaceName);
    await expect(workspacePicker).toContainText(renamedWorkspaceName);
    await expect(card).not.toContainText("Last successful check");
    const secondWorkspaceStatus = await readImportStatus(apiClient, secondWorkspace.id);
    expect(secondWorkspaceStatus?.status).toBe("not_started");
    expect(secondWorkspaceStatus?.imported_ranges ?? []).toEqual([]);
    await selectWorkspace(seedWorkspace.name);
    await expect(card).toContainText("Last successful check");
    await expect(card.getByRole("button", { name: "Import past usage", exact: true })).toBeVisible();
    await card.getByRole("button", { name: "Import past usage", exact: true }).click();
    const completed = await waitForImportStatus(apiClient, seedData.workspaceId, "completed", expect);
    expect(completed).toMatchObject({
      sessions_found: 2,
      sessions_imported: 1,
      sessions_missing: 0,
      sessions_skipped: 0,
      sessions_changed: 0,
      sessions_unverified: 1,
    });
    const targetAfterImport = await readUsageTargetRecord(
      usage,
      testPage,
      seedData.workspaceId,
      firstTask.task.id,
      firstTask.sessionId,
      expect,
    );
    const changedTargetFields = Object.keys({ ...targetBeforeImport, ...targetAfterImport })
      .filter((key) => key !== "SubjectBinding" && JSON.stringify(targetBeforeImport[key]) !== JSON.stringify(targetAfterImport[key]))
      .sort();
    expect(changedTargetFields).toEqual([]);
    expect(targetAfterImport.SubjectBinding === targetBeforeImport.SubjectBinding).toBe(true);

    let reportReady;
    try {
      reportReady = await usage.waitForUsage(testPage, seedData.workspaceId, "1620", {
        group: "session",
        task_id: firstTask.task.id,
        session_id: firstTask.sessionId,
      });
    } catch (error) {
      const observed = await usage.readUsage(testPage, seedData.workspaceId, {
        group: "session",
        task_id: firstTask.task.id,
        session_id: firstTask.sessionId,
      }).catch(() => undefined);
      const canonical = await usage.usageFixture(testPage, seedData.workspaceId, {
        operation: "canonical",
        filter: { TaskIDs: [firstTask.task.id], SessionIDs: [firstTask.sessionId] },
        page: { Limit: 200 },
      }).catch(() => undefined);
      throw new Error(`${String(error)}\nRetained read summary: ${JSON.stringify({
        projection_status: observed?.projection_status,
        projection_pending: observed?.projection_pending,
        has_generation: Boolean(observed?.projection_generation),
        total_tokens: observed?.totals?.amounts_decimal?.total_tokens,
        canonical_rows: canonical?.rows?.length ?? 0,
        canonical_token_values: canonical?.rows?.map((row) => ({
          input_tokens: row.InputTokens,
          output_tokens: row.OutputTokens,
          cache_read_tokens: row.CacheReadTokens,
          cache_write_tokens: row.CacheWriteTokens,
          reasoning_tokens: row.ReasoningTokens,
          total_tokens: row.TotalTokens,
          cost_subcents: row.CostSubcents,
        })) ?? [],
      })}`);
    }
    expect(Number(reportReady.totals.amounts_decimal?.cost_subcents ?? "0")).toBeGreaterThan(0);

    const readCanonicalRows = async () => {
      const result = await usage.usageFixture(testPage, seedData.workspaceId, {
        operation: "canonical",
        filter: { TaskIDs: [firstTask.task.id], SessionIDs: [firstTask.sessionId] },
        page: { Limit: 200 },
      });
      return result.rows.map((row) => ({
        id: row.ID,
        revision: row.Revision,
        payloadDigest: row.PayloadDigest,
        totalTokens: row.TotalTokens,
        costSubcents: row.CostSubcents,
      })).sort((left, right) => left.id.localeCompare(right.id));
    };
    const beforeRepeatRows = await readCanonicalRows();
    expect(beforeRepeatRows.length).toBeGreaterThan(0);
    expect(beforeRepeatRows.every((row) => row.revision > 0)).toBe(true);

    await testPage.goto(`/settings/plugins/${pluginId}`);
    await expect(card.getByRole("button", { name: "Import again", exact: true })).toBeVisible({ timeout: 30_000 });
    const targetBeforeRepeat = await usage.usageTarget(testPage, seedData.workspaceId, firstTask.task.id, firstTask.sessionId);
    await card.getByRole("button", { name: "Import again", exact: true }).click();
    const repeated = await waitForImportStatus(apiClient, seedData.workspaceId, "completed", expect);
    const targetAfterRepeat = await usage.usageTarget(testPage, seedData.workspaceId, firstTask.task.id, firstTask.sessionId);
    expect(targetAfterRepeat.SubjectBinding === targetBeforeRepeat.SubjectBinding).toBe(true);
    expect(repeated).toMatchObject({
      sessions_found: 2,
      sessions_imported: 1,
      sessions_missing: 0,
      sessions_skipped: 0,
      sessions_changed: 0,
      sessions_unverified: 1,
    });
    const afterRepeatRows = await readCanonicalRows();
    expect(afterRepeatRows).toEqual(beforeRepeatRows);
    const repeatUsage = await usage.waitForUsage(testPage, seedData.workspaceId, "1620", {
      group: "session",
      task_id: firstTask.task.id,
      session_id: firstTask.sessionId,
    });
    expect(Number(repeatUsage.totals.amounts_decimal?.cost_subcents ?? "0")).toBeGreaterThan(0);
    await expect(card).toContainText("1 of 2 sessions imported or already current.");

    const rebuildResponses = [];
    const captureRebuildResponse = (response) => {
      if (new URL(response.url()).pathname.endsWith("/actions/usage-reconcile-rebuild")) {
        rebuildResponses.push(response.status());
      }
    };
    testPage.on("response", captureRebuildResponse);
    await selectWorkspace(seedWorkspace.name);
    await testPage.context().addCookies([{ name: "kandev_locale", value: "pt-pt", url: new URL(testPage.url()).origin }]);
    await testPage.reload();
    await selectWorkspace(seedWorkspace.name);
    await card.locator("summary").click();
    const rebuildButton = card.getByRole("button", { name: "Reconstruir histórico de utilização", exact: true });
    await rebuildButton.click();
    const rebuildDialog = testPage.getByTestId("rebuild-history-dialog");
    await expect(rebuildDialog).toBeVisible();
    await expect(rebuildDialog).toContainText("Reconstruir o histórico de utilização?");
    await expect(rebuildDialog).toContainText(seedWorkspace.name);
    await expect(rebuildDialog).toContainText(/\d{4}/);
    if (prCapture?.capturing) {
      const { waitForFiniteAnimations } = await import(
        pathToFileURL(path.join(hostRoot, "apps/web/e2e/helpers/pr-capture.ts")).href
      );
      await waitForFiniteAnimations(rebuildDialog);
      await prCapture.screenshot(touch ? "phone-rebuild-confirmation" : "desktop-rebuild-confirmation", {
        caption: touch ? "Rebuild scope confirmation on a phone" : "Rebuild scope confirmation on desktop",
      });
    }
    await rebuildDialog.getByTestId("rebuild-history-cancel").click();
    await expect(rebuildDialog).toBeHidden();
    expect(rebuildResponses).toEqual([]);
    await card.getByRole("button", { name: "Reconstruir histórico de utilização", exact: true }).click();
    await testPage.getByTestId("rebuild-history-dialog").getByTestId("rebuild-history-confirm").click();
    await expect.poll(() => rebuildResponses.length, { timeout: 15_000 }).toBe(1);
    expect(rebuildResponses[0]).toBe(202);
    const rebuilt = await waitForReconciliation(apiClient, seedData.workspaceId, "completed", expect);
    expect(rebuilt.reconciliation.last_attempt_at).toBeTruthy();
    expect(rebuilt.reconciliation.last_success_at).toBeTruthy();
    testPage.off("response", captureRebuildResponse);
    await testPage.context().addCookies([{ name: "kandev_locale", value: "en", url: new URL(testPage.url()).origin }]);
    await testPage.reload();
    await selectWorkspace(seedWorkspace.name);
    await expect(card).toContainText("Last successful check");

    if (prCapture?.capturing) {
      const { waitForFiniteAnimations } = await import(
        pathToFileURL(path.join(hostRoot, "apps/web/e2e/helpers/pr-capture.ts")).href
      );
      await waitForFiniteAnimations(card);
      await prCapture.screenshot(touch ? "phone-import-completed" : "desktop-import-completed", {
        caption: touch ? "Completed historical import on a phone" : "Completed historical import on desktop",
      });
    }

    await testPage.goto(`/t/${skippedTask.task.id}`);
    if (touch) await testPage.getByRole("button", { name: "More actions", exact: true }).tap();
    const costAction = testPage.getByRole("button", { name: "Session cost", exact: true });
    await expect(costAction).toBeVisible();
    if (touch) await costAction.tap();
    else {
      await costAction.focus();
      await costAction.press("Enter");
    }
    await expect(testPage.locator('[data-slot="tooltip-content"]:visible')).toContainText("Cost can't be attributed safely for this session");

    const modelReport = await usage.readUsage(testPage, seedData.workspaceId, {
      group: "model",
      include_undated: "true",
      timezone: "UTC",
    });
    const modelReportSummary = {
      has_history: modelReport.has_history,
      has_range_data: modelReport.has_range_data,
      dated_coverage: modelReport.dated_coverage,
      undated_coverage: modelReport.undated_coverage,
      total_rows: modelReport.total_rows,
      row_count: modelReport.rows?.length,
      total_tokens: modelReport.totals?.amounts_decimal?.total_tokens,
      cost_subcents: modelReport.totals?.amounts_decimal?.cost_subcents,
    };
    expect(
      modelReportSummary.total_tokens,
      `unfiltered all-time model report: ${JSON.stringify(modelReportSummary)}`,
    ).toBe("1620");

    let pageReportSummary;
    const capturePageUsageResponse = async (response) => {
      const url = new URL(response.url());
      if (!url.pathname.endsWith("/stats/token-usage")) return;
      if (url.searchParams.get("group") !== "model") return;
      const body = await response.json().catch(() => undefined);
      if (!body) return;
      pageReportSummary = {
        status: response.status(),
        range: url.searchParams.get("range"),
        group: url.searchParams.get("group"),
        include_undated: url.searchParams.get("include_undated"),
        has_history: body.has_history,
        has_range_data: body.has_range_data,
        dated_coverage: body.dated_coverage,
        undated_coverage: body.undated_coverage,
        total_rows: body.total_rows,
        row_count: body.rows?.length,
        total_tokens: body.totals?.amounts_decimal?.total_tokens,
        cost_subcents: body.totals?.amounts_decimal?.cost_subcents,
      };
    };
    testPage.on("response", capturePageUsageResponse);
    try {
      await testPage.goto(`/settings/plugins/${pluginId}`);
      await selectWorkspace(seedWorkspace.name);
      const statsLink = card.getByRole("link", { name: /Open Stats/ });
      await expect(statsLink).toHaveAttribute("href", `/stats/token-usage?range=all&workspace=${seedData.workspaceId}`);
      if (touch) await statsLink.tap();
      else await statsLink.press("Enter");
      const summary = testPage.getByTestId("token-usage-summary");
      await expect(testPage.getByRole("tab", { name: "Token Usage", exact: true })).toBeVisible();
      await expect(summary).toContainText("1,620");
      if (prCapture?.capturing) {
        const { waitForFiniteAnimations } = await import(
          pathToFileURL(path.join(hostRoot, "apps/web/e2e/helpers/pr-capture.ts")).href
        );
        await waitForFiniteAnimations(summary);
        await prCapture.screenshot(touch ? "phone-import-stats" : "desktop-import-stats", {
          caption: touch ? "Imported usage on a phone" : "Imported usage on desktop",
        });
      }
    } catch (error) {
      throw new Error(`${String(error)}\nStats UI read: ${JSON.stringify(pageReportSummary)}`);
    } finally {
      testPage.off("response", capturePageUsageResponse);
    }

    await configure(apiClient, false, 1, expect);
    await testPage.goto(`/settings/plugins/${pluginId}`);
    await expect(card).toContainText("Turn on automatic tracking and save changes to import past usage.");
    const disabledAction = card.getByRole("button", { name: "Import disabled", exact: true });
    await expect(disabledAction).toBeDisabled();
    await expect(
      card.getByRole("combobox", { name: "Workspace", exact: true }),
    ).toContainText(seedWorkspace.name);
    if (prCapture?.capturing) {
      const { waitForFiniteAnimations } = await import(
        pathToFileURL(path.join(hostRoot, "apps/web/e2e/helpers/pr-capture.ts")).href
      );
      await waitForFiniteAnimations(card);
      await prCapture.screenshot(touch ? "phone-import-disabled" : "desktop-import-disabled", {
        caption: touch ? "Disabled collection guidance on a phone" : "Disabled collection guidance on desktop",
      });
    }
  } finally {
    if (fixturePluginInstalled) await apiClient.rawRequest("DELETE", "/api/plugins/kandev-plugin-e2e").catch(() => undefined);
    if (installed) await apiClient.rawRequest("DELETE", `/api/plugins/${pluginId}`).catch(() => undefined);
    if (secondTask?.task?.id) await apiClient.deleteTask(secondTask.task.id, { discardWorktreeChanges: true }).catch(() => undefined);
    if (skippedTask?.task?.id) await apiClient.deleteTask(skippedTask.task.id, { discardWorktreeChanges: true }).catch(() => undefined);
    if (firstTask?.task?.id) await apiClient.deleteTask(firstTask.task.id, { discardWorktreeChanges: true }).catch(() => undefined);
    if (secondWorkspace?.id) await apiClient.deleteWorkspace(secondWorkspace.id, renamedWorkspaceName).catch(() => undefined);
    try {
      await backend.restart();
    } finally {
      fixture.cleanup();
    }
  }
}

// Hold the activity view at a deterministic point. The separate restart
// journey exercises real admission, publication and Stats readback.
export async function checkImportActivity({ testPage, apiClient, expect, touch }) {
  await installSessionCostPackage(testPage, process.env.SESSION_COST_PACKAGE_PATH, expect);
  const pattern = "**/actions/historical-import-status";
  let failed = false;
  try {
    await testPage.route(pattern, (route) => route.fulfill({ json: {
      collection_setting_known: true, collection_enabled: true,
      status: failed ? "failed" : "running", phase: "daily",
      days_done: 0, days_total: 197, current_day: "2026-06-09",
      started_at: new Date(Date.now() - 150_000).toISOString(),
      sessions_found: 3248, attempt: failed ? 3 : 1, attempt_limit: 3,
      timed_out: failed, eta_seconds: failed ? undefined : 420,
      progress: { stage: "reading", done: 812, total: 3248, chunks: 187,
        bytes: 145000, updated_at: new Date().toISOString() },
    }}));
    await testPage.goto(`/settings/plugins/${pluginId}`);
    const card = testPage.getByTestId("historical-import-settings");
    await expect(card).toContainText("812 of 3248 sources");
    await expect(card).not.toContainText("0 of 197");
    const toggle = card.locator("summary").filter({ hasText: "Activity details" });
    if (touch) await toggle.tap();
    else await toggle.press("Enter");
    await expect(card.getByText(/Embedded reader/)).toBeVisible();
    if (process.env.SESSION_COST_SMOKE_ARTIFACT_DIR) {
      await card.screenshot({path: path.join(process.env.SESSION_COST_SMOKE_ARTIFACT_DIR, touch ? "phone-progress.png" : "desktop-progress.png")});
    }
    failed = true;
    await expect(card).toContainText("The operation timed out", {timeout: 15000});
    await expect(card.getByRole("button", {name: /Resume/})).toBeEnabled();
  } finally {
    await testPage.unroute(pattern);
    await apiClient.rawRequest("DELETE", "/api/plugins/kandev-session-cost");
  }
}
