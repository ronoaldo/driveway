import { apiJSON, apiRequest } from "../api.js";
import { openLocalPicker } from "../modals/local-picker.js";
import {
  getAccountsList,
  hasCredentialsConfigured,
  STATE_META,
  state,
} from "../state.js";
import {
  formatDateTime,
  reconnectTargetAccount,
  showToast,
  syncTargetAccount,
  togglePauseTargetAccount,
} from "../ui.js";

let callbacks = {
  onFullRefresh: async () => {},
  onRefreshStatus: async () => {},
};

function getElements() {
  return {
    accountsList: document.getElementById("settings-accounts-list"),
    btnAuthStart: document.getElementById("btn-auth-start"),
    authLinkBox: document.getElementById("auth-link-box"),
    authExternalLink: document.getElementById("auth-external-link"),

    localRootInput: document.getElementById("local-root-input"),
    btnBrowseLocal: document.getElementById("btn-browse-local"),

    prefWorkspaceMode: document.getElementById("pref-workspace-mode"),
    prefExportFormat: document.getElementById("pref-export-format"),
    pdfBidirectionalNote: document.getElementById("pdf-bidirectional-note"),
    prefPollInterval: document.getElementById("pref-poll-interval"),
    prefFullScan: document.getElementById("pref-full-scan"),
    prefIgnorePatterns: document.getElementById("pref-ignore-patterns"),

    prefDesktopNotify: document.getElementById("pref-desktop-notify"),
    autostartToggle: document.getElementById("autostart-toggle"),

    advancedDetails: document.getElementById("settings-advanced-details"),
    credentialsStatusBadge: document.getElementById("credentials-status-badge"),
    credentialsFile: document.getElementById("credentials-file"),
    btnUploadCreds: document.getElementById("btn-upload-creds"),
    credentialsPathHint: document.getElementById("credentials-path-hint"),

    dirtyBar: document.getElementById("settings-dirty-bar"),
    dirtySummary: document.getElementById("settings-dirty-summary"),
    btnDiscard: document.getElementById("btn-discard-settings"),
    btnSave: document.getElementById("btn-save-settings"),
    appVersionInfo: document.getElementById("app-version-info"),
  };
}

export function updatePdfNote() {
  const el = getElements();
  if (!el.pdfBidirectionalNote) {
    return;
  }
  const showNote =
    el.prefExportFormat?.value === "pdf" &&
    el.prefWorkspaceMode?.value === "bidirectional";
  el.pdfBidirectionalNote.classList.toggle("hidden", !showNote);
}

function getNormalizedIgnorePatterns(rawText) {
  return rawText
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter((line) => line.length > 0);
}

function hasPendingSettingsChanges() {
  const cfg = state.config;
  if (!cfg) {
    return false;
  }
  const el = getElements();
  const savedRoot = cfg.local_root || "";
  const currRoot = (el.localRootInput?.value || "").trim();
  if (currRoot !== savedRoot) {
    return true;
  }

  const savedMode = cfg.workspace_mode || "download_only";
  if ((el.prefWorkspaceMode?.value || "download_only") !== savedMode) {
    return true;
  }

  const savedFormat = cfg.export_format || "odf";
  if ((el.prefExportFormat?.value || "odf") !== savedFormat) {
    return true;
  }

  const savedPoll = String(cfg.poll_interval_sec || 30);
  if ((el.prefPollInterval?.value || "").trim() !== savedPoll) {
    return true;
  }

  const savedScan = String(cfg.full_scan_interval_min || 360);
  if ((el.prefFullScan?.value || "").trim() !== savedScan) {
    return true;
  }

  const savedIgnore = Array.isArray(cfg.ignore_patterns)
    ? cfg.ignore_patterns.join("\n")
    : "";
  const currIgnore = (el.prefIgnorePatterns?.value || "").trimEnd();
  if (currIgnore !== savedIgnore.trimEnd()) {
    return true;
  }

  return false;
}

function updateSettingsDirtyBar() {
  const el = getElements();
  if (!el.dirtyBar) {
    return;
  }
  const dirty = hasPendingSettingsChanges();
  el.dirtyBar.classList.remove("hidden");
  el.dirtyBar.classList.toggle("is-dirty", dirty);

  if (el.btnSave) {
    el.btnSave.disabled = !dirty;
  }
  if (el.btnDiscard) {
    el.btnDiscard.classList.toggle("hidden", !dirty);
  }
  if (el.dirtySummary) {
    el.dirtySummary.textContent = dirty
      ? "Alterações não salvas — clique em Salvar para aplicar"
      : "Todas as alterações salvas";
  }
}

