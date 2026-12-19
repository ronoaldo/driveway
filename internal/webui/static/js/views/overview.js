import { apiRequest } from "../api.js";
import {
  getAccountsList,
  hasCredentialsConfigured,
  MAX_PREVIEW_ROWS,
  STATE_META,
  state,
} from "../state.js";
import {
  createActivityRow,
  formatBytes,
  formatDateTime,
  reconnectTargetAccount,
  renderEmptyActivityRow,
  showToast,
  smartTruncatePath,
  syncTargetAccount,
  togglePauseTargetAccount,
} from "../ui.js";

const SVG_NS = "http://www.w3.org/2000/svg";

let callbacks = {
  onNavigate: () => {},
  onRefreshStatus: async () => {},
};

function getElements() {
  return {
    onboardingCard: document.getElementById("onboarding-card"),
    folderConflictsBanner: document.getElementById("folder-conflicts-banner"),
    folderConflictsBannerTitle: document.getElementById("folder-conflicts-banner-title"),
    btnGoFolderConflicts: document.getElementById("btn-go-folder-conflicts"),
    stepCreds: document.getElementById("step-creds"),
    stepAccount: document.getElementById("step-account"),
    stepFolder: document.getElementById("step-folder"),
    btnOnboardCreds: document.getElementById("btn-onboard-creds"),
    btnOnboardAccount: document.getElementById("btn-onboard-account"),
    btnOnboardFolder: document.getElementById("btn-onboard-folder"),

    storageLocalPanel: document.getElementById("storage-local-panel"),
    storageLocalBadge: document.getElementById("storage-local-badge"),
    storageLocalBody: document.getElementById("storage-local-body"),

    statusHeroCard: document.getElementById("status-hero-card"),
    statusBadge: document.getElementById("status-badge"),
    statusSummary: document.getElementById("status-summary"),
    statusError: document.getElementById("status-error"),
    statusLastSync: document.getElementById("status-last-sync"),
    statusPending: document.getElementById("status-pending"),
    statusLocalRoot: document.getElementById("status-local-root"),
    progressBlock: document.getElementById("progress-block"),
    statusCurrentFile: document.getElementById("status-current-file"),
    statusProgressText: document.getElementById("status-progress-text"),
    syncProgress: document.getElementById("sync-progress"),
    btnSyncNow: document.getElementById("btn-sync-now"),
    btnPauseResume: document.getElementById("btn-pause-resume"),
    btnOpenFolder: document.getElementById("btn-open-folder"),

    accountsCard: document.getElementById("overview-accounts-card"),
    accountsList: document.getElementById("overview-accounts-list"),
    activityBody: document.getElementById("overview-activity-body"),
    btnViewFullActivity: document.getElementById("btn-view-full-activity"),
  };
}

function renderOnboarding(el, accounts) {
  const hasCreds = hasCredentialsConfigured();
  const hasAccount = accounts.length > 0;
  const hasFolder = Boolean(
    (state.config && state.config.local_root) ||
      (state.status && state.status.local_root)
  );

  el.stepCreds?.classList.toggle("is-done", hasCreds);
  el.stepAccount?.classList.toggle("is-done", hasAccount);
  el.stepFolder?.classList.toggle("is-done", hasFolder);
}

function inferGooglePlanLabel(limitBytes) {
  const limit = Number(limitBytes || 0);
  if (!Number.isFinite(limit) || limit <= 0) {
    return "Ilimitado";
  }
  const gb = limit / (1024 * 1024 * 1024);
  if (gb <= 16) {
    return "Gratuito 15 GB";
  }
  if (gb <= 105) {
    return "Google One 100 GB";
  }
  if (gb <= 210) {
    return "Google One 200 GB";
  }
  if (gb <= 2100) {
    return "Google One 2 TB";
  }
  return `Google One ${formatBytes(limit)}`;
}

