import { apiRequest } from "../api.js";
import { state } from "../state.js";
import { closeDialog, createFolderSvgIcon, openDialog, showToast } from "../ui.js";

let onSelectCallback = null;

function getElements() {
  return {
    dialog: document.getElementById("local-picker-dialog"),
    breadcrumbs: document.getElementById("picker-breadcrumbs"),
    btnUp: document.getElementById("btn-picker-up"),
    list: document.getElementById("picker-list"),
    btnClose: document.getElementById("btn-picker-close"),
    btnCancel: document.getElementById("btn-picker-cancel"),
    btnSelect: document.getElementById("btn-picker-select"),
  };
}

function renderBreadcrumbs(breadcrumbsEl, currentPath) {
  if (!breadcrumbsEl) {
    return;
  }
  breadcrumbsEl.replaceChildren();

  const normalized = currentPath && currentPath.startsWith("/") ? currentPath : "/";
  const parts = normalized.split("/").filter(Boolean);

  const crumbs = [{ label: "/", path: "/" }];
  let acc = "";
  for (const part of parts) {
    acc += `/${part}`;
    crumbs.push({ label: part, path: acc });
  }

  crumbs.forEach((crumb, idx) => {
    if (idx > 0) {
      const sep = document.createElement("span");
      sep.className = "picker-crumb-sep";
      sep.setAttribute("aria-hidden", "true");
      sep.textContent = "/";
      breadcrumbsEl.appendChild(sep);
    }
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "picker-crumb";
    btn.textContent = crumb.label;
    if (idx === crumbs.length - 1) {
      btn.classList.add("is-current");
      btn.setAttribute("aria-current", "location");
    }
    btn.addEventListener("click", () => {
      loadPickerDir(crumb.path);
    });
    breadcrumbsEl.appendChild(btn);
  });
}

function updateOptionSelection(listEl, activeBtn) {
  if (!listEl) {
    return;
  }
  for (const item of listEl.querySelectorAll('[role="option"]')) {
    const isMatch = item === activeBtn;
    item.setAttribute("aria-selected", isMatch ? "true" : "false");
    item.classList.toggle("is-selected", isMatch);
  }
}

export async function loadPickerDir(dirPath) {
  const el = getElements();
  try {
    const qs = dirPath ? `?path=${encodeURIComponent(dirPath)}` : "";
    const data = await apiRequest(`/api/local-dirs${qs}`);
    state.pickerCurrent = data.current || "/";
    state.pickerParent = data.parent || "";

    renderBreadcrumbs(el.breadcrumbs, state.pickerCurrent);
    if (el.btnUp) {
      el.btnUp.disabled = !state.pickerParent;
    }

    if (!el.list) {
      return;
    }
    el.list.replaceChildren();

    if (!data.dirs || !data.dirs.length) {
      const empty = document.createElement("div");
      empty.className = "picker-empty";
      empty.textContent = "Nenhuma subpasta visível neste diretório.";
      el.list.appendChild(empty);
      return;
    }

    for (const dir of data.dirs) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "picker-item";
      btn.setAttribute("role", "option");
      btn.setAttribute("aria-selected", "false");

      const icon = createFolderSvgIcon("picker-item-icon");
      const nameSpan = document.createElement("span");
      nameSpan.className = "picker-item-name";
      nameSpan.textContent = dir.name;

      btn.append(icon, nameSpan);
      btn.addEventListener("focus", () => updateOptionSelection(el.list, btn));
      btn.addEventListener("click", () => loadPickerDir(dir.path));
      el.list.appendChild(btn);
    }
  } catch (err) {
    showToast(`Não foi possível listar a pasta: ${err.message}`, "error");
  }
}

export async function openLocalPicker(startPath, onSelect) {
  onSelectCallback = typeof onSelect === "function" ? onSelect : null;
  const el = getElements();
  await loadPickerDir((startPath || "").trim());
  openDialog(el.dialog);
}

export function initLocalPicker() {
  const el = getElements();
  if (!el.dialog) {
    return;
  }

  const handleClose = () => closeDialog(el.dialog);
  el.btnClose?.addEventListener("click", handleClose);
  el.btnCancel?.addEventListener("click", handleClose);

  el.btnUp?.addEventListener("click", () => {
    if (state.pickerParent) {
      loadPickerDir(state.pickerParent);
    }
  });

  el.btnSelect?.addEventListener("click", async () => {
    if (!state.pickerCurrent) {
      return;
    }
    const chosen = state.pickerCurrent;
    handleClose();
    if (onSelectCallback) {
      await onSelectCallback(chosen);
    }
  });

  el.dialog.addEventListener("keydown", (event) => {
    if (event.key === "Escape") {
      event.preventDefault();
      handleClose();
      return;
    }
    if (event.key === "Backspace" && state.pickerParent) {
      event.preventDefault();
      loadPickerDir(state.pickerParent);
      return;
    }
    if (!el.list) {
      return;
    }
    const options = Array.from(el.list.querySelectorAll('[role="option"]'));
    if (!options.length) {
      return;
    }
    const currentIdx = options.indexOf(document.activeElement);
    if (event.key === "ArrowDown") {
      event.preventDefault();
      const next = options[(currentIdx + 1) % options.length];
      next.focus();
    } else if (event.key === "ArrowUp") {
      event.preventDefault();
      const prev =
        options[(currentIdx <= 0 ? options.length : currentIdx) - 1];
      prev.focus();
    }
  });
}
