import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";

function bundleSource() {
  return readFileSync(new URL("../ui/bundle.js", import.meta.url), "utf8");
}

function element(type, props, ...children) {
  const node = { type, props: props || {}, children: children.flat(Infinity) };
  if (node.props.ref && typeof node.props.ref === "object") {
    node.props.ref.current = {
      contains(target) {
        return target === node.dom || Boolean(target && target.insideTrigger);
      },
    };
  }
  node.dom = new FakeElement();
  return node;
}

class FakeNode {}

class FakeElement extends FakeNode {
  constructor(closestResult = null) {
    super();
    this.closestResult = closestResult;
  }

  closest(selector) {
    return selector === '[data-slot="tooltip-content"]' ? this.closestResult : null;
  }
}

function createDocument() {
  const listeners = new Map();
  return {
    addEventListener(type, listener) {
      if (!listeners.has(type)) listeners.set(type, new Set());
      listeners.get(type).add(listener);
    },
    removeEventListener(type, listener) {
      listeners.get(type)?.delete(listener);
    },
    dispatchEvent(event) {
      for (const listener of listeners.get(event.type) || []) listener(event);
    },
  };
}

function findElement(node, predicate) {
  if (Array.isArray(node)) {
    for (const child of node) {
      const match = findElement(child, predicate);
      if (match) return match;
    }
    return null;
  }
  if (!node || typeof node !== "object") return null;
  if (predicate(node)) return node;
  return findElement(node.children, predicate);
}

function findElements(node, predicate, matches = []) {
  if (Array.isArray(node)) {
    for (const child of node) findElements(child, predicate, matches);
    return matches;
  }
  if (!node || typeof node !== "object") return matches;
  if (predicate(node)) matches.push(node);
  return findElements(node.children, predicate, matches);
}

function flushPromises() {
  return new Promise((resolve) => setImmediate(resolve));
}

function createFakeTimers() {
  let now = 0;
  let nextId = 1;
  const timers = new Map();
  return {
    setTimeout(callback, delay = 0) {
      const id = nextId++;
      timers.set(id, { callback, due: now + Number(delay || 0) });
      return id;
    },
    clearTimeout(id) {
      timers.delete(id);
    },
    now() {
      return now;
    },
    advance(duration) {
      const end = now + duration;
      while (true) {
        const next = [...timers.entries()]
          .filter(([, timer]) => timer.due <= end)
          .sort((a, b) => a[1].due - b[1].due)[0];
        if (!next) break;
        const [id, timer] = next;
        timers.delete(id);
        now = timer.due;
        timer.callback();
      }
      now = end;
    },
    size() {
      return timers.size;
    },
  };
}

function costResponse(overrides = {}) {
  return {
    found: true,
    cost: 1,
    turns: 1,
    cost_per_turn: 1,
    input: 10,
    output: 5,
    cache_read: 0,
    models: [],
    tokscale: { installed: true },
    acp_session_id: "acp-1",
    ...overrides,
  };
}

function savedCanonicalMetricResponse() {
  const amounts = { input: "100", output: "0", cache_read: "0", cache_write: "0", reasoning: "0", total: "100", turns: "2" };
  return costResponse({
    saved: true, report_state: "ready", projection_status: "ready", projection_generation: "canonical-metric-generation",
    cost: 0.002, cost_known: true, cost_basis: "estimated", currency: "USD", cost_per_turn: 0.001,
    input: 100, output: 0, cache_read: 0, cache_write: 0, reasoning: 0, total: 100, turns: 2,
    token_amounts: { ...amounts },
    models: [{
      model: "exact/model", provider: "provider", input: 100, output: 0, cache_read: 0, cache_write: 0, reasoning: 0,
      token_amounts: { ...amounts }, cost: 0.002, cost_known: true, cost_basis: "estimated", currency: "USD", cost_subcents_exact: "20",
    }],
  });
}

function renderedText(node) {
  if (Array.isArray(node)) return node.map(renderedText).join("");
  if (node == null || typeof node === "boolean") return "";
  if (typeof node !== "object") return String(node);
  return renderedText(node.children);
}

function createReactHarness() {
  const hooks = [];
  let pendingEffects = [];
  let component;
  let props;
  let cursor = 0;
  let tree;
  let treeBeforeEffects;
  let renderDepth = 0;

  const React = {
    useState(initial) {
      const index = cursor++;
      if (!(index in hooks)) hooks[index] = typeof initial === "function" ? initial() : initial;
      return [
        hooks[index],
        (next) => {
          hooks[index] = typeof next === "function" ? next(hooks[index]) : next;
          render();
        },
      ];
    },
    useRef(initial) {
      const index = cursor++;
      if (!(index in hooks)) hooks[index] = { current: initial };
      return hooks[index];
    },
    useEffect(effect, dependencies) {
      const index = cursor++;
      const previous = hooks[index];
      const changed =
        !previous ||
        !dependencies ||
        !previous.dependencies ||
        dependencies.some((value, dependencyIndex) => value !== previous.dependencies[dependencyIndex]);
      if (!changed) return;
      pendingEffects.push(() => {
        if (previous && previous.cleanup) previous.cleanup();
        hooks[index] = { dependencies, cleanup: null };
        hooks[index].cleanup = effect();
      });
    },
  };

  function render(nextProps) {
    if (nextProps) props = nextProps;
    const outerRender = renderDepth === 0;
    renderDepth += 1;
    cursor = 0;
    tree = component(props);
    if (outerRender) treeBeforeEffects = tree;
    const effects = pendingEffects;
    pendingEffects = [];
    effects.forEach((effect) => effect());
    renderDepth -= 1;
    return tree;
  }

  return {
    React,
    mount(nextComponent, nextProps) {
      component = nextComponent;
      props = nextProps;
      return render();
    },
    render,
    tree() {
      return tree;
    },
    treeBeforeEffects() {
      return treeBeforeEffects;
    },
  };
}

function createActionHarness(options = {}) {
  let definition;
  let Action;
  let translations = {};
  let Settings;
  const requests = [];
  const react = createReactHarness();
  const document = createDocument();
  const timers = createFakeTimers();
  const ui = Object.fromEntries(
    [
      "Button",
      "Spinner",
      "Tooltip",
      "TooltipTrigger",
      "TooltipContent",
      "Select",
      "SelectContent",
      "SelectItem",
      "SelectTrigger",
      "SelectValue",
      "Dialog",
      "DialogContent",
      "DialogDescription",
      "DialogHeader",
      "DialogTitle",
      "DialogFooter",
    ].map((name) => [name, name]),
  );
  if (options.progress) ui.Progress = "Progress";
  if (options.action) ui.Action = function Action() {};
  const sandbox = {
    window: {
      addEventListener() {}, removeEventListener() {},
      registerKandevPlugin(_id, nextDefinition) {
        definition = nextDefinition;
      },
    },
    encodeURIComponent,
    performance: {now: timers.now},
    AbortController,
    setTimeout: timers.setTimeout,
    clearTimeout: timers.clearTimeout,
    document,
    Element: FakeElement,
    isFinite,
    Math,
    Node: FakeNode,
    String,
  };
  vm.runInNewContext(bundleSource(), sandbox);

  const host = {
    React: react.React,
    jsx: element,
    ui,
    ...(options.locale
      ? {
          i18n: {
            useTranslation() {
              return {
                locale: options.locale || "en",
                t(key, translationOptions = {}) {
                  const count = translationOptions.count;
                  const pluralKey = count === undefined ? key : `${key}_${count === 1 ? "one" : "other"}`;
                  const message =
                    translations[options.locale]?.[pluralKey] ??
                    translations[options.locale]?.[key] ??
                    translations.en?.[pluralKey] ??
                    translationOptions.defaultValue ??
                    key;
                  const values = { ...(translationOptions.values || {}), ...(count === undefined ? {} : { count }) };
                  return message.replace(/\{\{([a-zA-Z0-9_]+)\}\}/g, (_match, name) => String(values[name] ?? ""));
                },
              };
            },
          },
        }
      : {}),
    ...(options.context ? { context: options.context } : {}),
    api: {
      supportsCostEstimates: Boolean(options.estimates),
      ...(options.invokeAction ? { invokeAction: options.invokeAction } : {}),
      fetch(url) {
        if (options.estimates && url.startsWith("cost-estimates")) return Promise.resolve({ok:true,json:() => options.estimates});
        let resolve;
        let reject;
        const promise = new Promise((nextResolve, nextReject) => {
          resolve = (data) => nextResolve({ ok: true, headers: {get: () => "application/json"}, json: () => Promise.resolve(data) });
          reject = nextReject;
        });
        requests.push({ url, resolve, reject });
        return promise;
      },
    },
  };
  definition.initialize(
    {
      registerComponent(slot, component) {
        if (slot === "chat-input-actions") Action = component;
        if (slot === "plugin-settings") Settings = component;
      },
      registerTranslations(nextTranslations) {
        translations = nextTranslations;
      },
    },
    host,
  );

  react.mount(options.settings ? Settings : Action, {
    slotProps: options.slotProps || {
      taskId: "task-1",
      activeSessionId: "session-1",
      sessionIds: ["session-1"],
      presentation: options.presentation,
    },
  });

  return {
    requests,
    document,
    advanceTime(duration) {timers.advance(duration);},
    translations() {
      return translations;
    },
    rerender(slotProps) {
      react.render({ slotProps });
    },
    text() {
      return renderedText(react.tree());
    },
    textBeforeEffects() {
      return renderedText(react.treeBeforeEffects());
    },
    tooltipBeforeEffects() {
      return findElement(react.treeBeforeEffects(), (node) => node.type === "Tooltip");
    },
    tree: react.tree,
    trigger() {
      return findElement(
        react.tree(),
        (node) => (node.type === "Button" || node.type === ui.Action) && node.props.id === "session-cost-action",
      );
    },
    tooltip() {
      return findElement(react.tree(), (node) => node.type === "Tooltip");
    },
    tooltipContent() {
      return findElement(react.tree(), (node) => node.type === "TooltipContent");
    },
    settings() {
      return Settings;
    },
    refresh() {
      return findElement(
        react.tree(),
        (node) => node.type === "Button" && node.props.id === "session-cost-refresh",
      );
    },
    busyRegion() {
      return findElement(react.tree(), (node) => node.props && "aria-busy" in node.props);
    },
  };
}

