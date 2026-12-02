import { closeDialog, openDialog } from "../ui.js";

let handlers = {
  onKeepLocal: null,
  onTrashLocal: null,
};

function getElements() {
  return {
    dialog: document.getElementById("unselect-dialog"),
    message: document.getElementById("unselect-message"),
    folderList: document.getElementById("unselect-folder-list"),
    btnKeep: document.getElementById("btn-keep-local"),
    btnTrash: document.getElementById("btn-trash-local"),
    btnCancel: document.getElementById("btn-unselect-cancel"),
  };
}

export function openUnselectDialog(removedFolders, callbacks = {}) {
  handlers = {
    onKeepLocal: callbacks.onKeepLocal || null,
    onTrashLocal: callbacks.onTrashLocal || null,
  };
  const el = getElements();
  if (el.folderList) {
    el.folderList.replaceChildren();
    for (const folder of removedFolders) {
      const li = document.createElement("li");
      li.textContent = folder.local_subdir || folder.name || folder.drive_id;
      el.folderList.appendChild(li);
    }
  }
  openDialog(el.dialog);
}

export function initUnselectDialog() {
  const el = getElements();
  if (!el.dialog) {
    return;
  }

  el.btnKeep?.addEventListener("click", async () => {
    closeDialog(el.dialog);
    if (handlers.onKeepLocal) {
      await handlers.onKeepLocal();
    }
  });

  el.btnTrash?.addEventListener("click", async () => {
    closeDialog(el.dialog);
    if (handlers.onTrashLocal) {
      await handlers.onTrashLocal();
    }
  });

  el.btnCancel?.addEventListener("click", () => {
    closeDialog(el.dialog);
  });
}
