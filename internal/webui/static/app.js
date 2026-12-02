(() => {
  "use strict";

  const STATE_META = {
    idle: {
      label: "Sincronizado",
      badgeClass: "badge-idle",
      summary: "Todos os arquivos estão sincronizados.",
    },
    syncing: {
      label: "Sincronizando",
      badgeClass: "badge-syncing",
      summary: "Sincronização em andamento…",
    },
    paused: {
      label: "Pausado",
      badgeClass: "badge-paused",
      summary: "A sincronização automática está pausada.",
    },
    error: {
      label: "Erro",
      badgeClass: "badge-error",
      summary: "Ocorreu um erro durante a sincronização.",
    },
    unauthenticated: {
      label: "Desconectado",
      badgeClass: "badge-unauth",
      summary: "Conecte sua conta Google na aba Contas e Pasta Local.",
    },
  };

  const ACTION_LABELS = {
    upload: "Envio",
    download: "Download",
    export: "Exportação",
    folder_upload: "Pasta Enviada",
    folder_download: "Pasta Baixada",
    move: "Movido/Renomeado",
    trash_local: "Lixeira Local",
    trash_remote: "Lixeira Drive",
    conflict: "Conflito",
    warning: "Aviso",
    error: "Erro",
    sync: "Sincronizado",
  };

  const MAX_PREVIEW_ROWS = 10;
  const MAX_ACTIVITY_ROWS = 100;
  const ACTIVITY_PAGE_SIZE = 50;

  const state = {
    status: null,
    config: null,
    activeTab: "status",
    activeFolderTab: "mydrive",
    selectedAccountId: "",
    foldersAccountId: "",
    activities: [],
    auditEntries: [],
    auditTotal: 0,
    auditLogPath: "",
    auditFilterAction: "",
    auditFilterQuery: "",
    auditUsingFallback: false,
    auditSearchTimer: null,
    auditLoaded: false,
    savedSyncAllMyDrive: false,
    savedSyncRootFiles: false,
    savedSelected: new Map(),
    selectedFolders: new Map(),
    foldersLoaded: false,
    pickerCurrent: "",
    pickerParent: "",
    toastTimer: null,
    eventSource: null,
  };

  const el = {
    headerAccount: document.getElementById("header-account"),
    accountSelector: document.getElementById("account-selector"),
    headerBadge: document.getElementById("header-badge"),
    sseIndicator: document.getElementById("sse-indicator"),
    toast: document.getElementById("toast"),

    tabButtons: Array.from(document.querySelectorAll(".tab-btn")),
    tabPanels: {
      status: document.getElementById("panel-status"),
      activity: document.getElementById("panel-activity"),
      account: document.getElementById("panel-account"),
      folders: document.getElementById("panel-folders"),
      prefs: document.getElementById("panel-prefs"),
    },

    // Status tab
    statusSummary: document.getElementById("status-summary"),
    statusBadge: document.getElementById("status-badge"),
    statusError: document.getElementById("status-error"),
    statusLastSync: document.getElementById("status-last-sync"),
    statusPending: document.getElementById("status-pending"),
    statusLocalRoot: document.getElementById("status-local-root"),
    statusCurrentFile: document.getElementById("status-current-file"),
    statusProgressText: document.getElementById("status-progress-text"),
    syncProgress: document.getElementById("sync-progress"),
    btnSyncNow: document.getElementById("btn-sync-now"),
    btnPauseResume: document.getElementById("btn-pause-resume"),
    btnOpenFolder: document.getElementById("btn-open-folder"),
    statusAccountsCard: document.getElementById("status-accounts-card"),
    statusAccountsList: document.getElementById("status-accounts-list"),
    btnViewFullActivity: document.getElementById("btn-view-full-activity"),
    activityBody: document.getElementById("activity-body"),

    // Activity tab
    activityFilterAction: document.getElementById("activity-filter-action"),
    activityFilterQuery: document.getElementById("activity-filter-query"),
    btnRefreshActivity: document.getElementById("btn-refresh-activity"),
    auditPathHint: document.getElementById("audit-path-hint"),
    auditLogPath: document.getElementById("audit-log-path"),
    auditActivityBody: document.getElementById("audit-activity-body"),
    auditActivityCount: document.getElementById("audit-activity-count"),
    btnActivityMore: document.getElementById("btn-activity-more"),

    // Account tab
    credentialsStatusBadge: document.getElementById("credentials-status-badge"),
    credentialsFile: document.getElementById("credentials-file"),
    btnUploadCreds: document.getElementById("btn-upload-creds"),
    credentialsPathHint: document.getElementById("credentials-path-hint"),
    accountsList: document.getElementById("accounts-list"),
    btnAuthStart: document.getElementById("btn-auth-start"),
    authLinkBox: document.getElementById("auth-link-box"),
    authExternalLink: document.getElementById("auth-external-link"),
    localRootInput: document.getElementById("local-root-input"),
    btnBrowseLocal: document.getElementById("btn-browse-local"),
    btnSaveLocalRoot: document.getElementById("btn-save-local-root"),

    // Folders tab
    foldersAccountSubtitle: document.getElementById("folders-account-subtitle"),
    foldersAccountRequiredNote: document.getElementById("folders-account-required-note"),
    btnReloadFolders: document.getElementById("btn-reload-folders"),
    btnApplyFolders: document.getElementById("btn-apply-folders"),
    folderSubtabButtons: Array.from(document.querySelectorAll(".subtab-btn")),
    folderSubpanels: {
      mydrive: document.getElementById("folder-panel-mydrive"),
      shared: document.getElementById("folder-panel-shared"),
    },
    syncRootFilesToggle: document.getElementById("sync-root-files-toggle"),
    syncAllToggle: document.getElementById("sync-all-toggle"),
    syncAllNote: document.getElementById("sync-all-note"),
    selectionSummary: document.getElementById("selection-summary"),
    selectionSummaryText: document.getElementById("selection-summary-text"),
    selectionDirtyBadge: document.getElementById("selection-dirty-badge"),
    myDriveTree: document.getElementById("mydrive-tree"),
    sharedTree: document.getElementById("shared-tree"),

    // Preferences tab
    prefsForm: document.getElementById("prefs-form"),
    prefWorkspaceMode: document.getElementById("pref-workspace-mode"),
    prefExportFormat: document.getElementById("pref-export-format"),
    pdfBidirectionalNote: document.getElementById("pdf-bidirectional-note"),
    prefPollInterval: document.getElementById("pref-poll-interval"),
    prefFullScan: document.getElementById("pref-full-scan"),
    prefIgnorePatterns: document.getElementById("pref-ignore-patterns"),
    prefDesktopNotify: document.getElementById("pref-desktop-notify"),
    autostartToggle: document.getElementById("autostart-toggle"),

    // Local picker dialog
    pickerDialog: document.getElementById("local-picker-dialog"),
    pickerCurrentPath: document.getElementById("picker-current-path"),
    pickerList: document.getElementById("picker-list"),
    btnPickerUp: document.getElementById("btn-picker-up"),
    btnPickerClose: document.getElementById("btn-picker-close"),
    btnPickerCancel: document.getElementById("btn-picker-cancel"),
    btnPickerSelect: document.getElementById("btn-picker-select"),

    // Unselect confirmation dialog
    unselectDialog: document.getElementById("unselect-dialog"),
    unselectFolderList: document.getElementById("unselect-folder-list"),
    btnKeepLocal: document.getElementById("btn-keep-local"),
    btnTrashLocal: document.getElementById("btn-trash-local"),
    btnUnselectCancel: document.getElementById("btn-unselect-cancel"),
  };

  async function apiRequest(url, options = {}) {
    const resp = await fetch(url, {
      credentials: "same-origin",
      ...options,
    });

    const contentType = resp.headers.get("Content-Type") || "";
    const isJSON = contentType.includes("application/json");
    const payload = isJSON ? await resp.json() : await resp.text();

    if (!resp.ok) {
      const msg =
        (payload && typeof payload === "object" && payload.error) ||
        (typeof payload === "string" && payload.trim()) ||
        `Erro HTTP ${resp.status}`;
      const err = new Error(msg);
      err.status = resp.status;
      throw err;
    }
    return payload;
  }

  function showToast(message, type = "info") {
    el.toast.textContent = message;
    el.toast.className = `toast toast-${type}`;
    if (state.toastTimer) {
      clearTimeout(state.toastTimer);
    }
    state.toastTimer = setTimeout(() => {
      el.toast.classList.add("hidden");
    }, 5000);
  }

  function formatDateTime(iso) {
    if (!iso) {
      return "Nunca";
    }
    const date = new Date(iso);
    if (Number.isNaN(date.getTime())) {
      return iso;
    }
    return date.toLocaleString("pt-BR");
  }

  function formatTime(iso) {
    if (!iso) {
      return "—";
    }
    const date = new Date(iso);
    if (Number.isNaN(date.getTime())) {
      return iso;
    }
    return date.toLocaleTimeString("pt-BR", {
      hour: "2-digit",
      minute: "2-digit",
      second: "2-digit",
    });
  }

  function getAccountsList(snapshot = state.status) {
    if (!snapshot) {
      return [];
    }
    if (Array.isArray(snapshot.accounts) && snapshot.accounts.length > 0) {
      return snapshot.accounts;
    }
    if (snapshot.account_email) {
      return [
        {
          id: snapshot.account_email,
          email: snapshot.account_email,
          state: snapshot.state,
          current_file: snapshot.current_file || "",
          progress_done: snapshot.progress_done || 0,
          progress_total: snapshot.progress_total || 0,
          pending_count: snapshot.pending_count || 0,
          last_sync_at: snapshot.last_sync_at || null,
          last_error: snapshot.last_error || "",
          sync_all_my_drive: Boolean(state.config && state.config.sync_all_my_drive),
          sync_root_files: Boolean(state.config && state.config.sync_root_files),
          _legacyFallback: true,
        },
      ];
    }
    return [];
  }

  function findSelectedAccount(snapshot = state.status) {
    if (!state.selectedAccountId) {
      return null;
    }
    const accounts = getAccountsList(snapshot);
    return accounts.find((acc) => acc.id === state.selectedAccountId) || null;
  }

  function getAccountSyncSettings(accountId) {
    const accounts = getAccountsList(state.status);
    const acc = accounts.find((item) => item.id === accountId);
    if (acc && !acc._legacyFallback) {
      return {
        sync_all_my_drive: Boolean(acc.sync_all_my_drive),
        sync_root_files: Boolean(acc.sync_root_files),
      };
    }
    if (state.config && Array.isArray(state.config.accounts)) {
      const cfgAcc = state.config.accounts.find((item) => item.id === accountId);
      if (cfgAcc) {
        return {
          sync_all_my_drive: Boolean(cfgAcc.sync_all_my_drive),
          sync_root_files: Boolean(cfgAcc.sync_root_files),
        };
      }
    }
    return {
      sync_all_my_drive: Boolean(state.config && state.config.sync_all_my_drive),
      sync_root_files: Boolean(state.config && state.config.sync_root_files),
    };
  }

  function syncAccountSelectorForTab() {
    const firstOpt = el.accountSelector.querySelector('option[value=""]');
    if (!firstOpt || el.accountSelector.disabled) {
      return;
    }
    const requireSingleAccount = state.activeTab === "folders";
    firstOpt.disabled = requireSingleAccount;
    firstOpt.textContent = requireSingleAccount
      ? "Selecione uma conta…"
      : "Todas as contas";
  }

  function renderAccountSelector(accounts) {
    const prevValue = state.selectedAccountId;
    el.accountSelector.replaceChildren();

    if (!accounts.length) {
      const opt = document.createElement("option");
      opt.value = "";
      opt.textContent = "Nenhuma conta";
      el.accountSelector.appendChild(opt);
      el.accountSelector.value = "";
      el.accountSelector.disabled = true;
      state.selectedAccountId = "";
      return;
    }

    el.accountSelector.disabled = false;
    const allOpt = document.createElement("option");
    allOpt.value = "";
    el.accountSelector.appendChild(allOpt);

    let stillExists = false;
    for (const acc of accounts) {
      const opt = document.createElement("option");
      opt.value = acc.id;
      opt.textContent = acc.email || acc.id;
      el.accountSelector.appendChild(opt);
      if (acc.id === prevValue) {
        stillExists = true;
      }
    }

    state.selectedAccountId = stillExists ? prevValue : "";
    el.accountSelector.value = state.selectedAccountId;
    syncAccountSelectorForTab();
  }

  function switchTab(tabName) {
    state.activeTab = tabName;
    for (const btn of el.tabButtons) {
      const isActive = btn.dataset.tab === tabName;
      btn.classList.toggle("active", isActive);
      btn.setAttribute("aria-selected", isActive ? "true" : "false");
    }

    for (const [name, panel] of Object.entries(el.tabPanels)) {
      panel.classList.toggle("hidden", name !== tabName);
    }

    syncAccountSelectorForTab();

    if (tabName === "folders") {
      const accounts = getAccountsList(state.status);
      if (!state.selectedAccountId && accounts.length === 1) {
        state.selectedAccountId = accounts[0].id;
        el.accountSelector.value = state.selectedAccountId;
        state.foldersLoaded = false;
        if (state.status) {
          renderStatus(state.status);
        }
      }
      if (!state.foldersLoaded || state.foldersAccountId !== state.selectedAccountId) {
        loadFoldersView();
      }
    }
    if (tabName === "activity" && !state.auditLoaded) {
      loadAuditActivity(false);
    }
  }

  function switchFolderTab(folderTab) {
    state.activeFolderTab = folderTab;
    for (const btn of el.folderSubtabButtons) {
      const isActive = btn.dataset.folderTab === folderTab;
      btn.classList.toggle("active", isActive);
      btn.setAttribute("aria-selected", isActive ? "true" : "false");
    }
    for (const [name, panel] of Object.entries(el.folderSubpanels)) {
      panel.classList.toggle("hidden", name !== folderTab);
    }
  }

  async function refreshStatus() {
    const snap = await apiRequest("/api/v1/status");
    renderStatus(snap);
    return snap;
  }

  async function syncTargetAccount(account) {
    try {
      if (account && !account._legacyFallback) {
        await apiRequest(`/api/v1/accounts/${encodeURIComponent(account.id)}/sync`, {
          method: "POST",
        });
      } else {
        await apiRequest("/api/v1/sync/now", { method: "POST" });
      }
      showToast(
        account ? `Sincronização iniciada para ${account.email}.` : "Sincronização iniciada.",
        "info"
      );
      await refreshStatus().catch(() => {});
    } catch (err) {
      showToast(`Não foi possível sincronizar: ${err.message}`, "error");
    }
  }

  async function togglePauseTargetAccount(account) {
    const isPaused = account ? account.state === "paused" : el.btnPauseResume.dataset.mode === "resume";
    const action = isPaused ? "resume" : "pause";
    try {
      if (account && !account._legacyFallback) {
        await apiRequest(
          `/api/v1/accounts/${encodeURIComponent(account.id)}/${action}`,
          { method: "POST" }
        );
      } else {
        await apiRequest(`/api/v1/sync/${action}`, { method: "POST" });
      }
      showToast(
        isPaused ? "Sincronização retomada." : "Sincronização pausada.",
        "info"
      );
      await refreshStatus().catch(() => {});
    } catch (err) {
      showToast(`Falha ao alterar estado: ${err.message}`, "error");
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
      if (state.selectedAccountId === account.id) {
        state.selectedAccountId = "";
      }
      if (state.foldersAccountId === account.id) {
        state.foldersAccountId = "";
      }
      el.authLinkBox.classList.add("hidden");
      state.foldersLoaded = false;
      state.auditLoaded = false;
      const [status, cfg] = await Promise.all([
        apiRequest("/api/v1/status"),
        apiRequest("/api/v1/config"),
      ]);
      renderStatus(status);
      renderConfig(cfg);
      if (state.activeTab === "activity") {
        loadAuditActivity(false);
      }
      if (state.activeTab === "folders") {
        loadFoldersView();
      }
      showToast("Conta removida com sucesso.", "success");
    } catch (err) {
      showToast(`Erro ao remover conta: ${err.message}`, "error");
    }
  }

  function renderCredentialsStatus() {
    const credsPath = (state.config && state.config.credentials_path) || "";
    const hasCreds = Boolean(
      credsPath || (state.status && state.status.has_credentials)
    );
    if (hasCreds) {
      el.credentialsStatusBadge.textContent = "Configurado";
      el.credentialsStatusBadge.className = "badge badge-idle";
      el.credentialsPathHint.textContent = credsPath
        ? `Credenciais configuradas em: ${credsPath}`
        : "Credenciais OAuth detectadas.";
    } else {
      el.credentialsStatusBadge.textContent = "Não configurado";
      el.credentialsStatusBadge.className = "badge badge-paused";
      el.credentialsPathHint.textContent = "Nenhum arquivo de credenciais importado.";
    }
  }

  function renderStatusAccountsCard(accounts) {
    const showCard = !state.selectedAccountId && accounts.length > 0;
    el.statusAccountsCard.classList.toggle("hidden", !showCard);
    el.statusAccountsList.replaceChildren();
    if (!showCard) {
      return;
    }

    for (const acc of accounts) {
      const meta = STATE_META[acc.state] || STATE_META.unauthenticated;
      const item = document.createElement("div");
      item.className = "account-summary-item";

      const main = document.createElement("div");
      main.className = "account-summary-main";

      const header = document.createElement("div");
      header.className = "account-summary-header";

      const emailEl = document.createElement("strong");
      emailEl.className = "account-card-email";
      emailEl.textContent = acc.email || acc.id;

      const badge = document.createElement("span");
      badge.className = `badge ${meta.badgeClass}`;
      badge.textContent = meta.label;

      header.append(emailEl, badge);

      const metaLine = document.createElement("span");
      metaLine.className = "account-summary-meta";
      const parts = [`Última sincronização: ${formatDateTime(acc.last_sync_at)}`];
      if (acc.pending_count > 0) {
        parts.push(`${acc.pending_count} pendente(s)`);
      }
      if (acc.current_file) {
        parts.push(`Atual: ${acc.current_file}`);
      }
      if (acc.last_error) {
        parts.push(`Erro: ${acc.last_error}`);
      }
      metaLine.textContent = parts.join(" • ");

      main.append(header, metaLine);

      const actions = document.createElement("div");
      actions.className = "account-summary-actions";

      const syncBtn = document.createElement("button");
      syncBtn.type = "button";
      syncBtn.className = "btn btn-secondary btn-sm";
      syncBtn.textContent = "Sincronizar";
      syncBtn.addEventListener("click", () => syncTargetAccount(acc));

      const pauseBtn = document.createElement("button");
      pauseBtn.type = "button";
      pauseBtn.className = "btn btn-secondary btn-sm";
      pauseBtn.textContent = acc.state === "paused" ? "Retomar" : "Pausar";
      pauseBtn.addEventListener("click", () => togglePauseTargetAccount(acc));

      actions.append(syncBtn, pauseBtn);
      item.append(main, actions);
      el.statusAccountsList.appendChild(item);
    }
  }

  function renderAccountsManagementList(accounts) {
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

      const syncBtn = document.createElement("button");
      syncBtn.type = "button";
      syncBtn.className = "btn btn-secondary btn-sm";
      syncBtn.textContent = "Sincronizar";
      syncBtn.addEventListener("click", () => syncTargetAccount(acc));

      const pauseBtn = document.createElement("button");
      pauseBtn.type = "button";
      pauseBtn.className = "btn btn-secondary btn-sm";
      pauseBtn.textContent = acc.state === "paused" ? "Retomar" : "Pausar";
      pauseBtn.addEventListener("click", () => togglePauseTargetAccount(acc));

      const removeBtn = document.createElement("button");
      removeBtn.type = "button";
      removeBtn.className = "btn btn-danger btn-sm";
      removeBtn.textContent = "Remover";
      removeBtn.addEventListener("click", () => removeAccount(acc));

      actions.append(syncBtn, pauseBtn, removeBtn);
      card.append(info, actions);
      el.accountsList.appendChild(card);
    }
  }

  function renderStatus(snapshot) {
    if (!snapshot) {
      return;
    }
    state.status = snapshot;
    const accounts = getAccountsList(snapshot);
    renderAccountSelector(accounts);

    const activeAccount = findSelectedAccount(snapshot);
    const view = activeAccount || snapshot;
    const meta = STATE_META[view.state] || STATE_META.unauthenticated;

    el.headerBadge.textContent = meta.label;
    el.headerBadge.className = `badge ${meta.badgeClass}`;
    el.statusBadge.textContent = meta.label;
    el.statusBadge.className = `badge ${meta.badgeClass}`;
    el.statusSummary.textContent = activeAccount
      ? `${activeAccount.email} — ${meta.summary}`
      : meta.summary;

    if (activeAccount) {
      el.headerAccount.textContent = activeAccount.email || activeAccount.id;
    } else if (accounts.length === 1) {
      el.headerAccount.textContent = accounts[0].email || accounts[0].id;
    } else if (accounts.length > 1) {
      el.headerAccount.textContent = `${accounts.length} contas conectadas`;
    } else {
      el.headerAccount.textContent = "Nenhuma conta conectada";
    }

    el.statusLastSync.textContent = formatDateTime(view.last_sync_at);
    el.statusPending.textContent = String(view.pending_count ?? 0);
    el.statusLocalRoot.textContent = snapshot.local_root || "—";

    if (view.last_error) {
      el.statusError.textContent = view.last_error;
      el.statusError.classList.remove("hidden");
    } else {
      el.statusError.textContent = "";
      el.statusError.classList.add("hidden");
    }

    const done = Number(view.progress_done || 0);
    const total = Number(view.progress_total || 0);
    if (total > 0) {
      el.syncProgress.max = total;
      el.syncProgress.value = Math.min(done, total);
      el.statusProgressText.textContent = `${done} / ${total}`;
    } else {
      el.syncProgress.max = 100;
      el.syncProgress.value = view.state === "idle" ? 100 : 0;
      el.statusProgressText.textContent = "0 / 0";
    }

    el.statusCurrentFile.textContent =
      view.current_file || "Nenhuma transferência em andamento";

    const isPaused = view.state === "paused";
    el.btnPauseResume.textContent = isPaused ? "Retomar" : "Pausar";
    el.btnPauseResume.dataset.mode = isPaused ? "resume" : "pause";

    el.autostartToggle.checked = Boolean(snapshot.autostart_on);

    renderCredentialsStatus();
    renderStatusAccountsCard(accounts);
    renderAccountsManagementList(accounts);

    if (Array.isArray(snapshot.recent_activity)) {
      state.activities = snapshot.recent_activity.slice(0, MAX_ACTIVITY_ROWS);
      renderActivityTable();
      if (state.auditUsingFallback) {
        applyLocalActivityFallback();
      }
    }
  }

  function matchesActiveAccount(entry) {
    const activeAccount = findSelectedAccount(state.status);
    if (!activeAccount || !entry.account_email) {
      return true;
    }
    return entry.account_email === activeAccount.email;
  }

  function matchesAuditFilters(entry) {
    if (!entry) {
      return false;
    }
    if (!matchesActiveAccount(entry)) {
      return false;
    }
    if (state.auditFilterAction && entry.action !== state.auditFilterAction) {
      return false;
    }
    if (state.auditFilterQuery) {
      const q = state.auditFilterQuery.toLowerCase();
      const pathMatch = (entry.path || "").toLowerCase().includes(q);
      const detailMatch = (entry.detail || "").toLowerCase().includes(q);
      const acctMatch = (entry.account_email || "").toLowerCase().includes(q);
      if (!pathMatch && !detailMatch && !acctMatch) {
        return false;
      }
    }
    return true;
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
    renderActivityTable();

    if ((state.auditLoaded || state.auditUsingFallback) && matchesAuditFilters(entry)) {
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

  function createActivityRow(item, includeDate) {
    const tr = document.createElement("tr");

    const tdTime = document.createElement("td");
    tdTime.className = "mono";
    tdTime.textContent = includeDate
      ? formatDateTime(item.timestamp)
      : formatTime(item.timestamp);

    const tdAction = document.createElement("td");
    const tag = document.createElement("span");
    const safeAction = (item.action || "info").replace(/[^a-z0-9_]/gi, "");
    tag.className = `action-tag action-${safeAction}`;
    tag.textContent = ACTION_LABELS[item.action] || item.action || "Evento";
    tdAction.appendChild(tag);

    const tdPath = document.createElement("td");
    const accounts = getAccountsList(state.status);
    if (item.account_email && (accounts.length > 1 || item.account_email)) {
      const pathWrap = document.createElement("div");
      pathWrap.className = "activity-path-cell";

      const acctBadge = document.createElement("span");
      acctBadge.className = "activity-account-badge";
      acctBadge.textContent = item.account_email;

      const pathText = document.createElement("span");
      pathText.className = "mono";
      pathText.textContent = item.path || "—";

      pathWrap.append(acctBadge, pathText);
      tdPath.appendChild(pathWrap);
    } else {
      tdPath.className = "mono";
      tdPath.textContent = item.path || "—";
    }

    const tdDetail = document.createElement("td");
    tdDetail.textContent = item.detail || "";

    tr.append(tdTime, tdAction, tdPath, tdDetail);
    return tr;
  }

  function renderEmptyActivityRow(tbody, message) {
    const tr = document.createElement("tr");
    const td = document.createElement("td");
    td.colSpan = 4;
    td.className = "empty-cell";
    td.textContent = message;
    tr.appendChild(td);
    tbody.appendChild(tr);
  }

  function renderActivityTable() {
    el.activityBody.replaceChildren();
    const preview = state.activities
      .filter(matchesActiveAccount)
      .slice(0, MAX_PREVIEW_ROWS);
    if (!preview.length) {
      renderEmptyActivityRow(
        el.activityBody,
        "Nenhuma atividade registrada até o momento."
      );
      return;
    }

    for (const item of preview) {
      el.activityBody.appendChild(createActivityRow(item, false));
    }
  }

  function renderAuditTable() {
    if (state.auditLogPath) {
      el.auditLogPath.textContent = state.auditLogPath;
      el.auditPathHint.classList.remove("hidden");
    } else {
      el.auditLogPath.textContent = "";
      el.auditPathHint.classList.add("hidden");
    }

    el.auditActivityBody.replaceChildren();
    if (!state.auditEntries.length) {
      const hasFilter = Boolean(
        state.auditFilterAction || state.auditFilterQuery || state.selectedAccountId
      );
      renderEmptyActivityRow(
        el.auditActivityBody,
        hasFilter
          ? "Nenhuma atividade encontrada para os filtros atuais."
          : "Nenhuma atividade registrada até o momento."
      );
    } else {
      for (const item of state.auditEntries) {
        el.auditActivityBody.appendChild(createActivityRow(item, true));
      }
    }

    el.auditActivityCount.textContent =
      state.auditTotal > 0
        ? `Exibindo ${state.auditEntries.length} de ${state.auditTotal} registro(s)`
        : "";

    const hasMore =
      !state.auditUsingFallback && state.auditEntries.length < state.auditTotal;
    el.btnActivityMore.classList.toggle("hidden", !hasMore);
  }

  function applyLocalActivityFallback() {
    state.auditUsingFallback = true;
    const filtered = state.activities.filter(matchesAuditFilters);
    state.auditEntries = filtered;
    state.auditTotal = filtered.length;
    state.auditLogPath = "";
    state.auditLoaded = true;
    renderAuditTable();
  }

  async function loadAuditActivity(append = false) {
    const offset = append ? state.auditEntries.length : 0;
    const qs = new URLSearchParams();
    if (state.selectedAccountId) {
      qs.set("account", state.selectedAccountId);
    }
    if (state.auditFilterAction) {
      qs.set("action", state.auditFilterAction);
    }
    if (state.auditFilterQuery) {
      qs.set("q", state.auditFilterQuery);
    }
    qs.set("limit", String(ACTIVITY_PAGE_SIZE));
    qs.set("offset", String(offset));

    try {
      const data = await apiRequest(`/api/v1/activity?${qs.toString()}`);
      const incoming = Array.isArray(data.entries) ? data.entries : [];
      state.auditUsingFallback = false;
      if (append) {
        const seen = new Set(
          state.auditEntries.filter((e) => e.id).map((e) => e.id)
        );
        for (const item of incoming) {
          if (!item.id || !seen.has(item.id)) {
            state.auditEntries.push(item);
            if (item.id) {
              seen.add(item.id);
            }
          }
        }
      } else {
        state.auditEntries = incoming;
      }
      state.auditTotal =
        typeof data.total === "number" ? data.total : state.auditEntries.length;
      state.auditLogPath = data.audit_log_path || "";
      state.auditLoaded = true;
      renderAuditTable();
    } catch (_) {
      applyLocalActivityFallback();
    }
  }

  function renderConfig(cfg) {
    if (!cfg) {
      return;
    }
    state.config = cfg;

    el.localRootInput.value = cfg.local_root || "";
    renderCredentialsStatus();

    if (!state.foldersLoaded && state.foldersAccountId) {
      el.syncAllToggle.checked = Boolean(cfg.sync_all_my_drive);
      el.syncRootFilesToggle.checked = Boolean(cfg.sync_root_files);
      updateSyncAllUI();
    }

    el.prefWorkspaceMode.value = cfg.workspace_mode || "bidirectional";
    el.prefExportFormat.value = cfg.export_format || "odf";
    el.prefPollInterval.value = String(cfg.poll_interval_sec || 60);
    el.prefFullScan.value = String(cfg.full_scan_interval_min || 30);
    el.prefIgnorePatterns.value = Array.isArray(cfg.ignore_patterns)
      ? cfg.ignore_patterns.join("\n")
      : "";
    el.prefDesktopNotify.checked = Boolean(cfg.desktop_notify);

    updatePdfNote();
  }

  function updatePdfNote() {
    const showNote =
      el.prefExportFormat.value === "pdf" &&
      el.prefWorkspaceMode.value === "bidirectional";
    el.pdfBidirectionalNote.classList.toggle("hidden", !showNote);
  }

  function hasSelectedDescendant(currentPath, isSharedSection) {
    if (!currentPath) {
      return false;
    }
    const prefix = `${currentPath}/`;
    for (const item of state.selectedFolders.values()) {
      if (Boolean(item.is_shared) !== Boolean(isSharedSection)) {
        continue;
      }
      const subdir = item.local_subdir || item.name || "";
      if (subdir.startsWith(prefix)) {
        return true;
      }
    }
    return false;
  }

  function setInheritedBadge(label, show) {
    if (!label) {
      return;
    }
    let badge = label.querySelector(".tree-inherited-badge");
    if (show) {
      if (!badge) {
        badge = document.createElement("span");
        badge.className = "tree-inherited-badge";
        badge.textContent = "Incluída pela pasta pai";
        label.appendChild(badge);
      }
    } else if (badge) {
      badge.remove();
    }
  }

  function syncRecursiveButton(recBtn, directSelected, selfRecursive, inherited) {
    if (!recBtn) {
      return;
    }
    if (inherited) {
      recBtn.classList.add("hidden");
      return;
    }
    recBtn.classList.remove("hidden");
    recBtn.classList.toggle("is-recursive", selfRecursive);
    recBtn.textContent = selfRecursive ? "Com subpastas" : "+ Subpastas";
    recBtn.setAttribute("aria-pressed", selfRecursive ? "true" : "false");
    if (selfRecursive) {
      recBtn.title =
        "Sincroniza esta pasta e todas as subpastas (clique para sincronizar apenas esta pasta)";
    } else if (directSelected) {
      recBtn.title =
        "Sincroniza apenas os arquivos diretos desta pasta (clique para incluir subpastas)";
    } else {
      recBtn.title = "Marcar esta pasta e incluir todas as subpastas";
    }
  }

  function syncTreeBranchUI(container, isSharedSection, ancestorRecursive = false) {
    const ul = container.querySelector(":scope > ul.tree-list");
    if (!ul) {
      return;
    }
    const syncAllActive = !isSharedSection && el.syncAllToggle.checked;

    for (const li of ul.children) {
      if (li.tagName !== "LI") {
        continue;
      }
      const row = li.querySelector(":scope > .tree-row");
      const label = row && row.querySelector(".tree-label");
      const cb = label && label.querySelector('input[type="checkbox"]');
      const recBtn = row && row.querySelector(".tree-recursive-btn");
      if (!cb) {
        continue;
      }

      const driveId = li.dataset.driveId || "";
      const currentPath = li.dataset.path || "";
      const inherited = ancestorRecursive || syncAllActive;
      const selectedItem = state.selectedFolders.get(driveId);
      const directSelected = Boolean(selectedItem);
      const selfRecursive = directSelected && Boolean(selectedItem.recursive);

      if (inherited) {
        cb.checked = true;
        cb.disabled = true;
        cb.indeterminate = false;
        setInheritedBadge(label, true);
        syncRecursiveButton(recBtn, directSelected, selfRecursive, true);
      } else {
        cb.disabled = false;
        setInheritedBadge(label, false);
        cb.checked = directSelected;
        cb.indeterminate =
          !directSelected && hasSelectedDescendant(currentPath, isSharedSection);
        syncRecursiveButton(recBtn, directSelected, selfRecursive, false);
      }

      const childrenWrap = li.querySelector(":scope > .tree-children-wrap");
      if (childrenWrap) {
        syncTreeBranchUI(
          childrenWrap,
          isSharedSection,
          inherited || selfRecursive
        );
      }
    }
  }

  function hasPendingSelectionChanges() {
    if (!state.foldersLoaded) {
      return false;
    }
    if (Boolean(el.syncAllToggle.checked) !== Boolean(state.savedSyncAllMyDrive)) {
      return true;
    }
    if (
      Boolean(el.syncRootFilesToggle.checked) !==
      Boolean(state.savedSyncRootFiles)
    ) {
      return true;
    }
    if (state.selectedFolders.size !== state.savedSelected.size) {
      return true;
    }
    for (const [id, curr] of state.selectedFolders.entries()) {
      const prev = state.savedSelected.get(id);
      if (!prev) {
        return true;
      }
      if (Boolean(curr.recursive) !== Boolean(prev.recursive)) {
        return true;
      }
    }
    return false;
  }

  function updateSelectionSummary() {
    if (!el.selectionSummaryText || !el.selectionDirtyBadge) {
      return;
    }
    if (!state.foldersAccountId) {
      const accounts = getAccountsList(state.status);
      el.selectionSummaryText.textContent =
        accounts.length > 0
          ? "Selecione uma conta no topo para configurar as pastas"
          : "Conecte uma conta Google para configurar as pastas";
      el.selectionSummary.classList.remove("has-changes");
      el.selectionDirtyBadge.classList.add("hidden");
      return;
    }
    const syncAll = el.syncAllToggle.checked;
    const syncRootFiles = el.syncRootFilesToggle.checked;

    let sharedCount = 0;
    let sharedRecursiveCount = 0;
    let recursiveCount = 0;
    for (const item of state.selectedFolders.values()) {
      if (item.recursive) {
        recursiveCount += 1;
      }
      if (item.is_shared) {
        sharedCount += 1;
        if (item.recursive) {
          sharedRecursiveCount += 1;
        }
      }
    }
    const totalCount = state.selectedFolders.size;

    if (syncAll) {
      if (sharedCount > 0) {
        let suffix =
          sharedCount === 1
            ? "1 pasta compartilhada"
            : `${sharedCount} pastas compartilhadas`;
        if (sharedRecursiveCount > 0) {
          suffix += ` (${sharedRecursiveCount} com subpastas)`;
        }
        el.selectionSummaryText.textContent = `Todo o Meu Drive (raiz e subpastas) + ${suffix}`;
      } else {
        el.selectionSummaryText.textContent =
          "Todo o Meu Drive selecionado (raiz e todas as subpastas)";
      }
    } else {
      const parts = [];
      if (syncRootFiles) {
        parts.push("Arquivos na raiz do Meu Drive");
      }
      if (totalCount > 0) {
        let folderPart =
          totalCount === 1
            ? "1 pasta selecionada"
            : `${totalCount} pastas selecionadas`;
        if (recursiveCount > 0) {
          folderPart += ` (${recursiveCount} com subpastas)`;
        }
        parts.push(folderPart);
      }
      el.selectionSummaryText.textContent = parts.length
        ? parts.join(" + ")
        : "Nenhuma pasta ou arquivo da raiz selecionado";
    }

    const dirty = hasPendingSelectionChanges();
    el.selectionSummary.classList.toggle("has-changes", dirty);
    el.selectionDirtyBadge.classList.toggle("hidden", !dirty);
  }

  function updateSyncAllUI() {
    const allEnabled = el.syncAllToggle.checked;
    const hasAccount = Boolean(state.foldersAccountId);
    el.syncRootFilesToggle.disabled = allEnabled || !hasAccount;
    el.syncAllNote.classList.toggle("hidden", !allEnabled);
    el.myDriveTree.classList.toggle("is-disabled", allEnabled);
    syncTreeBranchUI(el.myDriveTree, false, false);
    updateSelectionSummary();
  }

  async function saveConfigPatch(patch, successMsg) {
    const base = state.config || (await apiRequest("/api/v1/config"));
    const next = { ...base, ...patch };
    const updated = await apiRequest("/api/v1/config", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(next),
    });
    renderConfig(updated);
    if (successMsg) {
      showToast(successMsg, "success");
    }
    return updated;
  }

  // Local folder picker modal
  async function openLocalPicker() {
    const startPath = el.localRootInput.value.trim();
    await loadPickerDir(startPath);
    if (typeof el.pickerDialog.showModal === "function") {
      el.pickerDialog.showModal();
    } else {
      el.pickerDialog.setAttribute("open", "open");
    }
  }

  function closeLocalPicker() {
    if (typeof el.pickerDialog.close === "function") {
      el.pickerDialog.close();
    } else {
      el.pickerDialog.removeAttribute("open");
    }
  }

  async function loadPickerDir(dirPath) {
    try {
      const qs = dirPath ? `?path=${encodeURIComponent(dirPath)}` : "";
      const data = await apiRequest(`/api/local-dirs${qs}`);
      state.pickerCurrent = data.current || "";
      state.pickerParent = data.parent || "";
      el.pickerCurrentPath.textContent = state.pickerCurrent || "/";
      el.btnPickerUp.disabled = !state.pickerParent;

      el.pickerList.replaceChildren();
      if (!data.dirs || !data.dirs.length) {
        const empty = document.createElement("div");
        empty.className = "picker-empty";
        empty.textContent = "Nenhuma subpasta visível neste diretório.";
        el.pickerList.appendChild(empty);
        return;
      }

      for (const dir of data.dirs) {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "picker-item";
        btn.textContent = `${dir.name}/`;
        btn.addEventListener("click", () => loadPickerDir(dir.path));
        el.pickerList.appendChild(btn);
      }
    } catch (err) {
      showToast(`Não foi possível listar a pasta: ${err.message}`, "error");
    }
  }

  function setFoldersControlsEnabled(enabled) {
    el.syncAllToggle.disabled = !enabled;
    el.syncRootFilesToggle.disabled = !enabled || el.syncAllToggle.checked;
    el.btnReloadFolders.disabled = !enabled;
    el.btnApplyFolders.disabled = !enabled;
  }

  function renderTreeMessage(container, text) {
    container.replaceChildren();
    const msg = document.createElement("p");
    msg.className = "muted";
    msg.textContent = text;
    container.appendChild(msg);
  }

  function resetFoldersUnselectedState(subtitle, message, showRequiredNote) {
    state.foldersAccountId = "";
    state.foldersLoaded = false;
    state.savedSyncAllMyDrive = false;
    state.savedSyncRootFiles = false;
    state.savedSelected.clear();
    state.selectedFolders.clear();
    el.syncAllToggle.checked = false;
    el.syncRootFilesToggle.checked = false;
    el.syncAllNote.classList.add("hidden");
    el.myDriveTree.classList.remove("is-disabled");
    el.foldersAccountRequiredNote.classList.toggle("hidden", !showRequiredNote);
    el.foldersAccountSubtitle.textContent = subtitle;
    renderTreeMessage(el.myDriveTree, message);
    renderTreeMessage(el.sharedTree, message);
    setFoldersControlsEnabled(false);
    updateSelectionSummary();
  }

  // Selective sync folder trees
  async function loadFoldersView() {
    const accounts = getAccountsList(state.status);
    if (!accounts.length) {
      resetFoldersUnselectedState(
        "Conecte uma conta Google na aba Contas e Pasta Local para configurar pastas.",
        "Nenhuma conta Google conectada.",
        false
      );
      return;
    }

    let targetAccount = findSelectedAccount(state.status);
    if (!targetAccount) {
      if (accounts.length === 1) {
        targetAccount = accounts[0];
        state.selectedAccountId = targetAccount.id;
        el.accountSelector.value = targetAccount.id;
        renderStatus(state.status);
      } else {
        resetFoldersUnselectedState(
          "Selecione uma conta no seletor do topo para configurar as pastas sincronizadas.",
          "Selecione uma conta no topo para carregar as pastas.",
          true
        );
        return;
      }
    }

    const targetAccountId = targetAccount.id;
    state.foldersAccountId = targetAccountId;
    state.foldersLoaded = false;
    state.savedSelected.clear();
    state.selectedFolders.clear();
    el.syncAllToggle.checked = false;
    el.syncRootFilesToggle.checked = false;
    el.syncAllNote.classList.add("hidden");
    el.myDriveTree.classList.remove("is-disabled");
    el.foldersAccountRequiredNote.classList.add("hidden");
    setFoldersControlsEnabled(false);
    el.btnReloadFolders.disabled = false;
    el.foldersAccountSubtitle.textContent = `Configurando pastas da conta: ${targetAccount.email || targetAccountId}`;
    renderTreeMessage(el.myDriveTree, "Carregando pastas do Meu Drive…");
    renderTreeMessage(el.sharedTree, "Carregando pastas compartilhadas…");
    updateSelectionSummary();

    const useAccountParam = !targetAccount._legacyFallback;
    const acctParam = useAccountParam
      ? `account=${encodeURIComponent(targetAccountId)}`
      : "";

    try {
      const selectedURL = acctParam
        ? `/api/v1/folders/selected?${acctParam}`
        : "/api/v1/folders/selected";
      const myDriveURL = acctParam
        ? `/api/v1/folders/remote?${acctParam}&shared=false`
        : "/api/v1/folders/remote?shared=false";
      const sharedURL = acctParam
        ? `/api/v1/folders/remote?${acctParam}&shared=true`
        : "/api/v1/folders/remote?shared=true";

      const [selectedList, myDriveRoots, sharedRoots] = await Promise.all([
        apiRequest(selectedURL),
        apiRequest(myDriveURL),
        apiRequest(sharedURL),
      ]);
      if (state.foldersAccountId !== targetAccountId) {
        return;
      }

      const settings = getAccountSyncSettings(targetAccountId);
      state.savedSyncAllMyDrive = Boolean(settings.sync_all_my_drive);
      state.savedSyncRootFiles = Boolean(settings.sync_root_files);
      el.syncAllToggle.checked = state.savedSyncAllMyDrive;
      el.syncRootFilesToggle.checked = state.savedSyncRootFiles;

      state.savedSelected.clear();
      state.selectedFolders.clear();
      for (const item of selectedList || []) {
        const normalized = { ...item, recursive: Boolean(item.recursive) };
        state.savedSelected.set(item.drive_id, { ...normalized });
        state.selectedFolders.set(item.drive_id, { ...normalized });
      }

      renderFolderBranch(
        el.myDriveTree,
        myDriveRoots || [],
        false,
        false,
        "",
        false
      );
      renderFolderBranch(
        el.sharedTree,
        sharedRoots || [],
        true,
        false,
        "",
        false
      );
      state.foldersLoaded = true;
      setFoldersControlsEnabled(true);
      updateSyncAllUI();
      updateSelectionSummary();
    } catch (err) {
      if (state.foldersAccountId !== targetAccountId) {
        return;
      }
      const msg = `Erro ao carregar pastas remotas: ${err.message}`;
      renderTreeMessage(el.myDriveTree, msg);
      renderTreeMessage(el.sharedTree, msg);
      showToast(msg, "error");
    }
  }

  function buildSelectedFolderEntry(folder, isSharedSection, currentPath, recursive) {
    return {
      drive_id: folder.drive_id,
      name: folder.name,
      parent_id: folder.parent_id || "",
      is_shared: Boolean(folder.is_shared || isSharedSection),
      shortcut_id: folder.shortcut_id || "",
      local_subdir: currentPath,
      recursive: Boolean(recursive),
    };
  }

  function renderFolderBranch(
    container,
    folders,
    isSharedSection,
    isNested,
    parentPath = "",
    ancestorRecursive = false
  ) {
    container.replaceChildren();
    if (!folders.length) {
      const empty = document.createElement("p");
      empty.className = "muted";
      empty.textContent = isNested
        ? "Sem subpastas."
        : isSharedSection
        ? "Nenhuma pasta compartilhada encontrada."
        : "Nenhuma pasta encontrada na raiz do Meu Drive.";
      container.appendChild(empty);
      return;
    }

    const ul = document.createElement("ul");
    ul.className = isNested ? "tree-list tree-children" : "tree-list";

    const syncAllActive = !isSharedSection && el.syncAllToggle.checked;

    for (const folder of folders) {
      const currentPath = parentPath ? `${parentPath}/${folder.name}` : folder.name;
      const inherited = ancestorRecursive || syncAllActive;

      const li = document.createElement("li");
      li.dataset.driveId = folder.drive_id;
      li.dataset.path = currentPath;

      const row = document.createElement("div");
      row.className = "tree-row";

      const label = document.createElement("label");
      label.className = "tree-label";

      const cb = document.createElement("input");
      cb.type = "checkbox";
      cb.className = "checkbox-input";

      const selectedItem = state.selectedFolders.get(folder.drive_id);
      const directSelected = Boolean(selectedItem);
      const selfRecursive = directSelected && Boolean(selectedItem.recursive);

      if (inherited) {
        cb.checked = true;
        cb.disabled = true;
        cb.indeterminate = false;
      } else {
        cb.checked = directSelected;
        cb.disabled = false;
        cb.indeterminate =
          !directSelected && hasSelectedDescendant(currentPath, isSharedSection);
      }

      let childrenWrap = null;
      if (folder.has_kids) {
        const toggleBtn = document.createElement("button");
        toggleBtn.type = "button";
        toggleBtn.className = "tree-toggle";
        toggleBtn.textContent = "▸";
        toggleBtn.setAttribute("aria-expanded", "false");
        toggleBtn.setAttribute("aria-label", `Expandir ${folder.name}`);

        childrenWrap = document.createElement("div");
        childrenWrap.className = "tree-children-wrap hidden";
        let loaded = false;

        toggleBtn.addEventListener("click", async () => {
          const expanded = toggleBtn.getAttribute("aria-expanded") === "true";
          if (expanded) {
            toggleBtn.setAttribute("aria-expanded", "false");
            toggleBtn.textContent = "▸";
            childrenWrap.classList.add("hidden");
            return;
          }

          toggleBtn.setAttribute("aria-expanded", "true");
          toggleBtn.textContent = "▾";
          childrenWrap.classList.remove("hidden");

          if (!loaded) {
            childrenWrap.textContent = "Carregando…";
            try {
              const qs = new URLSearchParams({
                parent_id: folder.drive_id,
                shared: isSharedSection ? "true" : "false",
              });
              const activeAcct = findSelectedAccount(state.status);
              if (
                state.foldersAccountId &&
                (!activeAcct || !activeAcct._legacyFallback)
              ) {
                qs.set("account", state.foldersAccountId);
              }
              const kids = await apiRequest(`/api/v1/folders/remote?${qs.toString()}`);
              const currentSel = state.selectedFolders.get(folder.drive_id);
              const childAncestorRecursive =
                ancestorRecursive ||
                Boolean(currentSel && currentSel.recursive) ||
                (!isSharedSection && el.syncAllToggle.checked);
              renderFolderBranch(
                childrenWrap,
                kids || [],
                isSharedSection,
                true,
                currentPath,
                childAncestorRecursive
              );
              syncTreeBranchUI(
                isSharedSection ? el.sharedTree : el.myDriveTree,
                isSharedSection,
                false
              );
              loaded = true;
            } catch (err) {
              childrenWrap.textContent = `Falha ao carregar: ${err.message}`;
            }
          }
        });

        row.appendChild(toggleBtn);
      } else {
        const spacer = document.createElement("span");
        spacer.className = "tree-spacer";
        row.appendChild(spacer);
      }

      cb.addEventListener("change", () => {
        if (cb.checked) {
          state.selectedFolders.set(
            folder.drive_id,
            buildSelectedFolderEntry(folder, isSharedSection, currentPath, false)
          );
        } else {
          state.selectedFolders.delete(folder.drive_id);
        }
        syncTreeBranchUI(
          isSharedSection ? el.sharedTree : el.myDriveTree,
          isSharedSection,
          false
        );
        updateSelectionSummary();
      });

      const nameSpan = document.createElement("span");
      nameSpan.textContent = folder.name;

      label.append(cb, nameSpan);
      if (inherited) {
        setInheritedBadge(label, true);
      }

      const recBtn = document.createElement("button");
      recBtn.type = "button";
      recBtn.className = "tree-recursive-btn";
      syncRecursiveButton(recBtn, directSelected, selfRecursive, inherited);
      recBtn.addEventListener("click", (event) => {
        event.stopPropagation();
        const curr = state.selectedFolders.get(folder.drive_id);
        if (!curr) {
          state.selectedFolders.set(
            folder.drive_id,
            buildSelectedFolderEntry(folder, isSharedSection, currentPath, true)
          );
        } else {
          curr.recursive = !curr.recursive;
        }
        syncTreeBranchUI(
          isSharedSection ? el.sharedTree : el.myDriveTree,
          isSharedSection,
          false
        );
        updateSelectionSummary();
      });

      row.append(label, recBtn);
      li.appendChild(row);
      if (childrenWrap) {
        li.appendChild(childrenWrap);
      }
      ul.appendChild(li);
    }

    container.appendChild(ul);
  }

  function isCoveredByAncestorSelection(folder) {
    const subdir = folder.local_subdir || folder.name || "";
    if (!subdir) {
      return false;
    }
    const isShared = Boolean(folder.is_shared);
    for (const sel of state.selectedFolders.values()) {
      if (!sel.recursive) {
        continue;
      }
      if (Boolean(sel.is_shared) !== isShared) {
        continue;
      }
      const selPath = sel.local_subdir || sel.name || "";
      if (selPath && subdir.startsWith(`${selPath}/`)) {
        return true;
      }
    }
    return false;
  }

  function findUncheckedFolders() {
    const syncAll = el.syncAllToggle.checked;
    const removed = [];
    for (const [id, folder] of state.savedSelected.entries()) {
      if (syncAll && !folder.is_shared) {
        continue;
      }
      if (!state.selectedFolders.has(id) && !isCoveredByAncestorSelection(folder)) {
        removed.push(folder);
      }
    }
    return removed;
  }

  async function commitFolderSelection(trashUnselected) {
    try {
      const syncAll = el.syncAllToggle.checked;
      const syncRootFiles = el.syncRootFilesToggle.checked;
      const accountId = state.foldersAccountId;
      const activeAcct = findSelectedAccount(state.status);
      const useAccountRoute = Boolean(
        accountId && (!activeAcct || !activeAcct._legacyFallback)
      );

      if (useAccountRoute) {
        try {
          const updatedAcct = await apiRequest(
            `/api/v1/accounts/${encodeURIComponent(accountId)}/sync-settings`,
            {
              method: "PUT",
              headers: { "Content-Type": "application/json" },
              body: JSON.stringify({
                sync_all_my_drive: syncAll,
                sync_root_files: syncRootFiles,
              }),
            }
          );
          if (state.status && Array.isArray(state.status.accounts)) {
            const idx = state.status.accounts.findIndex((a) => a.id === accountId);
            if (idx >= 0 && updatedAcct && updatedAcct.id) {
              state.status.accounts[idx] = updatedAcct;
            }
          }
          if (state.config && Array.isArray(state.config.accounts)) {
            const cfgIdx = state.config.accounts.findIndex((a) => a.id === accountId);
            if (cfgIdx >= 0) {
              state.config.accounts[cfgIdx].sync_all_my_drive = syncAll;
              state.config.accounts[cfgIdx].sync_root_files = syncRootFiles;
            }
          }
        } catch (err) {
          if (err.status === 404 || err.status === 501) {
            await saveConfigPatch(
              {
                sync_all_my_drive: syncAll,
                sync_root_files: syncRootFiles,
              },
              null
            );
          } else {
            throw err;
          }
        }
      } else {
        await saveConfigPatch(
          {
            sync_all_my_drive: syncAll,
            sync_root_files: syncRootFiles,
          },
          null
        );
      }

      const folders = Array.from(state.selectedFolders.values()).map((item) => ({
        ...item,
        recursive: Boolean(item.recursive),
      }));

      const selectedURL = useAccountRoute
        ? `/api/v1/folders/selected?account=${encodeURIComponent(accountId)}`
        : "/api/v1/folders/selected";

      await apiRequest(selectedURL, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          folders,
          trash_unselected: Boolean(trashUnselected),
        }),
      });

      state.savedSyncAllMyDrive = syncAll;
      state.savedSyncRootFiles = syncRootFiles;
      state.savedSelected.clear();
      for (const f of folders) {
        state.savedSelected.set(f.drive_id, { ...f });
      }
      updateSelectionSummary();
      showToast("Seleção de pastas aplicada com sucesso.", "success");
    } catch (err) {
      showToast(`Erro ao aplicar seleção: ${err.message}`, "error");
    }
  }

  function openUnselectDialog(removedFolders) {
    el.unselectFolderList.replaceChildren();
    for (const folder of removedFolders) {
      const li = document.createElement("li");
      li.textContent = folder.local_subdir || folder.name || folder.drive_id;
      el.unselectFolderList.appendChild(li);
    }
    if (typeof el.unselectDialog.showModal === "function") {
      el.unselectDialog.showModal();
    } else {
      el.unselectDialog.setAttribute("open", "open");
    }
  }

  function closeUnselectDialog() {
    if (typeof el.unselectDialog.close === "function") {
      el.unselectDialog.close();
    } else {
      el.unselectDialog.removeAttribute("open");
    }
  }

  // Live SSE connection
  function connectEvents() {
    if (state.eventSource) {
      state.eventSource.close();
    }
    const es = new EventSource("/api/v1/events");
    state.eventSource = es;

    es.onopen = () => {
      el.sseIndicator.textContent = "Ao vivo";
      el.sseIndicator.className = "sse-pill sse-connected";
    };

    es.onerror = () => {
      el.sseIndicator.textContent = "Reconectando…";
      el.sseIndicator.className = "sse-pill sse-disconnected";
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

  function bindEvents() {
    for (const btn of el.tabButtons) {
      btn.addEventListener("click", () => switchTab(btn.dataset.tab));
    }

    for (const btn of el.folderSubtabButtons) {
      btn.addEventListener("click", () => switchFolderTab(btn.dataset.folderTab));
    }

    el.accountSelector.addEventListener("change", () => {
      state.selectedAccountId = el.accountSelector.value;
      if (state.status) {
        renderStatus(state.status);
      }
      state.auditLoaded = false;
      if (state.activeTab === "activity") {
        loadAuditActivity(false);
      }
      state.foldersLoaded = false;
      if (state.activeTab === "folders") {
        loadFoldersView();
      }
    });

    el.btnSyncNow.addEventListener("click", () => {
      const activeAccount = findSelectedAccount(state.status);
      syncTargetAccount(activeAccount);
    });

    el.btnPauseResume.addEventListener("click", () => {
      const activeAccount = findSelectedAccount(state.status);
      togglePauseTargetAccount(activeAccount);
    });

    el.btnOpenFolder.addEventListener("click", async () => {
      try {
        await apiRequest("/api/local-dirs/open", { method: "POST" });
      } catch (err) {
        showToast(`Não foi possível abrir a pasta local: ${err.message}`, "error");
      }
    });

    el.btnViewFullActivity.addEventListener("click", () => {
      switchTab("activity");
    });

    el.activityFilterAction.addEventListener("change", () => {
      state.auditFilterAction = el.activityFilterAction.value;
      loadAuditActivity(false);
    });

    el.activityFilterQuery.addEventListener("input", () => {
      if (state.auditSearchTimer) {
        clearTimeout(state.auditSearchTimer);
      }
      state.auditSearchTimer = setTimeout(() => {
        state.auditFilterQuery = el.activityFilterQuery.value.trim();
        loadAuditActivity(false);
      }, 250);
    });

    el.btnRefreshActivity.addEventListener("click", () => {
      loadAuditActivity(false);
    });

    el.btnActivityMore.addEventListener("click", () => {
      loadAuditActivity(true);
    });

    el.btnUploadCreds.addEventListener("click", async () => {
      const file = el.credentialsFile.files && el.credentialsFile.files[0];
      if (!file) {
        showToast("Selecione um arquivo credentials.json antes de importar.", "error");
        return;
      }
      try {
        const content = await file.text();
        await apiRequest("/api/v1/auth/credentials", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: content,
        });
        const [cfg, status] = await Promise.all([
          apiRequest("/api/v1/config"),
          apiRequest("/api/v1/status"),
        ]);
        renderStatus(status);
        renderConfig(cfg);
        el.credentialsFile.value = "";
        showToast("Credenciais importadas com sucesso.", "success");
      } catch (err) {
        showToast(`Erro ao importar credenciais: ${err.message}`, "error");
      }
    });

    el.btnAuthStart.addEventListener("click", async () => {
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
          el.authExternalLink.href = data.auth_url;
          el.authLinkBox.classList.remove("hidden");
          window.open(data.auth_url, "_blank", "noopener,noreferrer");
          showToast("Conclua o login na aba do Google aberta no navegador.", "info");
        }
      } catch (err) {
        showToast(`Erro ao iniciar login: ${err.message}`, "error");
      }
    });

    el.btnBrowseLocal.addEventListener("click", openLocalPicker);
    el.btnPickerClose.addEventListener("click", closeLocalPicker);
    el.btnPickerCancel.addEventListener("click", closeLocalPicker);
    el.btnPickerUp.addEventListener("click", () => {
      if (state.pickerParent) {
        loadPickerDir(state.pickerParent);
      }
    });
    el.btnPickerSelect.addEventListener("click", async () => {
      if (!state.pickerCurrent) {
        return;
      }
      el.localRootInput.value = state.pickerCurrent;
      closeLocalPicker();
      try {
        await saveConfigPatch(
          { local_root: state.pickerCurrent },
          "Pasta local atualizada com sucesso."
        );
      } catch (err) {
        showToast(`Erro ao salvar pasta local: ${err.message}`, "error");
      }
    });

    el.btnSaveLocalRoot.addEventListener("click", async () => {
      const localRoot = el.localRootInput.value.trim();
      if (!localRoot) {
        showToast("Informe o caminho da pasta local.", "error");
        return;
      }
      try {
        await saveConfigPatch(
          { local_root: localRoot },
          "Pasta local atualizada com sucesso."
        );
      } catch (err) {
        showToast(`Erro ao salvar pasta local: ${err.message}`, "error");
      }
    });

    el.autostartToggle.addEventListener("change", async () => {
      const enabled = el.autostartToggle.checked;
      try {
        await apiRequest("/api/v1/autostart", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ enabled }),
        });
        showToast(
          enabled
            ? "Inicialização automática ativada."
            : "Inicialização automática desativada.",
          "success"
        );
      } catch (err) {
        el.autostartToggle.checked = !enabled;
        showToast(`Erro ao configurar inicialização automática: ${err.message}`, "error");
      }
    });

    el.syncRootFilesToggle.addEventListener("change", updateSelectionSummary);
    el.syncAllToggle.addEventListener("change", updateSyncAllUI);
    el.btnReloadFolders.addEventListener("click", loadFoldersView);

    el.btnApplyFolders.addEventListener("click", () => {
      const removed = findUncheckedFolders();
      if (removed.length > 0) {
        openUnselectDialog(removed);
        return;
      }
      commitFolderSelection(false);
    });

    el.btnKeepLocal.addEventListener("click", async () => {
      closeUnselectDialog();
      await commitFolderSelection(false);
    });

    el.btnTrashLocal.addEventListener("click", async () => {
      closeUnselectDialog();
      await commitFolderSelection(true);
    });

    el.btnUnselectCancel.addEventListener("click", closeUnselectDialog);

    el.prefWorkspaceMode.addEventListener("change", updatePdfNote);
    el.prefExportFormat.addEventListener("change", updatePdfNote);

    el.prefsForm.addEventListener("submit", async (event) => {
      event.preventDefault();
      const pollSec = Number.parseInt(el.prefPollInterval.value, 10);
      const fullScanMin = Number.parseInt(el.prefFullScan.value, 10);
      if (!Number.isFinite(pollSec) || pollSec < 10) {
        showToast("O intervalo de verificação deve ser de pelo menos 10 segundos.", "error");
        return;
      }
      if (!Number.isFinite(fullScanMin) || fullScanMin < 5) {
        showToast("O intervalo de varredura completa deve ser de pelo menos 5 minutos.", "error");
        return;
      }

      const ignorePatterns = el.prefIgnorePatterns.value
        .split(/\r?\n/)
        .map((line) => line.trim())
        .filter((line) => line.length > 0);

      try {
        await saveConfigPatch(
          {
            workspace_mode: el.prefWorkspaceMode.value,
            export_format: el.prefExportFormat.value,
            poll_interval_sec: pollSec,
            full_scan_interval_min: fullScanMin,
            ignore_patterns: ignorePatterns,
            desktop_notify: el.prefDesktopNotify.checked,
          },
          "Preferências salvas com sucesso."
        );
      } catch (err) {
        showToast(`Erro ao salvar preferências: ${err.message}`, "error");
      }
    });
  }

  async function init() {
    bindEvents();
    try {
      const [status, cfg] = await Promise.all([
        apiRequest("/api/v1/status"),
        apiRequest("/api/v1/config"),
      ]);
      renderStatus(status);
      renderConfig(cfg);
    } catch (err) {
      showToast(`Erro ao carregar dados iniciais: ${err.message}`, "error");
    }
    connectEvents();
  }

  init();
})();
