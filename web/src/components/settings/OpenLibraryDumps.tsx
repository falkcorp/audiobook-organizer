// file: web/src/components/settings/OpenLibraryDumps.tsx
// version: 2.4.0
// guid: e5f6a7b8-c9d0-1e2f-3a4b-5c6d7e8f9a0b
// last-edited: 2026-12-06

import { useState, useEffect, useCallback, useRef } from 'react';
import {
  Box,
  Button,
  LinearProgress,
  Typography,
  Alert,
  Chip,
  CircularProgress,
  Stack,
  Select,
  MenuItem,
  FormControl,
  InputLabel,
} from '@mui/material';
import CheckCircleIcon from '@mui/icons-material/CheckCircle';
import {
  getOLDumpStatus,
  startOLDumpDownload,
  startOLDumpImport,
  uploadOLDump,
  deleteOLDumpData,
  OLDumpStatus,
  OLDumpTypeStatus,
  OLDownloadProgress,
  OLUploadedFile,
} from '../../services/api';
import { useOperationsStore, type ActiveOperation } from '../../stores/useOperationsStore';
import { isTerminal } from '../../utils/operationPolling';

type OpsState = ReturnType<typeof useOperationsStore.getState>;

// A server-loaded op carries the def id in def_id (its `type` is only the tail,
// e.g. "import"); the optimistic placeholder wrapTrigger inserts between the
// click and the server's answer carries it in type. Matching the legacy short
// type alone ('ol_dump_import') missed every server-loaded op.
function opMatcher(defId: string, ...legacyTypes: string[]) {
  return (op: ActiveOperation) =>
    op.def_id === defId || op.type === defId || legacyTypes.includes(op.type);
}
const isDownloadOp = opMatcher('openlibrary.download');
const isImportOp = opMatcher('openlibrary.import', 'ol_dump_import');

/**
 * Tracks one kind of background op for a button: whether it is running, and a
 * callback when the watched op ends. "Running" is the OR of the start request in
 * flight, the op the click started not having ended (covers the gap before the
 * store hears of it), and a live op of that kind in the store (covers a page
 * reload). The watcher runs off a store subscription so a finished op is caught
 * even after it has left liveOperations; it adopts a live op found on load, but
 * never a placeholder id, which the store renames when the start request returns.
 */
function useTrackedOp(
  match: (op: ActiveOperation) => boolean,
  onEnd: (op: ActiveOperation) => void
) {
  const [starting, setStarting] = useState(false);
  const [opId, setOpId] = useState<string | null>(null);
  const live = useOperationsStore((s) => s.liveOperations.find(match));
  const tracked = useOperationsStore((s) => (opId ? s.operations[opId] : undefined));
  const watchedRef = useRef<string | null>(null);
  const onEndRef = useRef(onEnd);
  useEffect(() => {
    onEndRef.current = onEnd;
  });

  useEffect(() => {
    const check = (state: OpsState) => {
      if (!watchedRef.current) {
        const found = state.liveOperations.find(match);
        if (found && !found.id.startsWith('optimistic-')) watchedRef.current = found.id;
      }
      const id = watchedRef.current;
      const op = id ? state.operations[id] : undefined;
      if (!op || !isTerminal(op.status)) return;
      watchedRef.current = null;
      setOpId(null);
      onEndRef.current(op);
    };
    check(useOperationsStore.getState());
    return useOperationsStore.subscribe(check);
  }, [match]);

  const watch = useCallback((id: string | null | undefined) => {
    if (!id) return;
    watchedRef.current = id;
    setOpId(id);
  }, []);

  const trackedRunning = !!opId && !(tracked && isTerminal(tracked.status));
  return { running: starting || trackedRunning || !!live, starting, setStarting, watch };
}

/** Overall byte percentage across the dumps currently downloading, or null. */
function downloadPercent(downloads: Record<string, OLDownloadProgress>): number | null {
  let done = 0;
  let total = 0;
  for (const d of Object.values(downloads)) {
    if (d.status !== 'downloading') continue;
    if (d.total_size <= 0) return null;
    done += d.downloaded;
    total += d.total_size;
  }
  return total > 0 ? Math.min(100, Math.round((done / total) * 100)) : null;
}

