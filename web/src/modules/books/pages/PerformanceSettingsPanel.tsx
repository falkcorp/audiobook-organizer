// file: web/src/modules/books/pages/PerformanceSettingsPanel.tsx
// guid: 8db40370-7907-437c-8853-cfbd333e50fa

// The Performance tab.

import { PerformanceSettingsTab } from '../../../components/settings/PerformanceSettingsTab';
import { useBooksSettings } from './booksSettingsContext';

export function PerformanceSettingsPanel() {
  const { handleChange, settings } = useBooksSettings();

  return <PerformanceSettingsTab settings={settings} handleChange={handleChange} />;
}