export async function saveConfigPatch(patch, successMsg) {
  const base = state.config || (await apiRequest("/api/v1/config"));
  const next = { ...base, ...patch };
  const updated = await apiJSON("/api/v1/config", "PUT", next);
  renderSettingsConfig(updated);
  if (successMsg) {
    showToast(successMsg, "success");
  }
  return updated;
}

export function renderCredentialsStatus() {
  const el = getElements();
  const credsPath = (state.config && state.config.credentials_path) || "";
  const hasCreds = hasCredentialsConfigured();

  if (el.credentialsStatusBadge) {
    if (hasCreds) {
      el.credentialsStatusBadge.textContent = "Configurado";
      el.credentialsStatusBadge.className = "badge badge-idle";
    } else {
      el.credentialsStatusBadge.textContent = "Não configurado";
      el.credentialsStatusBadge.className = "badge badge-paused";
    }
  }
  if (el.credentialsPathHint) {
    if (hasCreds) {
      el.credentialsPathHint.textContent = credsPath
        ? `Credenciais configuradas em: ${credsPath}`
        : "Credenciais OAuth detectadas.";
    } else {
      el.credentialsPathHint.textContent =
        "Nenhum arquivo de credenciais importado.";
    }
  }

  if (el.advancedDetails && !state.credentialsExpandedInitialized) {
    el.advancedDetails.open = !hasCreds;
    state.credentialsExpandedInitialized = true;
  }
}

async function removeAccount(account) {
  if (!account) {
    return;
  }
  if (!window.confirm(`Deseja realmente remover a conta ${account.email}?`)) {
    return;
  }
  try {
    if (account._legacyFallback) {
      await apiRequest("/api/v1/auth/logout", { method: "POST" });
    } else {
      await apiRequest(`/api/v1/accounts/${encodeURIComponent(account.id)}`, {
        method: "DELETE",
      });
    }
    if (state.foldersAccountId === account.id) {
      state.foldersAccountId = "";
    }
    const el = getElements();
    el.authLinkBox?.classList.add("hidden");
    state.foldersLoaded = false;
    state.auditLoaded = false;
    await callbacks.onFullRefresh();
    showToast("Conta removida com sucesso.", "success");
  } catch (err) {
    showToast(`Erro ao remover conta: ${err.message}`, "error");
  }
}

export function renderSettingsAccounts(accounts = getAccountsList(state.status)) {
  const el = getElements();
  if (!el.accountsList) {
    return;
  }
  el.accountsList.replaceChildren();

  if (!accounts.length) {
    const empty = document.createElement("div");
    empty.className = "account-box";
    const span = document.createElement("span");
    span.className = "muted";
    span.textContent = "Nenhuma conta Google conectada.";
    empty.appendChild(span);
    el.accountsList.appendChild(empty);
    return;
  }

  for (const acc of accounts) {
    const meta = STATE_META[acc.state] || STATE_META.unauthenticated;
    const card = document.createElement("div");
    card.className = "account-card-item";

    const info = document.createElement("div");
    info.className = "account-card-info";

    const header = document.createElement("div");
    header.className = "account-card-header";

    const emailEl = document.createElement("strong");
    emailEl.className = "account-card-email";
    emailEl.textContent = acc.email || acc.id;

    const badge = document.createElement("span");
    badge.className = `badge ${meta.badgeClass}`;
    badge.textContent = meta.label;

    header.append(emailEl, badge);

    const metaEl = document.createElement("span");
    metaEl.className = "account-card-meta";
    metaEl.textContent = `Última sincronização: ${formatDateTime(acc.last_sync_at)}`;

    info.append(header, metaEl);

    const actions = document.createElement("div");
    actions.className = "account-card-actions";

    if (acc.state === "unauthenticated") {
      const reconnectBtn = document.createElement("button");
      reconnectBtn.type = "button";
      reconnectBtn.className = "btn btn-primary btn-sm";
      reconnectBtn.textContent = "Reconectar";
      reconnectBtn.addEventListener("click", () => reconnectTargetAccount(acc));
      actions.append(reconnectBtn);
    } else {
      const syncBtn = document.createElement("button");
      syncBtn.type = "button";
      syncBtn.className = "btn btn-secondary btn-sm";
      syncBtn.textContent = "Sincronizar";
      syncBtn.addEventListener("click", () =>
        syncTargetAccount(acc, callbacks.onRefreshStatus)
      );

      const isPaused = acc.state === "paused";
      const pauseBtn = document.createElement("button");
      pauseBtn.type = "button";
      pauseBtn.className = "btn btn-secondary btn-sm";
      pauseBtn.textContent = isPaused ? "Retomar" : "Pausar";
      pauseBtn.addEventListener("click", () =>
        togglePauseTargetAccount(acc, isPaused, callbacks.onRefreshStatus)
      );

      actions.append(syncBtn, pauseBtn);
    }

    const removeBtn = document.createElement("button");
    removeBtn.type = "button";
    removeBtn.className = "btn btn-danger btn-sm";
    removeBtn.textContent = "Remover";
    removeBtn.addEventListener("click", () => removeAccount(acc));

    actions.append(removeBtn);
    card.append(info, actions);
    el.accountsList.appendChild(card);
  }
}

