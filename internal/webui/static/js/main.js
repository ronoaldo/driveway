import { apiRequest } from "./api.js";
import { initFolderConflictDialog } from "./modals/folder-conflict.js";
import { initLocalPicker } from "./modals/local-picker.js";
import { initUnselectDialog } from "./modals/unselect-folders.js";
import { MAX_ACTIVITY_ROWS, state } from "./state.js";
import { showToast } from "./ui.js";
import {
  applyLocalActivityFallback,
  initActivity,
  loadAuditActivity,
  matchesAuditFilters,
  renderActivityAccountFilter,
  renderAuditTable,
} from "./views/activity.js";
import {
  initFolders,
  loadFoldersView,
  renderFolderAccountPills,
  renderFolderConflicts,
} from "./views/folders.js";
import {
  initOverview,
  renderOverview,
  renderOverviewActivity,
} from "./views/overview.js";
import {
  focusSettingsSection,
  initSettings,
  renderSettingsConfig,
  renderSettingsStatus,
} from "./views/settings.js";

const THEME_STORAGE_KEY = "driveway-theme";
const THEME_ORDER = ["system", "light", "dark"];
const THEME_LABELS = {
  system: "Tema: Sistema",
  light: "Tema: Claro",
  dark: "Tema: Escuro",
};

function applyTheme(theme) {
  const valid = THEME_ORDER.includes(theme) ? theme : "system";
  state.theme = valid;

  if (valid === "system") {
    document.documentElement.removeAttribute("data-theme");
  } else {
    document.documentElement.setAttribute("data-theme", valid);
  }

  try {
    localStorage.setItem(THEME_STORAGE_KEY, valid);
  } catch (_) {
    // Ignore storage errors in restricted environments.
  }

  const label = document.getElementById("theme-label");
  if (label) {
    label.textContent = THEME_LABELS[valid];
  }
}

function initTheme() {
  let saved = "system";
  try {
    saved = localStorage.getItem(THEME_STORAGE_KEY) || "system";
  } catch (_) {
    saved = "system";
  }
  applyTheme(saved);

  const btn = document.getElementById("btn-theme-toggle");
  btn?.addEventListener("click", () => {
    const idx = THEME_ORDER.indexOf(state.theme);
    const next = THEME_ORDER[(idx + 1) % THEME_ORDER.length];
    applyTheme(next);
  });
}

function renderUpdateBanner(snapshot) {
  const banner = document.getElementById("update-banner");
  const btn = document.getElementById("btn-restart-daemon");
  if (!banner) {
    return;
  }
  const available = Boolean(snapshot && snapshot.update_available);
  banner.classList.toggle("hidden", !available);
  if (btn && !available) {
    btn.disabled = false;
    btn.textContent = "Reiniciar agora";
  }
}

function initUpdateBanner() {
  const btn = document.getElementById("btn-restart-daemon");
  btn?.addEventListener("click", async () => {
    btn.disabled = true;
    btn.textContent = "Reiniciando...";
    state.restarting = true;
    try {
      await apiRequest("/api/v1/restart", { method: "POST" });
      showToast("Reiniciando o serviço driveway...", "info");
    } catch (err) {
      state.restarting = false;
      btn.disabled = false;
      btn.textContent = "Reiniciar agora";
      showToast(`Erro ao reiniciar o serviço: ${err.message}`, "error");
    }
  });
}

function renderStatus(snapshot) {
  if (!snapshot) {
    return;
  }
  state.status = snapshot;

  if (Array.isArray(snapshot.recent_activity)) {
    state.activities = snapshot.recent_activity.slice(0, MAX_ACTIVITY_ROWS);
  }

  renderUpdateBanner(snapshot);
  renderOverview(snapshot);
  renderActivityAccountFilter();
  renderFolderAccountPills();
  renderFolderConflicts(snapshot);
  renderSettingsStatus(snapshot);

  if (state.auditUsingFallback) {
    applyLocalActivityFallback();
  }
}

function renderConfig(cfg) {
  if (!cfg) {
    return;
  }
  state.config = cfg;
  renderOverview(state.status);
  renderSettingsConfig(cfg);
}

function prependActivity(entry) {
  if (!entry) {
    return;
  }
  const existingIdx = state.activities.findIndex(
    (item) => entry.id && item.id === entry.id
  );
  if (existingIdx >= 0) {
    state.activities.splice(existingIdx, 1);
  }
  state.activities.unshift(entry);
  if (state.activities.length > MAX_ACTIVITY_ROWS) {
    state.activities.length = MAX_ACTIVITY_ROWS;
  }
  renderOverviewActivity();

  if (
    (state.auditLoaded || state.auditUsingFallback) &&
    matchesAuditFilters(entry)
  ) {
    const auditIdx = state.auditEntries.findIndex(
      (item) => entry.id && item.id === entry.id
    );
    if (auditIdx >= 0) {
      state.auditEntries.splice(auditIdx, 1);
    } else {
      state.auditTotal += 1;
    }
    state.auditEntries.unshift(entry);
    renderAuditTable();
  }
}

