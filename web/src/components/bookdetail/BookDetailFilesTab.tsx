// file: web/src/components/bookdetail/BookDetailFilesTab.tsx
// guid: a7b8c9d0-e1f2-3456-abcd-567890123456

import {
  Box,
  Button,
  CircularProgress,
  FormControlLabel,
  Paper,
  Stack,
  Switch,
  TextField,
  Typography,
} from '@mui/material';
import LinkIcon from '@mui/icons-material/Link';
import type { Book, BookFile, BookSegment, BookTags } from '../../services/api';
import { BookDetailVersionGroup } from './BookDetailVersionGroup';
import { ChangeLog } from '../ChangeLog';
import { RetiredVersionsPanel } from './RetiredVersionsPanel';

export interface BookDetailFilesTabProps {
  book: Book;
  versions: Book[];
  bookFiles: BookFile[];
  /** Retired rows for the "Show retired files" switch; null while they load. */
  retiredFiles: BookFile[] | null;
  showRetiredFiles: boolean;
  segments: BookSegment[];
  versionSegments: ReadonlyMap<string, BookSegment[]>;
  versionFileTags: ReadonlyMap<string, BookTags | null>;
  expandedVersionIds: Set<string>;
  expandedSegmentVersionIds: Set<string>;
  selectedSegmentIds: Set<string>;
  filesRefreshKey: number;
  compareSnapshotTs: string | null;
  linkSearchOpen: boolean;
  linkSearchQuery: string;
  linkSearchResults: Book[];
  linkSearchLoading: boolean;
  splittingVersion: boolean;
  splittingToBooks: boolean;
  onShowRetiredFilesChange: (show: boolean) => void;
  onSetLinkSearchOpen: (open: boolean) => void;
  onSetLinkSearchQuery: (q: string) => void;
  onInlineLinkVersion: (targetId: string) => void;
  onToggleVersionExpanded: (versionId: string) => void;
  onSetExpandedSegmentVersionIds: (fn: (prev: Set<string>) => Set<string>) => void;
  onSetSelectedSegmentIds: (ids: Set<string>) => void;
  onSetActiveTab: (tab: 'info' | 'files') => void;
  onSetRelocateSegment: (seg: BookSegment | null) => void;
  onSetPrimary: (versionId: string) => void;
  onUnlinkVersion: (versionId: string) => void;
  onMoveToVersion: (targetBookId: string) => void;
  onSplitVersion: () => void;
  onSplitToBooks: () => void;
  onClearCompareSnapshot: (ts: string | null) => void;
  onExtractTrackInfo: () => Promise<void>;
  onLoadBook: () => void;
  onRefreshFiles: () => void;
}