test("new hosts render one localized Action without plugin shell styles", async () => {
  const view = createActionHarness({ action: true, locale: "pt-pt" });
  const trigger = view.trigger();

  assert.equal(trigger.type.name, "Action");
  assert.equal(trigger.props.id, "session-cost-action");
  assert.equal(trigger.props.label, "Custo da sessão");
  assert.equal(trigger.props.tooltip, "");
  assert.ok(trigger.props.icon);
  assert.equal(trigger.props.text, undefined);
  assert.equal(typeof trigger.props.ref.current.contains, "function");
  for (const shellProp of ["className", "style", "size", "variant", "asChild"]) {
    assert.equal(shellProp in trigger.props, false);
  }
  assert.equal(view.translations().en.actionLabel, "Session cost");
  assert.equal(view.translations()["pt-pt"].actionLabel, "Custo da sessão");

  trigger.props.onMouseEnter();
  trigger.props.onFocus();
  trigger.props.onClick();
  assert.equal(view.requests.length, 1);
  assert.equal(view.tooltip().props.open, true);
  assert.equal(view.trigger().props.pressed, true);

  view.requests[0].resolve(costResponse({ cost: 1.25, cost_per_turn: 1.25 }));
  await flushPromises();

  assert.equal(view.trigger().props.label, "Custo da sessão");
  assert.equal(view.trigger().props.text, "$1.25");
  assert.equal(view.trigger().props.tone, "warning");
  assert.match(view.text(), /1 turno/);
  assert.match(view.text(), /\$1\.25 \/ turno/);
  assert.doesNotMatch(view.text(), /Tokscale estimate|Estimativa do Tokscale/);
  assert.match(view.text(), /Entrada10/);
  assert.equal(view.refresh().props["aria-label"], "Atualizar");
  assert.equal(view.refresh().props.id, "session-cost-refresh");
});

test("no session, renders nothing", () => {
  for (const action of [false, true]) {
    const view = createActionHarness({
      action,
      slotProps: { taskId: "task-1", activeSessionId: null, sessionIds: [] },
    });

    assert.equal(view.tree(), null);
    assert.equal(view.requests.length, 0);

    view.rerender({ taskId: "task-1", activeSessionId: "session-1", sessionIds: ["session-1"] });
    assert.equal(view.trigger().props.id, "session-cost-action");
    assert.equal(view.requests.length, 0);
  }
});

test("unsupported usage guidance names both remedies in every locale", () => {
  const translations = createActionHarness({ action: true, locale: "en" }).translations();
  const remedies = {
    en: ["Update Kandev", "turn on Usage history in Settings > System > Feature Toggles"],
    "pt-pt": ["Atualize o Kandev", "ative o Histórico de utilização em Definições > Sistema > Interruptores de funcionalidades"],
  };

  for (const [locale, phrases] of Object.entries(remedies)) {
    for (const key of ["usageUpgrade", "importUnsupported"]) {
      for (const phrase of phrases) {
        assert.ok(translations[locale][key].includes(phrase), `${locale}.${key} is missing ${phrase}`);
      }
    }
  }
});

test("older-host mobile fallback keeps a touch target and lets loaded cost content set its width", async () => {
  const view = createActionHarness({ presentation: "mobile" });
  const trigger = view.trigger();

  assert.equal(trigger.type, "Button");
  assert.equal(trigger.props.variant, "ghost");
  assert.match(trigger.props.className, /min-h-11/);
  assert.match(trigger.props.className, /min-w-11/);
  assert.match(trigger.props.className, /\[@media\(pointer:coarse\)\]:h-11/);
  assert.match(trigger.props.className, /\[@media\(pointer:coarse\)\]:w-11/);

  trigger.props.onFocus();
  view.requests[0].resolve(costResponse({ cost: 123456789.12, cost_per_turn: 1.25 }));
  await flushPromises();

  const loadedTrigger = view.trigger();
  assert.equal(loadedTrigger.props.size, "sm");
  assert.match(loadedTrigger.props.className, /px-1\.5/);
  assert.doesNotMatch(loadedTrigger.props.className, /\[@media\(pointer:coarse\)\]:w-11/);
  assert.match(view.text(), /123,456,789\.12/);
  assert.match(renderedText(loadedTrigger), /\$123,456,789\.12/);
  assert.doesNotMatch(renderedText(loadedTrigger), /≈/);
});

test("Devin estimates are labeled in details and approximate both toolbar triggers", async () => {
  const estimated = costResponse({
    cost: 0.017315,
    cost_per_turn: 0.0086575,
    turns: 2,
    input: 1800,
    output: 520,
    cache_read: 620,
    cost_is_estimate: true,
    models: [
      { model: "claude-opus-4-6", cost: 0.014750000000000001, input: 1200, output: 340, cache_read: 500 },
      { model: "gpt-5", cost: 0.002565, input: 600, output: 180, cache_read: 120 },
    ],
  });

  const action = createActionHarness({ action: true });
  action.trigger().props.onClick();
  action.requests[0].resolve(estimated);
  await flushPromises();

  assert.equal(action.trigger().props.text, "≈$0.02");
  assert.equal(action.trigger().props.label, "Session cost");
  assert.match(action.text(), /Tokscale estimate/);
  assert.match(action.text(), /\$0\.02/);
  assert.match(action.text(), /\$0\.0087 \/ turn/);
  assert.match(action.text(), /1\.8K/);
  assert.match(action.text(), /520/);
  assert.match(action.text(), /620/);
  assert.match(action.text(), /claude-opus-4-6/);
  assert.match(action.text(), /gpt-5/);

  const fallback = createActionHarness();
  fallback.trigger().props.onClick();
  fallback.requests[0].resolve(estimated);
  await flushPromises();
  assert.equal(fallback.trigger().type, "Button");
  assert.match(renderedText(fallback.trigger()), /≈\$0\.02/);
  assert.match(fallback.text(), /Tokscale estimate/);

  const portuguese = createActionHarness({ action: true, locale: "pt-pt" });
  portuguese.trigger().props.onClick();
  portuguese.requests[0].resolve(estimated);
  await flushPromises();
  assert.match(portuguese.text(), /Estimativa do Tokscale/);
});

test("new Action forwards the existing disclosure handlers and closes outside or on Escape", () => {
  const view = createActionHarness({ action: true });
  const trigger = view.trigger();

  trigger.props.onClick();
  assert.equal(view.tooltip().props.open, true);
  view.document.dispatchEvent({ type: "pointerdown", target: new FakeElement() });
  assert.equal(view.tooltip().props.open, false);

  view.trigger().props.onClick();
  view.document.dispatchEvent({ type: "keydown", key: "Escape" });
  assert.equal(view.tooltip().props.open, false);
  assert.equal(view.requests.length, 2);
});

test("registers an owner-scoped settings component for historical import", () => {
  const view = createActionHarness();

  assert.equal(typeof view.settings(), "function");
});

test("first tap pins details open and starts one initial request", () => {
  const view = createActionHarness();

  view.trigger().props.onClick();

  assert.equal(view.tooltip().props.open, true);
  assert.equal(view.requests.length, 1);
});

test("focus then click shares one request and stays open through its result", async () => {
  const view = createActionHarness();
  const trigger = view.trigger();

  trigger.props.onFocus();
  trigger.props.onClick();

  assert.equal(view.requests.length, 1);
  assert.equal(view.tooltip().props.open, true);

  view.requests[0].resolve(costResponse({ cost: 1.25, input: 100, output: 50 }));
  await flushPromises();

  assert.equal(view.tooltip().props.open, true);
});

test("per-model rows use compact token labels", async () => {
  const view = createActionHarness();

  view.trigger().props.onClick();
  view.requests[0].resolve(
    costResponse({
      models: [{ model: "gpt-5.6-sol", cost: 15.01, input: 2000000, output: 168000, cache_read: 75600000 }],
    }),
  );
  await flushPromises();

  assert.match(view.text(), /gpt-5\.6-sol/);
  assert.match(view.text(), /In 2MOut 168KCache 75\.6M/);
});