function createStackedBarSvg(segments, ariaLabel) {
  const svg = document.createElementNS(SVG_NS, "svg");
  svg.setAttribute("viewBox", "0 0 100 10");
  svg.setAttribute("preserveAspectRatio", "none");
  svg.setAttribute("class", "storage-bar-svg");
  svg.setAttribute("role", "img");
  svg.setAttribute("aria-label", ariaLabel);

  const track = document.createElementNS(SVG_NS, "rect");
  track.setAttribute("x", "0");
  track.setAttribute("y", "0");
  track.setAttribute("width", "100");
  track.setAttribute("height", "10");
  track.setAttribute("class", "storage-bar-track");
  svg.appendChild(track);

  let cursor = 0;
  for (const seg of segments) {
    const rawPct = Number(seg.pct || 0);
    if (!Number.isFinite(rawPct) || rawPct <= 0 || cursor >= 100) {
      continue;
    }
    const width = Math.min(100 - cursor, Math.max(0.4, rawPct));
    const rect = document.createElementNS(SVG_NS, "rect");
    rect.setAttribute("x", cursor.toFixed(2));
    rect.setAttribute("y", "0");
    rect.setAttribute("width", width.toFixed(2));
    rect.setAttribute("height", "10");
    rect.setAttribute("class", `storage-seg ${seg.className}`);
    if (seg.title) {
      const titleEl = document.createElementNS(SVG_NS, "title");
      titleEl.textContent = seg.title;
      rect.appendChild(titleEl);
    }
    svg.appendChild(rect);
    cursor += width;
  }

  return svg;
}

function createLegendItem(dotClass, label, valueText) {
  const item = document.createElement("span");
  item.className = "storage-legend-item";

  const dot = document.createElement("span");
  dot.className = `storage-legend-dot ${dotClass}`;
  dot.setAttribute("aria-hidden", "true");

  const text = document.createElement("span");
  text.textContent = valueText ? `${label}: ${valueText}` : label;

  item.append(dot, text);
  return item;
}

function buildAccountCloudStorageRow(acc) {
  const quota = acc.storage_quota;
  const row = document.createElement("div");
  row.className = "account-storage-row";

  if (!quota || quota.usage == null) {
    const placeholder = document.createElement("span");
    placeholder.className = "muted storage-placeholder";
    placeholder.textContent = "Cota de armazenamento ainda não carregada.";
    row.appendChild(placeholder);
    return row;
  }

  const limit = Number(quota.limit || 0);
  const usage = Math.max(0, Number(quota.usage || 0));
  const drive = Math.max(0, Number(quota.usage_in_drive || 0));
  const trash = Math.max(0, Number(quota.usage_in_drive_trash || 0));
  const other = Math.max(0, usage - drive - trash);
  const free = limit > 0 ? Math.max(0, limit - usage) : 0;

  const header = document.createElement("div");
  header.className = "storage-row-header";

  const titleWrap = document.createElement("div");
  titleWrap.className = "storage-row-title";

  const planPill = document.createElement("span");
  planPill.className = "storage-plan-pill";
  planPill.textContent = inferGooglePlanLabel(limit);
  titleWrap.appendChild(planPill);

  const usageText = document.createElement("span");
  usageText.className = "storage-usage-text tabular-nums";
  usageText.textContent =
    limit > 0
      ? `${formatBytes(usage)} de ${formatBytes(limit)}`
      : `${formatBytes(usage)} usados`;

  header.append(titleWrap, usageText);

  const denom = limit > 0 ? limit : usage > 0 ? usage : 1;
  const segments = [
    {
      pct: (drive / denom) * 100,
      className: "seg-google-drive",
      title: `Google Drive: ${formatBytes(drive)}`,
    },
    {
      pct: (other / denom) * 100,
      className: "seg-google-other",
      title: `Outros serviços (Gmail/Fotos): ${formatBytes(other)}`,
    },
    {
      pct: (trash / denom) * 100,
      className: "seg-google-trash",
      title: `Lixeira: ${formatBytes(trash)}`,
    },
  ];

  const bar = createStackedBarSvg(
    segments,
    `Uso na nuvem: ${usageText.textContent}`
  );

  const legend = document.createElement("div");
  legend.className = "storage-legend";
  legend.append(
    createLegendItem("legend-dot-drive", "Drive", formatBytes(drive)),
    createLegendItem("legend-dot-other", "Outros", formatBytes(other)),
    createLegendItem("legend-dot-trash", "Lixeira", formatBytes(trash))
  );
  if (limit > 0) {
    legend.append(
      createLegendItem("legend-dot-free", "Livre", formatBytes(free))
    );
  }

  row.append(header, bar, legend);
  return row;
}

