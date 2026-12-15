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

export function smartTruncatePath(path, maxLen = 40) {
  if (path == null) {
    return "";
  }
  const str = String(path);
  if (str.length <= maxLen) {
    return str;
  }
  const parts = str.split("/");
  if (parts.length <= 1) {
    return smartTruncate(str, maxLen);
  }
  const file = parts[parts.length - 1];
  if (file.length + 2 >= maxLen) {
    return `…/${smartTruncate(file, Math.max(8, maxLen - 2))}`;
  }
  const suffix = `/${file}`;
  const availHead = maxLen - suffix.length - 2;
  if (availHead >= 4) {
    const head = str.slice(0, availHead).replace(/\/+$/, "");
    if (head) {
      return `${head}/…${suffix}`;
    }
  }
  return `…${suffix}`;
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

export function createActivityRow(item, includeDate) {
  const tr = document.createElement("tr");

  const tdTime = document.createElement("td");
  tdTime.className = "mono activity-col-time";
  tdTime.textContent = includeDate
    ? formatDateTime(item.timestamp)
    : formatTime(item.timestamp);
  if (item.timestamp) {
    tdTime.title = formatDateTime(item.timestamp);
  }

  const tdAction = document.createElement("td");
  tdAction.className = "activity-col-action";
  const tag = document.createElement("span");
  const safeAction = (item.action || "info").replace(/[^a-z0-9_]/gi, "");
  tag.className = `action-tag action-${safeAction}`;
  tag.textContent = ACTION_LABELS[item.action] || item.action || "Evento";
  tdAction.appendChild(tag);

  const tdPath = document.createElement("td");
  tdPath.className = "activity-col-path";
  const rawPath = item.path || "";
  const accounts = getAccountsList(state.status);
  if (item.account_email && accounts.length > 1) {
    const pathWrap = document.createElement("div");
    pathWrap.className = "activity-path-cell";

    const acctBadge = document.createElement("span");
    acctBadge.className = "activity-account-badge";
    acctBadge.textContent = item.account_email;
    acctBadge.title = item.account_email;

    const prefix = `${item.account_email}/`;
    const strippedPath = rawPath.startsWith(prefix)
      ? rawPath.slice(prefix.length)
      : rawPath;

    const pathText = document.createElement("span");
    pathText.className = "mono activity-path-text";
    pathText.textContent = strippedPath
      ? smartTruncatePath(strippedPath, 54)
      : "—";
    pathText.title = rawPath || "—";

    pathWrap.append(acctBadge, pathText);
    tdPath.appendChild(pathWrap);
  } else {
    tdPath.classList.add("mono");
    tdPath.textContent = rawPath ? smartTruncatePath(rawPath, 54) : "—";
    tdPath.title = rawPath || "—";
  }

  const tdDetail = document.createElement("td");
  tdDetail.className = "activity-col-detail";
  const rawDetail = item.detail || "";
  tdDetail.textContent = rawDetail ? smartTruncate(rawDetail, 64) : "";
  if (rawDetail) {
    tdDetail.title = rawDetail;
  }

  tr.append(tdTime, tdAction, tdPath, tdDetail);
  return tr;
}

export function renderEmptyActivityRow(tbody, message) {
  const tr = document.createElement("tr");
  const td = document.createElement("td");
  td.colSpan = 4;
  td.className = "empty-cell";
  td.textContent = message;
  tr.appendChild(td);
  tbody.appendChild(tr);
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