test("per-model token columns align left, center, and right", async () => {
  const view = createActionHarness();

  view.trigger().props.onClick();
  view.requests[0].resolve(
    costResponse({
      models: [
        { model: "gpt-5.6-sol", cost: 15.01, input: 2000000, output: 168000, cache_read: 75600000 },
        { model: "gpt-5.6-luna", cost: 0.83, input: 200000, output: 11700, cache_read: 300000 },
      ],
    }),
  );
  await flushPromises();

  const tokenGrid = findElement(
    view.tree(),
    (node) => node.type === "div" && node.props.style && node.props.style.gridTemplateColumns === "repeat(3, minmax(0, 1fr))",
  );
  assert.ok(tokenGrid);
  assert.equal(tokenGrid.children.length, 3);
  assert.equal(tokenGrid.children[0].props.style.textAlign, "left");
  assert.equal(tokenGrid.children[1].props.style.textAlign, "center");
  assert.equal(tokenGrid.children[2].props.style.textAlign, "right");
  assert.match(view.text(), /In 2MOut 168KCache 75\.6M/);
  assert.match(view.text(), /In 200KOut 11\.7KCache 300K/);
});

test("Cursor costs are approximate, show their sync time, and explain sync problems", async () => {
  const synced = { synced_at: "2026-12-28T08:00:00Z" };
  const view = createActionHarness({ action: true });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ cost: 0.09, cost_is_estimate: true, cursor_sync: synced }));
  await flushPromises();
  assert.equal(view.trigger().props.text, "≈$0.09");
  assert.match(view.text(), /Cursor token cost\. Synced .*2026/);
  assert.doesNotMatch(view.text(), /Tokscale estimate/);

  const failed = createActionHarness({ action: true });
  failed.trigger().props.onClick();
  failed.requests[0].resolve(costResponse({ cursor_sync: { ...synced, problem: "sync_failed" } }));
  await flushPromises();
  assert.match(failed.text(), /Couldn't sync Cursor usage/);

  for (const [locale, pattern] of [["en", /tokscale cursor login/], ["pt-pt", /Inicie sessão no Cursor/]]) {
    const loggedOut = createActionHarness({ action: true, locale });
    loggedOut.trigger().props.onClick();
    loggedOut.requests[0].resolve(costResponse({ found: false, cost: 0, turns: 0, input: 0, output: 0, cursor_sync: { problem: "login_required" } }));
    await flushPromises();
    assert.match(loggedOut.text(), pattern);
  }
});

test("a missing Cursor login is explained instead of a missing transcript", async () => {
  const empty = { found: false, cost: 0, turns: 0, input: 0, output: 0, report_state: "failed", report_error: "source_missing", compatibility: "source_missing", acp_session_id: "" };
  for (const [sync, pattern] of [[{ problem: "login_required" }, /tokscale cursor login/], [{}, /No recorded usage/]]) {
    const view = createActionHarness({ action: true });
    view.trigger().props.onClick();
    view.requests[0].resolve(costResponse({ ...empty, cursor_sync: sync }));
    await flushPromises();
    assert.match(view.text(), pattern);
    assert.doesNotMatch(view.text(), /transcript/);
  }
});

test("second tap closes without loading and reopening rechecks saved usage", async () => {
  const view = createActionHarness();

  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ found: false, cost: 0, turns: 0, input: 0, output: 0 }));
  await flushPromises();

  view.trigger().props.onClick();
  assert.equal(view.tooltip().props.open, false);
  assert.equal(view.requests.length, 1);

  view.trigger().props.onClick();
  assert.equal(view.tooltip().props.open, true);
  assert.equal(view.requests.length, 2);
});

test("pinned Refresh forces one request and stays open while disabled", async () => {
  const view = createActionHarness();

  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse());
  await flushPromises();

  assert.ok(view.refresh());
  assert.equal(view.refresh().props.type, "button");
  assert.equal(view.refresh().props.size, "icon-xs");
  assert.equal(view.refresh().props["aria-label"], "Refresh");
  assert.doesNotMatch(view.refresh().props.className, /(^| )(min-h-11|w-full)( |$)/);
  assert.match(view.refresh().props.className, /pointer:coarse\)\]:h-11/);
  // The action sits in the header, right after the title.
  const header = findElement(view.tooltipContent(), (node) =>
    node.children?.some((child) => child?.props?.id === "session-cost-refresh"));
  assert.deepEqual(header.children.map((child) => child.type).slice(1), ["span", "Button"]);

  view.refresh().props.onClick();

  assert.equal(view.requests.length, 2);
  assert.equal(view.tooltip().props.open, true);
  assert.equal(view.refresh().props.disabled, true);
  assert.equal(view.busyRegion().props["aria-busy"], true);

  view.refresh().props.onClick();
  assert.equal(view.requests.length, 2);

  view.requests[1].resolve(costResponse({ cost: 2, input: 20, output: 10 }));
  await flushPromises();

  assert.equal(view.tooltip().props.open, true);
  assert.equal(view.refresh().props.disabled, false);
});

test("inside interaction stays open while outside pointer and Escape dismiss", () => {
  const view = createActionHarness();

  view.trigger().props.onClick();
  view.document.dispatchEvent({
    type: "pointerdown",
    target: new FakeElement({ dataset: { slot: "tooltip-content" } }),
  });
  assert.equal(view.tooltip().props.open, true);

  view.document.dispatchEvent({ type: "pointerdown", target: new FakeElement() });
  assert.equal(view.tooltip().props.open, false);
  assert.equal(view.requests.length, 1);

  view.trigger().props.onClick();
  view.document.dispatchEvent({ type: "keydown", key: "Escape" });
  assert.equal(view.tooltip().props.open, false);
  assert.equal(view.requests.length, 2);
});

test("session changes close details and ignore the prior session response", async () => {
  const view = createActionHarness();

  view.trigger().props.onClick();
  view.rerender({ taskId: "task-1", activeSessionId: "session-2", sessionIds: ["session-1", "session-2"] });

  assert.equal(view.tooltip().props.open, false);

  view.trigger().props.onClick();
  assert.equal(view.requests.length, 2);
  view.requests[1].resolve(costResponse({ cost: 2, input: 20, output: 10, acp_session_id: "acp-2" }));
  await flushPromises();
  assert.match(view.text(), /\$2\.00/);

  view.requests[0].resolve(costResponse({ cost: 9, input: 90, output: 45 }));
  await flushPromises();

  assert.match(view.text(), /\$2\.00/);
  assert.doesNotMatch(view.text(), /\$9\.00/);
});

test("session change render never exposes the prior cached details", async () => {
  const view = createActionHarness();

  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ cost: 9, input: 90, output: 45 }));
  await flushPromises();
  assert.match(view.text(), /\$9\.00/);

  view.rerender({ taskId: "task-1", activeSessionId: "session-2", sessionIds: ["session-1", "session-2"] });

  assert.equal(view.tooltipBeforeEffects().props.open, false);
  assert.doesNotMatch(view.textBeforeEffects(), /\$9\.00/);
});

test("hover and focus stay ephemeral, accessible, and cache-aware", async () => {
  const view = createActionHarness();
  const trigger = view.trigger();

  view.tooltip().props.onOpenChange(true);
  trigger.props.onMouseEnter();
  trigger.props.onFocus();

  assert.equal(view.requests.length, 1);
  assert.equal(view.trigger().props["aria-label"], "Session cost");
  assert.equal(view.trigger().props["aria-expanded"], true);
  assert.equal(view.busyRegion().props["aria-busy"], true);
  assert.equal(view.refresh(), null);
  assert.match(view.tooltipContent().props.className, /pointer-events-auto/);
  assert.match(view.text(), /Calculating cost/);

  view.requests[0].resolve(costResponse({ cost: 3, input: 30, output: 15 }));
  await flushPromises();

  assert.equal(view.busyRegion().props["aria-busy"], false);
  assert.match(view.text(), /\$3\.00/);
  assert.equal(view.refresh(), null);

  view.trigger().props.onMouseEnter();
  view.trigger().props.onFocus();
  assert.equal(view.requests.length, 1);

  view.tooltip().props.onOpenChange(false);
  assert.equal(view.tooltip().props.open, false);
});

test("Refresh error renders in place and re-enables the native button", async () => {
  const view = createActionHarness();

  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ found: false, cost: 0, turns: 0, input: 0, output: 0 }));
  await flushPromises();

  view.refresh().props.onClick();
  view.requests[1].reject(new Error("network down"));
  await flushPromises();

  assert.equal(view.tooltip().props.open, true);
  assert.match(view.text(), /Couldn't load or refresh cost. Try again./);
  assert.equal(view.refresh().props.type, "button");
  assert.equal(view.refresh().props.disabled, false);
});