function renderLocalStorage(el, snapshot) {
  if (!el.storageLocalBody) {
    return;
  }
  const isWarning = Boolean(snapshot && snapshot.disk_space_warning);
  el.storageLocalPanel?.classList.toggle("is-warning", isWarning);
  el.storageLocalBadge?.classList.toggle("hidden", !isWarning);

  el.storageLocalBody.replaceChildren();
  const ls = snapshot && snapshot.local_storage;
  if (!ls || !Number(ls.total_bytes)) {
    const empty = document.createElement("p");
    empty.className = "muted storage-placeholder";
    empty.textContent = "Informações de disco local indisponíveis.";
    el.storageLocalBody.appendChild(empty);
    return;
  }

  const total = Math.max(1, Number(ls.total_bytes || 0));
  const free = Math.max(0, Number(ls.free_bytes || 0));
  const used = Math.max(0, Number(ls.used_bytes ?? Math.max(0, total - free)));
  const syncBytes = Math.min(used, Math.max(0, Number(ls.sync_folder_bytes || 0)));
  const otherUsed = Math.max(0, used - syncBytes);

  const header = document.createElement("div");
  header.className = "storage-row-header";

  const label = document.createElement("span");
  label.className = "muted";
  label.textContent = `${formatBytes(free)} livres`;

  const usageText = document.createElement("span");
  usageText.className = "storage-usage-text tabular-nums";
  usageText.textContent = `${formatBytes(used)} de ${formatBytes(total)}`;

  header.append(label, usageText);

  const bar = createStackedBarSvg(
    [
      {
        pct: (syncBytes / total) * 100,
        className: "seg-local-sync",
        title: `Pasta driveway: ${formatBytes(syncBytes)}`,
      },
      {
        pct: (otherUsed / total) * 100,
        className: "seg-local-other",
        title: `Outros arquivos no disco: ${formatBytes(otherUsed)}`,
      },
    ],
    `Disco local: ${usageText.textContent}`
  );

  const legend = document.createElement("div");
  legend.className = "storage-legend";
  legend.append(
    createLegendItem("legend-dot-drive", "driveway", formatBytes(syncBytes)),
    createLegendItem("legend-dot-local-other", "Sistema/Outros", formatBytes(otherUsed)),
    createLegendItem("legend-dot-free", "Livre", formatBytes(free))
  );

  el.storageLocalBody.append(header, bar, legend);
}

