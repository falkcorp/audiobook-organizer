// file: web/src/components/common/ServerFileBrowser.tsx
// guid: a1b2c3d4-e5f6-7890-abcd-ef1234567890

// Moved to @mediacore/ui-kit (F9-05). The browser takes browse/include/exclude as props; this
// wrapper supplies core's library browse route (services/libraryBrowse: host paths inside
// the registered roots, directories only, since the F7-09 flip deleted /filesystem/browse)
// and books' /api/v1/filesystem/exclude for the folder exclusions.

import { ServerFileBrowser as UiKitServerFileBrowser, type ServerFileBrowserProps } from '@mediacore/ui-kit';
import * as api from '../../services/api';
import { browseLibrary } from '../../services/libraryBrowse';

type LegacyServerFileBrowserProps = Omit<ServerFileBrowserProps, 'browse' | 'include' | 'exclude'>;

export function ServerFileBrowser(props: LegacyServerFileBrowserProps) {
  return (
    <UiKitServerFileBrowser
      {...props}
      browse={browseLibrary}
      include={api.includeFilesystemPath}
      exclude={(path) => api.excludeFilesystemPath(path)}
    />
  );
}
