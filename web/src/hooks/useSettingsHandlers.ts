// file: web/src/hooks/useSettingsHandlers.ts
// guid: b8c9d0e1-f2a3-4567-bcde-678901234567

import { ChangeEvent, Dispatch, MutableRefObject, SetStateAction } from 'react';
import { NavigateFunction } from 'react-router';
import * as api from '../services/api';
import type { SecretStatus } from '../services/configView';
import type { SettingsState } from '../modules/books/pages/settingsState';
import { saveMetadataSources } from '../utils/metadataSources';
import { clearInstanceSecret, setInstanceSecret } from '../services/coreIntegrations';

/** Where the OpenAI key lives since the F7-09 flip (R12): the ai/openai instance's api_key. */
const OPENAI_KIND = 'ai';
const OPENAI_INSTANCE = 'openai';
const OPENAI_KEY_FIELD = 'api_key';
import { useImportFolderHandlers } from './useImportFolderHandlers';
import { useBackupHandlers } from './useBackupHandlers';
import { useSignInRequiredForAction, type SignInRequiredGate } from './useSignInRequiredForAction';
import { useMetadataSourceHandlers } from './useMetadataSourceHandlers';
import { sanitizeSettingsImportWithReport } from '../utils/sanitizeSettingsImport';
import { pagePaths } from '../lib/pagePaths';

// ---------------------------------------------------------------------------
// Local types
// ---------------------------------------------------------------------------

export type { SettingsState };

/**
 * ScanStatus is the one definition of an import-path scan row's state. The
 * settings components import it rather than redeclaring it: a local copy of the
 * union that lacks a status compiles fine and renders that status as nothing.
 *
 * `interrupted` is neutral, not a failure: the operation stopped without
 * finishing and `message` says whether and when it resumes. `message` is set
 * only on `interrupted` and `error` rows.
 */
export interface ScanStatus {
  status: 'scanning' | 'complete' | 'error' | 'cancelled' | 'interrupted';
  scanned: number;
  total: number;
  operationId?: string;
  errors?: string[];
  message?: string;
}

export interface ScanErrorTarget {
  path: string;
  errors: string[];
}

interface Blocker {
  state: 'idle' | 'blocked';
  proceed: (() => void) | null;
  reset: (() => void) | null;
}

// ---------------------------------------------------------------------------
// Hook parameter interface
// ---------------------------------------------------------------------------