function renderAccountsCards(el, accounts) {
  if (!el.accountsList) {
    return;
  }
  el.accountsList.replaceChildren();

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
    const fullParts = [...parts];
    if (acc.pending_count > 0) {
      const pendingText = `${acc.pending_count} pendente(s)`;
      parts.push(pendingText);
      fullParts.push(pendingText);
    }
    if (acc.current_file) {
      parts.push(`Atual: ${smartTruncatePath(acc.current_file, 36)}`);
      fullParts.push(`Atual: ${acc.current_file}`);
    }
    if (acc.last_error) {
      parts.push(`Erro: ${acc.last_error}`);
      fullParts.push(`Erro: ${acc.last_error}`);
    }
    metaLine.textContent = parts.join(" • ");
    metaLine.title = fullParts.join(" • ");

    main.append(header, metaLine);

    const actions = document.createElement("div");
    actions.className = "account-summary-actions";

    const top = document.createElement("div");
    top.className = "account-summary-top";

    if (acc.state === "unauthenticated") {
      const reconnectBtn = document.createElement("button");
      reconnectBtn.type = "button";
      reconnectBtn.className = "btn btn-primary btn-sm";
      reconnectBtn.textContent = "Reconectar";
      reconnectBtn.addEventListener("click", () => reconnectTargetAccount(acc));
      actions.append(reconnectBtn);
    } else {
      const isPaused = acc.state === "paused";
      const isSyncing = acc.state === "syncing";

      if (isPaused) {
        const resumeBtn = document.createElement("button");
        resumeBtn.type = "button";
        resumeBtn.className = "btn btn-primary btn-sm";
        resumeBtn.textContent = "Retomar";
        resumeBtn.addEventListener("click", () =>
          togglePauseTargetAccount(acc, true, callbacks.onRefreshStatus)
        );
        actions.append(resumeBtn);
      } else if (isSyncing) {
        const pauseBtn = document.createElement("button");
        pauseBtn.type = "button";
        pauseBtn.className = "btn btn-secondary btn-sm";
        pauseBtn.textContent = "Pausar";
        pauseBtn.addEventListener("click", () =>
          togglePauseTargetAccount(acc, false, callbacks.onRefreshStatus)
        );
        actions.append(pauseBtn);
      } else {
        const syncBtn = document.createElement("button");
        syncBtn.type = "button";
        syncBtn.className = "btn btn-secondary btn-sm";
        syncBtn.textContent = "Sincronizar";
        syncBtn.addEventListener("click", () =>
          syncTargetAccount(acc, callbacks.onRefreshStatus)
        );

        const pauseBtn = document.createElement("button");
        pauseBtn.type = "button";
        pauseBtn.className = "btn btn-secondary btn-sm";
        pauseBtn.textContent = "Pausar";
        pauseBtn.addEventListener("click", () =>
          togglePauseTargetAccount(acc, false, callbacks.onRefreshStatus)
        );
        actions.append(syncBtn, pauseBtn);
      }

      const openFolderBtn = document.createElement("button");
      openFolderBtn.type = "button";
      openFolderBtn.className = "btn btn-secondary btn-sm";
      openFolderBtn.textContent = "Abrir Pasta";
      openFolderBtn.title = "Abrir pasta local sincronizada";
      openFolderBtn.addEventListener("click", async () => {
        try {
          await apiRequest("/api/local-dirs/open", { method: "POST" });
        } catch (err) {
          showToast(
            `Não foi possível abrir a pasta local: ${err.message}`,
            "error"
          );
        }
      });
      actions.append(openFolderBtn);
    }

    top.append(main, actions);
    item.append(top, buildAccountCloudStorageRow(acc));
    el.accountsList.appendChild(item);
  }
}