export function renderAppVersion(snapshot = state.status) {
  const el = getElements();
  if (!el.appVersionInfo) {
    return;
  }
  const version = (snapshot && snapshot.version) || "";
  const commit = (snapshot && snapshot.commit) || "";
  const buildDate = (snapshot && snapshot.build_date) || "";

  if (!version) {
    el.appVersionInfo.textContent = "driveway";
    return;
  }

  const details = [];
  if (commit && commit !== "none") {
    details.push(`commit ${commit}`);
  }
  if (buildDate && buildDate !== "unknown") {
    details.push(buildDate);
  }
  el.appVersionInfo.textContent = details.length
    ? `Versão ${version} (${details.join(" • ")})`
    : `Versão ${version}`;
}

export function renderSettingsStatus(snapshot = state.status) {
  const el = getElements();
  if (el.autostartToggle && snapshot) {
    el.autostartToggle.checked = Boolean(snapshot.autostart_on);
  }
  renderCredentialsStatus();
  renderSettingsAccounts(getAccountsList(snapshot));
  renderAppVersion(snapshot);
}

export function renderSettingsConfig(cfg = state.config) {
  if (!cfg) {
    return;
  }
  state.config = cfg;
  const el = getElements();

  if (el.localRootInput) {
    el.localRootInput.value = cfg.local_root || "";
  }
  if (el.prefWorkspaceMode) {
    el.prefWorkspaceMode.value = cfg.workspace_mode || "download_only";
  }
  if (el.prefExportFormat) {
    el.prefExportFormat.value = cfg.export_format || "odf";
  }
  if (el.prefPollInterval) {
    el.prefPollInterval.value = String(cfg.poll_interval_sec || 30);
  }
  if (el.prefFullScan) {
    el.prefFullScan.value = String(cfg.full_scan_interval_min || 360);
  }
  if (el.prefIgnorePatterns) {
    el.prefIgnorePatterns.value = Array.isArray(cfg.ignore_patterns)
      ? cfg.ignore_patterns.join("\n")
      : "";
  }
  if (el.prefDesktopNotify) {
    el.prefDesktopNotify.checked = Boolean(cfg.desktop_notify);
  }

  renderCredentialsStatus();
  updatePdfNote();
  updateSettingsDirtyBar();
}

export function focusSettingsSection(section) {
  const el = getElements();
  if (section === "creds") {
    if (el.advancedDetails) {
      el.advancedDetails.open = true;
    }
    el.credentialsFile?.focus();
  } else if (section === "account") {
    el.btnAuthStart?.focus();
  } else if (section === "folder") {
    el.localRootInput?.focus();
  }
}