async function refreshStatus() {
  const snap = await apiRequest("/api/v1/status");
  renderStatus(snap);
  return snap;
}

async function fullRefresh() {
  const [status, cfg] = await Promise.all([
    apiRequest("/api/v1/status"),
    apiRequest("/api/v1/config"),
  ]);
  renderStatus(status);
  renderConfig(cfg);
  if (state.activeView === "activity") {
    loadAuditActivity(false);
  }
  if (state.activeView === "folders") {
    loadFoldersView();
  }
}

function switchView(viewName, options = {}) {
  state.activeView = viewName;

  for (const btn of document.querySelectorAll(".nav-btn[data-view]")) {
    const isActive = btn.dataset.view === viewName;
    btn.classList.toggle("active", isActive);
    if (isActive) {
      btn.setAttribute("aria-current", "page");
    } else {
      btn.removeAttribute("aria-current");
    }
  }

  for (const panel of document.querySelectorAll(".view-panel")) {
    const matches = panel.id === `view-${viewName}`;
    panel.classList.toggle("hidden", !matches);
  }

  if (viewName === "folders" && !state.foldersLoaded) {
    loadFoldersView();
  }
  if (viewName === "activity" && !state.auditLoaded) {
    loadAuditActivity(false);
  }
  if (viewName === "settings" && options.focus) {
    focusSettingsSection(options.focus);
  }
}

const SSE_STATES = {
  connecting: {
    label: "Conectando…",
    className: "sse-pill sse-connecting",
    title: "Conectando ao serviço driveway…",
  },
  connected: {
    label: "Conectado",
    className: "sse-pill sse-connected",
    title: "Conectado ao serviço driveway em tempo real",
  },
  reconnecting: {
    label: "Reconectando…",
    className: "sse-pill sse-disconnected",
    title: "Conexão interrompida — tentando reconectar ao serviço driveway…",
  },
  disconnected: {
    label: "Desconectado",
    className: "sse-pill sse-disconnected",
    title: "Desconectado do serviço driveway",
  },
};

function updateSseIndicator(status) {
  const indicator = document.getElementById("sse-indicator");
  if (!indicator) {
    return;
  }
  const key =
    typeof status === "boolean"
      ? status
        ? "connected"
        : "reconnecting"
      : status;
  const meta = SSE_STATES[key] || SSE_STATES.disconnected;
  indicator.textContent = meta.label;
  indicator.className = meta.className;
  indicator.title = meta.title;
}

function connectEvents() {
  if (state.sseReconnectTimer) {
    clearTimeout(state.sseReconnectTimer);
    state.sseReconnectTimer = null;
  }
  if (state.eventSource) {
    state.eventSource.close();
  }

  updateSseIndicator("connecting");
  const es = new EventSource("/api/v1/events");
  state.eventSource = es;

  es.onopen = () => {
    state.sseReconnectDelay = 1000;
    updateSseIndicator("connected");
    if (state.restarting) {
      state.restarting = false;
      window.location.reload();
    }
  };

  es.onerror = () => {
    if (es.readyState === EventSource.CLOSED) {
      updateSseIndicator("disconnected");
      const delay = state.sseReconnectDelay;
      state.sseReconnectDelay = Math.min(delay * 2, 15000);
      state.sseReconnectTimer = setTimeout(connectEvents, delay);
    } else {
      updateSseIndicator("reconnecting");
    }
  };

  es.onmessage = (msg) => {
    try {
      const ev = JSON.parse(msg.data);
      if (ev.type === "status" && ev.status) {
        renderStatus(ev.status);
      } else if (ev.type === "activity" && ev.activity) {
        prependActivity(ev.activity);
      }
    } catch (_) {
      // Ignore malformed SSE frames.
    }
  };
}

async function init() {
  initTheme();
  initUpdateBanner();
  initLocalPicker();
  initUnselectDialog();
  initFolderConflictDialog();
  initOverview({
    onNavigate: switchView,
    onRefreshStatus: refreshStatus,
  });
  initFolders({
    onRefreshStatus: refreshStatus,
    onConfigUpdated: (cfg) => {
      state.config = cfg;
      renderOverview(state.status);
      renderSettingsConfig(cfg);
    },
  });
  initActivity();
  initSettings({
    onFullRefresh: fullRefresh,
    onRefreshStatus: refreshStatus,
  });

  for (const btn of document.querySelectorAll(".nav-btn[data-view]")) {
    btn.addEventListener("click", () => {
      switchView(btn.dataset.view);
    });
  }

  try {
    await fullRefresh();
  } catch (err) {
    showToast(`Erro ao carregar dados iniciais: ${err.message}`, "error");
  }

  connectEvents();
}

init();