test("localized Action keeps unpriced saved usage unavailable without a success tone", async () => {
  const view = createActionHarness({ action: true, locale: "pt-pt" });
  assert.equal(view.translations().en.importTitle, "Import past usage");
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ cost: 0, cost_known: false, cache_write: 12, reasoning: 4, total: 36 }));
  await flushPromises();
  assert.equal(view.trigger().props.text, undefined);
  assert.equal(view.trigger().props.tone, "neutral");
  assert.match(view.text(), /Indisponível/);
  assert.match(view.text(), /Escrita da cache12/);
  assert.match(view.text(), /Raciocínio4/);
  assert.doesNotMatch(view.text(), /\$0\.00/);
});


test("historical import actions follow the selected workspace and interpolate status values", async () => {
  const actions = [];
  const view = createActionHarness({ locale: "en", settings: true,
    context: { getWorkspaceIds: () => ["ws-1", "ws-2"], getActiveWorkspaceId: () => "ws-2" },
    invokeAction: (key, input) => {
      actions.push({ key, input });
      return Promise.resolve({ status: "completed", phase: "completed", collection_enabled: true, collection_setting_known: true, sessions_found: 13, sessions_imported: 7, sessions_missing: 2, sessions_skipped: 1, sessions_changed: 1, sessions_unverified: 1, undated: true, last_successful_at: "2026-10-05T16:07:00Z" });
    },
  });
  await flushPromises();
  assert.equal(actions[0].key, "historical-import-status");
  assert.equal(actions[0].input.workspaceId, "ws-2");
  assert.match(view.text(), /7 of 13 sessions imported or already current\./);
  assert.match(view.text(), /No local transcript: 2/);
  assert.match(view.text(), /Not eligible \(unsafe source\): 1/);
  assert.match(view.text(), /Access changed: 1/);
  assert.match(view.text(), /Source not verified: 1/);
  assert.match(view.text(), /Last imported/);
  assert.doesNotMatch(view.text(), /Last imported 2026-10-05T16:07:00Z/);
  assert.doesNotMatch(view.text(), /Charts fill in as days finish|You can leave this page|no source date/);
  const start = findElement(view.tree(), (node) => node.type === "Button" && renderedText(node) === "Import again");
  start.props.onClick();
  await flushPromises();
  const startAction = actions.findLast((action) => action.key === "historical-import-start");
  assert.ok(startAction);
  assert.equal(startAction.input.workspaceId, "ws-2");
});

test("legacy reconstruction failure remains visible and the explicit import action stays available", async () => {
  for (const [locale, warning, action] of [
    ["en", "Some previously saved usage still lacks verified source coverage", "Import again"],
    ["pt-pt", "Parte da utilização guardada anteriormente continua sem cobertura", "Importar novamente"],
  ]) {
    const view = createActionHarness({
      locale,
      settings: true,
      context: { getWorkspaceIds: () => ["ws-1"], getActiveWorkspaceId: () => "ws-1" },
      invokeAction: () => Promise.resolve({
        status: "incomplete", phase: "completed", legacy_reconstruction_required: true,
        collection_enabled: true, collection_setting_known: true, sessions_found: 2, sessions_unverified: 2,
      }),
    });
    await flushPromises();
    assert.ok(view.text().includes(warning));
    assert.ok(findElement(view.tree(), (node) => node.props?.["data-testid"] === "legacy-reconstruction-required"));
    assert.ok(findElement(view.tree(), (node) => node.type === "Button" && renderedText(node) === action));
  }
});

test("pre-import reconciliation status shows collection, gaps, and localized check times", async () => {
  const payload = {
    status: "not_started",
    collection_enabled: true,
    collection_setting_known: true,
    collection_started_at: "2026-03-08",
    imported_ranges: [],
    collected_ranges: [{ start: "2026-03-08", end: "2026-03-10" }],
    coverage_gaps: [{ start: "2026-03-09", end: "2026-03-09" }],
    reconciliation: {
      status: "completed",
      last_attempt_at: "2026-03-11T03:15:00Z",
      last_success_at: "2026-03-10T03:15:00Z",
      last_collected_at: "2026-03-11T10:05:00Z",
      next_daily_at: "2026-03-12T03:15:00Z",
      next_weekly_at: "2026-03-17T03:15:00Z",
      retry_ranges: [],
      last_error: "",
    },
  };

  for (const [locale, expected] of [
    ["en", ["Collecting since", "Last sync", "Earlier history not imported", "1 day missing", "Last checked"]],
    ["pt-pt", ["A recolher desde", "Última sincronização", "O histórico anterior não foi importado", "1 dia sem cobertura", "Última verificação"]],
  ]) {
    const view = createActionHarness({
      locale,
      settings: true,
      context: { getWorkspaceIds: () => ["ws-1"], getActiveWorkspaceId: () => "ws-1" },
      invokeAction: () => Promise.resolve(payload),
    });
    await flushPromises();

    for (const label of expected) assert.ok(view.text().includes(label), `${locale} status includes ${label}`);
    assert.ok(findElement(view.tree(), (node) => node.type === "Button" && renderedText(node) === (locale === "en" ? "Import past usage" : "Importar utilização anterior")));
    assert.ok(findElement(view.tree(), (node) => node.type === "Button" && renderedText(node) === (locale === "en" ? "Check for new usage" : "Procurar nova utilização")));
    assert.ok(findElement(view.tree(), (node) => node.type === "Button" && renderedText(node) === (locale === "en" ? "Rebuild usage history" : "Reconstruir histórico de utilização")));
    assert.doesNotMatch(view.text(), /2026-03-11T03:15:00Z|2026-03-11T10:05:00Z/);
  }
});

test("reconcile uses the selected workspace and rebuild invokes only after confirmation", async () => {
  const calls = [];
  const labels = [
    { id: "ws-1", label: "Research" },
    { id: "ws-2", label: "Sandbox" },
  ];
  const completed = {
    status: "completed",
    collection_enabled: true,
    collection_setting_known: true,
    collection_started_at: "2026-03-08",
    imported_ranges: [{ start: "2026-03-08", end: "2026-03-10" }],
    collected_ranges: [{ start: "2026-03-10", end: "2026-03-11" }],
    coverage_gaps: [{ start: "2026-03-09", end: "2026-03-09" }],
    reconciliation: {
      status: "completed",
      last_attempt_at: "2026-03-11T03:15:00Z",
      last_success_at: "2026-03-10T03:15:00Z",
      last_collected_at: "2026-03-11T10:05:00Z",
      next_daily_at: "2026-03-12T03:15:00Z",
      next_weekly_at: "2026-03-17T03:15:00Z",
      retry_ranges: [],
      last_error: "",
    },
  };
  let currentStatus = completed;
  const view = createActionHarness({
    locale: "en",
    settings: true,
    context: {
      getWorkspaceIds: () => ["ws-1", "ws-2"],
      getActiveWorkspaceId: () => "ws-2",
      getWorkspaceLabels: () => labels,
    },
    invokeAction(key, input) {
      calls.push({ key, input });
      if (key === "usage-reconcile-now") {
        currentStatus = {
          ...completed,
          reconciliation: { ...completed.reconciliation, status: "running" },
        };
        return Promise.resolve(currentStatus);
      }
      if (key === "usage-reconcile-rebuild") return Promise.resolve(currentStatus);
      return Promise.resolve(currentStatus);
    },
  });
  await flushPromises();

  const reconcile = findElement(view.tree(), (node) => node.type === "Button" && renderedText(node) === "Check for new usage");
  assert.ok(reconcile);
  reconcile.props.onClick();
  await flushPromises();
  assert.ok(calls.some((call) => call.key === "usage-reconcile-now" && call.input.workspaceId === "ws-2"));

  const importAction = findElement(view.tree(), (node) => node.type === "Button" && ["Import past usage", "Import again"].includes(renderedText(node)));
  const rebuildAction = findElement(view.tree(), (node) => node.type === "Button" && renderedText(node) === "Rebuild usage history");
  assert.equal(importAction.props.disabled, true);
  assert.equal(rebuildAction.props.disabled, true);

  currentStatus = completed;
  view.advanceTime(2000);
  await flushPromises();

  const openRebuild = findElement(view.tree(), (node) => node.type === "Button" && renderedText(node) === "Rebuild usage history");
  openRebuild.props.onClick();
  const dialog = findElement(view.tree(), (node) => node.props?.["data-testid"] === "rebuild-history-dialog");
  assert.ok(dialog);
  assert.match(renderedText(dialog), /Sandbox/);
  assert.match(renderedText(dialog), /Mar 8, 2026/);
  assert.match(renderedText(dialog), /Mar 11, 2026/);
  assert.doesNotMatch(renderedText(dialog), /Research/);

  const cancel = findElement(view.tree(), (node) => node.props?.["data-testid"] === "rebuild-history-cancel");
  cancel.props.onClick();
  await flushPromises();
  assert.equal(calls.filter((call) => call.key === "usage-reconcile-rebuild").length, 0);

  const reopen = findElement(view.tree(), (node) => node.type === "Button" && renderedText(node) === "Rebuild usage history");
  reopen.props.onClick();
  const confirm = findElement(view.tree(), (node) => node.props?.["data-testid"] === "rebuild-history-confirm");
  confirm.props.onClick();
  await flushPromises();
  const rebuildCalls = calls.filter((call) => call.key === "usage-reconcile-rebuild");
  assert.equal(rebuildCalls.length, 1);
  assert.equal(rebuildCalls[0].input.workspaceId, "ws-2");
});

