import { apiJSON, apiRequest } from "../api.js";
import { openFolderConflictRenameDialog } from "../modals/folder-conflict.js";
import { openUnselectDialog } from "../modals/unselect-folders.js";
import {
  findAccountById,
  getAccountsList,
  getAccountSyncSettings,
  state,
} from "../state.js";
import { reconnectTargetAccount, showToast, smartTruncate } from "../ui.js";

let callbacks = {
  onConfigUpdated: () => {},
  onRefreshStatus: async () => {},
};

let lastRenderedConflictsKey = "";

function getElements() {
  return {
    accountPills: document.getElementById("folders-account-pills"),
    folderConflictsCard: document.getElementById("folder-conflicts-card"),
    folderConflictsBadge: document.getElementById("folder-conflicts-badge"),
    folderConflictsList: document.getElementById("folder-conflicts-list"),
    emptyState: document.getElementById("folders-empty-state"),
    workspace: document.getElementById("folders-workspace"),

    modeAll: document.getElementById("folders-mode-all"),
    modeSelective: document.getElementById("folders-mode-selective"),
    syncRootFilesToggle: document.getElementById("sync-root-files-toggle"),

    subtabButtons: Array.from(
      document.querySelectorAll('#view-folders .subtab-btn[data-folder-tab]')
    ),
    subpanels: {
      mydrive: document.getElementById("folder-panel-mydrive"),
      shared: document.getElementById("folder-panel-shared"),
    },

    searchInput: document.getElementById("folder-search-input"),
    btnForceFullSync: document.getElementById("btn-force-full-sync"),
    btnReload: document.getElementById("btn-reload-folders"),
    myDriveTree: document.getElementById("mydrive-tree"),
    sharedTree: document.getElementById("shared-tree"),

    dirtyBar: document.getElementById("folders-dirty-bar"),
    dirtySummary: document.getElementById("folders-dirty-summary"),
    btnDiscard: document.getElementById("btn-discard-folders"),
    btnApply: document.getElementById("btn-apply-folders"),
  };
}

function isSyncAllEnabled(el = getElements()) {
  return Boolean(el.modeAll && el.modeAll.checked);
}

function setSyncMode(syncAll, el = getElements()) {
  if (el.modeAll) {
    el.modeAll.checked = Boolean(syncAll);
  }
  if (el.modeSelective) {
    el.modeSelective.checked = !syncAll;
  }
}

async function resolveFolderConflictRequest(conflict, action, newName = "") {
  const endpoint = conflict.account_id
    ? `/api/v1/accounts/${encodeURIComponent(conflict.account_id)}/folder-conflicts/${encodeURIComponent(conflict.id)}/resolve`
    : `/api/v1/folder-conflicts/${encodeURIComponent(conflict.id)}/resolve`;
  const payload = { action };
  if (newName) {
    payload.new_name = newName;
  }
  await apiRequest(endpoint, {
    method: "POST",
    body: JSON.stringify(payload),
  });
}

