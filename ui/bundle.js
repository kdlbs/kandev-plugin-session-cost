// Session Cost — chat-toolbar plugin. Registers a coins icon into the
// "chat-input-actions" slot; opening it fetches the current session's cost
// once, and its pinned detail offers an explicit refresh. The plugin backend
// resolves the ACP transcript id server-side via the Host data API, runs
// tokscale, and computes cost-per-turn. The whole
// payload — total spend, cost/turn, per-model split, and the amber/red colour
// thresholds — is produced backend-side. Personal plugin estimates are added only for display.
//
// No build step, no bundled React: everything comes from the shared host.

// ---- colour palette (readable on the popover in both light & dark) --------
var COLOR = {
  green: "#10b981",
  amber: "#f59e0b",
  red: "#ef4444",
  accent: "#6366f1",
};
// Per-model dot palette, cycled by a stable hash of the model name.
var POLL_INTERVAL_MS = 2000;
var POLL_TIMEOUT_MS = 130000;
var MODEL_DOTS = ["#6366f1", "#10b981", "#f59e0b", "#ec4899", "#06b6d4", "#8b5cf6", "#f43f5e"];

var TRANSLATIONS = {
  en: {
    requestFailed: "Couldn't load or refresh cost. Try again.",
    usageUpgrade: "Retained usage isn't available. Update Kandev, or turn on Usage history in Settings > System > Feature Toggles. Previous saved usage is preserved.",
    canonicalPending: "Saved usage is updating. Showing the last completed selection.",
    canonicalPreparing: "Saved usage is preparing.",
    liveEstimate: "Live estimate",
    notSaved: "Not saved",
    sinceLastOpened: "Since last opened, {{date}}",
    unverifiedPrice: "Unverified price",
    savingShort: "Saving…",
    updatingShort: "Updating…",
    saveFailedShort: "Save failed",
    refreshFailedShort: "Refresh failed · Previous result",
    timedOutShort: "Timed out · Previous result",
    noModelPrice: "No price for this model",
    noModelPrices_one: "No price for {{count}} model",
    noModelPrices_other: "No price for {{count}} models",
    lastSaved: "Last saved",
    savedLabel: "Saved",
    amountUnavailable: "Amount unavailable",
    checkingEligibility: "Checking eligibility",
    savedUsageUnavailable: "Saved usage unavailable",
    savedUnavailable: "Saved usage is temporarily unavailable. Try again.",
    savedTimeout: "Saved usage request timed out. Try again.",
    couldNotLoad: "Could not load",
    updateTimedOut: "Update timed out",
    retry: "Retry",
    liveEstimateUnavailable: "Live estimate is unavailable while saved usage is preparing.",
    savedQueryRejected: "Kandev rejected the saved usage query. Reload Session Cost to try again.",
    invalidPublication: "Kandev returned an invalid saved usage response. Reload Session Cost to try again.",
    usageAccessDenied: "Saved usage is no longer accessible.",
    sourceContextUnavailable: "Source usage is unavailable for this retained scope. Saved usage remains authoritative.",
    sourceMissing: "No readable local transcript was found for this session.",
    sourceUnsupported: "Live estimates are unavailable for this source.",
    sourceReadFailed: "Could not read this session. Try again.",
    sourceContextPreparing: "Source eligibility is preparing. Saved usage remains authoritative.",
    sourceIneligible: "Cost can't be attributed safely for this session because its transcript may include other work.",
    sourceMembershipChanged: "Source model groups changed. Restore the previous source grouping and refresh.",
    importPreparing: "Preparing historical source metadata.",
    estimatedCost: "Estimated cost",
    estimateSaveFailed: "Couldn't save usage. Showing a live estimate.",
    updateFailed: "Couldn't refresh cost. Showing the previous result. Try again.",
    reportFailed: "Couldn't update cost. Try again.",
    reportTimeout: "The cost report took too long. Try again.",
    reportUnavailable: "Couldn't start tokscale. Check its command in Settings → Plugins → Session Cost.",
    updatingCost: "Updating cost. Showing the previous result.",
    previousResult: "Previous result",
    pollingTimeout: "Cost calculation is taking too long. Refresh to try again.",
    pollingTimeoutPrevious: "Cost calculation is taking too long. Showing the previous result. Refresh to try again.",
    requestTimeout: "The session cost request took too long. Try again.",
    unpriced_one: "{{count}} unpriced record",
    unpriced_other: "{{count}} unpriced records",
    actionLabel: "Session cost",
    calculatingCost: "Calculating cost…",
    loadCostError: "Couldn't load cost: {{error}}",
    openToLoadCost: "Open to load session cost",
    tokscaleUnavailable: "tokscale isn't available — set its command in Settings → Plugins → Session Cost.",
    voice: "Voice", agentSubtotal: "Agent", taskOnly: "Task only · excluded from session",
    estimatesFailed: "Personal estimates unavailable", dailyHistory: "Daily breakdown (UTC)", personalCosts: "My plugin estimates",
    noAgentTranscript: "No agent transcript for this session yet — run the agent first.",
    noRecordedUsage: "No recorded usage for this session yet.",
    turnCount_one: "{{count}} turn",
    turnCount_other: "{{count}} turns",
    tokscaleEstimate: "Tokscale estimate",
    cursorCost: "Cursor token cost.",
    cursorSyncedAt: "Cursor token cost. Synced {{date}}.",
    cursorLoginRequired: "Run tokscale cursor login to sync Cursor costs.",
    cursorSyncFailed: "Couldn't sync Cursor usage. Recent usage may be missing.",
    costPerTurn: "{{amount}} / turn",
    input: "Input",
    output: "Output",
    cacheRead: "Cache read",
    cacheWrite: "Cache write",
    reasoning: "Reasoning",
    total: "Total",
    partialUsage: "Partial usage",
    unavailable: "Unavailable",
    staleAt: "Last saved {{date}}. Recent usage may be missing.",
    savedAt: "Saved {{date}}",
    refreshFailed: "Refresh failed: {{error}}",
    modelInput: "In {{count}}",
    modelOutput: "Out {{count}}",
    modelCacheRead: "Cache {{count}}",
    refreshSessionCost: "Refresh session cost",
    refreshingCost: "Refreshing…",
    refresh: "Refresh",
  },
  "pt-pt": {
    requestFailed: "Não foi possível carregar ou atualizar o custo. Tente novamente.",
    importUnsupported: "Atualize o Kandev para importar o histórico de utilização.",
    importLegacyDiagnostics: "A importação anterior usou contagens de sessões em falta que não são fiáveis. Inicie uma nova importação para obter contagens exatas.",
    usageUpgrade: "A utilização retida não está disponível. Atualize o Kandev ou ative o Histórico de utilização em Definições > Sistema > Interruptores de funcionalidades. A utilização guardada anteriormente é preservada.",
    canonicalPending: "A utilização guardada está a ser atualizada. A mostrar a última seleção concluída.",
    canonicalPreparing: "A utilização guardada está a ser preparada.",
    liveEstimate: "Estimativa em direto",
    notSaved: "Não guardado",
    sinceLastOpened: "Desde a última abertura, {{date}}",
    unverifiedPrice: "Preço não verificado",
    savingShort: "A guardar…",
    updatingShort: "A atualizar…",
    saveFailedShort: "Falha ao guardar",
    refreshFailedShort: "Atualização falhou · Resultado anterior",
    timedOutShort: "Tempo esgotado · Resultado anterior",
    noModelPrice: "Sem preço para este modelo",
    noModelPrices_one: "Sem preço para {{count}} modelo",
    noModelPrices_other: "Sem preço para {{count}} modelos",
    lastSaved: "Último valor guardado",
    savedLabel: "Guardado",
    amountUnavailable: "Valor indisponível",
    checkingEligibility: "A verificar elegibilidade",
    savedUsageUnavailable: "Utilização guardada indisponível",
    savedUnavailable: "A utilização guardada está temporariamente indisponível. Tente novamente.",
    savedTimeout: "O pedido de utilização guardada expirou. Tente novamente.",
    couldNotLoad: "Não foi possível carregar",
    updateTimedOut: "A atualização expirou",
    retry: "Tentar novamente",
    liveEstimateUnavailable: "A estimativa em direto não está disponível enquanto a utilização guardada está a ser preparada.",
    savedQueryRejected: "O Kandev rejeitou a consulta de utilização guardada. Volte a carregar o Session Cost para tentar novamente.",
    invalidPublication: "O Kandev devolveu uma resposta inválida de utilização guardada. Volte a carregar o Session Cost para tentar novamente.",
    usageAccessDenied: "A utilização guardada já não está acessível.",
    sourceContextUnavailable: "A utilização da origem não está disponível para este âmbito guardado. A utilização guardada mantém-se como referência.",
    sourceMissing: "Não foi encontrada uma transcrição local legível para esta sessão.",
    sourceUnsupported: "As estimativas em direto não estão disponíveis para esta origem.",
    sourceReadFailed: "Não foi possível ler esta sessão. Tente novamente.",
    sourceContextPreparing: "A elegibilidade da origem está a ser preparada. A utilização guardada mantém-se como referência.",
    sourceIneligible: "O custo não pode ser atribuído com segurança a esta sessão porque a transcrição pode incluir outro trabalho.",
    sourceMembershipChanged: "Os grupos de modelos da origem mudaram. Reponha o agrupamento anterior e atualize.",
    importPreparing: "A preparar os metadados das origens do histórico.",
    estimatedCost: "Custo estimado",
    estimateSaveFailed: "Não foi possível guardar a utilização. A mostrar uma estimativa em tempo real.",
    updateFailed: "Não foi possível atualizar o custo. A mostrar o resultado anterior. Tente novamente.",
    reportFailed: "Não foi possível atualizar o custo. Tente novamente.",
    reportTimeout: "O relatório de custos demorou demasiado tempo. Tente novamente.",
    reportUnavailable: "Não foi possível iniciar o tokscale. Verifique o comando em Definições → Plugins → Session Cost.",
    updatingCost: "A atualizar o custo. A mostrar o resultado anterior.",
    previousResult: "Resultado anterior",
    pollingTimeout: "O cálculo do custo está a demorar demasiado. Atualize para tentar novamente.",
    pollingTimeoutPrevious: "O cálculo do custo está a demorar demasiado. A mostrar o resultado anterior. Atualize para tentar novamente.",
    requestTimeout: "O pedido do custo da sessão demorou demasiado. Tente novamente.",
    unpriced_one: "{{count}} registo sem preço",
    unpriced_other: "{{count}} registos sem preço",
    actionLabel: "Custo da sessão",
    calculatingCost: "A calcular o custo…",
    loadCostError: "Não foi possível carregar o custo: {{error}}",
    openToLoadCost: "Abra para carregar o custo da sessão",
    tokscaleUnavailable: "tokscale não está disponível — defina o comando em Definições → Plugins → Session Cost.",
    voice: "Voz", agentSubtotal: "Agente", taskOnly: "Só tarefa · excluído da sessão",
    estimatesFailed: "Estimativas pessoais indisponíveis", dailyHistory: "Detalhes por dia (UTC)", personalCosts: "As minhas estimativas de plugins",
    noAgentTranscript: "Ainda não existe uma transcrição do agente para esta sessão — execute o agente primeiro.",
    noRecordedUsage: "Ainda não há utilização registada para esta sessão.",
    turnCount_one: "{{count}} turno",
    turnCount_other: "{{count}} turnos",
    tokscaleEstimate: "Estimativa do Tokscale",
    cursorCost: "Custo dos tokens no Cursor.",
    cursorSyncedAt: "Custo dos tokens no Cursor. Sincronizado em {{date}}.",
    cursorLoginRequired: "Inicie sessão no Cursor com tokscale cursor login para sincronizar os custos.",
    cursorSyncFailed: "Não foi possível sincronizar o Cursor. Pode faltar utilização recente.",
    costPerTurn: "{{amount}} / turno",
    input: "Entrada",
    output: "Saída",
    cacheRead: "Leitura da cache",
    cacheWrite: "Escrita da cache",
    reasoning: "Raciocínio",
    total: "Total",
    partialUsage: "Utilização parcial",
    unavailable: "Indisponível",
    staleAt: "Última gravação em {{date}}. Pode faltar utilização recente.",
    savedAt: "Guardado em {{date}}",
    refreshFailed: "A atualização falhou: {{error}}",
    modelInput: "Entrada {{count}}",
    modelOutput: "Saída {{count}}",
    modelCacheRead: "Cache {{count}}",
    refreshSessionCost: "Atualizar o custo da sessão",
    refreshingCost: "A atualizar…",
    refresh: "Atualizar",
  },
};

function englishMessage(key, options) {
  var count = options && options.count;
  var pluralKey = count === undefined ? key : key + (count === 1 ? "_one" : "_other");
  return TRANSLATIONS.en[pluralKey] || TRANSLATIONS.en[key] || key;
}

function interpolate(message, options) {
  var values = Object.assign({}, (options && options.values) || {});
  if (options && options.count !== undefined) values.count = options.count;
  return String(message).replace(/\{\{([a-zA-Z0-9_]+)\}\}/g, function (_match, name) {
    return values[name] === undefined ? "" : String(values[name]);
  });
}

function translate(t, key, options) {
  var settings = options || {};
  var defaultValue = englishMessage(key, settings);
  if (typeof t === "function") {
    return t(key, {
      defaultValue: defaultValue,
      count: settings.count,
      values: settings.values,
    });
  }
  return interpolate(defaultValue, settings);
}