export function initSettings(opts = {}) {
  callbacks = { ...callbacks, ...opts };
  const el = getElements();

  el.btnAuthStart?.addEventListener("click", async () => {
    try {
      let data;
      try {
        data = await apiRequest("/api/v1/accounts/auth/start", {
          method: "POST",
        });
      } catch (err) {
        if (err.status === 404) {
          data = await apiRequest("/api/v1/auth/start", { method: "POST" });
        } else {
          throw err;
        }
      }
      if (data && data.auth_url) {
        let parsedAuthURL;
        try {
          parsedAuthURL = new URL(data.auth_url);
        } catch {
          parsedAuthURL = null;
        }
        if (
          !parsedAuthURL ||
          !["http:", "https:"].includes(parsedAuthURL.protocol)
        ) {
          showToast("URL de autenticação inválida recebida do daemon.", "error");
          return;
        }
        const safeURL = parsedAuthURL.toString();
        if (el.authExternalLink) {
          el.authExternalLink.href = safeURL;
        }
        el.authLinkBox?.classList.remove("hidden");
        window.open(safeURL, "_blank", "noopener,noreferrer");
        showToast(
          "Conclua o login na aba do Google aberta no navegador.",
          "info"
        );
      }
    } catch (err) {
      showToast(`Erro ao iniciar login: ${err.message}`, "error");
    }
  });

  el.btnBrowseLocal?.addEventListener("click", () => {
    const startPath = el.localRootInput?.value || "";
    openLocalPicker(startPath, async (chosenPath) => {
      if (el.localRootInput) {
        el.localRootInput.value = chosenPath;
      }
      try {
        await saveConfigPatch(
          { local_root: chosenPath },
          "Pasta local atualizada com sucesso."
        );
      } catch (err) {
        showToast(`Erro ao salvar pasta local: ${err.message}`, "error");
      }
    });
  });

  const dirtyInputs = [
    el.localRootInput,
    el.prefWorkspaceMode,
    el.prefExportFormat,
    el.prefPollInterval,
    el.prefFullScan,
    el.prefIgnorePatterns,
  ];
  for (const input of dirtyInputs) {
    if (!input) {
      continue;
    }
    const eventName =
      input.tagName === "SELECT" ? "change" : "input";
    input.addEventListener(eventName, () => {
      if (input === el.prefWorkspaceMode || input === el.prefExportFormat) {
        updatePdfNote();
      }
      updateSettingsDirtyBar();
    });
  }

  el.btnDiscard?.addEventListener("click", () => {
    renderSettingsConfig(state.config);
  });

  el.btnSave?.addEventListener("click", async () => {
    const localRoot = (el.localRootInput?.value || "").trim();
    if (!localRoot) {
      showToast("Informe o caminho da pasta local.", "error");
      return;
    }
    const pollSec = Number.parseInt(el.prefPollInterval?.value || "", 10);
    const fullScanMin = Number.parseInt(el.prefFullScan?.value || "", 10);
    if (!Number.isFinite(pollSec) || pollSec < 5) {
      showToast(
        "O intervalo de verificação deve ser de pelo menos 5 segundos.",
        "error"
      );
      return;
    }
    if (!Number.isFinite(fullScanMin) || fullScanMin < 1) {
      showToast(
        "O intervalo de varredura completa deve ser de pelo menos 1 minuto.",
        "error"
      );
      return;
    }

    const ignorePatterns = getNormalizedIgnorePatterns(
      el.prefIgnorePatterns?.value || ""
    );

    try {
      await saveConfigPatch(
        {
          local_root: localRoot,
          workspace_mode: el.prefWorkspaceMode?.value || "download_only",
          export_format: el.prefExportFormat?.value || "odf",
          poll_interval_sec: pollSec,
          full_scan_interval_min: fullScanMin,
          ignore_patterns: ignorePatterns,
        },
        "Configurações salvas com sucesso."
      );
    } catch (err) {
      showToast(`Erro ao salvar configurações: ${err.message}`, "error");
    }
  });

  el.prefDesktopNotify?.addEventListener("change", async () => {
    const enabled = Boolean(el.prefDesktopNotify.checked);
    try {
      await saveConfigPatch(
        { desktop_notify: enabled },
        enabled
          ? "Notificações na área de trabalho ativadas."
          : "Notificações na área de trabalho desativadas."
      );
    } catch (err) {
      el.prefDesktopNotify.checked = !enabled;
      showToast(`Erro ao salvar preferência de notificações: ${err.message}`, "error");
    }
  });

  el.autostartToggle?.addEventListener("change", async () => {
    const enabled = Boolean(el.autostartToggle.checked);
    try {
      await apiJSON("/api/v1/autostart", "POST", { enabled });
      showToast(
        enabled
          ? "Inicialização automática ativada."
          : "Inicialização automática desativada.",
        "success"
      );
    } catch (err) {
      el.autostartToggle.checked = !enabled;
      showToast(
        `Erro ao configurar inicialização automática: ${err.message}`,
        "error"
      );
    }
  });

  el.btnUploadCreds?.addEventListener("click", async () => {
    const file = el.credentialsFile?.files && el.credentialsFile.files[0];
    if (!file) {
      showToast(
        "Selecione um arquivo credentials.json antes de importar.",
        "error"
      );
      return;
    }
    try {
      const content = await file.text();
      await apiRequest("/api/v1/auth/credentials", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: content,
      });
      if (el.credentialsFile) {
        el.credentialsFile.value = "";
      }
      state.credentialsExpandedInitialized = false;
      await callbacks.onFullRefresh();
      showToast("Credenciais importadas com sucesso.", "success");
    } catch (err) {
      showToast(`Erro ao importar credenciais: ${err.message}`, "error");
    }
  });

  updateSettingsDirtyBar();
}
