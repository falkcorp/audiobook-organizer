// file: web/src/modules/books/pages/MetadataSettingsPanel.tsx
// guid: 6f8a8844-6c64-4f49-a551-d4f9833c2cf8

// The Metadata tab.

import { Alert } from '@mui/material';
import { MetadataSettingsTab } from '../../../components/settings/MetadataSettingsTab';
import { useBooksSettings } from './booksSettingsContext';

export function MetadataSettingsPanel() {
  const {
    expandedSource,
    handleChange,
    handleClearOpenAIKey,
    handleCredentialChange,
    handleSourceReorder,
    handleSourceToggle,
    handleTestAIConnection,
    handleTestMetadataSource,
    handleToggleClearCredential,
    metadataSourcesError,
    openaiKeyError,
    openaiKeyStatus,
    openaiTestState,
    setExpandedSource,
    setSettings,
    settingLocks,
    settings,
    sourceTestStatus,
  } = useBooksSettings();

  return (
    <>
      {metadataSourcesError && (
        <Alert severity="error" sx={{ mb: 2 }} data-testid="metadata-sources-error">
          The metadata sources could not be loaded, so they are shown as defaults and are not saved:{' '}
          {metadataSourcesError}
        </Alert>
      )}
      <MetadataSettingsTab
        settings={settings}
        setSettings={setSettings}
        handleChange={handleChange}
        expandedSource={expandedSource}
        setExpandedSource={setExpandedSource}
        openaiTestState={openaiTestState}
        openaiKeyError={openaiKeyError}
        openaiKeyStatus={openaiKeyStatus}
        openaiKeyLock={settingLocks.openai_api_key}
        handleClearOpenAIKey={handleClearOpenAIKey}
        sourceTestStatus={sourceTestStatus}
        handleTestAIConnection={handleTestAIConnection}
        handleSourceToggle={handleSourceToggle}
        handleTestMetadataSource={handleTestMetadataSource}
        handleCredentialChange={handleCredentialChange}
        handleToggleClearCredential={handleToggleClearCredential}
        handleSourceReorder={handleSourceReorder}
      />
    </>
  );
}