export interface UseSettingsHandlersParams {
  settings: SettingsState;
  setSettings: Dispatch<SetStateAction<SettingsState>>;
  setSaved: Dispatch<SetStateAction<boolean>>;
  setOpenaiKeyStatus: Dispatch<SetStateAction<SecretStatus | undefined>>;
  setConfigLoaded: Dispatch<SetStateAction<boolean>>;
  setDedupConfig: Dispatch<SetStateAction<api.DedupConfig>>;
  setEmbeddingConfig: Dispatch<SetStateAction<api.EmbeddingConfig>>;
  setMetadataScoringConfig: Dispatch<SetStateAction<api.MetadataScoringConfig>>;
  setMaintenanceConfig: Dispatch<SetStateAction<api.MaintenanceConfig>>;
  setScheduledConfig: Dispatch<SetStateAction<api.ScheduledTasksConfig | null>>;
  setToolsConfig: Dispatch<SetStateAction<api.ToolsConfig>>;
  setLibraryPathError: Dispatch<SetStateAction<string | null>>;
  setOpenaiKeyError: Dispatch<SetStateAction<string | null>>;
  setExtensionsError: Dispatch<SetStateAction<string | null>>;
  setExcludePatternError: Dispatch<SetStateAction<string | null>>;
  setImportFolders: Dispatch<SetStateAction<api.ImportPath[]>>;
  setScanStatuses: Dispatch<SetStateAction<Record<number, ScanStatus>>>;
  setCancelScanTarget: Dispatch<SetStateAction<api.ImportPath | null>>;
  setScanErrorTarget: Dispatch<SetStateAction<ScanErrorTarget | null>>;
  setBackups: Dispatch<SetStateAction<api.BackupInfo[]>>;
  setBackupNotice: Dispatch<
    SetStateAction<{ severity: 'success' | 'error' | 'info'; message: string } | null>
  >;
  setBackupsLoading: Dispatch<SetStateAction<boolean>>;
  setRestoreTarget: Dispatch<SetStateAction<api.BackupInfo | null>>;
  setRestoreDialogOpen: Dispatch<SetStateAction<boolean>>;
  setRestoreInProgress: Dispatch<SetStateAction<boolean>>;
  setDeleteBackupTarget: Dispatch<SetStateAction<api.BackupInfo | null>>;
  setDeleteBackupInProgress: Dispatch<SetStateAction<boolean>>;
  setCreateBackupInProgress: Dispatch<SetStateAction<boolean>>;
  setOpenaiTestState: Dispatch<
    SetStateAction<{
      status: 'idle' | 'loading' | 'success' | 'error';
      message?: string;
      model?: string;
    }>
  >;
  setSavedSnapshot: Dispatch<SetStateAction<string>>;
  setSourceTestStatus: Dispatch<
    SetStateAction<
      Record<
        string,
        { testing: boolean; result?: { success: boolean; message?: string; error?: string } }
      >
    >
  >;
  setExpandedSource: Dispatch<SetStateAction<string | null>>;
  setBrowserOpen: Dispatch<SetStateAction<boolean>>;
  setSelectedPath: Dispatch<SetStateAction<string | null>>;
  setAddFolderDialogOpen: Dispatch<SetStateAction<boolean>>;
  setNewFolderPath: Dispatch<SetStateAction<string>>;
  setShowFolderBrowser: Dispatch<SetStateAction<boolean>>;
  setImportDialogOpen: Dispatch<SetStateAction<boolean>>;
  setImportPayload: Dispatch<SetStateAction<Partial<api.Config> | null>>;
  setImportFileName: Dispatch<SetStateAction<string>>;
  setImportNotice: Dispatch<SetStateAction<string | null>>;
  setExportInProgress: Dispatch<SetStateAction<boolean>>;
  setImportInProgress: Dispatch<SetStateAction<boolean>>;
  setExtensionsInput: Dispatch<SetStateAction<string>>;
  setExcludePatternInput: Dispatch<SetStateAction<string>>;
  openaiKeyStatus: SecretStatus | undefined;
  configLoaded: boolean;
  navigate: NavigateFunction;
  scanIntervalsRef: MutableRefObject<Record<number, number>>;
  isUnmountedRef: MutableRefObject<boolean>;
  timeoutRef: MutableRefObject<ReturnType<typeof setTimeout> | null>;
  restoreTarget: api.BackupInfo | null;
  restoreVerify: boolean;
  deleteBackupTarget: api.BackupInfo | null;
  cancelScanTarget: api.ImportPath | null;
  scanStatuses: Record<number, ScanStatus>;
  importPayload: Partial<api.Config> | null;
  importFileName: string;
  savedSettings: SettingsState | null;
  /** Why the metadata instances could not be read at load; the sources are then not saved. */
  metadataSourcesError?: string | null;
  extensionsInput: string;
  excludePatternInput: string;
  newFolderPath: string;
  selectedPath: string | null;
  blocker: Blocker;
  dedupConfig: api.DedupConfig;
  embeddingConfig: api.EmbeddingConfig;
  metadataScoringConfig: api.MetadataScoringConfig;
  maintenanceConfig: api.MaintenanceConfig;
  scheduledConfig: api.ScheduledTasksConfig | null;
  toolsConfig: api.ToolsConfig;
  importInputRef: MutableRefObject<HTMLInputElement | null>;
  loadConfig: () => Promise<void>;
  initialSettings: SettingsState;
}

// ---------------------------------------------------------------------------
// Hook return type
// ---------------------------------------------------------------------------

