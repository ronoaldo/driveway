import { closeDialog, openDialog } from "../ui.js";

let activeConflict = null;
let onConfirmRename = null;

function getElements() {
  return {
    dialog: document.getElementById("folder-conflict-dialog"),
    pathEl: document.getElementById("folder-conflict-path"),
    input: document.getElementById("folder-conflict-new-name"),
    errorEl: document.getElementById("folder-conflict-error"),
    btnConfirm: document.getElementById("btn-folder-conflict-confirm"),
    btnCancel: document.getElementById("btn-folder-conflict-cancel"),
    form: document.getElementById("folder-conflict-form"),
  };
}

function setError(el, message) {
  if (!el.errorEl) {
    return;
  }
  if (message) {
    el.errorEl.textContent = message;
    el.errorEl.classList.remove("hidden");
  } else {
    el.errorEl.textContent = "";
    el.errorEl.classList.add("hidden");
  }
}

export function openFolderConflictRenameDialog(conflict, handlers = {}) {
  activeConflict = conflict || null;
  onConfirmRename = handlers.onConfirmRename || null;

  const el = getElements();
  if (!el.dialog || !activeConflict) {
    return;
  }

  if (el.pathEl) {
    el.pathEl.textContent =
      activeConflict.local_subdir ||
      activeConflict.folder_name ||
      activeConflict.local_rel_path;
  }
  if (el.input) {
    const baseName = activeConflict.folder_name || "Nova pasta";
    el.input.value = `${baseName} (local)`;
  }
  setError(el, "");
  if (el.btnConfirm) {
    el.btnConfirm.disabled = false;
    el.btnConfirm.textContent = "Renomear e sincronizar";
  }

  openDialog(el.dialog);
  el.input?.focus();
  el.input?.select();
}

export function initFolderConflictDialog() {
  const el = getElements();
  if (!el.dialog) {
    return;
  }

  el.btnCancel?.addEventListener("click", () => {
    closeDialog(el.dialog);
  });

  el.form?.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    if (!activeConflict || !onConfirmRename) {
      closeDialog(el.dialog);
      return;
    }

    const newName = (el.input?.value || "").trim();
    if (!newName || newName === "." || newName === ".." || /[/\\]/.test(newName)) {
      setError(el, "Informe um nome de pasta válido (sem barras).");
      el.input?.focus();
      return;
    }

    setError(el, "");
    if (el.btnConfirm) {
      el.btnConfirm.disabled = true;
      el.btnConfirm.textContent = "Renomeando…";
    }

    try {
      await onConfirmRename(activeConflict, newName);
      closeDialog(el.dialog);
    } catch (err) {
      setError(el, err?.message || "Não foi possível renomear a pasta.");
      if (el.btnConfirm) {
        el.btnConfirm.disabled = false;
        el.btnConfirm.textContent = "Renomear e sincronizar";
      }
      el.input?.focus();
    }
  });
}