export function renderOverviewActivity() {
  const el = getElements();
  if (!el.activityBody) {
    return;
  }
  el.activityBody.replaceChildren();
  const preview = state.activities.slice(0, MAX_PREVIEW_ROWS);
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

function renderFolderConflictsBanner(el, snapshot) {
  if (!el.folderConflictsBanner) {
    return;
  }
  const conflicts = Array.isArray(snapshot?.folder_conflicts)
    ? snapshot.folder_conflicts
    : [];
  const count = conflicts.length;
  el.folderConflictsBanner.classList.toggle("hidden", count === 0);
  if (count > 0 && el.folderConflictsBannerTitle) {
    el.folderConflictsBannerTitle.textContent =
      count === 1
        ? "1 conflito de pasta pendente"
        : `${count} conflitos de pasta pendentes`;
  }
}

export function renderOverview(snapshot = state.status) {
  const el = getElements();
  const accounts = getAccountsList(snapshot);
  const hasAccounts = accounts.length > 0;

  renderFolderConflictsBanner(el, snapshot);

  el.onboardingCard?.classList.toggle("hidden", hasAccounts);
  el.statusHeroCard?.classList.toggle("hidden", !hasAccounts);
  el.accountsCard?.classList.toggle("hidden", !hasAccounts);

  if (!hasAccounts) {
    renderOnboarding(el, accounts);
    renderOverviewActivity();
    return;
  }

  renderLocalStorage(el, snapshot);

  const meta = STATE_META[snapshot.state] || STATE_META.unauthenticated;
  if (el.statusBadge) {
    el.statusBadge.textContent = meta.label;
    el.statusBadge.className = `badge ${meta.badgeClass}`;
  }
  if (el.statusSummary) {
    el.statusSummary.textContent =
      accounts.length > 1
        ? `${accounts.length} contas conectadas — ${meta.summary}`
        : `${accounts[0].email || accounts[0].id} — ${meta.summary}`;
  }

  if (el.statusLastSync) {
    el.statusLastSync.textContent = formatDateTime(snapshot.last_sync_at);
  }
  if (el.statusPending) {
    el.statusPending.textContent = String(snapshot.pending_count ?? 0);
  }
  if (el.statusLocalRoot) {
    const rawRoot = snapshot.local_root || "";
    el.statusLocalRoot.textContent = rawRoot
      ? smartTruncatePath(rawRoot, 26)
      : "—";
    el.statusLocalRoot.title = rawRoot;
  }

  if (el.statusError) {
    if (snapshot.last_error) {
      el.statusError.textContent = snapshot.last_error;
      el.statusError.classList.remove("hidden");
    } else {
      el.statusError.textContent = "";
      el.statusError.classList.add("hidden");
    }
  }

  const done = Number(snapshot.progress_done || 0);
  const total = Number(snapshot.progress_total || 0);
  const isSyncing = snapshot.state === "syncing" || total > 0;
  if (el.progressBlock) {
    el.progressBlock.classList.remove("hidden");
    el.progressBlock.classList.toggle("is-idle", !isSyncing);
  }
  if (isSyncing) {
    if (el.syncProgress) {
      el.syncProgress.max = total > 0 ? total : 100;
      el.syncProgress.value = total > 0 ? Math.min(done, total) : 0;
    }
    if (el.statusProgressText) {
      el.statusProgressText.textContent = `${done} / ${total}`;
    }
    if (el.statusCurrentFile) {
      const rawCurrent = snapshot.current_file || "";
      el.statusCurrentFile.textContent = rawCurrent
        ? smartTruncatePath(rawCurrent, 56)
        : "Sincronização em andamento…";
      el.statusCurrentFile.title = rawCurrent;
    }
  } else {
    if (el.syncProgress) {
      el.syncProgress.max = 100;
      el.syncProgress.value = 0;
    }
    if (el.statusProgressText) {
      el.statusProgressText.textContent = "0 / 0";
    }
    if (el.statusCurrentFile) {
      el.statusCurrentFile.textContent = "Nenhuma transferência em andamento";
      el.statusCurrentFile.title = "";
    }
  }

  const isPaused = snapshot.state === "paused";
  if (el.btnPauseResume) {
    el.btnPauseResume.textContent = isPaused ? "Retomar" : "Pausar";
    el.btnPauseResume.dataset.mode = isPaused ? "resume" : "pause";
  }

  renderAccountsCards(el, accounts);
  renderOverviewActivity();
}

export function initOverview(opts = {}) {
  callbacks = { ...callbacks, ...opts };
  const el = getElements();

  el.btnOnboardCreds?.addEventListener("click", () => {
    callbacks.onNavigate("settings", { focus: "creds" });
  });
  el.btnOnboardAccount?.addEventListener("click", () => {
    callbacks.onNavigate("settings", { focus: "account" });
  });
  el.btnOnboardFolder?.addEventListener("click", () => {
    callbacks.onNavigate("settings", { focus: "folder" });
  });

  el.btnSyncNow?.addEventListener("click", () => {
    syncTargetAccount(null, callbacks.onRefreshStatus);
  });

  el.btnPauseResume?.addEventListener("click", () => {
    const isPaused = el.btnPauseResume.dataset.mode === "resume";
    togglePauseTargetAccount(null, isPaused, callbacks.onRefreshStatus);
  });

  el.btnOpenFolder?.addEventListener("click", async () => {
    try {
      await apiRequest("/api/local-dirs/open", { method: "POST" });
    } catch (err) {
      showToast(`Não foi possível abrir a pasta local: ${err.message}`, "error");
    }
  });

  el.btnGoFolderConflicts?.addEventListener("click", () => {
    const firstConflict = state.status?.folder_conflicts?.[0];
    if (firstConflict?.account_id) {
      state.foldersAccountId = firstConflict.account_id;
    }
    callbacks.onNavigate("folders");
    requestAnimationFrame(() => {
      document
        .getElementById("folder-conflicts-card")
        ?.scrollIntoView({ behavior: "smooth", block: "start" });
    });
  });

  el.btnViewFullActivity?.addEventListener("click", () => {
    callbacks.onNavigate("activity");
  });
}