export function renderFolderConflicts(snapshot = state.status) {
  const el = getElements();
  if (!el.folderConflictsCard || !el.folderConflictsList) {
    return;
  }
  const allConflicts = Array.isArray(snapshot?.folder_conflicts)
    ? snapshot.folder_conflicts
    : [];
  const activeAccountId = state.foldersAccountId || "";
  const conflicts = activeAccountId
    ? allConflicts.filter(
        (c) => !c.account_id || c.account_id === activeAccountId
      )
    : allConflicts;

  const hasConflicts = conflicts.length > 0;
  el.folderConflictsCard.classList.toggle("hidden", !hasConflicts);
  if (!hasConflicts) {
    if (lastRenderedConflictsKey !== "") {
      lastRenderedConflictsKey = "";
      el.folderConflictsList.replaceChildren();
    }
    return;
  }

  const renderKey = conflicts
    .map(
      (c) =>
        `${c.id}|${c.account_id || ""}|${c.local_subdir || ""}|${c.remote_drive_id || ""}`
    )
    .join(";");
  if (renderKey === lastRenderedConflictsKey) {
    return;
  }
  lastRenderedConflictsKey = renderKey;

  if (el.folderConflictsBadge) {
    el.folderConflictsBadge.textContent =
      conflicts.length === 1
        ? "1 pendente"
        : `${conflicts.length} pendentes`;
  }

  const fragment = document.createDocumentFragment();
  for (const conflict of conflicts) {
    const item = document.createElement("div");
    item.className = "folder-conflict-item";

    const header = document.createElement("div");
    header.className = "folder-conflict-header";

    const title = document.createElement("strong");
    title.className = "folder-conflict-title";
    title.textContent = conflict.folder_name || conflict.local_subdir;
    header.appendChild(title);

    if (conflict.account_email) {
      const acctBadge = document.createElement("span");
      acctBadge.className = "badge badge-neutral";
      acctBadge.textContent = conflict.account_email;
      header.appendChild(acctBadge);
    }

    const pathEl = document.createElement("div");
    pathEl.className = "folder-conflict-path";
    pathEl.textContent = conflict.local_subdir || conflict.local_rel_path;

    const desc = document.createElement("p");
    desc.className = "folder-conflict-desc";
    desc.textContent =
      "Já existe uma pasta com este nome no Google Drive (não selecionada). Renomeie a pasta local para criá-la como nova pasta na nuvem ou sincronize a pasta remota existente.";

    const actions = document.createElement("div");
    actions.className = "folder-conflict-actions";

    const btnRename = document.createElement("button");
    btnRename.type = "button";
    btnRename.className = "btn btn-secondary btn-sm";
    btnRename.textContent = "Renomear pasta local";
    btnRename.addEventListener("click", () => {
      openFolderConflictRenameDialog(conflict, {
        onConfirmRename: async (targetConflict, newName) => {
          await resolveFolderConflictRequest(
            targetConflict,
            "rename_local",
            newName
          );
          showToast(
            `Pasta renomeada para "${newName}". Sincronização iniciada.`,
            "success"
          );
          await callbacks.onRefreshStatus();
          setTimeout(() => {
            loadFoldersView({ force: true }).catch(() => {});
          }, 600);
        },
      });
    });

    const btnSyncExisting = document.createElement("button");
    btnSyncExisting.type = "button";
    btnSyncExisting.className = "btn btn-primary btn-sm";
    btnSyncExisting.textContent = "Sincronizar pasta existente";
    btnSyncExisting.addEventListener("click", async () => {
      btnSyncExisting.disabled = true;
      btnRename.disabled = true;
      btnSyncExisting.textContent = "Sincronizando…";
      try {
        await resolveFolderConflictRequest(conflict, "sync_existing");
        showToast(
          `Pasta existente "${conflict.folder_name}" adicionada à sincronização.`,
          "success"
        );
        await callbacks.onRefreshStatus();
        await loadFoldersView({ force: true });
      } catch (err) {
        btnSyncExisting.disabled = false;
        btnRename.disabled = false;
        btnSyncExisting.textContent = "Sincronizar pasta existente";
        showToast(`Erro ao resolver conflito: ${err.message}`, "error");
      }
    });

    actions.append(btnRename, btnSyncExisting);
    item.append(header, pathEl, desc, actions);
    fragment.appendChild(item);
  }

  el.folderConflictsList.replaceChildren(fragment);
}

