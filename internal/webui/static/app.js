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
      summary: "Conecte sua conta Google na aba Conta e Pasta Local.",
    },
  };

  const ACTION_LABELS = {
    upload: "Envio",
    download: "Download",
    export: "Exportação",
    trash_local: "Lixeira Local",
    trash_remote: "Lixeira Drive",
    conflict: "Conflito",
    warning: "Aviso",
    error: "Erro",
  };

  const MAX_ACTIVITY_ROWS = 100;

  const state = {
    status: null,
    config: null,
    activities: [],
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
    headerBadge: document.getElementById("header-badge"),
    sseIndicator: document.getElementById("sse-indicator"),
    toast: document.getElementById("toast"),

    tabButtons: Array.from(document.querySelectorAll(".tab-btn")),
    tabPanels: {
      status: document.getElementById("panel-status"),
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
    activityBody: document.getElementById("activity-body"),

    // Account tab
    accountEmail: document.getElementById("account-email"),
    credentialsFile: document.getElementById("credentials-file"),
    btnUploadCreds: document.getElementById("btn-upload-creds"),
    credentialsPathHint: document.getElementById("credentials-path-hint"),
    btnAuthStart: document.getElementById("btn-auth-start"),
    btnAuthLogout: document.getElementById("btn-auth-logout"),
    authLinkBox: document.getElementById("auth-link-box"),
    authExternalLink: document.getElementById("auth-external-link"),
    localRootInput: document.getElementById("local-root-input"),
    btnBrowseLocal: document.getElementById("btn-browse-local"),
    btnSaveLocalRoot: document.getElementById("btn-save-local-root"),
    autostartToggle: document.getElementById("autostart-toggle"),

    // Folders tab
    btnReloadFolders: document.getElementById("btn-reload-folders"),
    btnApplyFolders: document.getElementById("btn-apply-folders"),
    syncAllToggle: document.getElementById("sync-all-toggle"),
    syncAllNote: document.getElementById("sync-all-note"),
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
      throw new Error(msg);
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

  function switchTab(tabName) {
    for (const btn of el.tabButtons) {
      const isActive = btn.dataset.tab === tabName;
      btn.classList.toggle("active", isActive);
      btn.setAttribute("aria-selected", isActive ? "true" : "false");
    }

    for (const [name, panel] of Object.entries(el.tabPanels)) {
      panel.classList.toggle("hidden", name !== tabName);
    }

    if (tabName === "folders" && !state.foldersLoaded) {
      loadFoldersView();
    }
  }

  function renderStatus(snapshot) {
    if (!snapshot) {
      return;
    }
    state.status = snapshot;
    const meta = STATE_META[snapshot.state] || STATE_META.unauthenticated;

    el.headerBadge.textContent = meta.label;
    el.headerBadge.className = `badge ${meta.badgeClass}`;
    el.statusBadge.textContent = meta.label;
    el.statusBadge.className = `badge ${meta.badgeClass}`;
    el.statusSummary.textContent = meta.summary;

    const emailText = snapshot.account_email || "Nenhuma conta conectada";
    el.headerAccount.textContent = emailText;
    el.accountEmail.textContent = emailText;

    el.statusLastSync.textContent = formatDateTime(snapshot.last_sync_at);
    el.statusPending.textContent = String(snapshot.pending_count ?? 0);
    el.statusLocalRoot.textContent = snapshot.local_root || "—";

    if (snapshot.last_error) {
      el.statusError.textContent = snapshot.last_error;
      el.statusError.classList.remove("hidden");
    } else {
      el.statusError.textContent = "";
      el.statusError.classList.add("hidden");
    }

    const done = Number(snapshot.progress_done || 0);
    const total = Number(snapshot.progress_total || 0);
    if (total > 0) {
      el.syncProgress.max = total;
      el.syncProgress.value = Math.min(done, total);
      el.statusProgressText.textContent = `${done} / ${total}`;
    } else {
      el.syncProgress.max = 100;
      el.syncProgress.value = snapshot.state === "idle" ? 100 : 0;
      el.statusProgressText.textContent = "0 / 0";
    }

    el.statusCurrentFile.textContent =
      snapshot.current_file || "Nenhuma transferência em andamento";

    const isPaused = snapshot.state === "paused";
    el.btnPauseResume.textContent = isPaused ? "Retomar" : "Pausar";
    el.btnPauseResume.dataset.mode = isPaused ? "resume" : "pause";

    el.autostartToggle.checked = Boolean(snapshot.autostart_on);

    if (Array.isArray(snapshot.recent_activity)) {
      state.activities = snapshot.recent_activity.slice(0, MAX_ACTIVITY_ROWS);
      renderActivityTable();
    }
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
  }

  function renderActivityTable() {
    el.activityBody.replaceChildren();
    if (!state.activities.length) {
      const tr = document.createElement("tr");
      const td = document.createElement("td");
      td.colSpan = 4;
      td.className = "empty-cell";
      td.textContent = "Nenhuma atividade registrada até o momento.";
      tr.appendChild(td);
      el.activityBody.appendChild(tr);
      return;
    }

    for (const item of state.activities) {
      const tr = document.createElement("tr");

      const tdTime = document.createElement("td");
      tdTime.className = "mono";
      tdTime.textContent = formatTime(item.timestamp);

      const tdAction = document.createElement("td");
      const tag = document.createElement("span");
      const safeAction = (item.action || "info").replace(/[^a-z0-9_]/gi, "");
      tag.className = `action-tag action-${safeAction}`;
      tag.textContent = ACTION_LABELS[item.action] || item.action || "Evento";
      tdAction.appendChild(tag);

      const tdPath = document.createElement("td");
      tdPath.className = "mono";
      tdPath.textContent = item.path || "—";

      const tdDetail = document.createElement("td");
      tdDetail.textContent = item.detail || "";

      tr.append(tdTime, tdAction, tdPath, tdDetail);
      el.activityBody.appendChild(tr);
    }
  }

  function renderConfig(cfg) {
    if (!cfg) {
      return;
    }
    state.config = cfg;

    el.localRootInput.value = cfg.local_root || "";
    el.credentialsPathHint.textContent = cfg.credentials_path
      ? `Credenciais configuradas em: ${cfg.credentials_path}`
      : "Nenhum arquivo de credenciais importado.";

    el.syncAllToggle.checked = Boolean(cfg.sync_all_my_drive);
    updateSyncAllUI();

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

  function updateSyncAllUI() {
    const allEnabled = el.syncAllToggle.checked;
    el.syncAllNote.classList.toggle("hidden", !allEnabled);
    el.myDriveTree.classList.toggle("is-disabled", allEnabled);
    const checkboxes = el.myDriveTree.querySelectorAll('input[type="checkbox"]');
    for (const cb of checkboxes) {
      cb.disabled = allEnabled;
    }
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

  // Selective sync folder trees
  async function loadFoldersView() {
    el.myDriveTree.textContent = "Carregando pastas do Meu Drive…";
    el.sharedTree.textContent = "Carregando pastas compartilhadas…";

    try {
      const [selectedList, myDriveRoots, sharedRoots] = await Promise.all([
        apiRequest("/api/v1/folders/selected"),
        apiRequest("/api/v1/folders/remote?shared=false"),
        apiRequest("/api/v1/folders/remote?shared=true"),
      ]);

      state.savedSelected.clear();
      state.selectedFolders.clear();
      for (const item of selectedList || []) {
        state.savedSelected.set(item.drive_id, { ...item });
        state.selectedFolders.set(item.drive_id, { ...item });
      }

      renderFolderBranch(el.myDriveTree, myDriveRoots || [], false, false);
      renderFolderBranch(el.sharedTree, sharedRoots || [], true, false);
      updateSyncAllUI();
      state.foldersLoaded = true;
    } catch (err) {
      const msg = `Erro ao carregar pastas remotas: ${err.message}`;
      el.myDriveTree.textContent = msg;
      el.sharedTree.textContent = msg;
      showToast(msg, "error");
    }
  }

  function renderFolderBranch(container, folders, isSharedSection, isNested) {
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

    for (const folder of folders) {
      const li = document.createElement("li");
      const row = document.createElement("div");
      row.className = "tree-row";

      let childrenWrap = null;
      if (folder.has_kids) {
        const toggleBtn = document.createElement("button");
        toggleBtn.type = "button";
        toggleBtn.className = "tree-toggle";
        toggleBtn.textContent = "▸";
        toggleBtn.setAttribute("aria-expanded", "false");
        toggleBtn.setAttribute("aria-label", `Expandir ${folder.name}`);

        childrenWrap = document.createElement("div");
        childrenWrap.className = "hidden";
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
              const kids = await apiRequest(`/api/v1/folders/remote?${qs.toString()}`);
              renderFolderBranch(childrenWrap, kids || [], isSharedSection, true);
              updateSyncAllUI();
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

      const label = document.createElement("label");
      label.className = "tree-label";

      const cb = document.createElement("input");
      cb.type = "checkbox";
      cb.className = "checkbox-input";
      cb.checked = state.selectedFolders.has(folder.drive_id);
      if (!isSharedSection && el.syncAllToggle.checked) {
        cb.disabled = true;
      }

      cb.addEventListener("change", () => {
        if (cb.checked) {
          const prev = state.savedSelected.get(folder.drive_id);
          state.selectedFolders.set(folder.drive_id, {
            drive_id: folder.drive_id,
            name: folder.name,
            parent_id: folder.parent_id || "",
            is_shared: Boolean(folder.is_shared || isSharedSection),
            shortcut_id: folder.shortcut_id || "",
            local_subdir: prev ? prev.local_subdir || "" : "",
          });
        } else {
          state.selectedFolders.delete(folder.drive_id);
        }
      });

      const nameSpan = document.createElement("span");
      nameSpan.textContent = folder.name;

      label.append(cb, nameSpan);
      row.appendChild(label);
      li.appendChild(row);
      if (childrenWrap) {
        li.appendChild(childrenWrap);
      }
      ul.appendChild(li);
    }

    container.appendChild(ul);
  }

  function findUncheckedFolders() {
    const syncAll = el.syncAllToggle.checked;
    const removed = [];
    for (const [id, folder] of state.savedSelected.entries()) {
      if (syncAll && !folder.is_shared) {
        continue;
      }
      if (!state.selectedFolders.has(id)) {
        removed.push(folder);
      }
    }
    return removed;
  }

  async function commitFolderSelection(trashUnselected) {
    try {
      const syncAll = el.syncAllToggle.checked;
      if (!state.config || state.config.sync_all_my_drive !== syncAll) {
        await saveConfigPatch({ sync_all_my_drive: syncAll }, null);
      }

      const folders = Array.from(state.selectedFolders.values());
      await apiRequest("/api/v1/folders/selected", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          folders,
          trash_unselected: Boolean(trashUnselected),
        }),
      });

      state.savedSelected.clear();
      for (const f of folders) {
        state.savedSelected.set(f.drive_id, { ...f });
      }
      showToast("Seleção de pastas aplicada com sucesso.", "success");
    } catch (err) {
      showToast(`Erro ao aplicar seleção: ${err.message}`, "error");
    }
  }

  function openUnselectDialog(removedFolders) {
    el.unselectFolderList.replaceChildren();
    for (const folder of removedFolders) {
      const li = document.createElement("li");
      li.textContent = folder.name || folder.drive_id;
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

    el.btnSyncNow.addEventListener("click", async () => {
      try {
        await apiRequest("/api/v1/sync/now", { method: "POST" });
        showToast("Sincronização iniciada.", "info");
      } catch (err) {
        showToast(`Não foi possível sincronizar: ${err.message}`, "error");
      }
    });

    el.btnPauseResume.addEventListener("click", async () => {
      const isResume = el.btnPauseResume.dataset.mode === "resume";
      const endpoint = isResume ? "/api/v1/sync/resume" : "/api/v1/sync/pause";
      try {
        await apiRequest(endpoint, { method: "POST" });
        showToast(
          isResume ? "Sincronização retomada." : "Sincronização pausada.",
          "info"
        );
      } catch (err) {
        showToast(`Falha ao alterar estado: ${err.message}`, "error");
      }
    });

    el.btnOpenFolder.addEventListener("click", async () => {
      try {
        await apiRequest("/api/local-dirs/open", { method: "POST" });
      } catch (err) {
        showToast(`Não foi possível abrir a pasta local: ${err.message}`, "error");
      }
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
        const cfg = await apiRequest("/api/v1/config");
        renderConfig(cfg);
        el.credentialsFile.value = "";
        showToast("Credenciais importadas com sucesso.", "success");
      } catch (err) {
        showToast(`Erro ao importar credenciais: ${err.message}`, "error");
      }
    });

    el.btnAuthStart.addEventListener("click", async () => {
      try {
        const data = await apiRequest("/api/v1/auth/start", { method: "POST" });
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

    el.btnAuthLogout.addEventListener("click", async () => {
      if (!window.confirm("Deseja realmente sair desta conta Google?")) {
        return;
      }
      try {
        await apiRequest("/api/v1/auth/logout", { method: "POST" });
        el.authLinkBox.classList.add("hidden");
        state.foldersLoaded = false;
        showToast("Conta desconectada com sucesso.", "success");
      } catch (err) {
        showToast(`Erro ao sair da conta: ${err.message}`, "error");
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