export const BookDetailFilesTab = ({
  book,
  versions,
  bookFiles,
  retiredFiles,
  showRetiredFiles,
  segments,
  versionSegments,
  versionFileTags,
  expandedVersionIds,
  expandedSegmentVersionIds,
  selectedSegmentIds,
  filesRefreshKey,
  compareSnapshotTs,
  linkSearchOpen,
  linkSearchQuery,
  linkSearchResults,
  linkSearchLoading,
  splittingVersion,
  splittingToBooks,
  onShowRetiredFilesChange,
  onSetLinkSearchOpen,
  onSetLinkSearchQuery,
  onInlineLinkVersion,
  onToggleVersionExpanded,
  onSetExpandedSegmentVersionIds,
  onSetSelectedSegmentIds,
  onSetActiveTab,
  onSetRelocateSegment,
  onSetPrimary,
  onUnlinkVersion,
  onMoveToVersion,
  onSplitVersion,
  onSplitToBooks,
  onClearCompareSnapshot,
  onExtractTrackInfo,
  onLoadBook,
  onRefreshFiles,
}: BookDetailFilesTabProps) => {
  const allVersions = versions.length > 0 ? versions : [book];

  // Group versions by format, but use a unique key per version when
  // multiple versions share the same format (so each gets its own tray).
  const formatCounts = new Map<string, number>();
  for (const v of allVersions) {
    const fmt = v.format?.toUpperCase() || 'UNKNOWN';
    formatCounts.set(fmt, (formatCounts.get(fmt) ?? 0) + 1);
  }
  const formatGroups = new Map<string, Book[]>();
  for (const v of allVersions) {
    const fmt = v.format?.toUpperCase() || 'UNKNOWN';
    const key = (formatCounts.get(fmt) ?? 0) > 1 ? v.id : fmt;
    if (!formatGroups.has(key)) formatGroups.set(key, []);
    formatGroups.get(key)!.push(v);
  }

  return (
    <Stack spacing={0}>
      {/* Link another version — above format trays */}
      <Box sx={{ mb: 1 }}>
        {!linkSearchOpen ? (
          <Button
            size="small"
            variant="text"
            startIcon={<LinkIcon />}
            onClick={() => onSetLinkSearchOpen(true)}
          >
            Link Another Version
          </Button>
        ) : (
          <Stack spacing={1} sx={{ maxWidth: 400 }}>
            <Stack
              direction="row"
              sx={{
                alignItems: 'center',
                justifyContent: 'space-between',
              }}
            >
              <Typography variant="caption">Search for a book to link as a version</Typography>
              <Button size="small" onClick={() => onSetLinkSearchOpen(false)}>
                Cancel
              </Button>
            </Stack>
            <TextField
              size="small"
              autoFocus
              placeholder="Search by title or author..."
              value={linkSearchQuery}
              onChange={(e) => onSetLinkSearchQuery(e.target.value)}
              fullWidth
            />
            {linkSearchLoading && <CircularProgress size={16} />}
            {linkSearchResults.map((result) => (
              <Button
                key={result.id}
                variant="outlined"
                size="small"
                sx={{ justifyContent: 'flex-start', textTransform: 'none' }}
                onClick={() => onInlineLinkVersion(result.id)}
              >
                {result.title} — {result.author_name}
              </Button>
            ))}
          </Stack>
        )}
      </Box>

      {/* Retired files switch: lists this book's retired rows (include_retired)
          read-only under its files. Off by default; they are not its files. */}
      <Box sx={{ mb: 1 }}>
        <FormControlLabel
          control={
            <Switch
              size="small"
              checked={showRetiredFiles}
              onChange={(e) => onShowRetiredFilesChange(e.target.checked)}
              slotProps={{ input: { 'aria-label': 'Show retired files' } }}
            />
          }
          label={<Typography variant="body2">Show retired files</Typography>}
        />
        {showRetiredFiles && retiredFiles === null && (
          <Typography variant="caption" sx={{ color: 'text.secondary' }}>
            Loading retired files...
          </Typography>
        )}
        {showRetiredFiles && retiredFiles !== null && retiredFiles.length === 0 && (
          <Typography variant="caption" sx={{ color: 'text.secondary' }}>
            This book has no retired files.
          </Typography>
        )}
      </Box>

      {/* Format group sections */}
      {Array.from(formatGroups.entries()).map(([, groupVersions]) => (
        <BookDetailVersionGroup
          key={groupVersions.map((v) => v.id).join('-')}
          book={book}
          groupVersions={groupVersions}
          expandedVersionIds={expandedVersionIds}
          expandedSegmentVersionIds={expandedSegmentVersionIds}
          bookFiles={bookFiles}
          retiredFiles={retiredFiles ?? undefined}
          segments={segments}
          versionSegments={versionSegments}
          versionFileTags={versionFileTags}
          selectedSegmentIds={selectedSegmentIds}
          versions={versions}
          filesRefreshKey={filesRefreshKey}
          compareSnapshotTs={compareSnapshotTs}
          splittingVersion={splittingVersion}
          splittingToBooks={splittingToBooks}
          onToggleVersionExpanded={onToggleVersionExpanded}
          onSetPrimary={onSetPrimary}
          onUnlinkVersion={onUnlinkVersion}
          onSetSelectedSegmentIds={onSetSelectedSegmentIds}
          onSetExpandedSegmentVersionIds={onSetExpandedSegmentVersionIds}
          onSetActiveTab={onSetActiveTab}
          onSetRelocateSegment={onSetRelocateSegment}
          onMoveToVersion={onMoveToVersion}
          onSplitVersion={onSplitVersion}
          onSplitToBooks={onSplitToBooks}
          onExtractTrackInfo={onExtractTrackInfo}
          onClearCompareSnapshot={() => onClearCompareSnapshot(null)}
        />
      ))}

      {book.file_path && (
        <Box sx={{ mt: 2 }}>
          <Typography variant="caption" color="text.secondary">
            File Path
          </Typography>
          <Typography variant="body2" sx={{ fontFamily: 'monospace', wordBreak: 'break-all' }}>
            {book.file_path}
          </Typography>
        </Box>
      )}

      {/* Retired versions: files of trashed or merged books moved onto this one */}
      <RetiredVersionsPanel key={book.id} bookId={book.id} refreshKey={filesRefreshKey} />

      {/* Change Log */}
      <Paper sx={{ p: 2, mt: 2 }} data-testid="changelog-section">
        <Typography
          variant="subtitle1"
          sx={{
            fontWeight: 'bold',
            mb: 1,
          }}
        >
          Change Log
        </Typography>
        <ChangeLog
          bookId={book.id}
          refreshKey={filesRefreshKey}
          onRevert={() => {
            onRefreshFiles();
            onLoadBook();
          }}
          onCompareSnapshot={(ts) => onClearCompareSnapshot(ts)}
        />
      </Paper>
    </Stack>
  );
};