export function switchFolderTab(folderTab) {
  state.activeFolderTab = folderTab;
  const el = getElements();
  for (const btn of el.subtabButtons) {
    const isActive = btn.dataset.folderTab === folderTab;
    btn.classList.toggle("active", isActive);
    btn.setAttribute("aria-selected", isActive ? "true" : "false");
  }
  for (const [name, panel] of Object.entries(el.subpanels)) {
    panel?.classList.toggle("hidden", name !== folderTab);
  }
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
  if (!container) {
    return;
  }
  const ul = container.querySelector(":scope > ul.tree-list");
  if (!ul) {
    return;
  }
  const syncAllActive = !isSharedSection && isSyncAllEnabled();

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
  const el = getElements();
  if (isSyncAllEnabled(el) !== Boolean(state.savedSyncAllMyDrive)) {
    return true;
  }
  if (
    Boolean(el.syncRootFilesToggle?.checked) !==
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

function updateDirtyBar() {
  const el = getElements();
  if (!el.dirtyBar) {
    return;
  }
  const hasAccount = getAccountsList(state.status).length > 0;
  el.dirtyBar.classList.toggle("hidden", !hasAccount);
  if (!hasAccount) {
    return;
  }

  const dirty = hasPendingSelectionChanges();
  el.dirtyBar.classList.toggle("is-dirty", dirty);

  if (el.btnApply) {
    el.btnApply.disabled = !dirty;
  }
  if (el.btnDiscard) {
    el.btnDiscard.classList.toggle("hidden", !dirty);
  }

  if (!el.dirtySummary) {
    return;
  }
  if (!dirty) {
    el.dirtySummary.textContent = "Seleção aplicada — todas as alterações salvas";
    return;
  }

  const syncAll = isSyncAllEnabled(el);
  const count = state.selectedFolders.size;
  if (syncAll) {
    el.dirtySummary.textContent =
      count > 0
        ? `Todo o Meu Drive + ${count} pasta(s) compartilhada(s)`
        : "Todo o Meu Drive selecionado";
  } else {
    el.dirtySummary.textContent =
      count === 1
        ? "1 pasta selecionada — alterações não aplicadas"
        : `${count} pastas selecionadas — alterações não aplicadas`;
  }
}

function updateSyncAllUI() {
  const el = getElements();
  const allEnabled = isSyncAllEnabled(el);
  const hasAccount = Boolean(state.foldersAccountId);
  if (el.syncRootFilesToggle) {
    el.syncRootFilesToggle.disabled = allEnabled || !hasAccount;
  }
  el.myDriveTree?.classList.toggle("is-disabled", allEnabled);
  syncTreeBranchUI(el.myDriveTree, false, false);
  updateDirtyBar();
}

function applyTreeFilterToContainer(container, query) {
  if (!container) {
    return;
  }
  const ul = container.querySelector(":scope > ul.tree-list");
  if (!ul) {
    return;
  }

  const filterList = (listEl) => {
    let anyVisible = false;
    for (const li of listEl.children) {
      if (li.tagName !== "LI") {
        continue;
      }
      const name = (li.dataset.name || "").toLowerCase();
      const selfMatches = !query || name.includes(query);
      const childrenWrap = li.querySelector(":scope > .tree-children-wrap");
      const childUl = childrenWrap?.querySelector(":scope > ul.tree-list");
      const childMatches = childUl ? filterList(childUl) : false;

      const visible = selfMatches || childMatches;
      li.classList.toggle("hidden", !visible);
      if (visible) {
        anyVisible = true;
      }
    }
    return anyVisible;
  };

  filterList(ul);
}

function applyFolderSearch() {
  const el = getElements();
  const q = state.folderSearchQuery.trim().toLowerCase();
  applyTreeFilterToContainer(el.myDriveTree, q);
  applyTreeFilterToContainer(el.sharedTree, q);
}

function renderTreeMessage(container, text) {
  if (!container) {
    return;
  }
  container.replaceChildren();
  const msg = document.createElement("p");
  msg.className = "muted";
  msg.textContent = text;
  container.appendChild(msg);
}

function isAuthError(err) {
  if (!err) {
    return false;
  }
  if (err.status === 401) {
    return true;
  }
  const msg = String(err.message || "").toLowerCase();
  return (
    msg.includes("invalid_grant") ||
    msg.includes("token expired") ||
    msg.includes("not authenticated") ||
    msg.includes("não autenticada") ||
    msg.includes("sessão expirada")
  );
}

function renderTreeReconnectPrompt(container, account) {
  if (!container) {
    return;
  }
  container.replaceChildren();
  const box = document.createElement("div");
  box.className = "empty-state";

  const title = document.createElement("p");
  title.className = "muted";
  const label = (account && (account.email || account.id)) || "esta conta";
  title.textContent = `A sessão de ${label} expirou ou foi revogada. Reconecte a conta para gerenciar as pastas.`;

  const btn = document.createElement("button");
  btn.type = "button";
  btn.className = "btn btn-primary btn-sm";
  btn.textContent = "Reconectar";
  btn.addEventListener("click", () => reconnectTargetAccount(account));

  box.append(title, btn);
  container.appendChild(box);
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

function renderTreeStatusNode(container, text) {
  if (!container) {
    return;
  }
  container.replaceChildren();
  const wrap = document.createElement("div");
  wrap.className = "tree-children";
  const msg = document.createElement("p");
  msg.className = "tree-status-node muted";
  msg.textContent = text;
  wrap.appendChild(msg);
  container.appendChild(wrap);
}

function renderFolderBranch(
  container,
  folders,
  isSharedSection,
  isNested,
  parentPath = "",
  ancestorRecursive = false
) {
  if (!container) {
    return;
  }
  container.replaceChildren();
  if (!folders.length) {
    if (isNested) {
      renderTreeStatusNode(container, "Sem subpastas.");
    } else {
      const empty = document.createElement("p");
      empty.className = "muted";
      empty.textContent = isSharedSection
        ? "Nenhuma pasta compartilhada encontrada."
        : "Nenhuma pasta encontrada na raiz do Meu Drive.";
      container.appendChild(empty);
    }
    return;
  }

  const el = getElements();
  const ul = document.createElement("ul");
  ul.className = isNested ? "tree-list tree-children" : "tree-list";
  const syncAllActive = !isSharedSection && isSyncAllEnabled(el);

  for (const folder of folders) {
    const currentPath = parentPath ? `${parentPath}/${folder.name}` : folder.name;
    const inherited = ancestorRecursive || syncAllActive;

    const li = document.createElement("li");
    li.dataset.driveId = folder.drive_id;
    li.dataset.path = currentPath;
    li.dataset.name = folder.name || "";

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
          renderTreeStatusNode(childrenWrap, "Carregando…");
          try {
            const qs = new URLSearchParams({
              parent_id: folder.drive_id,
              shared: isSharedSection ? "true" : "false",
            });
            const activeAcct = findAccountById(state.foldersAccountId);
            if (
              state.foldersAccountId &&
              (!activeAcct || !activeAcct._legacyFallback)
            ) {
              qs.set("account", state.foldersAccountId);
            }
            const kids = await apiRequest(
              `/api/v1/folders/remote?${qs.toString()}`
            );
            const currentSel = state.selectedFolders.get(folder.drive_id);
            const childAncestorRecursive =
              ancestorRecursive ||
              Boolean(currentSel && currentSel.recursive) ||
              (!isSharedSection && isSyncAllEnabled());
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
            applyFolderSearch();
            loaded = true;
          } catch (err) {
            renderTreeStatusNode(childrenWrap, `Falha ao carregar: ${err.message}`);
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
      updateDirtyBar();
    });

    const nameSpan = document.createElement("span");
    nameSpan.className = "tree-folder-name";
    nameSpan.textContent = smartTruncate(folder.name || "", 44);
    nameSpan.title = folder.name || "";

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
      updateDirtyBar();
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
  const syncAll = isSyncAllEnabled();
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
  const el = getElements();
  const prevApplyLabel = el.btnApply ? el.btnApply.textContent : "";
  if (el.btnApply) {
    el.btnApply.disabled = true;
    el.btnApply.textContent = "Aplicando...";
  }
  if (el.btnDiscard) {
    el.btnDiscard.disabled = true;
  }
  try {
    const syncAll = isSyncAllEnabled(el);
    const syncRootFiles = Boolean(el.syncRootFilesToggle?.checked);
    const accountId = state.foldersAccountId;
    const activeAcct = findAccountById(accountId);
    const useAccountRoute = Boolean(
      accountId && (!activeAcct || !activeAcct._legacyFallback)
    );

    const saveGlobalSyncConfig = async () => {
      const base = state.config || (await apiRequest("/api/v1/config"));
      const next = {
        ...base,
        sync_all_my_drive: syncAll,
        sync_root_files: syncRootFiles,
      };
      const updated = await apiJSON("/api/v1/config", "PUT", next);
      state.config = updated;
      callbacks.onConfigUpdated(updated);
    };

    if (useAccountRoute) {
      try {
        const updatedAcct = await apiJSON(
          `/api/v1/accounts/${encodeURIComponent(accountId)}/sync-settings`,
          "PUT",
          {
            sync_all_my_drive: syncAll,
            sync_root_files: syncRootFiles,
          }
        );
        if (state.status && Array.isArray(state.status.accounts)) {
          const idx = state.status.accounts.findIndex((a) => a.id === accountId);
          if (idx >= 0 && updatedAcct && updatedAcct.id) {
            state.status.accounts[idx] = updatedAcct;
          }
        }
        if (state.config && Array.isArray(state.config.accounts)) {
          const cfgIdx = state.config.accounts.findIndex(
            (a) => a.id === accountId
          );
          if (cfgIdx >= 0) {
            state.config.accounts[cfgIdx].sync_all_my_drive = syncAll;
            state.config.accounts[cfgIdx].sync_root_files = syncRootFiles;
          }
        }
      } catch (err) {
        if (err.status === 404 || err.status === 501) {
          await saveGlobalSyncConfig();
        } else {
          throw err;
        }
      }
    } else {
      await saveGlobalSyncConfig();
    }

    const folders = Array.from(state.selectedFolders.values()).map((item) => ({
      ...item,
      recursive: Boolean(item.recursive),
    }));

    const selectedURL = useAccountRoute
      ? `/api/v1/folders/selected?account=${encodeURIComponent(accountId)}`
      : "/api/v1/folders/selected";

    await apiJSON(selectedURL, "PUT", {
      folders,
      trash_unselected: Boolean(trashUnselected),
    });

    state.savedSyncAllMyDrive = syncAll;
    state.savedSyncRootFiles = syncRootFiles;
    state.savedSelected.clear();
    for (const f of folders) {
      state.savedSelected.set(f.drive_id, { ...f });
    }
    updateDirtyBar();
    showToast("Seleção de pastas aplicada com sucesso.", "success");
  } catch (err) {
    showToast(`Erro ao aplicar seleção: ${err.message}`, "error");
  } finally {
    if (el.btnApply) {
      el.btnApply.textContent = prevApplyLabel || "Aplicar Seleção";
    }
    if (el.btnDiscard) {
      el.btnDiscard.disabled = false;
    }
    updateDirtyBar();
  }
}

export function renderFolderAccountPills() {
  const el = getElements();
  const accounts = getAccountsList(state.status);
  if (!el.accountPills) {
    return;
  }

  el.accountPills.replaceChildren();
  const hidePills = accounts.length <= 1;
  el.accountPills.classList.toggle("hidden", hidePills);

  if (accounts.length > 0) {
    const stillExists = accounts.some((a) => a.id === state.foldersAccountId);
    if (!stillExists) {
      state.foldersAccountId = accounts[0].id;
      state.foldersLoaded = false;
    }
  } else {
    state.foldersAccountId = "";
    state.foldersLoaded = false;
  }

  if (hidePills) {
    return;
  }

  for (const acc of accounts) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "account-pill";
    const isActive = acc.id === state.foldersAccountId;
    btn.classList.toggle("active", isActive);
    btn.setAttribute("aria-pressed", isActive ? "true" : "false");
    btn.textContent = acc.email || acc.id;
    btn.addEventListener("click", () => {
      if (state.foldersAccountId === acc.id) {
        return;
      }
      state.foldersAccountId = acc.id;
      state.foldersLoaded = false;
      renderFolderAccountPills();
      loadFoldersView();
    });
    el.accountPills.appendChild(btn);
  }
}

export async function loadFoldersView() {
  const el = getElements();
  const accounts = getAccountsList(state.status);

  renderFolderAccountPills();

  if (!accounts.length) {
    el.emptyState?.classList.remove("hidden");
    el.workspace?.classList.add("hidden");
    el.dirtyBar?.classList.add("hidden");
    return;
  }

  el.emptyState?.classList.add("hidden");
  el.workspace?.classList.remove("hidden");

  const targetAccount =
    findAccountById(state.foldersAccountId) || accounts[0];
  state.foldersAccountId = targetAccount.id;
  const targetAccountId = targetAccount.id;
  renderFolderConflicts(state.status);

  state.foldersLoaded = false;
  state.savedSelected.clear();
  state.selectedFolders.clear();
  setSyncMode(false, el);
  if (el.syncRootFilesToggle) {
    el.syncRootFilesToggle.checked = false;
    el.syncRootFilesToggle.disabled = true;
  }
  if (el.modeAll) el.modeAll.disabled = true;
  if (el.modeSelective) el.modeSelective.disabled = true;
  el.myDriveTree?.classList.remove("is-disabled");
  updateDirtyBar();

  if (targetAccount.state === "unauthenticated") {
    renderTreeReconnectPrompt(el.myDriveTree, targetAccount);
    renderTreeReconnectPrompt(el.sharedTree, targetAccount);
    return;
  }

  renderTreeMessage(el.myDriveTree, "Carregando pastas do Meu Drive…");
  renderTreeMessage(el.sharedTree, "Carregando pastas compartilhadas…");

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
    setSyncMode(state.savedSyncAllMyDrive, el);
    if (el.syncRootFilesToggle) {
      el.syncRootFilesToggle.checked = state.savedSyncRootFiles;
    }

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

    if (el.modeAll) el.modeAll.disabled = false;
    if (el.modeSelective) el.modeSelective.disabled = false;
    state.foldersLoaded = true;
    updateSyncAllUI();
    applyFolderSearch();
  } catch (err) {
    if (state.foldersAccountId !== targetAccountId) {
      return;
    }
    if (isAuthError(err)) {
      renderTreeReconnectPrompt(el.myDriveTree, targetAccount);
      renderTreeReconnectPrompt(el.sharedTree, targetAccount);
      showToast(
        "Sessão expirada ou revogada — reconecte sua conta para listar as pastas.",
        "error"
      );
      return;
    }
    const msg = `Erro ao carregar pastas remotas: ${err.message}`;
    renderTreeMessage(el.myDriveTree, msg);
    renderTreeMessage(el.sharedTree, msg);
    showToast(msg, "error");
  }
}

export function initFolders(opts = {}) {
  callbacks = { ...callbacks, ...opts };
  const el = getElements();

  for (const btn of el.subtabButtons) {
    btn.addEventListener("click", () => {
      switchFolderTab(btn.dataset.folderTab);
    });
  }

  el.modeAll?.addEventListener("change", updateSyncAllUI);
  el.modeSelective?.addEventListener("change", updateSyncAllUI);
  el.syncRootFilesToggle?.addEventListener("change", updateDirtyBar);

  el.searchInput?.addEventListener("input", () => {
    state.folderSearchQuery = el.searchInput.value;
    applyFolderSearch();
  });

  el.btnForceFullSync?.addEventListener("click", async () => {
    const btn = el.btnForceFullSync;
    const accountId = getActiveFoldersAccountId();
    const url = accountId
      ? `/api/v1/accounts/${encodeURIComponent(accountId)}/sync?full=true`
      : "/api/v1/sync/now?full=true";
    btn.disabled = true;
    try {
      await apiRequest(url, { method: "POST" });
      showToast("Sincronização completa iniciada.", "success");
    } catch (err) {
      showToast(err.message || "Erro ao iniciar sincronização completa.", "error");
    } finally {
      btn.disabled = false;
    }
  });

  el.btnReload?.addEventListener("click", () => {
    loadFoldersView();
  });

  el.btnDiscard?.addEventListener("click", () => {
    setSyncMode(state.savedSyncAllMyDrive, el);
    if (el.syncRootFilesToggle) {
      el.syncRootFilesToggle.checked = state.savedSyncRootFiles;
    }
    state.selectedFolders.clear();
    for (const [id, item] of state.savedSelected.entries()) {
      state.selectedFolders.set(id, { ...item });
    }
    updateSyncAllUI();
    syncTreeBranchUI(el.sharedTree, true, false);
  });

  el.btnApply?.addEventListener("click", () => {
    const removed = findUncheckedFolders();
    if (removed.length > 0) {
      openUnselectDialog(removed, {
        onKeepLocal: () => commitFolderSelection(false),
        onTrashLocal: () => commitFolderSelection(true),
      });
      return;
    }
    commitFolderSelection(false);
  });
}
