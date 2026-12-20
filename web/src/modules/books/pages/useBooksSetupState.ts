// file: web/src/modules/books/pages/useBooksSetupState.ts
// guid: c3cc45c0-8208-4239-adf7-525f5ea2a555

// F9-04 slice 5: books' first-run setup state (07 §7.11 "setup"): moved verbatim from the WelcomeWizard.

import { useState, useEffect } from 'react';
import * as api from '../../../services/api';
import { STORAGE_KEYS } from '../../../lib/storageKeys';
import { useToast } from '../../../components/toast/ToastProvider';
import { installRecommendedTools } from './installRecommendedTools';
import { useSignInRequiredForAction } from '../../../hooks/useSignInRequiredForAction';
import { SIGN_IN_REQUIRED_MESSAGE } from '../../../utils/signInRequired';
import { setInstanceSecret } from '../../../services/coreIntegrations';

/**
 * All of the first-run wizard's books state: the library path, the OpenAI key,
 * the import folders, and the save that applies them. The steps read it through the context the
 * provider offers, so it survives moving between steps.
 */
export function useBooksSetupState({
  open,
  onComplete,
}: {
  open: boolean;
  onComplete: () => void;
}) {
  const [libraryPath, setLibraryPath] = useState('');
  const [homePath, setHomePath] = useState('');
  const [libraryPathSelection, setLibraryPathSelection] = useState('');
  const [showLibraryBrowser, setShowLibraryBrowser] = useState(false);
  const [openaiKey, setOpenaiKey] = useState('');
  const [testingKey, setTestingKey] = useState(false);
  const [keyTestResult, setKeyTestResult] = useState<'success' | 'error' | null>(null);
  const [importFolders, setImportFolders] = useState<string[]>([]);
  const [importFolderSelection, setImportFolderSelection] = useState('');
  const [showImportBrowser, setShowImportBrowser] = useState(false);
  const [saving, setSaving] = useState(false);
  // 'skip' is what the Tools step's Skip button sets: nothing is installed. 'custom' shows the tools
  // panel, which installs one tool at a time itself.
  const [toolInstallChoice, setToolInstallChoice] = useState<'recommended' | 'custom' | 'skip'>(
    'recommended'
  );
  const { toast } = useToast();
  // SEC5-8: under auth-off core refuses the import-path add and the tool install this wizard ends with.
  const signInGate = useSignInRequiredForAction();

  useEffect(() => {
    if (!open) return;
    let cancelled = false;

    // HEAD pre-filled the library path with the server user's home directory
    // (GET /filesystem/home); that route is deleted at the F7-09 flip and core
    // serves no host path, so the browser starts at the filesystem root and the
    // path is typed or picked.
    const loadHomePath = () => {
      if (cancelled) return;
      setHomePath((prev) => ((prev || '').trim() ? prev : '/'));
    };

    loadHomePath();

    return () => {
      cancelled = true;
    };
  }, [open]);

  const handleOpenLibraryBrowser = () => {
    setLibraryPathSelection(libraryPath || homePath || '/');
    setShowLibraryBrowser(true);
  };

  const handleLibraryPathSelect = (path: string) => {
    setLibraryPathSelection(path);
  };

  const handleConfirmLibraryPath = () => {
    const trimmed = (libraryPathSelection || '').trim();
    if (trimmed) {
      setLibraryPath(trimmed);
    }
    setShowLibraryBrowser(false);
  };

  const handleTestOpenAIKey = async () => {
    if (!(openaiKey || '').trim()) {
      setKeyTestResult('error');
      return;
    }

    setTestingKey(true);
    setKeyTestResult(null);

    try {
      // SEC-9: the backend makes the outbound OpenAI call, so the raw key never
      // appears in the browser's network log. The result shape is unchanged
      // from the caller's point of view.
      const result = await api.validateOpenAIKey(openaiKey);
      setKeyTestResult(result.valid ? 'success' : 'error');
    } catch (_error) {
      setKeyTestResult('error');
    } finally {
      setTestingKey(false);
    }
  };

  const handleOpenImportBrowser = () => {
    setImportFolderSelection(homePath || '/');
    setShowImportBrowser(true);
  };

  const handleImportFolderSelect = (path: string) => {
    setImportFolderSelection(path);
  };

  const handleConfirmImportFolder = () => {
    const trimmed = (importFolderSelection || '').trim();
    if (trimmed) {
      setImportFolders((prev) => (prev.includes(trimmed) ? prev : [...prev, trimmed]));
    }
    setShowImportBrowser(false);
  };

  const handleRemoveImportFolder = (index: number) => {
    setImportFolders(importFolders.filter((_, i) => i !== index));
  };

  // Saves the whole setup. Throws when the setup itself was not saved; the optional parts
  // (the OpenAI key and import folders) report through toasts instead.
  const apply = async () => {
    // Step 1: the OpenAI key. Since the F7-09 flip it is the ai/openai
    // integration instance's api_key, written with the instance PUT; PUT
    // /config refuses it (R12). It goes first so AI parsing is turned on below
    // only when a key was stored. The instance route needs an interactive
    // admin, so a first-run caller who has none is told to set the key in
    // Settings later; the rest of the setup still saves.
    const key = (openaiKey || '').trim();
    let keyStored = false;
    if (key) {
      try {
        await setInstanceSecret('ai', 'openai', 'api_key', key);
        keyStored = true;
      } catch (error) {
        const reason = error instanceof Error ? error.message : String(error);
        toast(
          `The OpenAI key was not saved (${reason}). Set it in Settings > Metadata.`,
          'warning'
        );
      }
    }

    // Step 2: Save the setup in ONE request. The server lets an unauthenticated
    // first-run caller write exactly these keys, and only until setup_complete
    // is set: a key sent in a later request is refused once setup is complete,
    // so AI parsing travels with setup_complete, never after.
    await api.updateConfig({
      root_dir: libraryPath,
      playlist_dir: `${libraryPath}/playlists`,
      ...(keyStored ? { enable_ai_parsing: true } : {}),
      setup_complete: true,
    });

    // Step 2: Add import folders. Under auth-off core refuses the add (SEC5-8), so none is
    // attempted and the user is told why instead of the refusal being logged per folder.
    let signInRefused = signInGate.blocked && importFolders.length > 0;
    for (const path of signInGate.blocked ? [] : importFolders) {
      try {
        await api.addImportPath(path, path.split('/').pop() || path);
      } catch (error) {
        if (signInGate.refuse(error)) {
          signInRefused = true;
          break;
        }
        console.error(`Failed to add import folder ${path}:`, error);
      }
    }
    if (signInRefused) {
      toast(
        `${SIGN_IN_REQUIRED_MESSAGE}. Import folders can be added from Settings once sign-in is on.`,
        'warning'
      );
    }

    // Mark wizard as completed (store in localStorage for now)
    localStorage.setItem(STORAGE_KEYS.WELCOME_WIZARD_COMPLETED, 'true');

    onComplete();

    // Last, and not awaited: the setup is already saved, and the install downloads for as long as
    // Ollama takes. It reports through toasts and never throws.
    if (toolInstallChoice === 'recommended') {
      void installRecommendedTools(toast, signInGate.blocked);
    }
  };

  /** The shell wizard's Complete (SetupContribution.useFinish): the shell shows a failure. */
  const finish = async () => {
    setSaving(true);
    try {
      await apply();
    } finally {
      setSaving(false);
    }
  };

  const complete = async () => {
    setSaving(true);

    try {
      await apply();
    } catch (error) {
      console.error('Failed to complete setup:', error);
      // Name the server's reason: a library root can now be refused (a 422 that
      // names the field, a 403 for a caller short of the admin role), and
      // "check the console" hides which.
      const reason = error instanceof Error && error.message ? `\n\n${error.message}` : '';
      alert(`Failed to save settings.${reason}`);
    } finally {
      setSaving(false);
    }
  };

  // Only the library path blocks the way forward; the other steps are optional.
  const canProceed = (stepId: string) =>
    stepId === 'library-path' ? (libraryPath || '').trim() !== '' : true;

  return {
    libraryPath,
    setLibraryPath,
    homePath,
    libraryPathSelection,
    showLibraryBrowser,
    setShowLibraryBrowser,
    openaiKey,
    setOpenaiKey,
    testingKey,
    keyTestResult,
    importFolders,
    importFolderSelection,
    showImportBrowser,
    setShowImportBrowser,
    saving,
    toolInstallChoice,
    setToolInstallChoice,
    signInGate,
    handleOpenLibraryBrowser,
    handleLibraryPathSelect,
    handleConfirmLibraryPath,
    handleTestOpenAIKey,
    handleOpenImportBrowser,
    handleImportFolderSelect,
    handleConfirmImportFolder,
    handleRemoveImportFolder,
    complete,
    finish,
    canProceed,
  };
}