test("disabled collection gives exact save guidance and disables import", async () => {
  const view = createActionHarness({ locale: "en", settings: true,
    context: { getWorkspaceIds: () => ["workspace-12345678"], getActiveWorkspaceId: () => "workspace-12345678" },
    invokeAction: () => Promise.resolve({ status: "disabled", collection_enabled: false, collection_setting_known: true }),
  });
  await flushPromises();
  await flushPromises();

  assert.match(view.text(), /Turn on automatic tracking and save changes to import past usage\./);
  const blocked = findElement(view.tree(), (node) => node.type === "Button" && renderedText(node) === "Import disabled");
  assert.ok(blocked);
  assert.equal(blocked.props.disabled, true);
  assert.match(view.text(), /Current workspace \(12345678\)/);
});

test("import action conflicts show recovery guidance instead of a raw HTTP code", async () => {
  const view = createActionHarness({ locale: "en", settings: true,
    context: { getWorkspaceIds: () => ["workspace-1"], getActiveWorkspaceId: () => "workspace-1" },
    invokeAction: () => Promise.reject(new Error("plugin action returned HTTP 409")),
  });
  await flushPromises();
  assert.match(view.text(), /Could not load import status\. Refresh settings and try again\./);
  assert.doesNotMatch(view.text(), /409/);
});

test("workspace labels are disambiguated, renamed, and removed with visible access", async () => {
  let workspaceListener;
  let labelListener;
  let ids = ["ws-11111111", "ws-22222222"];
  let labels = [
    { id: ids[0], label: "Research" },
    { id: ids[1], label: "Research" },
  ];
  const context = {
    getWorkspaceIds: () => ids,
    getActiveWorkspaceId: () => ids[0],
    subscribeWorkspaces(listener) { workspaceListener = listener; return () => {}; },
    getWorkspaceLabels: () => labels,
    subscribeWorkspaceLabels(listener) { labelListener = listener; return () => {}; },
  };
  const view = createActionHarness({ locale: "en", settings: true, context,
    invokeAction: () => Promise.resolve({ status: "not_started", collection_enabled: true, collection_setting_known: true }),
  });
  await flushPromises();

  const optionTexts = () => findElements(view.tree(), (node) => node.type === "SelectItem").map(renderedText);
  assert.deepEqual(optionTexts(), ["Research (11111111)", "Research (22222222)"]);

  labels = [labels[0], { id: ids[1], label: "Sandbox" }];
  labelListener(labels);
  assert.deepEqual(optionTexts(), ["Research", "Sandbox"]);

  ids = [ids[1]];
  labels = [{ id: ids[0], label: "Sandbox" }];
  workspaceListener(ids);
  labelListener(labels);
  assert.match(view.text(), /Workspace: Sandbox/);
  assert.doesNotMatch(view.text(), /Research|ws-11111111/);
});

test("legacy hosts show a localized workspace fallback and ignore a removed active id", async () => {
  let workspaceListener;
  const context = {
    getWorkspaceIds: () => ["ws-12345678"],
    getActiveWorkspaceId: () => "removed-workspace",
    subscribeWorkspaces(listener) { workspaceListener = listener; return () => {}; },
  };
  const view = createActionHarness({ locale: "pt-pt", settings: true, context,
    invokeAction: (_key, input) => Promise.resolve({
      workspace_id: input.workspaceId,
      status: "not_started",
      collection_enabled: true,
      collection_setting_known: true,
    }),
  });
  await flushPromises();

  assert.match(view.text(), /Workspace atual \(12345678\)/);
  assert.doesNotMatch(view.text(), /removed-workspace/);

  workspaceListener([]);
  assert.match(view.text(), /Não existe nenhum workspace disponível\./);
  assert.doesNotMatch(view.text(), /12345678/);
});

test("an action result from a previous workspace cannot replace the selected workspace status", async () => {
  const actionRequests = [];
  const view = createActionHarness({ locale: "en", settings: true,
    context: { getWorkspaceIds: () => ["ws-1", "ws-2"], getActiveWorkspaceId: () => "ws-1" },
    invokeAction(key, input) {
      if (key === "historical-import-status" && input.workspaceId === "ws-1") {
        return Promise.resolve({ status: "completed", collection_enabled: true, collection_setting_known: true, sessions_found: 1, sessions_imported: 1 });
      }
      if (key === "historical-import-status" && input.workspaceId === "ws-2") {
        return Promise.resolve({ status: "completed", collection_enabled: true, collection_setting_known: true, sessions_found: 2, sessions_imported: 2 });
      }
      let resolve;
      const promise = new Promise((done) => { resolve = done; });
      actionRequests.push({ key, input, resolve });
      return promise;
    },
  });
  await flushPromises();
  assert.match(view.text(), /1 of 1 sessions imported or already current\./);
  const start = findElement(view.tree(), (node) => node.type === "Button" && renderedText(node) === "Import again");
  start.props.onClick();
  const startRequest = actionRequests.find((request) => request.key === "historical-import-start");
  assert.ok(startRequest);
  const select = findElement(view.tree(), (node) => node.type === "Select");
  select.props.onValueChange("ws-2");
  assert.doesNotMatch(view.text(), /1 of 1 sessions imported or already current\./);
  await flushPromises();
  assert.match(view.text(), /2 of 2 sessions imported or already current\./);

  startRequest.resolve({ status: "completed", collection_enabled: true, collection_setting_known: true, sessions_found: 99, sessions_imported: 99 });
  await flushPromises();
  assert.match(view.text(), /2 of 2 sessions imported or already current\./);
  assert.doesNotMatch(view.text(), /99 of 99/);
});

test("authenticated usage action polls a pending report without repeating refresh", async () => {
  const actions = [];
  const results = [costResponse({ found: false, report_state: "pending" }), costResponse({ report_state: "ready", saved: true })];
  const view = createActionHarness({ invokeAction(key, input, options) {
    actions.push({key, input, options});
    return Promise.resolve(results.shift());
  }});
  view.trigger().props.onClick();
  await flushPromises();
  assert.equal(actions.length, 1);
  assert.equal(actions[0].key, "session-usage");
  assert.equal(actions[0].input.body.refresh, false);
  assert.ok(actions[0].options.signal instanceof AbortSignal);
  assert.match(view.text(), /Calculating cost/);
  assert.equal(view.refresh().props.disabled, true);
  view.advanceTime(2000);
  await flushPromises();
  assert.equal(actions.length, 2);
  assert.equal(actions[1].input.body.refresh, false);
  assert.match(view.text(), /\$1.00/);
  assert.equal(view.refresh().props.disabled, false);
  view.advanceTime(4000);
  assert.equal(actions.length, 2);
});

test("retained categories preserve unknown and exact integers", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({
    input: null, output: null, cache_read: 0, turns: null,
    token_amounts: { input: "9223372036854775807", output: null, cache_read: "0", turns: null },
    models: [{ model: "exact/model-id", input: null, output: null, cache_read: 0, cost: 1,
      token_amounts: { input: "9223372036854775807", output: null, cache_read: "0" } }],
  }));
  await flushPromises();
  assert.match(view.text(), /9,223,372,036,854,775,807/);
  assert.match(view.text(), /Unavailable/);
  assert.doesNotMatch(view.text(), /Cache read0/);
  assert.doesNotMatch(view.text(), /9,223,372,036,854,776,000/);
});

test("saved split canonical metrics render known totals and Kandev cost per turn", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(savedCanonicalMetricResponse());
  await flushPromises();
  assert.match(view.text(), /Total100/);
  assert.match(view.text(), /Input100/);
  assert.match(view.text(), /Estimated cost/);
  assert.match(view.text(), /\$0\.001 \/ turn/);
  assert.equal((view.text().match(/exact\/model/g) || []).length, 1);
  assert.doesNotMatch(view.text(), /Unavailable/);
});

test("saved applicable unknown cost preserves known tokens without a cost per turn", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  const payload = savedCanonicalMetricResponse();
  payload.cost_known = false;
  payload.cost_per_turn = 0;
  payload.models[0].cost_known = false;
  payload.models[0].cost_subcents_exact = null;
  view.trigger().props.onClick();
  view.requests[0].resolve(payload);
  await flushPromises();
  assert.match(view.text(), /Total100/);
  assert.match(view.text(), /Input100/);
  assert.match(view.text(), /Unavailable/);
  assert.doesNotMatch(view.text(), /\$|\/ turn/);
});


test("live estimate with incomplete price coverage keeps tokens without a fake dollar total", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({
    live_estimate: true, saved: false, canonical_pending: true, report_state: "pending",
    cost: 0, cost_known: false, cost_basis: "unknown", turns: 0, total: 15, input: 12, output: 3,
    models: [{ model: "review-unknown-model-991", cost: 0, cost_known: false, input: 12, output: 3, cache_read: 0 }],
  }));
  await flushPromises();
  assert.match(view.text(), /Live estimate/);
  assert.match(view.text(), /review-unknown-model-991/);
  assert.match(view.text(), /Unavailable/);
  assert.match(view.text(), /12/);
  assert.match(view.text(), /3/);
  assert.doesNotMatch(view.text(), /\$0\.00|\$0\.00 /);
  assert.equal(view.trigger().props.text, undefined);
});

