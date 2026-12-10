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
  formatDateTime,
  reconnectTargetAccount,
  renderEmptyActivityRow,
  showToast,
  syncTargetAccount,
  togglePauseTargetAccount,
} from "../ui.js";

let callbacks = {
  onNavigate: () => {},
  onRefreshStatus: async () => {},
};

function getElements() {
  return {
    onboardingCard: document.getElementById("onboarding-card"),
    stepCreds: document.getElementById("step-creds"),
    stepAccount: document.getElementById("step-account"),
    stepFolder: document.getElementById("step-folder"),
    btnOnboardCreds: document.getElementById("btn-onboard-creds"),
    btnOnboardAccount: document.getElementById("btn-onboard-account"),
    btnOnboardFolder: document.getElementById("btn-onboard-folder"),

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
    item.append(main, actions);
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

export function renderOverview(snapshot = state.status) {
  const el = getElements();
  const accounts = getAccountsList(snapshot);
  const hasAccounts = accounts.length > 0;

  el.onboardingCard?.classList.toggle("hidden", hasAccounts);
  el.statusHeroCard?.classList.toggle("hidden", !hasAccounts);
  el.accountsCard?.classList.toggle("hidden", !hasAccounts);

  if (!hasAccounts) {
    renderOnboarding(el, accounts);
    renderOverviewActivity();
    return;
  }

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
    el.statusLocalRoot.textContent = snapshot.local_root || "—";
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
    el.progressBlock.classList.toggle("hidden", !isSyncing);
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
      el.statusCurrentFile.textContent =
        snapshot.current_file || "Sincronização em andamento…";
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

  el.btnViewFullActivity?.addEventListener("click", () => {
    callbacks.onNavigate("activity");
  });
}
