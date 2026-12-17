export const STATE_META = {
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
  offline: {
    label: "Offline",
    badgeClass: "badge-paused",
    summary: "Sem conexão com a rede. Aguardando conectividade para sincronizar.",
  },
  error: {
    label: "Erro",
    badgeClass: "badge-error",
    summary: "Ocorreu um erro durante a sincronização.",
  },
  unauthenticated: {
    label: "Desconectado",
    badgeClass: "badge-unauth",
    summary: "Conecte sua conta Google em Configurações.",
  },
};

export const ACTION_LABELS = {
  upload: "Envio",
  download: "Download",
  export: "Exportação",
  folder_upload: "Pasta Enviada",
  folder_download: "Pasta Baixada",
  move: "Movido/Renomeado",
  trash_local: "Lixeira Local",
  trash_remote: "Lixeira Drive",
  conflict: "Conflito",
  warning: "Aviso",
  error: "Erro",
  sync: "Sincronizado",
};

export const MAX_PREVIEW_ROWS = 5;
export const MAX_ACTIVITY_ROWS = 100;
export const ACTIVITY_PAGE_SIZE = 20;

export const state = {
  status: null,
  config: null,
  activeView: "overview",
  activeFolderTab: "mydrive",
  foldersAccountId: "",
  activities: [],
  auditEntries: [],
  auditTotal: 0,
  auditLogPath: "",
  auditFilterAction: "",
  auditFilterAccount: "",
  auditFilterDate: "",
  auditFilterQuery: "",
  auditUsingFallback: false,
  auditSearchTimer: null,
  auditLoaded: false,
  savedSyncAllMyDrive: false,
  savedSyncRootFiles: false,
  savedSelected: new Map(),
  selectedFolders: new Map(),
  foldersLoaded: false,
  folderSearchQuery: "",
  pickerCurrent: "",
  pickerParent: "",
  toastTimer: null,
  eventSource: null,
  sseReconnectTimer: null,
  sseReconnectDelay: 1000,
  theme: "system",
  credentialsExpandedInitialized: false,
  restarting: false,
};

export function getAccountsList(snapshot = state.status) {
  if (!snapshot) {
    return [];
  }
  if (Array.isArray(snapshot.accounts) && snapshot.accounts.length > 0) {
    return snapshot.accounts;
  }
  if (snapshot.account_email) {
    return [
      {
        id: snapshot.account_email,
        email: snapshot.account_email,
        state: snapshot.state,
        current_file: snapshot.current_file || "",
        progress_done: snapshot.progress_done || 0,
        progress_total: snapshot.progress_total || 0,
        pending_count: snapshot.pending_count || 0,
        last_sync_at: snapshot.last_sync_at || null,
        last_error: snapshot.last_error || "",
        sync_all_my_drive: Boolean(state.config && state.config.sync_all_my_drive),
        sync_root_files: Boolean(state.config && state.config.sync_root_files),
        _legacyFallback: true,
      },
    ];
  }
  return [];
}

export function findAccountById(accountId, snapshot = state.status) {
  if (!accountId) {
    return null;
  }
  const accounts = getAccountsList(snapshot);
  return accounts.find((acc) => acc.id === accountId) || null;
}

export function hasCredentialsConfigured() {
  const credsPath = (state.config && state.config.credentials_path) || "";
  return Boolean(credsPath || (state.status && state.status.has_credentials));
}

export function getAccountSyncSettings(accountId) {
  const accounts = getAccountsList(state.status);
  const acc = accounts.find((item) => item.id === accountId);
  if (acc && !acc._legacyFallback) {
    return {
      sync_all_my_drive: Boolean(acc.sync_all_my_drive),
      sync_root_files: Boolean(acc.sync_root_files),
    };
  }
  if (state.config && Array.isArray(state.config.accounts)) {
    const cfgAcc = state.config.accounts.find((item) => item.id === accountId);
    if (cfgAcc) {
      return {
        sync_all_my_drive: Boolean(cfgAcc.sync_all_my_drive),
        sync_root_files: Boolean(cfgAcc.sync_root_files),
      };
    }
  }
  return {
    sync_all_my_drive: Boolean(state.config && state.config.sync_all_my_drive),
    sync_root_files: Boolean(state.config && state.config.sync_root_files),
  };
}
