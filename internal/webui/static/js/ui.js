import { apiRequest } from "./api.js";
import { ACTION_LABELS, getAccountsList, state } from "./state.js";

const SVG_NS = "http://www.w3.org/2000/svg";

export function showToast(message, type = "info") {
  const toast = document.getElementById("toast");
  if (!toast) {
    return;
  }
  toast.textContent = message;
  toast.className = `toast toast-${type}`;
  if (state.toastTimer) {
    clearTimeout(state.toastTimer);
  }
  state.toastTimer = setTimeout(() => {
    toast.classList.add("hidden");
  }, 5000);
}

export function formatDateTime(iso) {
  if (!iso) {
    return "Nunca";
  }
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) {
    return iso;
  }
  return date.toLocaleString("pt-BR");
}

export function formatTime(iso) {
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

export function smartTruncate(text, maxLen = 48) {
  if (text == null) {
    return "";
  }
  const str = String(text);
  if (str.length <= maxLen) {
    return str;
  }
  const keep = Math.max(4, maxLen - 1);
  const head = Math.ceil(keep * 0.55);
  const tail = keep - head;
  return `${str.slice(0, head)}…${str.slice(str.length - tail)}`;
}

export function smartTruncatePath(path, maxLen = 36) {
  if (path == null) {
    return "";
  }
  const str = String(path);
  if (str.length <= maxLen) {
    return str;
  }
  const keep = Math.max(6, maxLen - 1);
  const head = Math.ceil(keep * 0.52);
  const tail = keep - head;
  return `${str.slice(0, head)}…${str.slice(str.length - tail)}`;
}

export function formatBytes(bytes) {
  if (bytes == null || !Number.isFinite(Number(bytes)) || Number(bytes) < 0) {
    return "—";
  }
  const n = Number(bytes);
  if (n === 0) {
    return "0 B";
  }
  const units = ["B", "KB", "MB", "GB", "TB", "PB"];
  const idx = Math.min(
    units.length - 1,
    Math.floor(Math.log(n) / Math.log(1024))
  );
  const value = n / Math.pow(1024, idx);
  const digits = idx >= 3 ? 1 : idx === 2 && value < 10 ? 1 : 0;
  return `${value.toLocaleString("pt-BR", {
    minimumFractionDigits: 0,
    maximumFractionDigits: digits,
  })} ${units[idx]}`;
}

export function createFolderSvgIcon(className = "picker-item-icon") {
  const svg = document.createElementNS(SVG_NS, "svg");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("fill", "none");
  svg.setAttribute("stroke", "currentColor");
  svg.setAttribute("stroke-width", "1.8");
  svg.setAttribute("stroke-linecap", "round");
  svg.setAttribute("stroke-linejoin", "round");
  svg.setAttribute("aria-hidden", "true");
  svg.setAttribute("class", className);

  const path = document.createElementNS(SVG_NS, "path");
  path.setAttribute(
    "d",
    "M3 6.5A1.5 1.5 0 0 1 4.5 5h4.38a1.5 1.5 0 0 1 1.15.54l1.14 1.37a1.5 1.5 0 0 0 1.15.54H19.5A1.5 1.5 0 0 1 21 9v9.5a1.5 1.5 0 0 1-1.5 1.5h-15A1.5 1.5 0 0 1 3 18.5v-12Z"
  );
  svg.appendChild(path);
  return svg;
}

function createActionSvgIcon(action) {
  const svg = document.createElementNS(SVG_NS, "svg");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("fill", "none");
  svg.setAttribute("stroke", "currentColor");
  svg.setAttribute("stroke-width", "1.8");
  svg.setAttribute("stroke-linecap", "round");
  svg.setAttribute("stroke-linejoin", "round");
  svg.setAttribute("aria-hidden", "true");
  svg.setAttribute("class", "activity-icon-svg");

  const addPath = (d) => {
    const p = document.createElementNS(SVG_NS, "path");
    p.setAttribute("d", d);
    svg.appendChild(p);
  };

  switch (action) {
    case "upload":
      addPath("M12 19V5");
      addPath("M5 12l7-7 7 7");
      break;
    case "download":
    case "export":
      addPath("M12 5v14");
      addPath("M19 12l-7 7-7-7");
      break;
    case "folder_upload":
    case "folder_download":
      addPath("M3 6.5A1.5 1.5 0 0 1 4.5 5h4.38a1.5 1.5 0 0 1 1.15.54l1.14 1.37a1.5 1.5 0 0 0 1.15.54H19.5A1.5 1.5 0 0 1 21 9v9.5a1.5 1.5 0 0 1-1.5 1.5h-15A1.5 1.5 0 0 1 3 18.5v-12Z");
      break;
    case "move":
      addPath("M7 7h12l-3-3");
      addPath("M17 17H5l3 3");
      break;
    case "trash_local":
    case "trash_remote":
      addPath("M3 6h18");
      addPath("M8 6V4h8v2");
      addPath("M19 6l-1 14H6L5 6");
      break;
    case "conflict":
    case "warning":
      addPath("M12 9v4");
      addPath("M12 17h.01");
      addPath("M10.29 3.86L1.82 18a2 2 0 0 0 1.71 3h16.94a2 2 0 0 0 1.71-3L13.71 3.86a2 2 0 0 0-3.42 0Z");
      break;
    case "error":
      addPath("M18 6L6 18");
      addPath("M6 6l12 12");
      break;
    case "sync":
      addPath("M20 6L9 17l-5-5");
      break;
    default:
      addPath("M12 16v-4");
      addPath("M12 8h.01");
      addPath("M12 22a10 10 0 1 0 0-20 10 10 0 0 0 0 20Z");
      break;
  }
  return svg;
}

export function createActivityRow(item, includeDate) {
  const row = document.createElement("div");
  row.className = "activity-feed-item";
  row.setAttribute("role", "listitem");

  const safeAction = (item.action || "info").replace(/[^a-z0-9_]/gi, "");
  const actionLabel = ACTION_LABELS[item.action] || item.action || "Evento";

  const iconWrap = document.createElement("div");
  iconWrap.className = `activity-feed-icon action-${safeAction}`;
  iconWrap.title = actionLabel;
  iconWrap.appendChild(createActionSvgIcon(item.action));

  const main = document.createElement("div");
  main.className = "activity-feed-main";

  const rawPath = item.path || "";
  const accounts = getAccountsList(state.status);
  let fullPath = rawPath;
  if (
    item.account_email &&
    rawPath &&
    !rawPath.startsWith(`${item.account_email}/`) &&
    rawPath !== item.account_email
  ) {
    fullPath = `${item.account_email}/${rawPath}`;
  }

  const top = document.createElement("div");
  top.className = "activity-feed-top";

  const titleEl = document.createElement("strong");
  titleEl.className = "activity-feed-title mono";
  titleEl.title = fullPath || "—";
  const bdi = document.createElement("bdi");
  bdi.textContent = fullPath || "—";
  titleEl.appendChild(bdi);

  const timeEl = document.createElement("span");
  timeEl.className = "activity-feed-time mono tabular-nums";
  timeEl.textContent = includeDate
    ? formatDateTime(item.timestamp)
    : formatTime(item.timestamp);
  if (item.timestamp) {
    timeEl.title = formatDateTime(item.timestamp);
  }

  top.append(titleEl, timeEl);

  const meta = document.createElement("div");
  meta.className = "activity-feed-meta";

  const acctEmail =
    item.account_email ||
    (accounts.length === 1 ? accounts[0].email || accounts[0].id : "");
  if (acctEmail) {
    const acctBadge = document.createElement("span");
    acctBadge.className = "activity-account-badge";
    acctBadge.textContent = acctEmail;
    acctBadge.title = acctEmail;
    meta.appendChild(acctBadge);
  }

  const tag = document.createElement("span");
  tag.className = `action-tag action-${safeAction}`;
  tag.textContent = actionLabel;
  tag.title = actionLabel;
  meta.appendChild(tag);

  const rawDetail = item.detail || "";
  const detailEl = document.createElement("div");
  detailEl.className = "activity-feed-detail";
  detailEl.textContent = rawDetail || "—";
  if (rawDetail) {
    detailEl.title = rawDetail;
  }

  main.append(top, meta, detailEl);
  row.append(iconWrap, main);
  return row;
}

export function renderEmptyActivityRow(container, message) {
  const empty = document.createElement("div");
  empty.className = "empty-cell";
  empty.textContent = message;
  container.appendChild(empty);
}

export function openDialog(dialog) {
  if (!dialog) {
    return;
  }
  if (typeof dialog.showModal === "function") {
    if (!dialog.open) {
      dialog.showModal();
    }
  } else {
    dialog.setAttribute("open", "open");
  }
}

export function closeDialog(dialog) {
  if (!dialog) {
    return;
  }
  if (typeof dialog.close === "function") {
    if (dialog.open) {
      dialog.close();
    }
  } else {
    dialog.removeAttribute("open");
  }
}

export async function syncTargetAccount(account, onRefresh) {
  try {
    if (account && !account._legacyFallback) {
      await apiRequest(
        `/api/v1/accounts/${encodeURIComponent(account.id)}/sync`,
        { method: "POST" }
      );
    } else {
      await apiRequest("/api/v1/sync/now", { method: "POST" });
    }
    showToast(
      account
        ? `Sincronização iniciada para ${account.email}.`
        : "Sincronização iniciada.",
      "info"
    );
    if (onRefresh) {
      await onRefresh().catch(() => {});
    }
  } catch (err) {
    showToast(`Não foi possível sincronizar: ${err.message}`, "error");
  }
}

export async function togglePauseTargetAccount(account, isCurrentlyPaused, onRefresh) {
  const action = isCurrentlyPaused ? "resume" : "pause";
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
      isCurrentlyPaused ? "Sincronização retomada." : "Sincronização pausada.",
      "info"
    );
    if (onRefresh) {
      await onRefresh().catch(() => {});
    }
  } catch (err) {
    showToast(`Falha ao alterar estado: ${err.message}`, "error");
  }
}

export async function reconnectTargetAccount(account) {
  try {
    let data;
    if (account && !account._legacyFallback && account.id) {
      data = await apiRequest(
        `/api/v1/accounts/${encodeURIComponent(account.id)}/reconnect`,
        { method: "POST" }
      );
    } else {
      data = await apiRequest("/api/v1/accounts/auth/start", {
        method: "POST",
      });
    }
    if (!data || !data.auth_url) {
      showToast("Não foi possível obter a URL de reconexão.", "error");
      return;
    }
    let parsed;
    try {
      parsed = new URL(data.auth_url);
    } catch {
      parsed = null;
    }
    if (!parsed || !["http:", "https:"].includes(parsed.protocol)) {
      showToast("URL de autenticação inválida recebida do daemon.", "error");
      return;
    }
    const safeURL = parsed.toString();
    window.open(safeURL, "_blank", "noopener,noreferrer");
    const label = (account && (account.email || account.id)) || "sua conta";
    showToast(
      `Conclua a reconexão de ${label} na aba do Google aberta no navegador.`,
      "info"
    );
  } catch (err) {
    showToast(`Falha ao iniciar reconexão: ${err.message}`, "error");
  }
}