// tierColor maps a session cost to a colour using the backend-supplied
// thresholds: green below warn, amber at/above warn, red at/above high.
function tierColor(cost, warn, high) {
  var w = typeof warn === "number" ? warn : 1;
  var h = typeof high === "number" ? high : 10;
  if (cost >= h) return COLOR.red;
  if (cost >= w) return COLOR.amber;
  return COLOR.green;
}

function dotColor(model) {
  var s = String(model || "");
  var hash = 0;
  for (var i = 0; i < s.length; i++) hash = (hash * 31 + s.charCodeAt(i)) >>> 0;
  return MODEL_DOTS[hash % MODEL_DOTS.length];
}

// ---- formatting -----------------------------------------------------------
function fmtUSD(n, maxFrac) {
  var v = typeof n === "number" && isFinite(n) ? n : 0;
  return "$" + v.toLocaleString(undefined, { minimumFractionDigits: 2, maximumFractionDigits: maxFrac || 2 });
}

function costText(data, value, maxFrac, t) {
  var partial = partialPrice(data);
  if (!maxFrac && data.includes_estimates && displayPrice(data) < 0.01) maxFrac = 5;
  if (!partial && data.cost_known === false) return translate(t, "unavailable");
  var estimate = data.cost_is_estimate || data.includes_estimates || data.cost_basis === "estimated" || data.price_unverified;
  return (estimate ? "≈" : "") + fmtUSD(partial ? data.priced_usd : value, maxFrac) + (partial ? "+" : "");
}

function partialPrice(data) {
  return data.cost_known === false && validNumber(data.priced_usd) && data.unpriced_count > 0;
}

function displayPrice(data) {
  return partialPrice(data) ? data.priced_usd : data.cost;
}

// ---- change since last opened ---------------------------------------------
var LAST_SEEN_KEY = "last-seen-cost";
// Reopening this soon continues the same look, so a stray hover keeps the change.
var SAME_LOOK_MS = 60000;

// knownPrice is null for a partial price too: pricing the rest isn't new spend.
function knownPrice(data) {
  return data.cost_known !== false && validNumber(data.cost) ? data.cost : null;
}

// costSnapshot is what the details show now. A null cost is unknown.
function costSnapshot(data) {
  if (!data || !data.found) return null;
  var models = {};
  (data.models || []).forEach(function (m) {
    // Rows that share a name can't be told apart later.
    models[m.model] = Object.prototype.hasOwnProperty.call(models, m.model) ? null : knownPrice(m);
  });
  return { cost: knownPrice(data), models: models };
}

function validSnapshot(value) {
  return Boolean(value) && (value.cost === null || validNumber(value.cost)) && Boolean(value.models) && typeof value.models === "object";
}

// lookBaseline picks what a new look compares with, or null on the first look.
function lookBaseline(stored, now) {
  if (!validSnapshot(stored)) return null;
  var age = now - stored.at;
  if (age >= 0 && age < SAME_LOOK_MS) return validSnapshot(stored.base) ? stored.base : null;
  return { cost: stored.cost, models: stored.models, at: stored.at };
}

// withCostDelta adds the growth since baseline to the total and each model.
function withCostDelta(data, baseline) {
  var current = costSnapshot(data);
  if (!current || !baseline) return data;
  function known(name) { return Object.prototype.hasOwnProperty.call(baseline.models, name); }
  // A missing model may have been renamed, so an unseen name isn't proof of new spend.
  var renamed = Object.keys(baseline.models).some(function (name) {
    return !Object.prototype.hasOwnProperty.call(current.models, name);
  });
  return Object.assign({}, data, {
    cost_delta: validNumber(current.cost) && validNumber(baseline.cost) ? current.cost - baseline.cost : undefined,
    cost_delta_since: validNumber(baseline.at) ? new Date(baseline.at).toISOString() : "",
    models: data.models.map(function (m) {
      var before = known(m.model) ? baseline.models[m.model] : renamed ? null : 0;
      var after = current.models[m.model];
      return validNumber(before) && validNumber(after) ? Object.assign({}, m, { cost_delta: after - before }) : m;
    }),
  });
}

// deltaText shows growth only: a lower amount is a price correction.
function deltaText(h, data, title) {
  if (!(data.cost_delta >= 0.005)) return null;
  return h(
    "span",
    { title: title, "data-cost-delta": true, style: { marginRight: "6px", fontSize: "10px", fontWeight: 600, opacity: 0.75, fontVariantNumeric: "tabular-nums" } },
    title ? h("span", { className: "sr-only" }, title + " ") : null,
    "+" + fmtUSD(data.cost_delta),
  );
}

// useCostDelta compares the open details with the user's previous look, and
// saves what they saw when the details close.
function useCostDelta(host, session, opened, data, ready) {
  var React = host.React;
  var baselineState = React.useState(null);
  var baseline = baselineState[0];
  var setBaseline = baselineState[1];
  var seenRef = React.useRef(null);
  var enabled = Boolean(data && data.show_cost_delta && host.storage);
  var snapshot = opened && enabled && ready ? costSnapshot(data) : null;
  if (snapshot) seenRef.current = { session: session, snapshot: snapshot };

  React.useEffect(function () {
    if (!opened || !enabled || !session) return undefined;
    var controller = new AbortController();
    var base;
    // Loading the baseline renders again, which records this look's own amount.
    seenRef.current = null;
    setBaseline(null);
    host.storage.get("session", session, LAST_SEEN_KEY, { signal: controller.signal }).then(function (entry) {
      if (controller.signal.aborted) return;
      base = lookBaseline(entry && entry.value, Date.now());
      setBaseline({ session: session, value: base });
    }).catch(function () {
      // Without the previous amount there is no change to show or replace.
    });
    return function () {
      controller.abort();
      var seen = seenRef.current;
      if (base === undefined || !seen || seen.session !== session) return;
      host.storage.set("session", session, LAST_SEEN_KEY, Object.assign({ at: Date.now(), base: base }, seen.snapshot))
        .catch(function () { /* The next look compares with the older amount. */ });
    };
  }, [opened, enabled, session]);

  return snapshot && baseline && baseline.session === session ? withCostDelta(data, baseline.value) : data;
}

// fmtCompact renders large token counts as 1.2K / 3.4M / 5.6B.
function fmtCompact(n) {
  var v = typeof n === "number" && isFinite(n) ? n : 0;
  var abs = Math.abs(v);
  if (abs >= 1e9) return (v / 1e9).toFixed(1).replace(/\.0$/, "") + "B";
  if (abs >= 1e6) return (v / 1e6).toFixed(1).replace(/\.0$/, "") + "M";
  if (abs >= 1e3) return (v / 1e3).toFixed(1).replace(/\.0$/, "") + "K";
  return String(v);
}

function tokenText(data, field, t) {
  var amounts = data && data.token_amounts;
  if (amounts && Object.prototype.hasOwnProperty.call(amounts, field)) {
    if (amounts[field] === null) return translate(t, "unavailable");
    if (data[field] === null) return String(amounts[field]).replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  }
  return fmtCompact(data[field]);
}

// ---- icon -----------------------------------------------------------------
function coinsIcon(h, size, color) {
  var s = size || 16;
  return h(
    "svg",
    {
      xmlns: "http://www.w3.org/2000/svg",
      width: s,
      height: s,
      viewBox: "0 0 24 24",
      fill: "none",
      stroke: color || "currentColor",
      strokeWidth: 2,
      strokeLinecap: "round",
      strokeLinejoin: "round",
      "aria-hidden": "true",
    },
    h("circle", { cx: 8, cy: 8, r: 6 }),
    h("path", { d: "M18.09 10.37A6 6 0 1 1 10.34 18" }),
    h("path", { d: "M7 6h1v4" }),
    h("path", { d: "M16.71 13.88l.7.71-2.82 2.82" }),
  );
}

// ---- popover pieces -------------------------------------------------------
function refreshIcon(h, spinning) {
  return h(
    "svg",
    {
      xmlns: "http://www.w3.org/2000/svg",
      width: 12,
      height: 12,
      viewBox: "0 0 24 24",
      fill: "none",
      stroke: "currentColor",
      strokeWidth: 2,
      strokeLinecap: "round",
      strokeLinejoin: "round",
      className: spinning ? "animate-spin" : undefined,
      "aria-hidden": "true",
    },
    h("path", { d: "M21 12a9 9 0 1 1-9-9c2.52 0 4.93 1 6.74 2.74L21 8" }),
    h("path", { d: "M21 3v5h-5" }),
  );
}

function headerRow(h, t, action) {
  return h(
    "div",
    {
      style: {
        display: "flex",
        alignItems: "center",
        gap: "6px",
        opacity: 0.7,
        fontSize: "10px",
        fontWeight: 600,
        letterSpacing: "0.06em",
        textTransform: "uppercase",
      },
    },
    coinsIcon(h, 13, COLOR.accent),
    h("span", null, translate(t, "actionLabel")),
    action || null,
  );
}

function statRow(h, label, value, valueColor) {
  return h(
    "div",
    { style: { display: "flex", justifyContent: "space-between", gap: "16px", fontSize: "11px" } },
    h("span", { style: { opacity: 0.65 } }, label),
    h(
      "span",
      { style: { fontVariantNumeric: "tabular-nums", color: valueColor || undefined, fontWeight: valueColor ? 600 : 400 } },
      value,
    ),
  );
}

var refreshStyles = `
  .session-cost-sweep {
    background: linear-gradient(90deg, transparent 30%, ${COLOR.accent} 50%, transparent 70%) center / 200% 100% no-repeat;
    opacity: 0.8;
  }
  @media (prefers-reduced-motion: no-preference) {
    .session-cost-sweep { animation: session-cost-sweep 2.4s linear 300ms infinite backwards; }
    @keyframes session-cost-sweep {
      from { background-position: 150% center; }
      to { background-position: -50% center; }
    }
  }
`;

function divider(h, refreshing) {
  return h("div", { "aria-hidden": true, style: { height: "1px", position: "relative", margin: "2px 0" } },
    h("div", { style: { height: "100%", background: "currentColor", opacity: 0.12 } }),
    refreshing ? h("div", { className: "session-cost-sweep", style: { position: "absolute", inset: 0 } }) : null,
  );
}

// stateShell wraps a compact status message (loading / empty / error) under the
// same header the populated card uses, so the popover never "jumps".
function stateShell(h, header, body) {
  return h(
    "div",
    { style: { display: "flex", flexDirection: "column", gap: "6px", minWidth: "170px" } },
    header,
    h("div", { role: "status", "aria-live": "polite", style: { fontSize: "12px", opacity: 0.75, lineHeight: 1.35, overflowWrap: "anywhere" } }, body),
  );
}

function estimateReasonKey(reason) {
  switch (reason) {
    case "no_transcript":
    case "source_missing":
      return "noAgentTranscript";
    case "source_ineligible":
      return "sourceIneligible";
    case "source_ambiguous":
    case "source_scope_changed":
      return "sourceMembershipChanged";
    case "source_unavailable":
      return "sourceContextUnavailable";
    case "no_usage":
      return "noRecordedUsage";
    case "preparing":
    case "canceled":
      return "checkingEligibility";
    case "access_denied":
      return "usageAccessDenied";
    case "upgrade_required":
      return "usageUpgrade";
    case "estimate_failed":
    default:
      return "liveEstimateUnavailable";
  }
}

function costBasisKey(d) {
  if (d.live_estimate) return "liveEstimate";
  if (d.canonical_pending && d.found) return "lastSaved";
  if (d.cost_basis === "estimated") return "estimatedCost";
  if (d.saved) return "savedLabel";
  return null;
}

function cursorProblemKey(d) {
  var problem = d && d.cursor_sync && d.cursor_sync.problem;
  if (problem === "login_required") return "cursorLoginRequired";
  return problem === "sync_failed" ? "cursorSyncFailed" : null;
}

// Long statuses that have a footer-sized form. The full sentence stays available
// as a hover title; statuses with real guidance are shown in full.
var SHORT_STATUS = {
  canonicalPreparing: "savingShort",
  canonicalPending: "updatingShort",
  estimateSaveFailed: "saveFailedShort",
  updateFailed: "refreshFailedShort",
  pollingTimeoutPrevious: "timedOutShort",
};

function shortStatus(t, status) {
  var key = Object.keys(SHORT_STATUS).find(function (k) { return translate(t, k) === status; });
  return key ? translate(t, SHORT_STATUS[key]) : null;
}

// noPriceNote explains an unavailable amount: a model has no listed price, or
// its listing lacks a rate for some of the recorded tokens.
function noPriceNote(d, t) {
  if (d.cost_known !== false || partialPrice(d)) return null;
  var unpriced = (d.models || []).filter(function (m) { return m.cost_known === false; }).length;
  return unpriced > 1
    ? translate(t, "noModelPrices", { count: unpriced })
    : translate(t, "noModelPrice");
}