function formatBytes(n: number): string {
  if (n < 0) return '?';
  if (n >= 1_073_741_824) return `${(n / 1_073_741_824).toFixed(1)} GB`;
  if (n >= 1_048_576) return `${(n / 1_048_576).toFixed(1)} MB`;
  if (n >= 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${n} B`;
}

function formatCount(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`;
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}K`;
  return String(n);
}

function DownloadStatusChip({ dl }: { dl?: OLDownloadProgress }) {
  if (!dl || dl.status === 'idle') return null;

  if (dl.status === 'downloading') {
    const pct = dl.total_size > 0 ? Math.round((dl.downloaded / dl.total_size) * 100) : null;
    return (
      <Box sx={{ display: 'flex', alignItems: 'center', gap: 0.5 }}>
        <CircularProgress size={14} />
        <Typography
          variant="caption"
          sx={{
            color: 'text.secondary',
          }}
        >
          {formatBytes(dl.downloaded)}
          {pct !== null ? ` (${pct}%)` : ''}
        </Typography>
      </Box>
    );
  }

  if (dl.status === 'complete') {
    return <Chip label={`Downloaded ${formatBytes(dl.downloaded)}`} size="small" color="info" />;
  }

  if (dl.status === 'error') {
    return <Chip label={`Error: ${dl.error}`} size="small" color="error" />;
  }

  return null;
}

function DumpTypeRow({
  label,
  status,
  download,
  uploadedFile,
  loading,
  importing,
}: {
  label: string;
  status?: OLDumpTypeStatus;
  download?: OLDownloadProgress;
  uploadedFile?: OLUploadedFile;
  loading?: boolean;
  importing?: boolean;
}) {
  const hasRecords = status && status.record_count > 0;
  const hasFile = !!uploadedFile;
  const isComplete = status && status.import_progress >= 1.0;
  const isInProgress = status && status.import_progress > 0 && status.import_progress < 1;

  return (
    <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, py: 0.5 }}>
      <Typography variant="body2" sx={{ minWidth: 80 }}>
        {label}
      </Typography>
      {loading ? (
        <CircularProgress size={16} />
      ) : hasRecords ? (
        <>
          <Chip
            label={`${formatCount(status.record_count)} records`}
            size="small"
            color={isComplete ? 'success' : 'info'}
            icon={isComplete ? <CheckCircleIcon /> : undefined}
          />
          {isInProgress && (
            <LinearProgress
              variant="determinate"
              value={status.import_progress * 100}
              sx={{ flexGrow: 1, maxWidth: 200 }}
            />
          )}
          {importing && !isInProgress && !isComplete && (
            <LinearProgress sx={{ flexGrow: 1, maxWidth: 200 }} />
          )}
        </>
      ) : hasFile ? (
        <>
          <Chip
            label={`Uploaded (${formatBytes(uploadedFile.size)}) - not imported`}
            size="small"
            color="warning"
          />
          {importing && <LinearProgress sx={{ flexGrow: 1, maxWidth: 200 }} />}
        </>
      ) : (
        <Chip label="No data" size="small" variant="outlined" />
      )}
      <DownloadStatusChip dl={download} />
    </Box>
  );
}

export function OpenLibraryDumps() {
  const [status, setStatus] = useState<OLDumpStatus | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [uploading, setUploading] = useState(false);
  const [uploadProgress, setUploadProgress] = useState(0);
  const [uploadType, setUploadType] = useState('editions');
  const fileInputRef = useRef<HTMLInputElement>(null);
  const timeoutRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const isUnmountedRef = useRef(false);

  const refresh = useCallback(async () => {
    try {
      const data = await getOLDumpStatus();
      setStatus(data);
      setError(null);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to load status');
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    setLoading(true);
    refresh();
  }, [refresh]);

  // refresh() clears the error on success, so a failure is set after it lands.
  const reportEnd = useCallback(
    (what: string) => (op: ActiveOperation) => {
      void refresh().then(() => {
        if (op.status !== 'completed' && !isUnmountedRef.current) {
          setError(`${what} ${op.status}${op.message ? `: ${op.message}` : ''}`);
        }
      });
    },
    [refresh]
  );
  const download = useTrackedOp(isDownloadOp, reportEnd('Download'));
  const imp = useTrackedOp(isImportOp, reportEnd('Import'));

  const rowDownloading =
    !!status?.downloads && Object.values(status.downloads).some((d) => d.status === 'downloading');
  // A dump the status endpoint reports downloading also keeps the button busy.
  const downloadActive = download.running || rowDownloading;
  const startingDownload = download.starting;
  const importing = imp.running;

  // Poll while downloading or importing
  useEffect(() => {
    if (!downloadActive && !importing) return;
    const id = setInterval(() => {
      refresh();
    }, 3000);
    return () => clearInterval(id);
  }, [downloadActive, importing, refresh]);

  // Cleanup download timeout on unmount
  useEffect(() => {
    return () => {
      isUnmountedRef.current = true;
      if (timeoutRef.current) {
        clearTimeout(timeoutRef.current);
        timeoutRef.current = null;
      }
    };
  }, []);

  const handleDownload = async () => {
    download.setStarting(true);
    setError(null);
    try {
      const result = await startOLDumpDownload();
      download.watch(result?.operation_id);
      if (timeoutRef.current) {
        clearTimeout(timeoutRef.current);
      }
      timeoutRef.current = setTimeout(() => {
        if (!isUnmountedRef.current) {
          refresh();
        }
        timeoutRef.current = null;
      }, 500);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Download failed');
    } finally {
      download.setStarting(false);
    }
  };

  const handleImport = async () => {
    imp.setStarting(true);
    setError(null);
    try {
      // startOLDumpImport goes through wrapTrigger, which already puts the op in
      // the operations store for the bell; a startPolling call here replaced the
      // reconciled op with a legacy-typed copy and toasted "started" twice.
      const result = await startOLDumpImport();
      imp.watch(result?.operation_id);
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Import failed');
    } finally {
      imp.setStarting(false);
    }
  };

  const handleUpload = async (e: React.ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    if (!file) return;
    setUploading(true);
    setUploadProgress(0);
    setError(null);
    try {
      await uploadOLDump(uploadType, file, (pct) => setUploadProgress(pct));
      refresh();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Upload failed');
    } finally {
      setUploading(false);
      setUploadProgress(0);
      if (fileInputRef.current) fileInputRef.current.value = '';
    }
  };

  const handleDelete = async () => {
    if (!confirm('Delete all Open Library dump data? This cannot be undone.')) return;
    setError(null);
    try {
      await deleteOLDumpData();
      refresh();
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Delete failed');
    }
  };

  const dl = status?.downloads || {};
  const uf = status?.uploaded_files || {};
  const pct = downloadPercent(dl);
  const downloadLabel = startingDownload
    ? 'Starting…'
    : downloadActive
      ? `Downloading…${pct !== null ? ` ${pct}%` : ''}`
      : 'Download Latest Dumps';

  return (
    <Box>
      {error && (
        <Alert severity="error" sx={{ mb: 2 }}>
          {error}
        </Alert>
      )}

      <Box sx={{ mb: 2 }}>
        <DumpTypeRow
          label="Editions"
          status={status?.status?.editions}
          download={dl.editions}
          uploadedFile={uf.editions}
          loading={loading}
          importing={importing}
        />
        <DumpTypeRow
          label="Authors"
          status={status?.status?.authors}
          download={dl.authors}
          uploadedFile={uf.authors}
          loading={loading}
          importing={importing}
        />
        <DumpTypeRow
          label="Works"
          status={status?.status?.works}
          download={dl.works}
          uploadedFile={uf.works}
          loading={loading}
          importing={importing}
        />
      </Box>

      <Stack direction="row" spacing={1} sx={{ flexWrap: 'wrap', gap: 1 }}>
        <Button
          variant="contained"
          size="small"
          onClick={handleDownload}
          disabled={downloadActive}
          startIcon={downloadActive ? <CircularProgress size={14} color="inherit" /> : undefined}
        >
          {downloadLabel}
        </Button>
        <Button variant="outlined" size="small" onClick={handleImport} disabled={importing}>
          {importing ? 'Importing...' : 'Import to Local DB'}
        </Button>
        <Button
          variant="outlined"
          size="small"
          color="error"
          onClick={handleDelete}
          disabled={importing}
        >
          Delete Data
        </Button>
        <Button variant="text" size="small" onClick={refresh}>
          Refresh
        </Button>
      </Stack>

      <Box sx={{ mt: 2, display: 'flex', alignItems: 'center', gap: 1 }}>
        <Typography
          variant="body2"
          sx={{
            color: 'text.secondary',
          }}
        >
          Manual upload:
        </Typography>
        <FormControl size="small" sx={{ minWidth: 120 }}>
          <InputLabel>Type</InputLabel>
          <Select value={uploadType} label="Type" onChange={(e) => setUploadType(e.target.value)}>
            <MenuItem value="editions">Editions</MenuItem>
            <MenuItem value="authors">Authors</MenuItem>
            <MenuItem value="works">Works</MenuItem>
          </Select>
        </FormControl>
        <Button variant="outlined" size="small" component="label" disabled={uploading}>
          {uploading ? 'Uploading...' : 'Upload .txt.gz'}
          <input type="file" hidden accept=".gz" ref={fileInputRef} onChange={handleUpload} />
        </Button>
      </Box>

      {uploading && (
        <Box sx={{ mt: 1, display: 'flex', alignItems: 'center', gap: 1 }}>
          <LinearProgress
            variant="determinate"
            value={uploadProgress}
            sx={{ flexGrow: 1, maxWidth: 300 }}
          />
          <Typography
            variant="caption"
            sx={{
              color: 'text.secondary',
            }}
          >
            {uploadProgress}%
          </Typography>
        </Box>
      )}
    </Box>
  );
}