test("mixed priced and unpriced live models keep known model cost without a fake total", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({
    live_estimate: true, saved: false, canonical_pending: true, report_state: "pending",
    cost: 0, cost_known: false, cost_basis: "unknown", turns: 0, total: 30, input: 22, output: 8,
    models: [
      { model: "priced-model", cost: 0.12, cost_known: true, input: 12, output: 3, cache_read: 0 },
      { model: "unpriced-model", cost: 0, cost_known: false, input: 10, output: 5, cache_read: 0 },
    ],
  }));
  await flushPromises();
  assert.match(view.text(), /priced-model/);
  assert.match(view.text(), /unpriced-model/);
  assert.match(view.text(), /\$0\.12/);
  assert.match(view.text(), /Unavailable/);
  assert.doesNotMatch(view.text(), /\$0\.00/);
});

test("fully priced measured zero still renders as zero", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({
    live_estimate: true, saved: false, canonical_pending: true, report_state: "pending",
    cost: 0, cost_known: true, cost_basis: "estimated", turns: 0, total: 15, input: 12, output: 3,
    models: [{ model: "free-model", cost: 0, cost_known: true, input: 12, output: 3, cache_read: 0 }],
  }));
  await flushPromises();
  assert.match(view.text(), /\$0\.00/);
  assert.doesNotMatch(view.text(), /Unavailable/);
});

test("saved applicable unknown token category preserves independent known cost", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  const payload = savedCanonicalMetricResponse();
  payload.input = null;
  payload.token_amounts.input = null;
  payload.models[0].input = null;
  payload.models[0].token_amounts.input = null;
  view.trigger().props.onClick();
  view.requests[0].resolve(payload);
  await flushPromises();
  assert.match(view.text(), /Total100/);
  assert.match(view.text(), /InputUnavailable/);
  assert.match(view.text(), /\$0\.001 \/ turn/);
  assert.doesNotMatch(view.text(), /Input0/);
});

test("unsupported retained hosts preserve saved costs and show upgrade guidance", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ saved: true, compatibility: "upgrade_required" }));
  await flushPromises();
  assert.match(view.text(), /\$1.00/);
  assert.match(view.text(), /Update Kandev, or turn on Usage history in Settings > System > Feature Toggles/);
});

test("failed import shows the stopped day and offers Resume", async () => {
  const view = createActionHarness({ locale: "en", settings: true,
    context: { getWorkspaceIds: () => ["ws"], getActiveWorkspaceId: () => "ws" },
    invokeAction: () => Promise.resolve({ status: "failed", phase: "daily", current_day: "2026-03-12", sessions_found: 9, sessions_imported: 7, sessions_missing: 2, sessions_skipped: 0 }),
  });
  await flushPromises();
  assert.match(view.text(), /Import stopped on 2026-03-12\./);
  assert.match(view.text(), /Check tokscale and try again\./);
  assert.ok(findElement(view.tree(), node => node.type === "Button" && renderedText(node) === "Resume"));
  assert.doesNotMatch(view.text(), /Imported 9 of 9/);
});

test("daily import shows counts, day progress, and an estimate", async () => {
  const view = createActionHarness({ locale: "en", progress: true, settings: true,
    context: { getWorkspaceIds: () => ["ws"], getActiveWorkspaceId: () => "ws" },
    invokeAction: () => Promise.resolve({ status: "running", phase: "daily", sessions_found: 312, sessions_imported: 287, sessions_missing: 21, sessions_skipped: 4, days_total: 238, days_done: 142, current_day: "2026-03-12", eta_seconds: 2400 }),
  });
  await flushPromises();
  assert.match(view.text(), /Step 2 of 2: Adding daily history/);
  assert.match(view.text(), /Sessions found: 312/);
  assert.match(view.text(), /Imported or already current: 287/);
  assert.match(view.text(), /No local transcript: 21/);
  assert.match(view.text(), /Not eligible \(unsafe source\): 4/);
  assert.match(view.text(), /142 of 238 days/);
  assert.match(view.text(), /Working on 2026-03-12/);
  assert.match(view.text(), /About 40 min left/);
  assert.match(view.text(), /All-time totals are ready/);
  const progress = findElement(view.tree(), node => node.type === "Progress");
  assert.equal(progress.props.value, 60);
  assert.equal(progress.props.max, 100);
  assert.equal(progress.props["aria-label"], "142 of 238 days");
  assert.ok(findElement(view.tree(), node => node.type === "Button" && renderedText(node) === "Cancel import"));
});

test("daily import remains readable when the Host does not provide Progress", async () => {
  const view = createActionHarness({ locale: "en", settings: true,
    context: { getWorkspaceIds: () => ["ws"], getActiveWorkspaceId: () => "ws" },
    invokeAction: () => Promise.resolve({ status: "running", phase: "daily", sessions_found: 4, sessions_imported: 2, sessions_missing: 1, sessions_skipped: 1, days_total: 10, days_done: 4, current_day: "2026-03-12" }),
  });
  await flushPromises();
  assert.match(view.text(), /4 of 10 days/);
  assert.match(view.text(), /Working on 2026-03-12/);
  assert.equal(findElement(view.tree(), node => node.type === "Progress"), null);
});

test("disabled import keeps Resume enabled so collection can be re-enabled", async () => {
  const view = createActionHarness({ locale: "en", settings: true,
    context: { getWorkspaceIds: () => ["ws"], getActiveWorkspaceId: () => "ws" },
    invokeAction: () => Promise.resolve({ status: "disabled", sessions_found: 2, sessions_imported: 0, sessions_missing: 0, sessions_skipped: 0 }),
  });
  await flushPromises();
  const resume = findElement(view.tree(), node => node.type === "Button" && renderedText(node) === "Resume");
  assert.ok(resume);
  assert.notEqual(resume.props.disabled, true);
});

test("queued import status does not name another workspace and remains cancellable", async () => {
  const view = createActionHarness({ locale: "en", settings: true,
    context: {
      getWorkspaceIds: () => ["ws-1", "ws-2"],
      getActiveWorkspaceId: () => "ws-2",
      getWorkspaceLabels: () => [{ id: "ws-1", label: "Research" }, { id: "ws-2", label: "Current project" }],
    },
    invokeAction: () => Promise.resolve({ status: "queued", sessions_found: 0, sessions_imported: 0, sessions_missing: 0, sessions_skipped: 0 }),
  });
  await flushPromises();
  assert.match(view.text(), /Waiting for another import to finish\./);
  assert.match(view.text(), /Research/);
  const status = findElement(view.tree(), node => node.props?.role === "status");
  assert.ok(status);
  assert.doesNotMatch(renderedText(status), /Research|ws-1/);
  assert.ok(findElement(view.tree(), node => node.type === "Button" && renderedText(node) === "Cancel import"));
});

test("canonical projection lag shows the last saved selection and polls for completion", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ saved: true, projection_status: "preparing", projection_generation: "opaque-complete", pending_projection_generation: "opaque-next", projection_pending: true }));
  await flushPromises();
  assert.match(view.text(), /\$1.00/);
  const status = findElement(view.tree(), (node) => node.props?.role === "status");
  assert.equal(status.props.className, "sr-only");
  const sweeps = [];
  findElement(view.tree(), (node) => {
    if (node.props?.className === "session-cost-sweep") sweeps.push(node);
    return false;
  });
  assert.equal(sweeps.length, 2);
  assert.equal(view.refresh().props.disabled, true);
  view.advanceTime(2000);
  await flushPromises();
  assert.equal(view.requests.length, 2);
  view.requests[1].resolve(costResponse({ saved: true, cost: 2, projection_status: "ready", projection_generation: "opaque-next", projection_pending: false }));
  await flushPromises();
  assert.match(view.text(), /\$2.00/);
  assert.doesNotMatch(view.text(), /Updating…/);
  assert.equal(view.refresh().props.disabled, false);
  view.advanceTime(4000);
  assert.equal(view.requests.length, 2);
});

test("empty canonical preparation does not claim accepted usage or zero cost", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ found: false, cost: 0, projection_status: "preparing", projection_generation: "opaque", projection_pending: true }));
  await flushPromises();
  assert.match(view.text(), /Saved usage is preparing./);
  assert.doesNotMatch(view.text(), /accepted|\$0\.00|No recorded usage/);
  assert.equal(view.refresh().props.disabled, true);
});

test("invalid saved usage queries show a query error without polling or invented amounts", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ found: false, saved: false, report_state: "failed", report_error: "invalid_query", cost_known: false }));
  await flushPromises();
  assert.match(view.text(), /Kandev rejected the saved usage query/);
  assert.doesNotMatch(view.text(), /start tokscale|\$0\.00|Showing the previous result/);
  assert.equal(view.refresh().props.disabled, false);
  view.advanceTime(4000);
  assert.equal(view.requests.length, 1);
});