// cardFooter gathers every note about the amount into one small row at the
// bottom of the card.
function cardFooter(h, d, t, status, locale, basisKey, extra) {
  var short = status ? shortStatus(t, status) : null;
  var notes = [];
  function note(text, props) {
    if (!text) return;
    if (notes.length) notes.push(" · ");
    notes.push(h("span", props || null, text));
  }
  if (basisKey === "liveEstimate" && !short && d.report_state === "ready") {
    note(translate(t, "notSaved"));
  } else if (basisKey === "liveEstimate" || basisKey === "lastSaved") {
    note(translate(t, basisKey));
  }
  if (short) note(short, { role: "status", "aria-live": "polite", title: status });
  note(noPriceNote(d, t));
  if (d.price_unverified) note(translate(t, "unverifiedPrice"));
  if (d.coverage === "partial") note(translate(t, "partialUsage"));
  if (partialPrice(d)) note(translate(t, "unpriced", { count: d.unpriced_count }));
  if (d.cursor_sync) {
    var synced = d.cursor_sync.synced_at;
    var problem = cursorProblemKey(d);
    note(synced ? translate(t, "cursorSyncedAt", { values: { date: formatImportTimestamp(synced, locale) } }) : translate(t, "cursorCost"));
    if (problem) note(translate(t, problem));
  } else if (d.cost_known !== false && d.cost_is_estimate && !d.live_estimate) {
    note(translate(t, "tokscaleEstimate"));
  }
  (extra || []).forEach(function (item) {
    note(item.text, item.error ? { style: { color: COLOR.red } } : null);
  });
  var guidance = status && !short
    ? h("div", { role: "status", "aria-live": "polite" }, status)
    : null;
  if (!guidance && !notes.length) return null;
  return h(
    "div",
    { "data-cost-footer": true, style: { fontSize: "10px", opacity: 0.65, lineHeight: 1.35, textAlign: "right", overflowWrap: "anywhere" } },
    guidance,
    notes.length ? h("div", null, notes) : null,
  );
}