export interface UseSettingsHandlersReturn {
  /** SEC5-8 gate shared by the import-path add and backup-restore dialogs. */
  signInGate: SignInRequiredGate;
  normalizeExtension: (value: string) => string;
  isValidOpenAIKey: (value: string) => boolean;
  handleChange: (field: string, value: string | boolean | number | string[]) => void;
  handleDedupChange: (patch: Partial<api.DedupConfig>) => void;
  handleEmbeddingChange: (patch: Partial<api.EmbeddingConfig>) => void;
  handleMetadataScoringChange: (patch: Partial<api.MetadataScoringConfig>) => void;
  handleMaintenanceChange: (patch: Partial<api.MaintenanceConfig>) => void;
  handleScheduledChange: (patch: Partial<api.ScheduledTasksConfig>) => void;
  handleToolsChange: (patch: Partial<api.ToolsConfig>) => void;
  handleBrowseLibraryPath: () => void;
  handleBrowserSelect: (path: string, isDir: boolean) => void;
  handleBrowserConfirm: () => void;
  handleBrowserCancel: () => void;
  loadImportFolders: () => Promise<void>;
  handleAddImportFolder: () => Promise<void>;
  handleRemoveImportFolder: (id: number) => Promise<void>;
  handleScanImportFolder: (folder: api.ImportPath) => Promise<void>;
  handleRequestCancelScan: (folder: api.ImportPath) => void;
  handleConfirmCancelScan: () => Promise<void>;
  handleViewScanErrors: (folder: api.ImportPath, status: ScanStatus) => void;
  loadBackups: () => Promise<void>;
  handleCreateBackup: () => Promise<void>;
  handleRequestRestore: (backup: api.BackupInfo) => void;
  handleConfirmRestore: () => Promise<void>;
  handleRequestDeleteBackup: (backup: api.BackupInfo) => void;
  handleConfirmDeleteBackup: () => Promise<void>;
  handleFolderBrowserSelect: (path: string, isDir: boolean) => void;
  handleSourceToggle: (sourceId: string) => void;
  handleTestMetadataSource: (sourceId: string) => Promise<void>;
  handleCredentialChange: (sourceId: string, field: string, value: string) => void;
  handleToggleClearCredential: (sourceId: string, field: string) => void;
  handleSourceReorder: (sourceId: string, direction: 'up' | 'down') => void;
  handleSave: () => Promise<boolean>;
  handleReset: () => void;
  handleAddExtension: () => void;
  handleRemoveExtension: (extension: string) => void;
  handleAddExcludePattern: () => void;
  handleRemoveExcludePattern: (pattern: string) => void;
  handleTestAIConnection: () => Promise<void>;
  handleExportSettings: () => Promise<void>;
  handleImportClick: () => void;
  handleImportFileChange: (event: ChangeEvent<HTMLInputElement>) => Promise<void>;
  handleConfirmImport: () => Promise<void>;
  handleSaveAndNavigate: () => Promise<void>;
  handleDiscardNavigation: () => void;
  handleCancelNavigation: () => void;
  handleClearOpenAIKey: () => void;
}

// ---------------------------------------------------------------------------
// Hook implementation
// ---------------------------------------------------------------------------