test("invalid canonical publications show a dedicated localized error without polling", async () => {
  const english = createActionHarness({ action: true, locale: "en" });
  english.trigger().props.onClick();
  english.requests[0].resolve(costResponse({ found: false, saved: false, report_state: "failed", report_error: "invalid_publication", cost_known: false }));
  await flushPromises();
  assert.match(english.text(), /Kandev returned an invalid saved usage response/);
  assert.doesNotMatch(english.text(), /Couldn't update cost\. Try again/);
  english.advanceTime(4000);
  assert.equal(english.requests.length, 1);

  const portuguese = createActionHarness({ action: true, locale: "pt-pt" });
  portuguese.trigger().props.onClick();
  portuguese.requests[0].resolve(costResponse({ found: false, saved: false, report_state: "failed", report_error: "invalid_publication", cost_known: false }));
  await flushPromises();
  assert.match(portuguese.text(), /O Kandev devolveu uma resposta inválida de utilização guardada/);
});

test("authorization denial clears earlier saved amounts and stops polling", async () => {
  for (const status of [401, 403, 404]) {
    const view = createActionHarness({ action: true, locale: "en" });
    view.trigger().props.onClick();
    view.requests[0].resolve(costResponse({ saved: true }));
    await flushPromises();
    assert.match(view.text(), /\$1.00/);
    view.refresh().props.onClick({ preventDefault() {}, stopPropagation() {} });
    assert.equal(view.requests.length, 2);
    const error = new Error("scope is no longer authorized");
    error.status = status;
    view.requests[1].reject(error);
    await flushPromises();
    assert.match(view.text(), /Saved usage is no longer accessible/);
    assert.doesNotMatch(view.text(), /\$1.00|Showing the previous result|Saved usage is updating|Updating…/);
    assert.equal(view.trigger().props.text, undefined);
    view.advanceTime(4000);
    assert.equal(view.requests.length, 2);
  }
});


test("missing and unsupported live sources explain safe compatibility guidance", async () => {
  const cases = [
    ["source_missing", /No readable local transcript was found for this session/],
    ["source_unsupported", /Live estimates are unavailable for this source/],
    ["source_read_failed", /Could not read this session/],
  ];
  for (const [compatibility, expected] of cases) {
    const view = createActionHarness({ action: true, locale: "en" });
    view.trigger().props.onClick();
    view.requests[0].resolve(costResponse({
      found: false, saved: false, cost_known: false, cost: 0, report_state: "failed",
      report_error: compatibility, compatibility, models: [],
    }));
    await flushPromises();
    assert.match(view.text(), expected, compatibility);
    assert.doesNotMatch(view.text(), /\$0\.00|Couldn't update cost|Calculating/);
    assert.equal(view.tooltipContent().props["aria-label"], "Session cost");
  }
  const portuguese = createActionHarness({ action: true, locale: "pt-pt" });
  portuguese.trigger().props.onClick();
  portuguese.requests[0].resolve(costResponse({
    found: false, saved: false, cost_known: false, cost: 0, report_state: "failed",
    report_error: "source_missing", compatibility: "source_missing", models: [],
  }));
  await flushPromises();
  assert.match(portuguese.text(), /Não foi encontrada uma transcrição local legível/);
});

test("the cost card displays a partial token total without implying a cost", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({
    coverage: "partial", cost_known: false, cost: 0, cost_basis: "unknown",
    input: null, output: null, cache_read: 200, cache_write: null, reasoning: null, total: 1300,
    token_amounts: { input: null, output: null, cache_read: "200", cache_write: null, reasoning: null, total: "1300" },
    models: [],
  }));
  await flushPromises();
  assert.match(view.text(), /Partial usage/);
  assert.match(view.text(), /Total1\.3K/);
  assert.doesNotMatch(view.text(), /\$0\.00/);
});

test("unsupported source context shows canonical amounts with explicit scope guidance", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ saved: true, report_state: "failed", report_error: "source_context", compatibility: "source_context_unavailable" }));
  await flushPromises();
  assert.match(view.text(), /Source usage is unavailable for this retained scope/);
  assert.match(view.text(), /\$1.00/);
  assert.doesNotMatch(view.text(), /start tokscale|Upgrade Kandev|Calculating/);
  view.advanceTime(4000);
  assert.equal(view.requests.length, 1);
});

test("unsupported empty source context does not show a zero or cached former-scope cost", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ found: false, saved: false, cost_known: false, report_state: "failed", compatibility: "source_context_unavailable" }));
  await flushPromises();
  assert.match(view.text(), /Source usage is unavailable for this retained scope/);
  assert.doesNotMatch(view.text(), /\$0\.00|\$1.00|Calculating/);
  view.advanceTime(4000);
  assert.equal(view.requests.length, 1);
});

test("source eligibility preparation polls without displaying a measured zero", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ found: false, saved: false, cost_known: false, report_state: "pending", compatibility: "source_context_preparing" }));
  await flushPromises();
  assert.match(view.text(), /Source eligibility is preparing/);
  assert.doesNotMatch(view.text(), /\$0\.00|\$1\.00|Calculating cost/);
  assert.equal(view.refresh().props.disabled, true);
  view.advanceTime(2000);
  await flushPromises();
  assert.equal(view.requests.length, 2);
  view.requests[1].resolve(costResponse({ found: false, saved: false, cost_known: false, report_state: "failed", compatibility: "source_context_unavailable" }));
  await flushPromises();
  assert.match(view.text(), /Source usage is unavailable/);
  view.advanceTime(4000);
  assert.equal(view.requests.length, 2);
});

test("source eligibility preparation preserves the selected canonical values", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ saved: true, projection_generation: "authorized-complete", report_state: "pending", compatibility: "source_context_preparing" }));
  await flushPromises();
  assert.match(view.text(), /Source eligibility is preparing/);
  assert.match(view.text(), /\$1\.00/);
  assert.doesNotMatch(view.text(), /Import completed|Calculating cost/);
});

test("historical discovery preparation remains cancellable and polls without completed counts", async () => {
  const actions = [];
  const view = createActionHarness({ settings: true, locale: "en",
    context: { getWorkspaceIds: () => ["ws"], getActiveWorkspaceId: () => "ws" },
    invokeAction(key) {
      actions.push(key);
      return Promise.resolve({ status: key === "historical-import-cancel" ? "cancelled" : "preparing", sessions_found: 0, sessions_imported: 0, sessions_missing: 0, sessions_skipped: 0 });
    },
  });
  await flushPromises();
  assert.match(view.text(), /Preparing session metadata/);
  assert.doesNotMatch(view.text(), /Imported 0 of 0|No local transcript|Skipped/);
  view.advanceTime(2000);
  await flushPromises();
  assert.ok(actions.filter(key => key === "historical-import-status").length >= 2, "preparation schedules a later status read");
  const cancel = findElement(view.tree(), node => node.type === "Button" && renderedText(node) === "Cancel import");
  assert.ok(cancel);
  cancel.props.onClick();
  await flushPromises();
  assert.ok(actions.includes("historical-import-cancel"));
});

test("ambiguous model membership preserves only the accepted saved selection", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ cost: 3, input: 300, total: 300, saved: true, stale: true, report_state: "failed", report_error: "source_membership", compatibility: "source_membership_ambiguous" }));
  await flushPromises();
  assert.match(view.text(), /Source model groups changed/);
  assert.match(view.text(), /\$3\.00/);
  assert.doesNotMatch(view.text(), /\$9\.00|Calculating cost/);
  view.advanceTime(4000);
  assert.equal(view.requests.length, 1);
  assert.equal(view.refresh().props.disabled, false);
});

test("ambiguous membership without saved rows clears an earlier raw result", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ cost: 9, saved: false }));
  await flushPromises();
  view.refresh().props.onClick();
  view.requests[1].resolve(costResponse({ found: false, cost_known: false, saved: false, report_state: "failed", report_error: "source_membership", compatibility: "source_membership_ambiguous" }));
  await flushPromises();
  assert.match(view.text(), /Source model groups changed/);
  assert.doesNotMatch(view.text(), /\$9\.00|\$0\.00/);
  view.advanceTime(4000);
  assert.equal(view.requests.length, 2);
});


test("live estimate labels its basis, amount and saved preparation status in order", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({
    found: true, saved: false, live_estimate: true, canonical_pending: true, report_state: "pending",
    cost: 0.12, cost_per_turn: 0.12, turns: 1, input: 10, output: 5, cache_read: 0, models: [],
  }));
  await flushPromises();
  const text = view.text();
  const basis = text.indexOf("Live estimate");
  const amount = text.indexOf("$0.12");
  const status = text.indexOf("Saving…");
  assert.ok(basis >= 0, "basis label is visible");
  assert.ok(amount > basis, "amount follows the basis label");
  assert.ok(status > amount, "preparation status follows the amount");
  assert.doesNotMatch(text, /Saved usage is updating|Estimated cost|\$0\.00/);
  assert.equal(view.busyRegion().props["aria-busy"], true);
  assert.equal(view.refresh().props.disabled, true);
});

