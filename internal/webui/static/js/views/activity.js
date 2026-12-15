import { apiRequest } from "../api.js";
import { ACTIVITY_PAGE_SIZE, getAccountsList, state } from "../state.js";
import { createActivityRow, renderEmptyActivityRow } from "../ui.js";

function getElements() {
  return {
    filterAction: document.getElementById("activity-filter-action"),
    filterAccount: document.getElementById("activity-filter-account"),
    filterDate: document.getElementById("activity-filter-date"),
    filterQuery: document.getElementById("activity-filter-query"),
    btnRefresh: document.getElementById("btn-refresh-activity"),
    body: document.getElementById("audit-activity-body"),
    count: document.getElementById("audit-activity-count"),
    btnMore: document.getElementById("btn-activity-more"),
    techDetails: document.getElementById("audit-tech-details"),
    logPath: document.getElementById("audit-log-path"),
  };
}

export function renderActivityAccountFilter() {
  const el = getElements();
  if (!el.filterAccount) {
    return;
  }
  const accounts = getAccountsList(state.status);
  const hideFilter = accounts.length <= 1;
  const wrapper = el.filterAccount.closest(".form-group") || el.filterAccount;
  wrapper.classList.toggle("hidden", hideFilter);

  const prev = state.auditFilterAccount;
  el.filterAccount.replaceChildren();

  const allOpt = document.createElement("option");
  allOpt.value = "";
  allOpt.textContent = "Todas as contas";
  el.filterAccount.appendChild(allOpt);

  let stillExists = false;
  for (const acc of accounts) {
    const opt = document.createElement("option");
    opt.value = acc.id;
    opt.textContent = acc.email || acc.id;
    el.filterAccount.appendChild(opt);
    if (acc.id === prev) {
      stillExists = true;
    }
  }

  state.auditFilterAccount = stillExists && !hideFilter ? prev : "";
  el.filterAccount.value = state.auditFilterAccount;
}

export function matchesAuditFilters(entry) {
  if (!entry) {
    return false;
  }
  if (state.auditFilterAccount && entry.account_email) {
    const accounts = getAccountsList(state.status);
    const target = accounts.find((a) => a.id === state.auditFilterAccount);
    const expectedEmail = target ? target.email : state.auditFilterAccount;
    if (entry.account_email !== expectedEmail) {
      return false;
    }
  }
  if (state.auditFilterAction && entry.action !== state.auditFilterAction) {
    return false;
  }
  if (state.auditFilterDate && entry.timestamp) {
    const d = new Date(entry.timestamp);
    if (!Number.isNaN(d.getTime())) {
      const y = d.getFullYear();
      const m = String(d.getMonth() + 1).padStart(2, "0");
      const day = String(d.getDate()).padStart(2, "0");
      if (`${y}-${m}-${day}` !== state.auditFilterDate) {
        return false;
      }
    }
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

export function renderAuditTable() {
  const el = getElements();
  if (el.logPath) {
    el.logPath.textContent = state.auditLogPath || "Não disponível";
  }

  if (!el.body) {
    return;
  }
  el.body.replaceChildren();

  if (!state.auditEntries.length) {
    const hasFilter = Boolean(
      state.auditFilterAction ||
        state.auditFilterQuery ||
        state.auditFilterAccount ||
        state.auditFilterDate
    );
    renderEmptyActivityRow(
      el.body,
      hasFilter
        ? "Nenhuma atividade encontrada para os filtros atuais."
        : "Nenhuma atividade registrada até o momento."
    );
  } else {
    for (const item of state.auditEntries) {
      el.body.appendChild(createActivityRow(item, true));
    }
  }

  if (el.count) {
    el.count.textContent =
      state.auditTotal > 0
        ? `Exibindo ${state.auditEntries.length} de ${state.auditTotal} registro(s)`
        : "";
  }

  const hasMore =
    !state.auditUsingFallback && state.auditEntries.length < state.auditTotal;
  el.btnMore?.classList.toggle("hidden", !hasMore);
}

export function applyLocalActivityFallback() {
  state.auditUsingFallback = true;
  const filtered = state.activities.filter(matchesAuditFilters);
  state.auditEntries = filtered;
  state.auditTotal = filtered.length;
  state.auditLogPath = "";
  state.auditLoaded = true;
  renderAuditTable();
}

export async function loadAuditActivity(append = false) {
  const offset = append ? state.auditEntries.length : 0;
  const qs = new URLSearchParams();
  if (state.auditFilterAccount) {
    qs.set("account", state.auditFilterAccount);
  }
  if (state.auditFilterAction) {
    qs.set("action", state.auditFilterAction);
  }
  if (state.auditFilterDate) {
    qs.set("date", state.auditFilterDate);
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

export function initActivity() {
  const el = getElements();

  el.filterAction?.addEventListener("change", () => {
    state.auditFilterAction = el.filterAction.value;
    loadAuditActivity(false);
  });

  el.filterAccount?.addEventListener("change", () => {
    state.auditFilterAccount = el.filterAccount.value;
    loadAuditActivity(false);
  });

  el.filterDate?.addEventListener("change", () => {
    state.auditFilterDate = el.filterDate.value || "";
    loadAuditActivity(false);
  });

  el.filterQuery?.addEventListener("input", () => {
    if (state.auditSearchTimer) {
      clearTimeout(state.auditSearchTimer);
    }
    state.auditSearchTimer = setTimeout(() => {
      state.auditFilterQuery = el.filterQuery.value.trim();
      loadAuditActivity(false);
    }, 250);
  });

  el.btnRefresh?.addEventListener("click", () => {
    loadAuditActivity(false);
  });

  el.btnMore?.addEventListener("click", () => {
    loadAuditActivity(true);
  });
}