export function useSettingsHandlers(params: UseSettingsHandlersParams): UseSettingsHandlersReturn {
  const {
    settings,
    setSettings,
    setSaved,
    setOpenaiKeyStatus,
    setConfigLoaded: _setConfigLoaded,
    setDedupConfig,
    setEmbeddingConfig,
    setMetadataScoringConfig,
    setMaintenanceConfig,
    setScheduledConfig,
    setToolsConfig,
    setLibraryPathError,
    setOpenaiKeyError,
    setExtensionsError,
    setExcludePatternError,
    setImportFolders,
    setScanStatuses,
    setCancelScanTarget,
    setScanErrorTarget,
    setBackups,
    setBackupNotice,
    setBackupsLoading,
    setRestoreTarget,
    setRestoreDialogOpen,
    setRestoreInProgress,
    setDeleteBackupTarget,
    setDeleteBackupInProgress,
    setCreateBackupInProgress,
    setOpenaiTestState,
    setSavedSnapshot,
    setSourceTestStatus,
    setExpandedSource: _setExpandedSource,
    setBrowserOpen,
    setSelectedPath,
    setAddFolderDialogOpen,
    setNewFolderPath,
    setShowFolderBrowser,
    setImportDialogOpen,
    setImportPayload,
    setImportFileName,
    setImportNotice,
    setExportInProgress,
    setImportInProgress,
    setExtensionsInput,
    setExcludePatternInput,
    openaiKeyStatus,
    configLoaded,
    navigate,
    scanIntervalsRef,
    isUnmountedRef,
    timeoutRef,
    restoreTarget,
    restoreVerify,
    deleteBackupTarget,
    cancelScanTarget,
    scanStatuses,
    importPayload,
    savedSettings,
    metadataSourcesError = null,
    extensionsInput,
    excludePatternInput,
    newFolderPath,
    selectedPath,
    blocker,
    dedupConfig,
    embeddingConfig,
    metadataScoringConfig,
    maintenanceConfig,
    scheduledConfig,
    toolsConfig,
    importInputRef,
    loadConfig,
    initialSettings,
  } = params;

  // -------------------------------------------------------------------------
  // Utility
  // -------------------------------------------------------------------------

  const normalizeExtension = (value: string): string => {
    const trimmed = value.trim();
    if (!trimmed) return '';
    const withDot = trimmed.startsWith('.') ? trimmed : `.${trimmed}`;
    return withDot.toLowerCase();
  };

  const isValidOpenAIKey = (value: string): boolean => {
    if (!value) return true;
    return /^sk-[A-Za-z0-9_-]{8,}$/.test(value);
  };

  // -------------------------------------------------------------------------
  // Settings change handlers
  // -------------------------------------------------------------------------

  const handleChange = (field: string, value: string | boolean | number | string[]) => {
    setSettings((prev) => ({ ...prev, [field]: value }));
    setSaved(false);
    if (field === 'libraryPath') {
      setLibraryPathError(null);
    }
    if (field === 'openaiApiKey') {
      setOpenaiKeyError(null);
      setOpenaiTestState({ status: 'idle' });
    }
  };

  const handleDedupChange = (patch: Partial<api.DedupConfig>) => {
    setDedupConfig((prev) => ({ ...prev, ...patch }));
    setSaved(false);
  };

  const handleEmbeddingChange = (patch: Partial<api.EmbeddingConfig>) => {
    setEmbeddingConfig((prev) => ({ ...prev, ...patch }));
    setSaved(false);
  };

  const handleMetadataScoringChange = (patch: Partial<api.MetadataScoringConfig>) => {
    setMetadataScoringConfig((prev) => ({ ...prev, ...patch }));
    setSaved(false);
  };

  const handleMaintenanceChange = (patch: Partial<api.MaintenanceConfig>) => {
    setMaintenanceConfig((prev) => ({ ...prev, ...patch }));
    setSaved(false);
  };

  const handleScheduledChange = (patch: Partial<api.ScheduledTasksConfig>) => {
    setScheduledConfig((prev) => (prev ? { ...prev, ...patch } : null));
    setSaved(false);
  };

  const handleToolsChange = (patch: Partial<api.ToolsConfig>) => {
    setToolsConfig((prev) => ({ ...prev, ...patch }));
    setSaved(false);
  };

  // -------------------------------------------------------------------------
  // Library path browser
  // -------------------------------------------------------------------------

  const handleBrowseLibraryPath = () => {
    setSelectedPath(settings.libraryPath);
    setBrowserOpen(true);
  };

  const handleBrowserSelect = (path: string, isDir: boolean) => {
    if (isDir) {
      setSelectedPath(path);
    }
  };

  const handleBrowserConfirm = () => {
    if (selectedPath) {
      handleChange('libraryPath', selectedPath);
    }
    setBrowserOpen(false);
  };

  const handleBrowserCancel = () => {
    setBrowserOpen(false);
    setSelectedPath(null);
  };

  // -------------------------------------------------------------------------
  // Import folder management
  // -------------------------------------------------------------------------

  // One SEC5-8 gate for the import-path add and the backup restore dialogs.
  const signInGate = useSignInRequiredForAction();

  // ── Import folder management (extracted to useImportFolderHandlers) ──────
  const importFolderHandlers = useImportFolderHandlers({
    setImportFolders,
    setScanStatuses,
    setCancelScanTarget,
    setScanErrorTarget,
    setNewFolderPath,
    setShowFolderBrowser,
    setAddFolderDialogOpen,
    scanIntervalsRef,
    cancelScanTarget,
    scanStatuses,
    newFolderPath,
    refuse: signInGate.refuse,
  });

  // ── Backup management (extracted to useBackupHandlers) ───────────────────
  const backupHandlers = useBackupHandlers({
    setBackups,
    setBackupNotice,
    setBackupsLoading,
    setRestoreTarget,
    setRestoreDialogOpen,
    setRestoreInProgress,
    setDeleteBackupTarget,
    setDeleteBackupInProgress,
    setCreateBackupInProgress,
    setNewFolderPath,
    restoreTarget,
    restoreVerify,
    deleteBackupTarget,
    refuse: signInGate.refuse,
  });

  // ── Metadata source management (extracted to useMetadataSourceHandlers) ──
  const metadataSourceHandlers = useMetadataSourceHandlers({
    settings,
    setSettings,
    setSaved,
    setSourceTestStatus,
  });

  // -------------------------------------------------------------------------
  // Save / reset
  // -------------------------------------------------------------------------

  const handleSave = async (): Promise<boolean> => {
    if (!configLoaded) {
      console.warn('[Settings] Save blocked — config not yet loaded');
      return false;
    }
    setLibraryPathError(null);
    setOpenaiKeyError(null);
    setExtensionsError(null);
    setExcludePatternError(null);

    const libraryPath = settings.libraryPath.trim();
    if (!libraryPath) {
      setLibraryPathError('Library path is required.');
      return false;
    }
    // root_dir is write-only since the F7-09 flip (a write of core.library.roots'
    // books-library entry, R13; GET /config does not serve it, so the diff cannot
    // drop it) and admin-only: it is sent only when the path changed. The
    // server checks the directory; HEAD's browse-based pre-check route is gone.
    const libraryPathChanged = !savedSettings || savedSettings.libraryPath !== libraryPath;
    if (settings.supportedExtensions.length === 0) {
      setExtensionsError('Add at least one extension.');
      return false;
    }
    if (!isValidOpenAIKey(settings.openaiApiKey)) {
      setOpenaiKeyError('Invalid API key format.');
      return false;
    }

    try {
      const updates: api.ConfigUpdate = {
        ...(libraryPathChanged ? { root_dir: libraryPath } : {}),
        playlist_dir: `${libraryPath}/playlists`,
        // updateConfig sends only what changed from what the server last said,
        // and a locked key must not be named at all: the server refuses a write
        // to a key an operator layer (flag, environment, config file) forces,
        // even with the value it already has. The field is disabled while locked,
        // so this is the effective value and drops out of the diff.
        database_path: settings.databasePath.trim(),
        organization_strategy: settings.organizationStrategy,
        scan_on_startup: settings.scanOnStartup,
        auto_organize: settings.autoOrganize,
        folder_naming_pattern: settings.folderNamingPattern,
        file_naming_pattern: settings.fileNamingPattern,
        create_backups: settings.createBackups,
        supported_extensions: settings.supportedExtensions,
        exclude_patterns: settings.excludePatterns,
        enable_disk_quota: settings.enableDiskQuota,
        disk_quota_percent: settings.diskQuotaPercent,
        enable_user_quotas: settings.enableUserQuotas,
        enable_ai_parsing: settings.enableAIParsing,
        // The OpenAI key and the metadata sources (with their API keys) are
        // integration instances since the F7-09 flip: PUT /config refuses them
        // (R12), so they are written below through the instance routes.
        concurrent_scans: settings.concurrentScans,
        cache_invalidate_on_book_update: settings.cacheInvalidateOnBookUpdate,
        metadata_fetch_cache_ttl_days: settings.metadataFetchCacheTTLDays,
        purge_soft_deleted_after_days: settings.purgeSoftDeletedAfterDays,
        backup_retention_days: settings.backupRetentionDays,
        purge_soft_deleted_delete_files: settings.purgeSoftDeletedDeleteFiles,
        log_level: settings.logLevel,
        auto_update: {
          enabled: settings.autoUpdateEnabled,
          channel: settings.autoUpdateChannel,
          check_minutes: settings.autoUpdateCheckMinutes,
        },
        maintenance: maintenanceConfig,
        embedding: embeddingConfig,
        dedup: dedupConfig,
        metadata_scoring: metadataScoringConfig,
        ...(scheduledConfig ? { scheduled: scheduledConfig } : {}),
        tools: toolsConfig,
        auto_rename_on_apply: settings.autoRenameOnApply,
        auto_write_tags_on_apply: settings.autoWriteTagsOnApply,
        verify_after_write: settings.verifyAfterWrite,
        // protected_paths is core.library.protected_paths since the flip, which
        // PUT /config does not accept: it is not sent.
      };

      const response = await api.updateConfig(updates);
      setOpenaiKeyStatus(response.secret_status?.openai_api_key);

      // The instance writes. Each runs even when another fails, and every
      // failure is reported: the config write above has already committed.
      const failures: string[] = [];
      let openaiKeyLeft = settings.openaiApiKey;
      if (settings.openaiApiKey) {
        try {
          const inst = await setInstanceSecret(
            OPENAI_KIND,
            OPENAI_INSTANCE,
            OPENAI_KEY_FIELD,
            settings.openaiApiKey
          );
          setOpenaiKeyStatus({ set: !!inst.secrets_set?.[OPENAI_KEY_FIELD], source: 'stored' });
          openaiKeyLeft = '';
        } catch (error) {
          failures.push(
            `OpenAI API key: ${error instanceof Error ? error.message : String(error)}`
          );
        }
      }
      let metadataSources = settings.metadataSources;
      if (metadataSourcesError) {
        failures.push(
          `Metadata sources were not saved: they could not be read (${metadataSourcesError}). Reload the page and try again.`
        );
      } else {
        const saved = await saveMetadataSources(settings.metadataSources);
        metadataSources = saved.sources;
        for (const f of saved.failures) failures.push(`Metadata source ${f.id}: ${f.message}`);
      }

      // Typed secrets that were stored leave the form; each source's credential
      // status comes from what the server answered, not from what was typed.
      const nextSettings = {
        ...settings,
        openaiApiKey: openaiKeyLeft,
        metadataSources,
      };
      setSettings(nextSettings);
      if (failures.length > 0) {
        alert(`Some settings were not saved.\n\n${failures.join('\n')}`);
        return false;
      }

      setSavedSnapshot(JSON.stringify(nextSettings));
      setSaved(true);
      if (timeoutRef.current) {
        clearTimeout(timeoutRef.current);
      }
      timeoutRef.current = setTimeout(() => {
        if (!isUnmountedRef.current) {
          setSaved(false);
        }
        timeoutRef.current = null;
      }, 3000);
      return true;
    } catch (error) {
      if (error instanceof api.ApiError && error.status === 401) {
        navigate(pagePaths.login);
        return false;
      }
      console.error('Failed to save settings:', error);
      // Surface the server's reason: a 400 names the exact setting it refused
      // (an unknown key, an invalid value), which a generic message hides.
      const reason = error instanceof Error && error.message ? `\n\n${error.message}` : '';
      alert(`Failed to save settings.${reason}`);
      return false;
    }
  };

  const handleReset = () => {
    if (!confirm('Reset all settings to defaults?')) return;

    setSettings(initialSettings);
    setSaved(false);
    setLibraryPathError(null);
    setOpenaiKeyError(null);
    setExtensionsError(null);
    setExcludePatternError(null);
  };

  // -------------------------------------------------------------------------
  // Extensions and exclude patterns
  // -------------------------------------------------------------------------

  const handleAddExtension = () => {
    const normalized = normalizeExtension(extensionsInput);
    if (!normalized) {
      setExtensionsError('Enter a file extension.');
      return;
    }
    if (!/^\.[a-z0-9]+$/i.test(normalized)) {
      setExtensionsError('Use letters or numbers, like .m4b');
      return;
    }
    if (settings.supportedExtensions.includes(normalized)) {
      setExtensionsError('Extension already added.');
      return;
    }
    setSettings((prev) => ({
      ...prev,
      supportedExtensions: [...prev.supportedExtensions, normalized].sort(),
    }));
    setExtensionsInput('');
    setExtensionsError(null);
    setSaved(false);
  };

  const handleRemoveExtension = (extension: string) => {
    setSettings((prev) => ({
      ...prev,
      supportedExtensions: prev.supportedExtensions.filter((item) => item !== extension),
    }));
    setExtensionsError(null);
    setSaved(false);
  };

  const handleAddExcludePattern = () => {
    const normalized = excludePatternInput.trim();
    if (!normalized) {
      setExcludePatternError('Enter a pattern to exclude.');
      return;
    }
    if (settings.excludePatterns.includes(normalized)) {
      setExcludePatternError('Pattern already added.');
      return;
    }
    setSettings((prev) => ({
      ...prev,
      excludePatterns: [...prev.excludePatterns, normalized],
    }));
    setExcludePatternInput('');
    setExcludePatternError(null);
    setSaved(false);
  };

  const handleRemoveExcludePattern = (pattern: string) => {
    setSettings((prev) => ({
      ...prev,
      excludePatterns: prev.excludePatterns.filter((item) => item !== pattern),
    }));
    setExcludePatternError(null);
    setSaved(false);
  };

  // -------------------------------------------------------------------------
  // AI connection test
  // -------------------------------------------------------------------------

  const handleTestAIConnection = async () => {
    const apiKey = settings.openaiApiKey.trim();
    if (!settings.enableAIParsing) {
      setOpenaiTestState({
        status: 'error',
        message: 'Enable AI parsing to test the connection.',
      });
      return;
    }
    if (apiKey && !isValidOpenAIKey(apiKey)) {
      setOpenaiKeyError('Invalid API key format.');
      return;
    }
    if (!apiKey && !openaiKeyStatus?.set) {
      setOpenaiTestState({
        status: 'error',
        message: 'API key not provided.',
      });
      return;
    }
    setOpenaiTestState({ status: 'loading' });
    try {
      const response = await api.testAIConnection(apiKey || undefined);
      setOpenaiTestState({
        status: 'success',
        message: response.message || 'Connection successful.',
      });
    } catch (error) {
      const message = error instanceof Error ? error.message : 'Connection failed.';
      setOpenaiTestState({
        status: 'error',
        message,
      });
    }
  };

  // -------------------------------------------------------------------------
  // Settings import / export
  // -------------------------------------------------------------------------

  const handleExportSettings = async () => {
    setExportInProgress(true);
    setImportNotice(null);
    try {
      // secret_status is server-computed (it carries key fingerprints), not a setting.
      const { secret_status: _secretStatus, ...config } = await api.getConfig();
      const blob = new Blob([JSON.stringify(config, null, 2)], {
        type: 'application/json',
      });
      const url = URL.createObjectURL(blob);
      const anchor = document.createElement('a');
      anchor.href = url;
      anchor.download = `settings-${new Date().toISOString()}.json`;
      document.body.appendChild(anchor);
      anchor.click();
      anchor.remove();
      URL.revokeObjectURL(url);
      setImportNotice('Settings exported.');
    } catch (error) {
      const message = error instanceof Error ? error.message : 'Export failed.';
      setImportNotice(message);
    } finally {
      setExportInProgress(false);
    }
  };

  const handleImportClick = () => {
    setImportNotice(null);
    if (importInputRef.current) {
      importInputRef.current.value = '';
      importInputRef.current.click();
    }
  };

  const handleImportFileChange = async (event: ChangeEvent<HTMLInputElement>) => {
    const file = event.target.files?.[0];
    if (!file) return;
    try {
      const text = await file.text();
      const parsed = JSON.parse(text) as Partial<api.Config>;
      // What the server has now decides which sources are new and which saved
      // addresses a file may not change. If it cannot be read, no address from
      // the file is imported.
      let current: api.Config | undefined;
      try {
        current = await api.getConfig();
      } catch {
        current = undefined;
      }
      const { cleaned, skipped, ignored } = sanitizeSettingsImportWithReport(parsed, current);
      setImportFileName(file.name);
      setImportPayload(cleaned);
      setImportDialogOpen(true);
      const notes: string[] = [];
      if (skipped.length > 0) {
        notes.push(
          `Secrets are not imported from a file: ${skipped.join(', ')}. Enter them in Settings.`
        );
      }
      if (ignored.length > 0) {
        notes.push(`Not imported: ${ignored.join('; ')}.`);
      }
      if (notes.length > 0) setImportNotice(notes.join(' '));
    } catch (error) {
      const message = error instanceof Error ? error.message : 'Import failed.';
      setImportNotice(message);
    }
  };

  const handleConfirmImport = async () => {
    if (!importPayload) return;
    setImportInProgress(true);
    try {
      await api.updateConfig(importPayload);
      await loadConfig();
      setImportDialogOpen(false);
      setImportPayload(null);
      setImportFileName('');
      setImportNotice('Settings imported successfully.');
    } catch (error) {
      const message = error instanceof Error ? error.message : 'Import failed.';
      setImportNotice(message);
    } finally {
      setImportInProgress(false);
    }
  };

  // -------------------------------------------------------------------------
  // Navigation blocker handlers
  // -------------------------------------------------------------------------

  const handleSaveAndNavigate = async () => {
    const success = await handleSave();
    if (success) {
      blocker.proceed?.();
    }
  };

  const handleDiscardNavigation = () => {
    blocker.proceed?.();
  };

  // The OpenAI key is write-only, so clearing it is its own request: the page
  // never holds the key to blank out.
  const handleClearOpenAIKey = () => {
    if (!confirm('Clear the saved OpenAI API key?')) return;
    void (async () => {
      try {
        // The key is the ai/openai instance's api_key since the F7-09 flip (R12).
        const inst = await clearInstanceSecret(OPENAI_KIND, OPENAI_INSTANCE, OPENAI_KEY_FIELD);
        setOpenaiKeyStatus({ set: !!inst.secrets_set?.[OPENAI_KEY_FIELD] });
      } catch (error) {
        if (error instanceof api.ApiError && error.status === 401) {
          navigate(pagePaths.login);
          return;
        }
        console.error('Failed to clear the OpenAI key:', error);
        const reason = error instanceof Error && error.message ? `\n\n${error.message}` : '';
        alert(`Failed to clear the OpenAI key.${reason}`);
      }
    })();
  };

  const handleCancelNavigation = () => {
    blocker.reset?.();
  };

  // -------------------------------------------------------------------------
  // Return
  // -------------------------------------------------------------------------

  return {
    normalizeExtension,
    isValidOpenAIKey,
    handleChange,
    handleDedupChange,
    handleEmbeddingChange,
    handleMetadataScoringChange,
    handleMaintenanceChange,
    handleScheduledChange,
    handleToolsChange,
    handleBrowseLibraryPath,
    handleBrowserSelect,
    handleBrowserConfirm,
    handleBrowserCancel,
    signInGate,
    ...importFolderHandlers,
    ...backupHandlers,
    ...metadataSourceHandlers,
    handleSave,
    handleReset,
    handleAddExtension,
    handleRemoveExtension,
    handleAddExcludePattern,
    handleRemoveExcludePattern,
    handleTestAIConnection,
    handleExportSettings,
    handleImportClick,
    handleImportFileChange,
    handleConfirmImport,
    handleSaveAndNavigate,
    handleDiscardNavigation,
    handleCancelNavigation,
    handleClearOpenAIKey,
  };
}