test("live cost makes unsaved usage visible", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({
    found: true, saved: false, live_estimate: true, report_state: "ready",
    cost: 0.12, cost_per_turn: 0.12, turns: 1, input: 10, output: 5, cache_read: 0, models: [],
  }));
  await flushPromises();
  assert.match(view.text(), /Live estimate.*Not saved/);
});

test("authorized saved usage wins over a mixed live estimate response", async () => {
  const view = createActionHarness({ action: true, locale: "en" });
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({
    found: true, saved: true, live_estimate: true, report_state: "ready",
    cost: 0.15, cost_per_turn: 0.15, turns: 1, input: 10, output: 5, cost_basis: "reported", currency: "USD",
  }));
  await flushPromises();
  assert.match(view.text(), /Saved/);
  assert.match(view.text(), /\$0\.15/);
  assert.doesNotMatch(view.text(), /Live estimate/);
  assert.equal(view.busyRegion().props["aria-busy"], false);
});

test("invalid live estimate fields fail as invalid responses without zero amounts", async () => {
  for (const payload of [
    costResponse({ live_estimate: "yes" }),
    costResponse({ live_estimate: true, estimate_reason: 7 }),
  ]) {
    const view = createActionHarness({ action: true, locale: "en" });
    view.trigger().props.onClick();
    view.requests[0].resolve(payload);
    await flushPromises();
    assert.match(view.text(), /Couldn't load or refresh cost/);
    assert.doesNotMatch(view.text(), /\$0\.00|\$1\.00/);
  }
});

test("preparation estimate reasons stay distinct, localized and free of invented zero", async () => {
  const cases = [
    ["no_transcript", /No agent transcript for this session yet/],
    ["source_ineligible", /Cost can't be attributed safely for this session/],
    ["source_ambiguous", /Source model groups changed/],
    ["source_unavailable", /Source usage is unavailable for this retained scope/],
    ["preparing", /Checking eligibility/],
    ["estimate_failed", /Live estimate is unavailable while saved usage is preparing/],
    ["access_denied", /Saved usage is no longer accessible/],
    ["upgrade_required", /Retained usage isn't available/],
  ];
  for (const [reason, expected] of cases) {
    const view = createActionHarness({ action: true, locale: "en" });
    view.trigger().props.onClick();
    view.requests[0].resolve(costResponse({
      found: false, saved: false, cost_known: false, cost: 0, canonical_pending: true,
      report_state: "pending", estimate_reason: reason, models: [],
    }));
    await flushPromises();
    assert.match(view.text(), expected, `reason ${reason}`);
    assert.doesNotMatch(view.text(), /\$0\.00|Calculating cost/, `reason ${reason}`);
  }
  const portuguese = createActionHarness({ action: true, locale: "pt-pt" });
  portuguese.trigger().props.onClick();
  portuguese.requests[0].resolve(costResponse({
    found: false, saved: false, cost_known: false, cost: 0, canonical_pending: true,
    report_state: "pending", estimate_reason: "preparing", models: [],
  }));
  await flushPromises();
  assert.match(portuguese.text(), /A verificar elegibilidade/);
});

test("saved settings revision rechecks collection without remounting", async () => {
  let enabled = false;
  const view = createActionHarness({settings:true,locale:"en",slotProps:{savedRevision:0},
    context:{getWorkspaceIds:()=>["ws"]},
    invokeAction:()=>Promise.resolve({status:"not_started",collection_setting_known:true,collection_enabled:enabled})});
  await flushPromises();
  assert.match(view.text(), /save changes/i);
  enabled = true; view.rerender({savedRevision:1});
  await flushPromises();
  assert.doesNotMatch(view.text(),/Import disabled/);
  assert.match(view.text(),/Kandev database/);
  assert.doesNotMatch(view.text(),/save changes/i);
});
test("retry uses measured sources and hides misleading dates", async () => {
 const view=createActionHarness({settings:true,locale:"en",context:{getWorkspaceIds:()=>["ws"]},invokeAction:()=>Promise.resolve({
 status:"running",phase:"daily",current_day:"2026-06-09",days_done:0,days_total:197,attempt:2,attempt_limit:3,timed_out:true,
 progress:{stage:"reading",done:90,total:300,updated_at:new Date().toISOString(),chunks:4}})});
 await flushPromises();
 assert.match(view.text(),/Attempt 2 of 3/);
 assert.match(view.text(),/90 of 300/);
 assert.doesNotMatch(view.text(),/0 of 197|2026-06-09/);
});
test("partial session preserves the known estimate in both locations",async()=>{
 const view=createActionHarness({action:true,locale:"en"});
 view.trigger().props.onClick();
 view.requests[0].resolve(costResponse({saved:true,cost_known:false,priced_usd:136.289,unpriced_count:1,includes_estimates:true}));
 await flushPromises();
 assert.match(view.text(),/≈\$136.29\+/);
 assert.equal(view.trigger().props.text,"≈$136.29+");
});

test("adds personal voice charges once, excluding task-only costs and preserving agent cost per turn", async () => {
  const item = {pluginId:"kandev-plugin-voice", model:"gpt-live-transcribe", day:"2026-12-27", events:1, unpriced:0, nanoUsd:17000000};
  const view = createActionHarness({action:true, estimates:[item,{...item, taskOnly:1, nanoUsd:500000000}]});
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ cost:1, turns:2, cost_per_turn:0.5 }));
  await flushPromises();
  assert.equal(view.trigger().props.text,"≈$1.02");
  assert.match(view.text(), /Voice · gpt-live-transcribe/);
  assert.match(view.text(), /Task only/);
  assert.match(view.text(), /\$0.50/);
  view.rerender({taskId:"t2", activeSessionId:"s2"});
  assert.doesNotMatch(view.textBeforeEffects(), /gpt-live-transcribe/);
});

test("unpriced plugin use does not turn a partial estimate into a known total", async () => {
  const view = createActionHarness({action:true, estimates:[{
    pluginId:"kandev-plugin-voice", model:"custom-server", day:"2026-12-27", events:1, unpriced:1, nanoUsd:0,
  }]});
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({turns:4, cost_per_turn:0.25}));
  await flushPromises();
  assert.equal(view.trigger().props.text,"≈$1.00+");
  assert.match(view.text(), /4 turns/);
  assert.match(view.text(), /\$0\.25 \/ turn/);
  assert.doesNotMatch(view.text(), /Tokscale estimate/);
});

test("voice breakdown remains visible before agent usage arrives", async () => {
  const view = createActionHarness({action:true, estimates:[{
    pluginId:"kandev-plugin-voice", model:"whisper-1", day:"2026-12-27", events:1, unpriced:0, nanoUsd:500000,
  }]});
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({found:false}));
  await flushPromises();
  assert.match(view.text(), /Voice · whisper-1/);
  assert.match(view.text(), /0.0005/);
  assert.equal(view.trigger().props.text,undefined);
});

test("refresh reloads personal estimates while the session popover stays pinned", async () => {
  const options = { action: true, estimates: [] };
  const view = createActionHarness(options);
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({ cost: 1 }));
  await flushPromises();
  assert.equal(view.trigger().props.text, "$1.00");

  options.estimates = [{
    pluginId: "kandev-plugin-voice", model: "whisper-1", day: "2026-12-27",
    events: 1, unpriced: 0, nanoUsd: 20000000,
  }];
  view.refresh().props.onClick();
  view.requests[1].resolve(costResponse({ cost: 1 }));
  await flushPromises();
  assert.equal(view.trigger().props.text, "≈$1.02");
  assert.match(view.text(), /Voice · whisper-1/);
});

test("live and unverified price notes sit in a small footer below the models", async () => {
  const view = createActionHarness();
  view.trigger().props.onClick();
  view.requests[0].resolve(costResponse({
    live_estimate: true,
    price_unverified: true,
    models: [{ model: "gemini-4-helium", cost: 1, input: 10, output: 5, cache_read: 0, price_unverified: true }],
  }));
  await flushPromises();

  const text = view.text();
  assert.ok(text.lastIndexOf("Not saved · Unverified price") > text.indexOf("gemini-4-helium"));
  assert.match(text, /≈\$1\.00/);
});

test("an unavailable amount explains that the model has no price", async () => {
  const one = createActionHarness();
  one.trigger().props.onClick();
  one.requests[0].resolve(costResponse({
    saved: true, cost: 0, cost_known: false,
    models: [{ model: "mystery-1", cost: 0, cost_known: false, input: 10, output: 5, cache_read: 0 }],
  }));
  await flushPromises();
  assert.match(one.text(), /No price for this model/);

  const two = createActionHarness();
  two.trigger().props.onClick();
  two.requests[0].resolve(costResponse({
    saved: true, cost: 0, cost_known: false,
    models: ["mystery-1", "mystery-2"].map((model) => ({ model, cost: 0, cost_known: false, input: 10, output: 5, cache_read: 0 })),
  }));
  await flushPromises();
  assert.match(two.text(), /No price for 2 models/);

  const priced = createActionHarness();
  priced.trigger().props.onClick();
  priced.requests[0].resolve(costResponse({ saved: true }));
  await flushPromises();
  assert.doesNotMatch(priced.text(), /No price for/);
});