function costCard(h, d, t, status, refreshing, locale, action, extra) {
  var costKnown = d.cost_known !== false;
  var color = costKnown || partialPrice(d) ? tierColor(displayPrice(d), d.warn_threshold, d.high_threshold) : undefined;
  var basisKey = costBasisKey(d);
  var basis = basisKey ? translate(t, basisKey) : "";
  var rows = [h("div", { style: { display: "flex", alignItems: "center", gap: "8px", justifyContent: "space-between", flexWrap: "wrap" } },
    headerRow(h, t, action),
    h("span", { style: { whiteSpace: "nowrap" } },
      deltaText(h, d, translate(t, "sinceLastOpened", { values: { date: formatImportTimestamp(d.cost_delta_since, locale) } })),
      h("span", { title: basis, "data-cost-basis": basisKey, style: { fontSize: "16px", fontWeight: 700, color: color, fontVariantNumeric: "tabular-nums" } },
        basis ? h("span", {className:"sr-only"}, basis) : null,
        costText(d,d.cost,undefined,t))))];
  if (refreshing) {
    rows.push(h("style", null, refreshStyles));
    rows.push(h("div", { role: "status", className: "sr-only" }, translate(t, "updatingCost")));
  }

  // Cost / turn — the headline secondary metric, computed server-side.
  if ((d.agent_cost_known ?? costKnown) && d.turns > 0) {
    rows.push(
      h(
        "div",
        {
          style: {
            display: "flex",
            alignItems: "baseline",
            justifyContent: "space-between",
            gap: "12px",
            fontSize: "11px",
          },
        },
        h("span", { style: { opacity: 0.65 } }, translate(t, "turnCount", { count: d.turns })),
        h(
          "span",
          { style: { color: COLOR.accent, fontWeight: 600, fontVariantNumeric: "tabular-nums" } },
          translate(t, "costPerTurn", { values: { amount: fmtUSD(d.cost_per_turn, 4) } }),
        ),
      ),
    );
  }

  rows.push(divider(h, refreshing));
  rows.push(
    h(
      "div",
      { style: { display: "flex", flexDirection: "column", gap: "2px" } },
      statRow(h, translate(t, "input"), tokenText(d, "input", t)),
      statRow(h, translate(t, "output"), tokenText(d, "output", t)),
      tokenText(d, "cache_read", t) === "0" ? null : statRow(h, translate(t, "cacheRead"), tokenText(d, "cache_read", t)),
      tokenText(d, "cache_write", t) === "0" ? null : statRow(h, translate(t, "cacheWrite"), tokenText(d, "cache_write", t)),
      tokenText(d, "reasoning", t) === "0" ? null : statRow(h, translate(t, "reasoning"), tokenText(d, "reasoning", t)),
      statRow(h, translate(t, "total"), tokenText(d, "total", t)),
    ),
  );

  var models = d.models || [];
  if (models.length || refreshing) rows.push(divider(h, refreshing));
  if (models.length) {
    rows.push(
      h(
        "div",
        { style: { display: "flex", flexDirection: "column", gap: "3px" } },
        models.map(function (m) {
          return h(
            "div",
            { style: { display: "flex", flexDirection: "column", gap: "2px", minWidth: 0 } },
            h(
              "div",
              { style: { display: "flex", justifyContent: "space-between", alignItems: "center", gap: "16px", fontSize: "11px" } },
              h(
                "span",
                { style: { display: "inline-flex", alignItems: "center", gap: "6px", minWidth: 0 } },
                h("span", {
                  style: {
                    width: "7px",
                    height: "7px",
                    borderRadius: "9999px",
                    background: dotColor(m.model),
                    flex: "0 0 auto",
                  },
                }),
                h(
                  "span",
                  { style: { opacity: 0.75, overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" } },
                  m.model,
                ),
              ),
              h("span", { style: { fontVariantNumeric: "tabular-nums", whiteSpace: "nowrap" } }, deltaText(h, m), costText(m, m.cost, undefined, t)),
            ),
            h(
              "div",
              {
                style: {
                  display: "grid",
                  gridTemplateColumns: "repeat(3, minmax(0, 1fr))",
                  columnGap: "8px",
                  paddingLeft: "13px",
                  opacity: 0.6,
                  fontSize: "10px",
                  fontVariantNumeric: "tabular-nums",
                  whiteSpace: "nowrap",
                  overflow: "hidden",
                  textOverflow: "ellipsis",
                },
              },
              h(
                "span",
                { style: { minWidth: 0, overflow: "hidden", textOverflow: "ellipsis", textAlign: "left" } },
                translate(t, "modelInput", { values: { count: tokenText(m, "input", t) } }),
              ),
              h(
                "span",
                { style: { minWidth: 0, overflow: "hidden", textOverflow: "ellipsis", textAlign: "center" } },
                translate(t, "modelOutput", { values: { count: tokenText(m, "output", t) } }),
              ),
              h(
                "span",
                { style: { minWidth: 0, overflow: "hidden", textOverflow: "ellipsis", textAlign: "right" } },
                translate(t, "modelCacheRead", { values: { count: tokenText(m, "cache_read", t) } }),
              ),
            ),
          );
        }),
      ),
    );
  }

  rows.push(cardFooter(h, d, t, refreshing ? null : status, locale, basisKey, extra));

  return h(
    "div",
    { style: { display: "flex", flexDirection: "column", gap: "6px", minWidth: "190px" } },
    rows,
  );
}

// tooltipBody renders the popover contents for the current fetch state.
function savedTooltipBody(h, ui, state, t, locale, action) {
  var header = headerRow(h, t, action);
  if (state.loading && state.data) {
    return costCard(h, state.data, t, null, false, locale, action, [{ text: translate(t, "refreshingCost") }]);
  }
  if (state.loading) {
    return stateShell(
      h,
      header,
      h(
        "span",
        { style: { display: "inline-flex", alignItems: "center", gap: "6px" } },
        ui.Spinner ? h(ui.Spinner, { style: { width: "13px", height: "13px" } }) : null,
        translate(t, "calculatingCost"),
      ),
    );
  }
  if (state.error && state.data) {
    var failure = translate(t, state.data.found ? "refreshFailed" : "loadCostError", { values: { error: state.error } });
    return costCard(h, state.data, t, null, false, locale, action, [{ text: failure, error: true }]);
  }
  if (state.error) return stateShell(h, header, translate(t, "loadCostError", { values: { error: state.error } }));
  var d = state.data;
  if (!d) return stateShell(h, header, translate(t, "openToLoadCost"));
  if (d.tokscale && d.tokscale.installed === false) {
    return stateShell(h, header, translate(t, "tokscaleUnavailable"));
  }
  if (!d.acp_session_id && !(d.saved && d.found)) return stateShell(h, header, translate(t, "noAgentTranscript"));
  if (!d.found) return stateShell(h, header, translate(t, "noRecordedUsage"));
  var extra = [];
  if (d.last_refresh) {
    extra.push({ text: translate(t, d.stale ? "staleAt" : "savedAt", { values: { date: formatImportTimestamp(d.last_refresh, locale) } }) });
  }
  if (d.error) extra.push({ text: translate(t, "refreshFailed", { values: { error: d.error } }), error: true });
  return costCard(h, d, t, null, false, locale, action, extra);
}

function tooltipBody(h, ui, state, t, locale, action) {
  var header = headerRow(h, t, action);
  var d = state.data;
  var hasCost = d && d.found && !(d.tokscale && d.tokscale.installed === false);
  var status = null;
  if (state.error) {
    status = state.error === "access_denied"
      ? translate(t, "usageAccessDenied")
      : state.error === "poll_timeout"
      ? translate(t, hasCost ? "pollingTimeoutPrevious" : "pollingTimeout")
      : state.error === "request_timeout"
        ? translate(t, hasCost ? "updateFailed" : "requestTimeout")
      : hasCost
        ? translate(t, "updateFailed")
        : state.error === "report_timeout"
          ? translate(t, "reportTimeout")
          : translate(t, "requestFailed");
  } else if (d && d.report_state === "failed") {
    var reportErrorKey =
      d.report_error === "access_denied"
        ? "usageAccessDenied"
        : d.report_error === "invalid_query"
        ? "savedQueryRejected"
        : d.report_error === "invalid_publication"
        ? "invalidPublication"
        : d.report_error === "saved_unavailable"
        ? "savedUnavailable"
        : d.report_error === "saved_timeout"
        ? "savedTimeout"
        : d.report_error === "timeout"
        ? "reportTimeout"
        : d.report_error === "unavailable"
          ? "reportUnavailable"
          : "reportFailed";
    status = hasCost
      ? translate(t, d.live_estimate ? "estimateSaveFailed" : "updateFailed")
      : translate(t, reportErrorKey);
  }
  if (!state.error) {
    if (d && d.report_error === "source_ineligible") status = translate(t, "sourceIneligible");
    else if (d && d.compatibility === "upgrade_required") status = translate(t, "usageUpgrade");
    else if (d && d.compatibility === "source_context_unavailable") status = translate(t, "sourceContextUnavailable");
    else if (d && d.compatibility === "source_missing") status = translate(t, "sourceMissing");
    else if (d && d.compatibility === "source_unsupported") status = translate(t, "sourceUnsupported");
    else if (d && d.compatibility === "source_read_failed") status = translate(t, "sourceReadFailed");
    else if (d && d.compatibility === "source_context_preparing") status = translate(t, "sourceContextPreparing");
    else if (d && d.compatibility === "source_membership_ambiguous") status = translate(t, "sourceMembershipChanged");
    else if (d && d.live_estimate) {
      if (d.canonical_pending) status = translate(t, "canonicalPreparing");
    } else if (d && d.canonical_pending) {
      status = d.found
        ? translate(t, "canonicalPending")
        : d.estimate_reason
          ? translate(t, estimateReasonKey(d.estimate_reason))
          : translate(t, "canonicalPreparing");
    } else if (d && !d.found && d.estimate_reason) {
      status = translate(t, estimateReasonKey(d.estimate_reason));
    }
  }
  var preparing = d && d.canonical_pending && !d.estimate_reason && !d.compatibility && d.report_state !== "failed";
  // Cursor has no local transcript, so a missing source means no synced usage.
  if (!state.error && d && d.cursor_sync && !d.found && (d.report_state !== "failed" || d.compatibility === "source_missing")) {
    var loggedOut = cursorProblemKey(d) === "cursorLoginRequired";
    if (loggedOut || !(state.loading || state.pending)) {
      return stateShell(h, header, translate(t, cursorProblemKey(d) || "noRecordedUsage"));
    }
    if (d.compatibility === "source_missing") status = null;
  }
  if ((state.loading || state.pending) && !hasCost && !state.error && (!status || preparing)) {
    return stateShell(
      h,
      header,
      h(
        "span",
        { style: { display: "inline-flex", alignItems: "center", gap: "6px" } },
        ui.Spinner ? h(ui.Spinner, { style: { width: "13px", height: "13px" } }) : null,
        status || translate(t, "calculatingCost"),
      ),
    );
  }
  if (state.error && !d) return stateShell(h, header, status);
  if (!d) return stateShell(h, header, translate(t, "openToLoadCost"));
  if (hasCost && !d.live_estimate && (state.loading || (state.pending && (d.stale || d.projection_pending)))) {
    return costCard(h, d, t, null, true, locale, action);
  }
  if (status && hasCost) return costCard(h, d, t, status, false, locale, action);
  if (status && !d.found) return stateShell(h, header, status);
  if (!d.acp_session_id && !(d.saved && d.found)) return stateShell(h, header, translate(t, "noAgentTranscript"));
  if (d.tokscale && d.tokscale.installed === false) {
    return stateShell(h, header, translate(t, "tokscaleUnavailable"));
  }
  if (!d.found) return stateShell(h, header, translate(t, cursorProblemKey(d) || "noRecordedUsage"));
  return savedTooltipBody(h, ui, state, t, locale, action);
}
// inlineCost is the small coloured amount shown next to the icon once loaded,
// so the chat bar "says the cost" without needing to open the popover.
function inlineCost(h, d) {
  if (!d || !d.found || (d.cost_known === false && !partialPrice(d)) || (d.tokscale && d.tokscale.installed === false)) return null;
  return h(
    "span",
    {
      style: {
        marginLeft: "3px",
        fontSize: "11px",
        fontWeight: 600,
        fontVariantNumeric: "tabular-nums",
        color: tierColor(displayPrice(d), d.warn_threshold, d.high_threshold),
      },
    },
    costText(d,d.cost),
  );
}

function validNumber(value) {
  return typeof value === "number" && isFinite(value) && value >= 0;
}

function validToken(data, field) {
  if (Number.isSafeInteger(data[field]) && data[field] >= 0) return true;
  return data[field] === null && data.token_amounts &&
    Object.prototype.hasOwnProperty.call(data.token_amounts, field) &&
    (data.token_amounts[field] === null || /^(0|[1-9][0-9]*)$/.test(data.token_amounts[field]));
}

function completedUsageResult(data) {
  if (!data || !data.found || data.live_estimate) return false;
  if (data.canonical_pending || data.report_state === "pending" || data.estimate_reason) {
    return Boolean(data.saved);
  }
  return true;
}

function validateCostResponse(data) {
  if (!data || typeof data !== "object" || Array.isArray(data)) throw new Error("invalid_response");
  var state = data.report_state === undefined ? "ready" : data.report_state;
  if (!["ready", "pending", "failed"].includes(state)) throw new Error("invalid_response");
  ["projection_status", "projection_generation", "pending_projection_generation"].forEach(function (field) {
    if (data[field] !== undefined && typeof data[field] !== "string") throw new Error("invalid_response");
  });
  ["projection_pending", "canonical_pending", "live_estimate"].forEach(function (field) {
    if (data[field] !== undefined && typeof data[field] !== "boolean") throw new Error("invalid_response");
  });
  if (data.estimate_reason !== undefined && typeof data.estimate_reason !== "string") throw new Error("invalid_response");
  if (data.live_estimate === true && data.saved === true) {
    // A complete saved selection always outranks a provisional estimate.
    data.live_estimate = false;
    delete data.estimate_reason;
  }
  if (data.live_estimate === true) delete data.estimate_reason;
  if (data.canonical_pending === true || data.projection_pending === true ||
      (data.projection_status !== undefined && !["", "ready"].includes(data.projection_status))) {
    data.canonical_pending = true;
    state = "pending";
  }
  if (typeof data.found !== "boolean" || typeof data.acp_session_id !== "string") throw new Error("invalid_response");
  if (data.stale !== undefined && typeof data.stale !== "boolean") throw new Error("invalid_response");
  if (data.cost_is_estimate !== undefined && typeof data.cost_is_estimate !== "boolean") throw new Error("invalid_response");
  if (data.report_error !== undefined && typeof data.report_error !== "string") throw new Error("invalid_response");
  if (data.tokscale !== undefined) {
    if (!data.tokscale || typeof data.tokscale !== "object" || Array.isArray(data.tokscale)) throw new Error("invalid_response");
    if (data.tokscale.installed !== undefined && typeof data.tokscale.installed !== "boolean") throw new Error("invalid_response");
  }
  if (data.models !== undefined && !Array.isArray(data.models)) throw new Error("invalid_response");
  if (data.found) {
    ["turns", "input", "output", "cache_read"].forEach(function (field) {
      if (!validToken(data, field)) throw new Error("invalid_response");
    });
    if (!validNumber(data.cost)) throw new Error("invalid_response");
    if (data.turns > 0 && !validNumber(data.cost_per_turn)) throw new Error("invalid_response");
    if (!Array.isArray(data.models)) throw new Error("invalid_response");
    ["warn_threshold", "high_threshold"].forEach(function (field) {
      if (data[field] !== undefined && !validNumber(data[field])) throw new Error("invalid_response");
    });
    data.models.forEach(function (model) {
      if (!model || typeof model !== "object" || Array.isArray(model) || typeof model.model !== "string") throw new Error("invalid_response");
      if (!validNumber(model.cost)) throw new Error("invalid_response");
      ["input", "output", "cache_read"].forEach(function (field) {
        if (!validToken(model, field)) throw new Error("invalid_response");
      });
    });
  }
  data.report_state = state;
  return data;
}

// Keep the agent measurement intact. Creation costs belong to the task
// and are shown separately so summing sessions never repeats them.
function useEstimates(host, task, session, opened, loaded, revision) {
  var pair = host.React.useState(null);
  var key = task + "/" + session;
  host.React.useEffect(function () {
    if (!host.api.supportsCostEstimates || !task || !session) return;
    var request;
    function refresh() {
      if (request) request.abort();
      var controller = new AbortController();
      request = controller;
      var path = "cost-estimates?scope=session&taskId=" + encodeURIComponent(task) +
        "&sessionId=" + encodeURIComponent(session);
      host.api.fetch(path, {signal: controller.signal}).then(function (res) {
        if (!res.ok) throw new Error();
        return res.json();
      }).then(function (items) {
        if (!controller.signal.aborted) pair[1]({ key: key, items: items });
      }).catch(function () {
        if (!controller.signal.aborted) pair[1]({key:key, failed:true});
      });
    }
    if (opened || loaded) refresh();
    if (!opened && !loaded) return;
    window.addEventListener("kandev:cost-estimates", refresh);
    return function () {
      window.removeEventListener("kandev:cost-estimates", refresh);
      if (request) request.abort();
    };
  }, [key, opened, loaded, revision]);
  return pair[0] && pair[0].key === key ? pair[0] : null;
}

function estimatedTotal(agent, estimates) {
  if (!estimates || !estimates.items || !agent || !agent.found) return agent;
  var amount = 0, missing = 0;
  estimates.items.forEach(function (item) {
    if (item.taskOnly) return;
    amount += item.nanoUsd;
    missing += item.unpriced;
  });
  if (!amount && !missing) return agent;
  var priced = displayPrice(agent);
  if (!validNumber(priced) || (agent.cost_known === false && !partialPrice(agent))) return agent;
  var total = priced + amount / 1e9;
  return Object.assign({}, agent, {
    cost: total, priced_usd: total, includes_estimates: true,
    agent_cost_known: agent.cost_known !== false,
    cost_known: agent.cost_known !== false && !missing,
    unpriced_count: (agent.unpriced_count || 0) + missing,
  });
}

function estimateRows(h, estimates, agent, t) {
  if (!estimates) return null;
  if (estimates.failed) return h("span", {className:"text-xs"}, translate(t,"estimatesFailed"));
  if (!estimates.items.length) return null;
  var totals = new Map();
  estimates.items.forEach(function (item) {
    var name = (item.taskOnly ? translate(t,"taskOnly") + " · " : "") +
      (item.pluginId === "kandev-plugin-voice" ? translate(t,"voice") : item.pluginId) + " · " + item.model;
    var row = totals.get(name) || { nano:0, unknown:0, count:0 };
    row.nano += item.nanoUsd;
    row.unknown += item.unpriced;
    row.count += item.events;
    totals.set(name, row);
  });
  function line(label, value) {
    return h("div", {key:label, style:{display:"flex", gap:"12px", justifyContent:"space-between"}},
      h("span", {style:{overflowWrap:"anywhere"}}, label), h("span", null, value));
  }
  return h("div", {style:{fontSize:"12px",display:"grid",gap:"4px"}},
    agent && agent.found ? line(translate(t,"agentSubtotal"), costText(agent,agent.cost,5,t)) : null,
    h("strong",null,translate(t,"personalCosts")),
    Array.from(totals, function (entry) {
      var row = entry[1];
      return line(entry[0], row.unknown === row.count ? translate(t,"unavailable")
        : "≈" + fmtUSD(row.nano / 1e9,5) + (row.unknown ? "+" : ""));
    }),
    h("details",null,h("summary",{style:{cursor:"pointer"}},translate(t,"dailyHistory")),
      h("div",{style:{maxHeight:"140px",overflowY:"auto"}}, estimates.items.map(function (item) {
        return line(item.day + " · " + item.pluginId + " · " + item.model + (item.taskOnly ? " · " + translate(t,"taskOnly") : ""),
          item.unpriced === item.events ? translate(t,"unavailable") : "≈" + fmtUSD(item.nanoUsd / 1e9,5) + (item.unpriced ? "+" : ""));
      }))));
}

function makeSessionCostAction(host) {
  var React = host.React;
  var h = host.jsx;
  var ui = host.ui;
  var Button = ui.Button;
  var Tooltip = ui.Tooltip;
  var TooltipTrigger = ui.TooltipTrigger;
  var TooltipContent = ui.TooltipContent;
  var useTranslation = host.i18n && typeof host.i18n.useTranslation === "function"
    ? host.i18n.useTranslation
    : null;

  return function SessionCostAction(props) {
    var translation = useTranslation ? useTranslation() : null;
    var t = translation && translation.t;
    var actionLabel = translate(t, "actionLabel");
    var ctx = (props && props.slotProps) || {};
    var activeSession = ctx.activeSessionId || null;
    var openHook = React.useState(false);
    var open = openHook[0];
    var setOpen = openHook[1];
    var pinnedHook = React.useState(false);
    var pinned = pinnedHook[0];
    var setPinned = pinnedHook[1];
    var stateHook = React.useState({ sessionId: activeSession, loading: false, pending: false, stale: false, data: null, error: null });
    var state = stateHook[0];
    var setState = stateHook[1];
    var pinnedRef = React.useRef(false);
    var triggerRef = React.useRef(null);
    var loadedForRef = React.useRef(null);
    var requestRef = React.useRef(null);
    var generationRef = React.useRef(0);
    var pollTimerRef = React.useRef(null);
    var pollDeadlineRef = React.useRef(null);
    var pollDeadlineTimerRef = React.useRef(null);
    var resetSessionRef = React.useRef(activeSession);
    var activeSessionRef = React.useRef(activeSession);
    activeSessionRef.current = activeSession;

    function clearPollTimer() {
      if (pollTimerRef.current !== null) clearTimeout(pollTimerRef.current);
      pollTimerRef.current = null;
    }

    function clearPollDeadlineTimer() {
      if (pollDeadlineTimerRef.current !== null) clearTimeout(pollDeadlineTimerRef.current);
      pollDeadlineTimerRef.current = null;
    }

    function clearPollDeadline() {
      clearPollDeadlineTimer();
      pollDeadlineRef.current = null;
    }

    function startPollDeadline(sessionId) {
      clearPollDeadline();
      var deadline = { sessionId: sessionId, at: performance.now() + POLL_TIMEOUT_MS };
      pollDeadlineRef.current = deadline;
      return deadline;
    }

    function expirePending(deadline) {
      if (pollDeadlineRef.current !== deadline || activeSessionRef.current !== deadline.sessionId) return;
      clearPollTimer();
      clearPollDeadline();
      var request = requestRef.current;
      if (request && request.sessionId === deadline.sessionId) {
        requestRef.current = null;
        if (request.timeoutTimer !== null) clearTimeout(request.timeoutTimer);
        generationRef.current += 1;
        if (request.controller) request.controller.abort();
      }
      setState(function (current) {
        if (current.sessionId !== deadline.sessionId) return current;
        return Object.assign({}, current, {
          loading: false,
          pending: false,
          stale: Boolean(current.data) || current.stale,
          error: "poll_timeout",
        });
      });
    }

    function cancelRequests() {
      clearPollTimer();
      clearPollDeadlineTimer();
      generationRef.current += 1;
      var request = requestRef.current;
      requestRef.current = null;
      if (!request) return;
      if (request.timeoutTimer !== null) clearTimeout(request.timeoutTimer);
      if (request.force) loadedForRef.current = null;
      if (request.controller) request.controller.abort();
    }

    function closeDetails() {
      cancelRequests();
      loadedForRef.current = null;
      pinnedRef.current = false;
      setPinned(false);
      setOpen(false);
      setState(function (current) {
        if (current.sessionId !== activeSessionRef.current) return current;
        return Object.assign({}, current, { loading: false });
      });
    }

    React.useEffect(
      function () {
        if (resetSessionRef.current !== activeSession) {
          resetSessionRef.current = activeSession;
          pinnedRef.current = false;
          loadedForRef.current = null;
          clearPollDeadline();
          setPinned(false);
          setOpen(false);
          setState({ sessionId: activeSession, loading: false, pending: false, stale: false, data: null, error: null });
        }
        return function () {
          cancelRequests();
          clearPollDeadline();
        };
      },
      [activeSession],
    );

    React.useEffect(function () {
      function closeOnOutsidePointer(event) {
        if (!pinnedRef.current || !(event.target instanceof Node)) return;
        if (
          (triggerRef.current && triggerRef.current.contains(event.target)) ||
          (event.target instanceof Element && event.target.closest('[data-slot="tooltip-content"]'))
        ) {
          return;
        }
        closeDetails();
      }

      function closeOnEscape(event) {
        if (event.key === "Escape" && pinnedRef.current) closeDetails();
      }

      document.addEventListener("pointerdown", closeOnOutsidePointer);
      document.addEventListener("keydown", closeOnEscape);
      return function () {
        document.removeEventListener("pointerdown", closeOnOutsidePointer);
        document.removeEventListener("keydown", closeOnEscape);
      };
    }, []);

    var stateMatchesActive = state.sessionId === activeSession;
    var visibleState = stateMatchesActive
      ? state
      : { sessionId: activeSession, loading: false, pending: false, stale: false, data: null, error: null };
    var visibleOpen = stateMatchesActive ? open : false;
    var visiblePinned = stateMatchesActive ? pinned : false;

    function load(force, poll) {
      var active = activeSession;
      if (!active) return;
      if (requestRef.current && requestRef.current.sessionId === active) return;
      if (!poll && !force && loadedForRef.current === active) return;
      if (!poll || !pollDeadlineRef.current || pollDeadlineRef.current.sessionId !== active) {
        startPollDeadline(active);
      }
      var controller = typeof AbortController === "function" ? new AbortController() : null;
      var request = {
        sessionId: active,
        generation: generationRef.current,
        controller: controller,
        timeoutTimer: null,
        force: Boolean(force),
        poll: Boolean(poll),
      };
      requestRef.current = request;
      setState(function (current) {
        if (current.sessionId !== active) {
          return { sessionId: active, loading: true, pending: false, stale: false, data: null, error: null };
        }
        return Object.assign({}, current, { loading: true, error: null });
      });
      var qs =
        "webhooks/session-cost?task_id=" +
        encodeURIComponent(ctx.taskId || "") +
        "&active=" +
        encodeURIComponent(active) +
        (force ? "&refresh=1" : "");
      function isCurrent() {
        return requestRef.current === request && request.generation === generationRef.current && activeSession === active;
      }
      function clearRequestTimer() {
        if (request.timeoutTimer !== null) clearTimeout(request.timeoutTimer);
        request.timeoutTimer = null;
      }
      request.timeoutTimer = setTimeout(function () {
        if (!isCurrent()) return;
        clearRequestTimer();
        requestRef.current = null;
        generationRef.current += 1;
        clearPollDeadline();
        loadedForRef.current = active;
        if (controller) controller.abort();
        setState(function (current) {
          if (current.sessionId !== active) return current;
          return Object.assign({}, current, { loading: false, pending: false, error: "request_timeout" });
        });
      }, 10000);

      var fetchOptions = controller ? { signal: controller.signal } : undefined;
      var fetchPromise;
      try {
        fetchPromise = host.api.invokeAction
          ? Promise.resolve(host.api.invokeAction("session-usage", {taskId: ctx.taskId || undefined, sessionId: active, body: {refresh: Boolean(force)}}, fetchOptions)).then(function(data) {return {ok: true, headers: {get: function(){return "application/json";}}, json: function(){return Promise.resolve(data);}};})
          : host.api.fetch(qs, fetchOptions);
      } catch (error) {
        fetchPromise = Promise.reject(error);
      }
      Promise.resolve(fetchPromise)
        .then(function (r) {
          if (!r || typeof r.json !== "function") throw new Error("invalid_response");
          if (r.ok === false || (typeof r.status === "number" && (r.status < 200 || r.status >= 300))) {
            var responseError = new Error("request_failed");
            responseError.status = r.status;
            throw responseError;
          }
          var contentType = r.headers && typeof r.headers.get === "function" ? r.headers.get("content-type") : "";
          if (typeof contentType !== "string" || !/^application\/(?:json|[a-z0-9!#$&^_.+-]+\+json)(?:\s*;|$)/i.test(contentType)) {
            throw new Error("invalid_response");
          }
          return Promise.resolve(r.json()).then(validateCostResponse);
        })
        .then(function (data) {
          if (!isCurrent()) return;
          clearRequestTimer();
          requestRef.current = null;
          loadedForRef.current = active;
          if (data.report_state === "pending") {
            if (!pollDeadlineRef.current || pollDeadlineRef.current.sessionId !== active) {
              startPollDeadline(active);
            }
          } else {
            clearPollDeadline();
          }
          setState(function (current) {
            if (current.sessionId !== active) return current;
            var nextData = data;
            if (
              data.report_state === "failed" &&
              (data.report_error === "saved_unavailable" || data.report_error === "saved_timeout") &&
              completedUsageResult(current.data)
            ) {
              nextData = Object.assign({}, current.data, {
                report_state: "failed",
                report_error: data.report_error,
                error: data.error,
                stale: true,
                canonical_pending: false,
                projection_pending: false,
              });
            }
            return {
              sessionId: active,
              loading: false,
              pending: nextData.report_state === "pending",
              stale: Boolean(nextData.stale),
              data: nextData,
              error: null,
            };
          });
        })
        .catch(function (error) {
          if (!isCurrent()) return;
          clearRequestTimer();
          requestRef.current = null;
          loadedForRef.current = active;
          clearPollDeadline();
          if (controller) controller.abort();
          var denied = error && [401, 403, 404].includes(error.status);
          setState(function (current) {
            if (current.sessionId !== active) return current;
            var keep = !denied && completedUsageResult(current.data);
            return {
              sessionId: active,
              loading: false,
              pending: false,
              stale: keep ? Boolean(current.data.stale) || current.stale : false,
              data: keep ? current.data : null,
              error: denied ? "access_denied" : "request_failed",
            };
          });
        });
    }

    React.useEffect(
      function () {
        if (!visibleOpen || !visibleState.pending) {
          clearPollTimer();
          clearPollDeadlineTimer();
          return undefined;
        }

        var deadline = pollDeadlineRef.current;
        if (!deadline || deadline.sessionId !== activeSession) deadline = startPollDeadline(activeSession);
        var remaining = deadline.at - performance.now();
        if (remaining <= 0) {
          expirePending(deadline);
          return undefined;
        }
        if (pollDeadlineTimerRef.current === null) {
          pollDeadlineTimerRef.current = setTimeout(function () {
            pollDeadlineTimerRef.current = null;
            expirePending(deadline);
          }, remaining);
        }
        if (visibleState.loading) return undefined;

        var timer = setTimeout(function () {
          if (pollTimerRef.current === timer) pollTimerRef.current = null;
          if (pollDeadlineRef.current !== deadline) return;
          if (performance.now() >= deadline.at) {
            expirePending(deadline);
            return;
          }
          load(false, true);
        }, Math.min(POLL_INTERVAL_MS, remaining));
        pollTimerRef.current = timer;
        return function () {
          if (pollTimerRef.current === timer) {
            clearTimeout(timer);
            pollTimerRef.current = null;
          }
        };
      },
      [visibleOpen, activeSession, visibleState.pending, visibleState.loading],
    );

    var estimateRevision = React.useState(0);
    var estimates = useEstimates(host, ctx.taskId, activeSession, visibleOpen, !visibleOpen && Boolean(visibleState.data), estimateRevision[0]);
    var agent = visibleState.data;
    var loaded = estimatedTotal(agent, estimates);
    var estimatesReady = !host.api.supportsCostEstimates || !ctx.taskId || Boolean(estimates && !estimates.failed);
    visibleState = Object.assign({}, visibleState, {data: useCostDelta(host, activeSession, visibleOpen, loaded, estimatesReady)});
    var iconColor = loaded && loaded.found && (loaded.cost_known !== false || partialPrice(loaded)) ? tierColor(displayPrice(loaded), loaded.warn_threshold, loaded.high_threshold) : undefined;
    var hasInlineCost = loaded && loaded.found && (loaded.cost_known !== false || partialPrice(loaded)) && !(loaded.tokscale && loaded.tokscale.installed === false);

    function onTriggerClick() {
      pinnedRef.current = stateMatchesActive ? !pinnedRef.current : true;
      setPinned(pinnedRef.current);
      setOpen(pinnedRef.current);
      if (pinnedRef.current) load(false);
      else closeDetails();
    }

    var actionTone =
      iconColor === COLOR.red ? "danger" : iconColor === COLOR.amber ? "warning" : iconColor ? "success" : "neutral";
    var trigger =
      typeof ui.Action === "function"
        ? h(ui.Action, {
            ref: triggerRef,
            id: "session-cost-action",
            label: actionLabel,
            icon: coinsIcon(h, 16, iconColor),
            text: hasInlineCost ? costText(loaded,loaded.cost) : undefined,
            tone: actionTone,
            pressed: visiblePinned,
            tooltip: "",
            "aria-expanded": visibleOpen,
            onMouseEnter: function () {
              load(false);
            },
            onFocus: function () {
              load(false);
            },
            onClick: onTriggerClick,
          })
        : h(
            Button,
            {
              ref: triggerRef,
              id: "session-cost-action",
              type: "button",
              variant: "ghost",
              size: loaded && loaded.found ? "sm" : "icon",
              className:
                (loaded && loaded.found ? "h-7 px-1.5 " : "h-7 w-7 ") +
                (ctx.presentation === "mobile" ? "min-h-11 min-w-11 " : "") +
                "[@media(pointer:coarse)]:h-11 " +
                (hasInlineCost ? "" : "[@media(pointer:coarse)]:w-11 ") +
                "cursor-pointer text-muted-foreground hover:text-foreground hover:bg-primary/10",
              "aria-label": actionLabel,
              "aria-expanded": visibleOpen,
              onMouseEnter: function () {
                load(false);
              },
              onFocus: function () {
                load(false);
              },
              onClick: onTriggerClick,
            },
            coinsIcon(h, 16, iconColor),
            inlineCost(h, loaded),
          );

    var refreshAction = null;
    if (visiblePinned) {
      var failed =
        Boolean(visibleState.error) ||
        Boolean(visibleState.data && visibleState.data.report_state === "failed");
      var busy = visibleState.loading || visibleState.pending;
      var refreshLabel = translate(t, busy ? "refreshingCost" : failed ? "retry" : "refresh");
      refreshAction = h(
        Button,
        {
          id: "session-cost-refresh",
          type: "button",
          variant: "ghost",
          size: "icon-xs",
          className: "cursor-pointer text-muted-foreground hover:text-foreground " +
            "[@media(pointer:coarse)]:h-11 [@media(pointer:coarse)]:w-11" +
            (ctx.presentation === "mobile" ? " min-h-11 min-w-11" : ""),
          // Keep the header's height when the touch target grows.
          style: { marginTop: "-4px", marginBottom: "-4px" },
          title: refreshLabel,
          "aria-label": refreshLabel,
          disabled: busy,
          onClick: function () {
            estimateRevision[1](function (value) { return value + 1; });
            load(true);
          },
        },
        refreshIcon(h, busy),
      );
    }

    // No session yet (e.g. a quick chat before its first message): nothing to cost.
    // Kept after every hook call so hook order stays stable when a session appears.
    if (!activeSession) return null;

    return h(
      Tooltip,
      {
        open: visibleOpen,
        onOpenChange: function (nextOpen) {
          if (!nextOpen) {
            if (stateMatchesActive && pinnedRef.current) return;
            closeDetails();
            return;
          }
          setOpen(true);
        },
      },
      h(TooltipTrigger, { asChild: true }, trigger),
      h(
        TooltipContent,
        {
          side: "top",
          align: "end",
          "aria-label": actionLabel,
          className: "pointer-events-auto px-3 py-2.5",
          style: { maxWidth: "min(90vw, 360px)", overflowWrap: "anywhere" },
        },
        h(
          "div",
          {
            "aria-busy": visibleState.loading || visibleState.pending,
            onPointerDown: function (event) {
              event.stopPropagation();
            },
            style: Object.assign(
              { display: "flex", flexDirection: "column", gap: "8px", minWidth: 0, maxWidth: "min(90vw, 360px)" },
              ctx.presentation === "mobile"
                ? {
                    maxHeight: "min(70dvh, 520px)",
                    overflowY: "auto",
                    WebkitOverflowScrolling: "touch",
                    overscrollBehavior: "contain",
                    paddingBottom: "env(safe-area-inset-bottom)",
                  }
                : {},
            ),
          },
          tooltipBody(h, ui, visibleState, t, translation && translation.locale, refreshAction),
          estimateRows(h, estimates, agent, t),
        ),
      ),
    );
  };
}

var IMPORT_TRANSLATIONS = {
  en: {
    importTitle: "Import past usage",
    statsLink: "Open Stats ↗",
    details: "Activity details",
    advanced: "Advanced",
    inventory: "Checking local sessions",
    reading: "Reading local usage and saving batches",
    publishing: "Publishing usage to Stats",
    attempt: "Attempt {{n}} of {{limit}}",
    timeoutStopped: "The operation timed out. Resume to retry from the last checkpoint.",
    timeoutNotice: "The previous read timed out. Retrying automatically.",
    units: "{{n}} of {{total}} sources",
    elapsed: "Elapsed {{duration}}",
    noEta: "ETA unavailable",
    lastProgress: "Last progress {{date}}",
    stalled: "No new progress for over a minute. Waiting for the current operation.",
    command: "Embedded reader · source-reader <scoped request>",
    savedChunks: "{{n}} batches accepted · {{bytes}} bytes staged",
    resumeNotice: "You can leave this page. Kandev resumes unfinished imports after a restart.",
    importDescription: "Save token counts and costs from eligible local sessions in the Kandev database. Open Stats to see spending by day and model. Your original sessions stay in place.",
    importWorkspace: "Workspace",
    importNoWorkspace: "No workspace is available.",
    importNotStarted: "History has not been imported.",
    importPreparing: "Preparing session metadata...",
    importQueued: "Waiting for another import to finish.",
    importStepOne: "Step 1 of 2: Reading all-time totals",
    importStepTwo: "Step 2 of 2: Adding daily history",
    importCompletedSummary: "{{success}} of {{found}} sessions imported or already current.",
    importFailed: "Import stopped on {{day}}.",
    importFailedGeneric: "Import stopped.",
    importFailedHint: "Check tokscale and try again.",
    importCancelled: "Import was cancelled.",
    importDisabled: "Turn on automatic tracking and save changes to import past usage.",
    importActionDisabled: "Import disabled",
    importCollectionStopped: "Import stopped because collection was turned off.",
    importCollectionCheckFailed: "Could not check Collect statistics. Refresh settings before importing.",
    importUnsupported: "Retained usage isn't available. Update Kandev, or turn on Usage history in Settings > System > Feature Toggles.",
    importIncomplete: "History is incomplete because some prior sources could not be verified.",
    importLegacyReconstructionRequired: "Some previously saved usage still lacks verified source coverage. Import history rebuilds only previously confirmed sources and dates.",
    importDayProgress: "{{done}} of {{total}} days",
    importWorkingDay: "Working on {{day}}",
    importEta: "About {{duration}} left",
    importUnitSecond: "sec",
    importUnitMinute: "min",
    importUnitHour: "h",
    importAllTimeReady: "All-time totals are ready. Charts fill in as days finish.",
    importLeavePage: "You can leave this page.",
    importSessionsFound: "Sessions found",
    importSessionsImported: "Imported or already current",
    importSessionsMissing: "No local transcript",
    importSessionsSkipped: "Not eligible (unsafe source)",
    importSessionsChanged: "Access changed",
    importSessionsUnverified: "Source not verified",
    importWorkspaceFallback: "Workspace {{id}}",
    importCurrentWorkspaceFallback: "Current workspace ({{id}})",
    importLastSuccessful: "Last imported {{value}}",
    importUndated: "Some lifetime usage has no source date and stays outside dated charts.",
    importCollectingSince: "Collecting since {{date}}",
    importLastSync: "Last sync {{value}}",
    importEarlierHistory: "Earlier history not imported.",
    importImportedRange: "Imported {{ranges}}",
    importCollectedRange: "Collected {{ranges}}",
    importRangeFormat: "{{start}} to {{end}}",
    importRangeSeparator: "; ",
    importCoverageGap: "{{count}} {{unit}} missing: {{ranges}}",
    importCoverageDayOne: "day",
    importCoverageDayOther: "days",
    importLastChecked: "Last checked {{value}}",
    importLastSuccessfulCheck: "Last successful check {{value}}",
    importReconciliationRunning: "Reconciliation is running.",
    importReconciliationQueued: "Reconciliation is waiting to start.",
    importReconciliationFailed: "Reconciliation failed. Try again.",
    importReconcileNow: "Check for new usage",
    importRebuildHistory: "Rebuild usage history",
    importRebuildTitle: "Rebuild usage history?",
    importRebuildDescription: "Re-read existing coverage for {{workspace}} over {{periods}}. This can take time.",
    importNoCoverage: "No existing coverage",
    importRebuildConfirm: "Rebuild history",
    importRebuildCancel: "Cancel",
    importRebuildPeriodSeparator: ", ",
    importStart: "Import past usage",
    importResume: "Resume",
    importAgain: "Import again",
    importCancel: "Cancel import",
    importWorking: "Working...",
    importError: "Could not load import status. Refresh settings and try again.",
  },
  "pt-pt": {
    importTitle: "Importar utilização anterior",
    statsLink: "Abrir Estatísticas ↗",
    details: "Detalhes da atividade",
    advanced: "Avançado",
    inventory: "A verificar sessões locais",
    reading: "A ler a utilização local e a guardar lotes",
    publishing: "A publicar nas Estatísticas",
    attempt: "Tentativa {{n}} de {{limit}}",
    timeoutStopped: "A operação excedeu o tempo limite. Retome a partir do último ponto guardado.",
    timeoutNotice: "A leitura anterior excedeu o tempo limite. A tentar novamente.",
    units: "{{n}} de {{total}} origens",
    elapsed: "Tempo decorrido {{duration}}",
    noEta: "Tempo restante desconhecido",
    lastProgress: "Último progresso {{date}}",
    stalled: "Sem progresso há mais de um minuto. A aguardar a operação atual.",
    command: "Leitor integrado · source-reader <pedido limitado>",
    savedChunks: "{{n}} lotes aceites · {{bytes}} bytes em preparação",
    resumeNotice: "Pode sair desta página. O Kandev retoma as importações após o reinício.",
    importDescription: "Guarde os tokens e os custos das sessões locais elegíveis na base de dados do Kandev. Consulte os gastos por dia e modelo nas Estatísticas. As sessões originais permanecem no local.",
    importWorkspace: "Workspace",
    importNoWorkspace: "Não existe nenhum workspace disponível.",
    importNotStarted: "O histórico ainda não foi importado.",
    importPreparing: "A preparar os metadados das sessões...",
    importQueued: "A aguardar que outra importação termine.",
    importStepOne: "Passo 1 de 2: Ler os totais de sempre",
    importStepTwo: "Passo 2 de 2: Adicionar o histórico diário",
    importCompletedSummary: "{{success}} de {{found}} sessões importadas ou já atualizadas.",
    importFailed: "A importação parou em {{day}}.",
    importFailedGeneric: "A importação parou.",
    importFailedHint: "Verifique o tokscale e tente novamente.",
    importCancelled: "A importação foi cancelada.",
    importDisabled: "Ative a recolha automática e guarde as alterações para importar a utilização anterior.",
    importActionDisabled: "Importação desativada",
    importCollectionStopped: "A importação parou porque “Collect statistics” foi desativada.",
    importCollectionCheckFailed: "Não foi possível verificar “Collect statistics”. Atualize as definições antes de importar.",
    importUnsupported: "A utilização retida não está disponível. Atualize o Kandev ou ative o Histórico de utilização em Definições > Sistema > Interruptores de funcionalidades.",
    importIncomplete: "O histórico está incompleto porque não foi possível verificar algumas origens anteriores.",
    importLegacyReconstructionRequired: "Parte da utilização guardada anteriormente continua sem cobertura de origem verificada. Importar histórico reconstrói apenas as origens e os períodos anteriormente confirmados.",
    importDayProgress: "{{done}} de {{total}} dias",
    importWorkingDay: "A processar {{day}}",
    importEta: "Faltam cerca de {{duration}}",
    importUnitSecond: "seg",
    importUnitMinute: "min",
    importUnitHour: "h",
    importAllTimeReady: "Os totais de sempre estão prontos. Os gráficos preenchem-se à medida que os dias terminam.",
    importLeavePage: "Pode sair desta página.",
    importSessionsFound: "Sessões encontradas",
    importSessionsImported: "Importadas ou já atualizadas",
    importSessionsMissing: "Sem transcrição local",
    importSessionsSkipped: "Não elegíveis (origem não segura)",
    importSessionsChanged: "Acesso alterado",
    importSessionsUnverified: "Origem não verificada",
    importWorkspaceFallback: "Workspace {{id}}",
    importCurrentWorkspaceFallback: "Workspace atual ({{id}})",
    importLastSuccessful: "Última importação {{value}}",
    importUndated: "Alguma utilização de sempre não tem data de origem e fica fora dos gráficos datados.",
    importCollectingSince: "A recolher desde {{date}}",
    importLastSync: "Última sincronização {{value}}",
    importEarlierHistory: "O histórico anterior não foi importado.",
    importImportedRange: "Importado {{ranges}}",
    importCollectedRange: "Recolhido {{ranges}}",
    importRangeFormat: "{{start}} a {{end}}",
    importRangeSeparator: "; ",
    importCoverageGap: "{{count}} {{unit}} sem cobertura: {{ranges}}",
    importCoverageDayOne: "dia",
    importCoverageDayOther: "dias",
    importLastChecked: "Última verificação {{value}}",
    importLastSuccessfulCheck: "Última verificação com sucesso {{value}}",
    importReconciliationRunning: "A reconciliação está em curso.",
    importReconciliationQueued: "A reconciliação está a aguardar para começar.",
    importReconciliationFailed: "A reconciliação falhou. Tente novamente.",
    importReconcileNow: "Procurar nova utilização",
    importRebuildHistory: "Reconstruir histórico de utilização",
    importRebuildTitle: "Reconstruir o histórico de utilização?",
    importRebuildDescription: "Voltar a ler a cobertura existente de {{workspace}} para {{periods}}. Esta operação pode demorar.",
    importNoCoverage: "Sem cobertura existente",
    importRebuildConfirm: "Reconstruir histórico",
    importRebuildCancel: "Cancelar",
    importRebuildPeriodSeparator: ", ",
    importStart: "Importar utilização anterior",
    importResume: "Retomar",
    importAgain: "Importar novamente",
    importCancel: "Cancelar importação",
    importWorking: "A processar...",
    importError: "Não foi possível carregar o estado da importação. Atualize as definições e tente novamente.",
  },
};

function importStatusKey(status) {
  switch (status) {
    case "preparing":
      return "importPreparing";
    case "queued":
      return "importQueued";
    case "running":
      return "importStepOne";
    case "completed":
      return "importCompletedSummary";
    case "incomplete":
      return "importIncomplete";
    case "failed":
      return "importFailedGeneric";
    case "cancelled":
      return "importCancelled";
    case "disabled":
      return "importDisabled";
    case "unsupported":
      return "importUnsupported";
    default:
      return "importNotStarted";
  }
}

function importDuration(t, seconds) {
  if (typeof seconds !== "number" || !isFinite(seconds) || seconds <= 0) return "";
  if (seconds < 90) return Math.max(1, Math.round(seconds)) + " " + importTranslation(t, "importUnitSecond");
  var minutes = Math.round(seconds / 60);
  if (minutes < 90) return minutes + " " + importTranslation(t, "importUnitMinute");
  var hours = Math.round(minutes / 60);
  return hours + " " + importTranslation(t, "importUnitHour");
}

function importTranslation(t, key, values) {
  return t(key, values ? { values: values } : undefined);
}

function shortenedWorkspaceId(id) {
  return id.length > 8 ? id.slice(-8) : id;
}

function visibleWorkspaceLabels(workspaceIds, labels) {
  return (labels || []).filter(function (item) {
    return item && workspaceIds.indexOf(item.id) >= 0 && typeof item.label === "string" && item.label.trim();
  }).map(function (item) {
    return { id: item.id, label: item.label.trim() };
  });
}

function workspaceDisplayLabel(id, labels, t, current) {
  var matches = labels.filter(function (item) { return item.id === id; });
  if (matches.length) {
    var label = matches[0].label;
    var duplicate = labels.filter(function (item) { return item.label === label; }).length > 1;
    return duplicate ? label + " (" + shortenedWorkspaceId(id) + ")" : label;
  }
  return importTranslation(t, current ? "importCurrentWorkspaceFallback" : "importWorkspaceFallback", {
    id: shortenedWorkspaceId(id),
  });
}

function formatImportTimestamp(value, locale) {
  if (typeof value !== "string" || !value) return "";
  var dateOnly = /^(\d{4})-(\d{2})-(\d{2})$/.exec(value);
  var date = dateOnly
    ? new Date(Number(dateOnly[1]), Number(dateOnly[2]) - 1, Number(dateOnly[3]))
    : new Date(value);
  if (!isFinite(date.getTime())) return value;
  try {
    var options = dateOnly ? { dateStyle: "medium" } : { dateStyle: "medium", timeStyle: "short" };
    return new Intl.DateTimeFormat(locale || "en", options).format(date);
  } catch (_error) {
    var fallbackOptions = dateOnly ? { dateStyle: "medium" } : { dateStyle: "medium", timeStyle: "short" };
    return new Intl.DateTimeFormat("en", fallbackOptions).format(date);
  }
}

function normalizedCoverageRanges(ranges) {
  return (Array.isArray(ranges) ? ranges : [])
    .map(function (range) {
      if (!range || typeof range.start !== "string" || typeof range.end !== "string") return null;
      var start = Date.parse(range.start + "T00:00:00Z");
      var end = Date.parse(range.end + "T00:00:00Z");
      if (!isFinite(start) || !isFinite(end) || end < start || new Date(start).toISOString().slice(0, 10) !== range.start || new Date(end).toISOString().slice(0, 10) !== range.end) return null;
      return { start: range.start, end: range.end, startTime: start, endTime: end };
    })
    .filter(Boolean)
    .sort(function (left, right) { return left.startTime - right.startTime || left.endTime - right.endTime; })
    .reduce(function (merged, range) {
      var previous = merged.length ? merged[merged.length - 1] : null;
      if (previous && range.startTime <= previous.endTime + 24 * 60 * 60 * 1000) {
        if (range.endTime > previous.endTime) {
          previous.end = range.end;
          previous.endTime = range.endTime;
        }
      } else {
        merged.push({ start: range.start, end: range.end, startTime: range.startTime, endTime: range.endTime });
      }
      return merged;
    }, []);
}

function formatCoverageRanges(ranges, locale, t) {
  return normalizedCoverageRanges(ranges).map(function (range) {
    var start = formatImportTimestamp(range.start, locale);
    var end = formatImportTimestamp(range.end, locale);
    return range.start === range.end ? start : importTranslation(t, "importRangeFormat", { start: start, end: end });
  }).join(importTranslation(t, "importRangeSeparator"));
}

function coverageDayCount(ranges) {
  return normalizedCoverageRanges(ranges).reduce(function (total, range) {
    return total + Math.floor((range.endTime - range.startTime) / (24 * 60 * 60 * 1000)) + 1;
  }, 0);
}

function makeHistoricalImportSettings(host) {
  var React = host.React;
  var h = host.jsx;
  var ui = host.ui || {};
  var Card = ui.Card || "div";
  var CardHeader = ui.CardHeader || "div";
  var CardTitle = ui.CardTitle || "div";
  var CardContent = ui.CardContent || "div";
  var Button = ui.Button || "button";
  var Progress = ui.Progress || null;
  var Spinner = ui.Spinner || null;
  var Select = ui.Select || null;
  var SelectContent = ui.SelectContent || null;
  var SelectItem = ui.SelectItem || null;
  var SelectTrigger = ui.SelectTrigger || null;
  var SelectValue = ui.SelectValue || null;
  var Dialog = ui.Dialog || null;
  var DialogContent = ui.DialogContent || null;
  var DialogDescription = ui.DialogDescription || null;
  var DialogHeader = ui.DialogHeader || null;
  var DialogTitle = ui.DialogTitle || null;
  var DialogFooter = ui.DialogFooter || null;

  return function HistoricalImportSettings(props) {
    var revision = props && props.slotProps && props.slotProps.savedRevision;
    var translation = host.i18n && host.i18n.useTranslation
      ? host.i18n.useTranslation()
      : { t: function (key) { return key; } };
    var t = translation.t;
    var locale = translation.locale || (host.i18n && host.i18n.locale) || "en";
    var context = host.context || {};
    var initialWorkspaceIds = context.getWorkspaceIds ? context.getWorkspaceIds() : [];
    var workspaceIdsState = React.useState(Array.prototype.slice.call(initialWorkspaceIds || []));
    var workspaceIds = workspaceIdsState[0];
    var setWorkspaceIds = workspaceIdsState[1];
    var initialWorkspaceLabels = context.getWorkspaceLabels ? context.getWorkspaceLabels() : [];
    var workspaceLabelsState = React.useState(Array.prototype.slice.call(initialWorkspaceLabels || []));
    var workspaceLabels = workspaceLabelsState[0];
    var setWorkspaceLabels = workspaceLabelsState[1];
    var workspaceLabelsRef = React.useRef(workspaceLabels);
    var selectedState = React.useState(function () {
      var active = context.getActiveWorkspaceId ? context.getActiveWorkspaceId() : undefined;
      return active && workspaceIds.indexOf(active) >= 0 ? active : (workspaceIds.length ? workspaceIds[0] : "");
    });
    var workspaceId = selectedState[0];
    var setWorkspaceId = selectedState[1];
    var workspaceScopeRef = React.useRef({ workspaceId: workspaceId, generation: 0 });
    if (workspaceScopeRef.current.workspaceId !== workspaceId || workspaceScopeRef.current.revision !== revision) {

      workspaceScopeRef.current = {
        workspaceId: workspaceId,
        generation: workspaceScopeRef.current.generation + 1, revision: revision,
      };
    }
    var displayWorkspaceLabels = visibleWorkspaceLabels(workspaceIds, workspaceLabels);
    var statusState = React.useState(null);
    var status = statusState[0];
    var setStatus = statusState[1];
    var loadingState = React.useState(false);
    var loading = loadingState[0];
    var setLoading = loadingState[1];
    var errorState = React.useState("");
    var error = errorState[0];
    var setError = errorState[1];
    var busyState = React.useState(false);
    var busy = busyState[0];
    var setBusy = busyState[1];
    var confirmRebuildState = React.useState(false);
    var confirmRebuild = confirmRebuildState[0];
    var setConfirmRebuild = confirmRebuildState[1];
    var pollState = React.useState(0);
    var poll = pollState[0];
    var setPoll = pollState[1];

    React.useEffect(function () {
      if (!context.subscribeWorkspaces) return undefined;
      function update(ids) {
        var next = Array.prototype.slice.call(ids || []);
        setWorkspaceIds(next);
        setWorkspaceId(function (current) {
          if (current && next.indexOf(current) >= 0) return current;
          var active = context.getActiveWorkspaceId ? context.getActiveWorkspaceId() : undefined;
          return active && next.indexOf(active) >= 0 ? active : (next.length ? next[0] : "");
        });
      }
      var unsubscribe = context.subscribeWorkspaces(update);
      update(context.getWorkspaceIds ? context.getWorkspaceIds() : workspaceIds);
      return unsubscribe;
    }, []);

    React.useEffect(function () {
      if (!context.subscribeWorkspaceLabels) return undefined;
      function update(labels) {
        var next = Array.prototype.slice.call(labels || []);
        if (JSON.stringify(next) === JSON.stringify(workspaceLabelsRef.current)) return;
        workspaceLabelsRef.current = next;
        setWorkspaceLabels(next);
      }
      var unsubscribe = context.subscribeWorkspaceLabels(update);
      update(context.getWorkspaceLabels ? context.getWorkspaceLabels() : []);
      return unsubscribe;
    }, []);

    React.useEffect(function () {
      setStatus(null);
      setError("");
      setBusy(false);
      setConfirmRebuild(false);
    }, [workspaceId, revision]);

    React.useEffect(function () {
      var cancelled = false;
      var timer = null;
      if (!workspaceId || !host.api || !host.api.invokeAction) {
        setStatus(null);
        setLoading(false);
        return undefined;
      }
      function readStatus() {
        setLoading(true);
        host.api.invokeAction("historical-import-status", { workspaceId: workspaceId })
          .then(function (next) {
            if (cancelled) return;
            setStatus(next || null);
            setLoading(false);
            var reconciliationStatus = next && next.reconciliation && next.reconciliation.status;
            if (next && (next.status === "running" || next.status === "preparing" || next.status === "queued" || reconciliationStatus === "running" || reconciliationStatus === "queued")) {
              timer = setTimeout(function () { setPoll(function (value) { return value + 1; }); }, 2000);
            }
          })
          .catch(function (reason) {
            if (cancelled) return;
            setLoading(false);
            setError(String(reason && reason.message ? reason.message : reason));
          });
      }
      setError("");
      readStatus();
      return function () {
        cancelled = true;
        if (timer !== null) clearTimeout(timer);
      };
    }, [workspaceId, poll, revision]);

    var importActive = Boolean(status && (status.status === "running" || status.status === "preparing" || status.status === "queued"));
    var reconciliation = status && status.reconciliation && typeof status.reconciliation === "object" ? status.reconciliation : {};
    var reconciliationActive = reconciliation.status === "running" || reconciliation.status === "queued";
    var reconciliationFailed = reconciliation.status === "failed";
    var collectionDisabled = Boolean(status && status.collection_setting_known === true && status.collection_enabled === false);
    var collectionSettingUnknown = Boolean(status && status.collection_setting_known === false);
    var importedRanges = normalizedCoverageRanges(status && status.imported_ranges);
    var collectedRanges = normalizedCoverageRanges(status && status.collected_ranges);
    var coverageGaps = normalizedCoverageRanges(status && status.coverage_gaps);
    var rebuildRanges = normalizedCoverageRanges(importedRanges.concat(collectedRanges));
    var hasCoverage = rebuildRanges.length > 0;
    var actionUnavailable = !status || busy || importActive || reconciliationActive || collectionDisabled || collectionSettingUnknown || !workspaceId;

    function runAction(action) {
      if (!workspaceId || busy || !host.api || !host.api.invokeAction) return;
      if (importActive && action !== "historical-import-cancel") return;
      if (reconciliationActive && action !== "historical-import-cancel") return;
      var requestScope = workspaceScopeRef.current;
      var requestWorkspaceId = workspaceId;
      setBusy(true);
      setError("");
      host.api.invokeAction(action, { workspaceId: requestWorkspaceId })
        .then(function (next) {
          if (workspaceScopeRef.current !== requestScope) return;
          setStatus(next || null);
          setConfirmRebuild(false);
          setPoll(function (value) { return value + 1; });
        })
        .catch(function (reason) {
          if (workspaceScopeRef.current !== requestScope) return;
          setError(String(reason && reason.message ? reason.message : reason));
        })
        .then(function () {
          if (workspaceScopeRef.current === requestScope) setBusy(false);
        });
    }

    var active = importActive;
    var activity = status && status.progress && status.progress.stage ? status.progress : null;
    var daily = Boolean(!activity && status && status.status === "running" && status.phase === "daily");
    var daysDone = status && typeof status.days_done === "number" ? status.days_done : 0;
    var daysTotal = status && typeof status.days_total === "number" ? status.days_total : 0;
    var sessionsFound = status && typeof status.sessions_found === "number" ? status.sessions_found : 0;
    var sessionsImported = status && typeof status.sessions_imported === "number" ? status.sessions_imported : 0;
    var sessionsMissing = status && typeof status.sessions_missing === "number" ? status.sessions_missing : 0;
    var sessionsSkipped = status && typeof status.sessions_skipped === "number" ? status.sessions_skipped : 0;
    var sessionsChanged = status && typeof status.sessions_changed === "number" ? status.sessions_changed : 0;
    var sessionsUnverified = status && typeof status.sessions_unverified === "number" ? status.sessions_unverified : 0;
    var statusMessage = importTranslation(t, importStatusKey(status && status.status));
    if (status && status.status === "running" && daily) {
      statusMessage = importTranslation(t, "importStepTwo");
    }
    if (status && status.status === "completed") {
      statusMessage = importTranslation(t, "importCompletedSummary", { success: sessionsImported, found: sessionsFound });
    }
    if (status && status.status === "failed") {
      statusMessage = status.current_day
        ? importTranslation(t, "importFailed", { day: status.current_day })
        : importTranslation(t, "importFailedGeneric");
    }
    if (collectionDisabled) statusMessage = importTranslation(t, "importDisabled");
    else if (collectionSettingUnknown) statusMessage = importTranslation(t, "importCollectionCheckFailed");
    else if (status && status.status === "disabled") statusMessage = importTranslation(t, "importCollectionStopped");
    var showCounts = Boolean(status && status.status !== "unsupported" && (sessionsFound > 0 || sessionsImported > 0 || status.status === "completed" || status.status === "incomplete"));
    var progressLabel = importTranslation(t, "importDayProgress", { done: daysDone, total: daysTotal });
    var progressPercent = daysTotal > 0 ? Math.max(0, Math.min(100, Math.round((daysDone / daysTotal) * 100))) : 0;
    var eta = status && typeof status.eta_seconds === "number" ? importDuration(t, status.eta_seconds) : "";
    var activityPanel = null;
    if (activity && status.status === "failed" && !collectionDisabled) {
      var failedStage = ["inventory", "reading", "publishing"].indexOf(activity.stage) >= 0 ? activity.stage : "inventory";
      statusMessage += " " + importTranslation(t, failedStage);
      if (status.timed_out) statusMessage += " " + importTranslation(t, "timeoutStopped");
    }
    if (activity && status.status === "running") {
      var stageKey = ["inventory","reading","publishing"].indexOf(activity.stage) >= 0 ? activity.stage : "inventory";
      var measured = activity.total > 0 && stageKey !== "publishing";
      var delayed = Date.now() - Date.parse(activity.updated_at) > 60000;
      var elapsed = importDuration(t, (Date.now() - Date.parse(status.started_at)) / 1000);
      statusMessage = importTranslation(t, stageKey);
      var units = measured ? importTranslation(t,"units",{n:activity.done,total:activity.total}) : "";
      activityPanel = h("div", {style:{display:"grid",gap:"9px",fontSize:"12px",overflowWrap:"anywhere"}},
        h("div",{style:{display:"flex",justifyContent:"space-between",flexWrap:"wrap",gap:"8px"}},
          units ? h("span", null, units) : null,
          elapsed ? h("span", null, importTranslation(t, "elapsed", {duration: elapsed})) : null,
          h("span", null, eta && !delayed && !status.timed_out ? importTranslation(t, "importEta", {duration: eta}) : importTranslation(t, "noEta"))),
        Progress ? h(Progress,{value:measured ? Math.min(100,activity.done*100/activity.total) : undefined,"aria-label":units||statusMessage}) : null,
        status.timed_out ? h("div",{role:"status",style:{color:COLOR.amber}},importTranslation(t,"timeoutNotice")) : null,
        delayed ? h("div",null,importTranslation(t,"stalled")) : null,
        h("details",null,h("summary",{style:{cursor:"pointer"}},importTranslation(t,"details")),
          h("div",{style:{fontVariantNumeric:"tabular-nums",lineHeight:1.75,opacity:0.8}},
            h("div",null,importTranslation(t,"attempt",{n:status.attempt,limit:status.attempt_limit})),
            h("div",null,importTranslation(t,"lastProgress",{date:formatImportTimestamp(activity.updated_at,locale)})),
            stageKey!=="publishing"?h("code",null,importTranslation(t,"command")):null,
            h("div",null,importTranslation(t,"savedChunks",{n:activity.chunks||0,bytes:(activity.bytes || 0).toLocaleString(locale)})))),
        h("span",{style:{opacity:0.75}},importTranslation(t,"resumeNotice")));
    }
    var collectionStartedAt = status && status.collection_started_at;
    var lastCollectedAt = reconciliation.last_collected_at;
    var lastCheckedAt = reconciliation.last_attempt_at;
    var lastSuccessfulCheckAt = reconciliation.last_success_at;
    var importedRangeText = formatCoverageRanges(importedRanges, locale, t);
    var collectedRangeText = formatCoverageRanges(collectedRanges, locale, t);
    var coverageGapText = formatCoverageRanges(coverageGaps, locale, t);
    var coverageGapDays = coverageDayCount(coverageGaps);
    var coverageGapUnit = importTranslation(t, coverageGapDays === 1 ? "importCoverageDayOne" : "importCoverageDayOther");
    var selectedWorkspaceLabel = workspaceDisplayLabel(workspaceId, displayWorkspaceLabels, t, true);
    var rebuildPeriodText = formatCoverageRanges(rebuildRanges, locale, t);
    var rebuildDescription = importTranslation(t, "importRebuildDescription", {
      workspace: selectedWorkspaceLabel,
      periods: rebuildPeriodText || importTranslation(t, "importNoCoverage"),
    });
    var reconciliationMessage = reconciliation.status === "running"
      ? importTranslation(t, "importReconciliationRunning")
      : reconciliation.status === "queued"
        ? importTranslation(t, "importReconciliationQueued")
        : reconciliationFailed
          ? importTranslation(t, "importReconciliationFailed")
          : "";
    var action = null;
    if (status && status.status === "unsupported") {
      action = null;
    } else if (active) {
      action = h(Button, { type: "button", variant: "outline", size: "sm", className: "min-h-11 w-full cursor-pointer md:w-auto", disabled: busy, onClick: function () { runAction("historical-import-cancel"); } }, importTranslation(t, "importCancel"));
    } else if (collectionDisabled || collectionSettingUnknown) {
      action = h(Button, { type: "button", variant: "outline", size: "sm", className: "min-h-11 w-full cursor-pointer md:w-auto", disabled: true }, importTranslation(t, "importActionDisabled"));
    } else if (status && (status.status === "failed" || status.status === "disabled")) {
      action = h(Button, { type: "button", variant: "default", size: "sm", className: "min-h-11 w-full cursor-pointer md:w-auto", disabled: actionUnavailable, onClick: function () { runAction("historical-import-start"); } }, importTranslation(t, "importResume"));
    } else {
      action = h(Button, { type: "button", variant: "default", size: "sm", className: "min-h-11 w-full cursor-pointer md:w-auto", disabled: actionUnavailable, onClick: function () { runAction("historical-import-start"); } }, importTranslation(t, status && (status.status === "completed" || status.status === "incomplete" || status.status === "cancelled") ? "importAgain" : "importStart"));
    }
    var maintenanceDisabled = actionUnavailable || !hasCoverage || !status || status.status === "unsupported";
    var reconcileAction = status && status.status !== "unsupported"
      ? h(Button, {
          type: "button",
          variant: "outline",
          size: "sm",
          className: "min-h-11 w-full cursor-pointer md:w-auto",
          "data-testid": "usage-reconcile-now",
          disabled: maintenanceDisabled,
          onClick: function () { runAction("usage-reconcile-now"); },
        }, importTranslation(t, "importReconcileNow"))
      : null;
    var rebuildAction = status && status.status !== "unsupported"
      ? h(Button, {
          type: "button",
          variant: "outline",
          size: "sm",
          className: "min-h-11 w-full cursor-pointer md:w-auto",
          "data-testid": "usage-reconcile-rebuild",
          disabled: maintenanceDisabled,
          "aria-haspopup": "dialog",
          "aria-expanded": confirmRebuild,
          onClick: function () { if (!maintenanceDisabled) setConfirmRebuild(true); },
        }, importTranslation(t, "importRebuildHistory"))
      : null;
    var rebuildDialog = confirmRebuild && Dialog && DialogContent
      ? h(Dialog, { open: true, onOpenChange: setConfirmRebuild },
          h(DialogContent, { "data-testid": "rebuild-history-dialog" },
            h(DialogHeader, null,
              h(DialogTitle, null, importTranslation(t, "importRebuildTitle")),
              DialogDescription ? h(DialogDescription, null, rebuildDescription) : h("p", null, rebuildDescription)),
            DialogFooter
              ? h(DialogFooter, null,
                  h(Button, { type: "button", variant: "outline", "data-testid": "rebuild-history-cancel", onClick: function () { setConfirmRebuild(false); } }, importTranslation(t, "importRebuildCancel")),
                  h(Button, { type: "button", "data-testid": "rebuild-history-confirm", disabled: actionUnavailable || !hasCoverage, onClick: function () { runAction("usage-reconcile-rebuild"); } }, importTranslation(t, "importRebuildConfirm")))
              : null))
      : confirmRebuild
        ? h("div", { role: "dialog", "aria-modal": "true", "data-testid": "rebuild-history-dialog" },
            h("h2", null, importTranslation(t, "importRebuildTitle")),
            h("p", null, rebuildDescription),
            h(Button, { type: "button", "data-testid": "rebuild-history-cancel", onClick: function () { setConfirmRebuild(false); } }, importTranslation(t, "importRebuildCancel")),
            h(Button, { type: "button", "data-testid": "rebuild-history-confirm", disabled: actionUnavailable || !hasCoverage, onClick: function () { runAction("usage-reconcile-rebuild"); } }, importTranslation(t, "importRebuildConfirm")))
        : null;
    var children = [
      h(CardHeader, { key: "header" },
        h("div",{style:{display:"flex",alignItems:"center",justifyContent:"space-between",gap:"10px",flexWrap:"wrap"}},
          h(CardTitle, null, importTranslation(t, "importTitle")),
          workspaceId && status && status.status!=="unsupported" ? h("a",{href:"/stats/token-usage?range=all&workspace="+encodeURIComponent(workspaceId),className:"text-sm font-medium text-primary hover:underline"},importTranslation(t,"statsLink")) : null),
        h("p", { style: { fontSize: "12px", opacity: 0.7, margin: 0 } }, importTranslation(t, "importDescription"))),
      h(CardContent, { key: "content", style: { display: "flex", flexDirection: "column", gap: "12px" } },
        workspaceIds.length > 1 && Select && SelectTrigger && SelectContent && SelectItem
          ? h("label", { style: { display: "flex", flexDirection: "column", gap: "5px", fontSize: "12px" } },
              h("span", null, importTranslation(t, "importWorkspace")),
              h(Select, { value: workspaceId, onValueChange: setWorkspaceId },
                h(SelectTrigger, { "aria-label": importTranslation(t, "importWorkspace") },
                  SelectValue ? h(SelectValue, { placeholder: importTranslation(t, "importWorkspace") }) : workspaceDisplayLabel(workspaceId, displayWorkspaceLabels, t, true)),
                h(SelectContent, null, workspaceIds.map(function (id) {
                  return h(SelectItem, { key: id, value: id }, workspaceDisplayLabel(id, displayWorkspaceLabels, t, id === workspaceId));
                }))))
          : workspaceId
            ? h("div", { style: { fontSize: "12px", opacity: 0.7 } }, importTranslation(t, "importWorkspace") + ": " + workspaceDisplayLabel(workspaceId, displayWorkspaceLabels, t, true))
            : h("div", { style: { fontSize: "12px", opacity: 0.7 } }, importTranslation(t, "importNoWorkspace")),
        h("div", { role: "status", "aria-live": "polite", style: { display: "flex", flexDirection: "column", gap: "6px", fontSize: "13px" } },
          h("span", null, statusMessage),
          loading && !status
            ? h("span", { style: { display: "flex", alignItems: "center", gap: "7px", fontSize: "12px", opacity: 0.7 } },
                Spinner ? h(Spinner, { style: { width: "14px", height: "14px" } }) : null,
                importTranslation(t, "importWorking"))
            : null,
          daily
            ? h("span", { style: { fontSize: "12px", opacity: 0.8 } },
                importTranslation(t, "importWorkingDay", { day: status.current_day || "-" }) + (eta ? " - " + importTranslation(t, "importEta", { duration: eta }) : ""))
            : null,
          reconciliationMessage
            ? h("span", { "data-testid": "usage-reconciliation-status" }, reconciliationMessage)
            : null),
        status && status.legacy_reconstruction_required
          ? h("div", { role: "alert", "data-testid": "legacy-reconstruction-required" }, importTranslation(t, "importLegacyReconstructionRequired"))
          : null,
        status && status.status !== "unsupported"
          ? h("div", { "data-testid": "usage-coverage-status", style: { display: "flex", flexDirection: "column", gap: "5px", fontSize: "12px", opacity: 0.8 } },
              collectionStartedAt
                ? h("span", null, importTranslation(t, "importCollectingSince", { date: formatImportTimestamp(collectionStartedAt, locale) }))
                : null,
              lastCollectedAt
                ? h("span", null, importTranslation(t, "importLastSync", { value: formatImportTimestamp(lastCollectedAt, locale) }))
                : null,
              importedRangeText
                ? h("span", null, importTranslation(t, "importImportedRange", { ranges: importedRangeText }))
                : null,
              !active && collectionStartedAt && !importedRanges.length && status.collection_enabled === true
                ? h("span", null, importTranslation(t, "importEarlierHistory"))
                : null,
              collectedRangeText
                ? h("span", null, importTranslation(t, "importCollectedRange", { ranges: collectedRangeText }))
                : null,
              coverageGapDays > 0
                ? h("span", { "data-testid": "usage-coverage-gaps" }, importTranslation(t, "importCoverageGap", { count: coverageGapDays, unit: coverageGapUnit, ranges: coverageGapText }))
                : null,
              lastCheckedAt
                ? h("span", null, importTranslation(t, "importLastChecked", { value: formatImportTimestamp(lastCheckedAt, locale) }))
                : null,
              lastSuccessfulCheckAt
                ? h("span", null, importTranslation(t, "importLastSuccessfulCheck", { value: formatImportTimestamp(lastSuccessfulCheckAt, locale) }))
                : null)
          : null,
        activityPanel || (daily && Progress
          ? h(Progress, { value: progressPercent, max: 100, "aria-label": progressLabel, "aria-valuetext": progressLabel })
          : (active || reconciliationActive) && Progress
            ? h(Progress, { "aria-label": statusMessage })
            : null),
        daily
          ? h("div", { style: { fontSize: "12px", opacity: 0.75 } }, progressLabel)
          : null,
        showCounts && !activityPanel
          ? h("div", { style: { display: "grid", gridTemplateColumns: "repeat(auto-fit, minmax(140px, 1fr))", gap: "6px 12px", fontSize: "12px", opacity: 0.8 } },
              h("span", null, importTranslation(t, "importSessionsFound") + ": " + sessionsFound),
              h("span", null, importTranslation(t, "importSessionsImported") + ": " + sessionsImported),
              h("span", null, importTranslation(t, "importSessionsMissing") + ": " + sessionsMissing),
              h("span", null, importTranslation(t, "importSessionsSkipped") + ": " + sessionsSkipped),
              sessionsChanged ? h("span", null, importTranslation(t, "importSessionsChanged") + ": " + sessionsChanged) : null,
              sessionsUnverified ? h("span", null, importTranslation(t, "importSessionsUnverified") + ": " + sessionsUnverified) : null)
          : null,
        daily
          ? h("div", { style: { display: "flex", flexDirection: "column", gap: "4px", fontSize: "12px", opacity: 0.75 } },
              h("span", null, importTranslation(t, "importAllTimeReady")),
              h("span", null, importTranslation(t, "importLeavePage")),
              status.last_successful_at
                ? h("span", null, importTranslation(t, "importLastSuccessful", { value: formatImportTimestamp(status.last_successful_at, locale) }))
                : null,
              status.undated ? h("span", null, importTranslation(t, "importUndated")) : null)
          : status && status.last_successful_at
            ? h("div", { style: { fontSize: "12px", opacity: 0.75 } }, importTranslation(t, "importLastSuccessful", { value: formatImportTimestamp(status.last_successful_at, locale) }))
            : null,
        status && status.status === "failed"
          ? h("div", { style: { fontSize: "12px", opacity: 0.75 } }, importTranslation(t, "importFailedHint"))
          : null,
        status && status.last_error
          ? h("div", { style: { color: COLOR.red, fontSize: "12px" } }, status.last_error)
          : null,
        error
          ? h("div", { style: { color: COLOR.red, fontSize: "12px" } }, importTranslation(t, "importError", { message: error }))
          : null,
        h("div", { style: { display: "flex", flexWrap: "wrap", gap: "8px" } }, action, hasCoverage && !active ? reconcileAction : null),
        hasCoverage && !active && rebuildAction ? h("details",null,h("summary",{className:"cursor-pointer text-sm"},importTranslation(t,"advanced")),rebuildAction) : null,
        rebuildDialog
      ),
    ];
    return h(Card, { "data-plugin": "kandev-session-cost", "data-testid": "historical-import-settings" }, children);
  };
}

window.registerKandevPlugin("kandev-session-cost", {
  initialize: function (registry, host) {
    if (typeof registry.registerTranslations === "function") {
      var translations = {};
      Object.keys(TRANSLATIONS).forEach(function (locale) {
        translations[locale] = Object.assign({}, TRANSLATIONS[locale], IMPORT_TRANSLATIONS[locale]);
      });
      registry.registerTranslations(translations);
    }
    registry.registerComponent("chat-input-actions", makeSessionCostAction(host));
    registry.registerComponent("plugin-settings", makeHistoricalImportSettings(host));
  },
});
