// file: web/src/components/library/ImportDialog.tsx
// guid: 37e37d89-dd9b-45e2-b65d-d4a475e688bd

import { useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Checkbox,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  FormControlLabel,
  LinearProgress,
  Link,
  Radio,
  RadioGroup,
  TextField,
  Typography,
} from '@mui/material';
import { Link as RouterLink } from 'react-router';
import * as api from '../../services/api';
import { activityOpPath, bookPath, pagePaths, withQuery } from '../../lib/pagePaths';
import { isTerminal } from '../../utils/operationPolling';
import { HELD_WHY } from '../inbox/heldWhy';
import { ServerFileBrowser } from '../common/ServerFileBrowser';

export interface ImportDialogProps {
  initialPath: string;
  /** The path was picked, or its import started. */
  onPath: (path: string) => void;
  onClose: () => void;
  /** An import ended, so the library may hold new books. */
  onImported: () => void;
}

const POLL_MS = 2000;
const n = (value: number, one: string, many = `${one}s`) => `${value.toLocaleString()} ${value === 1 ? one : many}`;
const message = (e: unknown, fallback: string) => (e instanceof Error ? e.message : fallback);

function asImportResult(data: unknown): api.LibraryImportResult | null {
  return data && typeof data === 'object' && 'found' in data ? (data as api.LibraryImportResult) : null;
}

function ImportResult({ result }: { result: api.LibraryImportResult }) {
  const known = result.already_in_library + (result.books_not_imported_copy ?? 0);
  const failed = result.failed ?? 0;
  const more = result.imported - result.books.length;
  return (
    <Box sx={{ mt: 2 }} data-testid="manual-import-result">
      <Alert severity={failed > 0 || result.files_left_out > 0 ? 'warning' : 'success'}>
        {n(result.found, 'book')} found: {result.imported.toLocaleString()} imported, {known.toLocaleString()} already in
        the library. {n(result.files_left_out, 'file')} left out, {failed.toLocaleString()} failed.
      </Alert>
      {result.books.length > 0 && (
        <>
          <Typography variant="subtitle2" sx={{ mt: 2 }}>
            Imported
          </Typography>
          {result.books.map((b) => (
            <Typography key={b.id} variant="body2">
              <Link component={RouterLink} to={bookPath(b.id)}>
                {b.title || 'Untitled book'}
              </Link>
            </Typography>
          ))}
          {more > 0 && <Typography variant="body2">and {more.toLocaleString()} more</Typography>}
        </>
      )}
      {result.left_out.length > 0 && (
        <>
          <Typography variant="subtitle2" sx={{ mt: 2 }}>
            Left out (<Link component={RouterLink} to={withQuery(pagePaths.review, 'section=held')}>details</Link>)
          </Typography>
          {result.left_out.map((h) => (
            <Box key={`${h.folder} ${h.kind}`} sx={{ mb: 1 }}>
              <Typography variant="body2" sx={{ overflowWrap: 'anywhere' }}>
                {h.folder} ({n(h.file_count, 'file')})
              </Typography>
              <Typography variant="body2" color="text.secondary">
                {HELD_WHY[h.kind] ?? 'It was left out of the library.'}
              </Typography>
            </Box>
          ))}
        </>
      )}
      {!!result.failed_sample?.length && (
        <>
          <Typography variant="subtitle2" sx={{ mt: 2 }}>
            Failed
          </Typography>
          {result.failed_sample.map((f) => (
            <Typography key={`${f.file_path} ${f.stage}`} variant="body2" sx={{ overflowWrap: 'anywhere' }}>
              {f.file_path}: {f.reason}
            </Typography>
          ))}
        </>
      )}
    </Box>
  );
}

// What the server takes as one audio file; anything else is asked for as a folder.
const AUDIO_FILE = /\.(m4b|m4a|mp3|mp4|aac|flac|ogg|opus|wma|wav|aax|aaxc)$/i;

interface OneBook {
  id: string;
  title: string;
  file_count?: number;
  organize_skipped?: string;
}

function OneBookResult({ book }: { book: OneBook }) {
  return (
    <Alert severity={book.organize_skipped ? 'warning' : 'success'} sx={{ mt: 2 }} data-testid="one-book-result">
      Imported{' '}
      <Link component={RouterLink} to={bookPath(book.id)}>
        {book.title || 'Untitled book'}
      </Link>
      {book.file_count ? ` as one book (${n(book.file_count, 'file')}).` : '.'}
      {book.organize_skipped && ` It was not organized: ${book.organize_skipped}`}
    </Alert>
  );
}

/**
 * The one import dialog, for a path on the server. By default it runs the
 * library.import job, which finds every book at or below the path, and shows what
 * came of it. "One book" makes the path a single book instead: a folder whose
 * chapters each carry their own title would otherwise be split. Mount it only
 * while it is open. Closing it does not stop a running job.
 */
export function ImportDialog({ initialPath, onPath, onClose, onImported }: ImportDialogProps) {
  const [path, setPath] = useState(initialPath);
  const [starting, setStarting] = useState(false);
  const [runId, setRunId] = useState<string | null>(null);
  const [run, setRun] = useState<api.OperationV2 | null>(null);
  const [result, setResult] = useState<api.LibraryImportResult | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [asOne, setAsOne] = useState(false);
  // Opt-in: an import moves no file unless asked.
  const [organize, setOrganize] = useState(false);
  const [oneBook, setOneBook] = useState<OneBook | null>(null);
  const imported = useRef(onImported);
  useEffect(() => {
    imported.current = onImported;
  });

  useEffect(() => {
    if (!runId) return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout>;
    const poll = async () => {
      try {
        const op = await api.getOperationV2(runId);
        if (cancelled) return;
        if (!isTerminal(op.status)) {
          setRun(op);
          timer = setTimeout(poll, POLL_MS);
          return;
        }
        // A run that failed on some files still says what it imported.
        const stored = await api.getOperationResult(runId).catch(() => null);
        if (cancelled) return;
        setResult(asImportResult(stored?.result_data));
        if (op.status !== 'completed') setError(op.error_message || 'The import did not finish.');
        setRun(op);
        setRunId(null);
        imported.current();
      } catch (e) {
        if (cancelled) return;
        setError(`${message(e, 'The progress could not be read.')} The import may still be running.`);
        setRunId(null);
      }
    };
    timer = setTimeout(poll, POLL_MS);
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [runId]);

  const busy = starting || runId !== null;
  const done = !busy && (oneBook !== null || (run !== null && isTerminal(run.status)));
  const total = run?.progress_total ?? 0;
  const current = run?.progress_current ?? 0;

  // A one-book import answers when it is finished, so there is no job to go back to.
  const blocked = asOne && starting;

  const start = async () => {
    const wanted = path.trim();
    if (!wanted) return;
    setStarting(true);
    setError(null);
    setResult(null);
    setRun(null);
    setOneBook(null);
    onPath(wanted);
    try {
      if (asOne) {
        const add = AUDIO_FILE.test(wanted) ? api.importFile : api.importFolder;
        setOneBook(await add(wanted, organize));
        imported.current();
        return;
      }
      const { operation_id: id } = await api.startLibraryImport(wanted);
      if (!id) throw new Error('The import did not start.');
      setRunId(id);
    } catch (e) {
      setError(message(e, 'The import did not start.'));
    } finally {
      setStarting(false);
    }
  };

  return (
    <Dialog open onClose={blocked ? undefined : onClose} maxWidth="md" fullWidth aria-labelledby="import-title">
      <DialogTitle id="import-title">Import</DialogTitle>
      <DialogContent>
        <TextField
          fullWidth
          autoFocus
          margin="dense"
          label="Absolute path"
          value={path}
          onChange={(e) => setPath(e.target.value)}
          placeholder="/path/to/audiobook-or-folder"
          helperText="One audio file, or a folder."
          disabled={busy}
        />
        <RadioGroup
          aria-label="What to import"
          value={asOne ? 'one' : 'all'}
          onChange={(e) => setAsOne(e.target.value === 'one')}
        >
          <FormControlLabel
            value="all"
            control={<Radio size="small" />}
            disabled={busy || done}
            label="Every book found there. Unfinished downloads are left out."
          />
          <FormControlLabel
            value="one"
            control={<Radio size="small" />}
            disabled={busy || done}
            label="One book: all audio files directly in the folder, in chapter order"
          />
        </RadioGroup>
        {asOne && (
          <FormControlLabel
            sx={{ ml: 2 }}
            control={<Checkbox size="small" checked={organize} onChange={(e) => setOrganize(e.target.checked)} />}
            disabled={busy || done}
            label="Organize into library after import"
          />
        )}
        {!busy && !done && (
          <ServerFileBrowser
            initialPath="/"
            showFiles
            allowDirSelect
            allowFileSelect
            onSelect={(picked) => {
              // The browser also reports the folder it opens at, which nobody picked.
              if (picked === '/') return;
              setPath(picked);
              onPath(picked);
            }}
          />
        )}
        {busy && (
          <Box sx={{ mt: 2 }}>
            <Typography variant="body2" color="text.secondary" sx={{ mb: 1 }}>
              {asOne ? 'Reading the files...' : run?.progress_message || run?.current_phase || 'Waiting for progress...'}
            </Typography>
            <LinearProgress
              aria-label="Importing"
              variant={total > 0 ? 'determinate' : 'indeterminate'}
              value={total > 0 ? Math.min(100, Math.round((current / total) * 100)) : 0}
            />
          </Box>
        )}
        {error && (
          <Alert severity="error" sx={{ mt: 2 }}>
            {error}
          </Alert>
        )}
        {done && !oneBook && !result && !error && (
          <Alert severity="info" sx={{ mt: 2 }}>
            The import finished, but its result could not be read.
          </Alert>
        )}
        {result && <ImportResult result={result} />}
        {oneBook && <OneBookResult book={oneBook} />}
      </DialogContent>
      <DialogActions>
        {run && (
          <Button component={RouterLink} to={activityOpPath(run.id)} sx={{ mr: 'auto' }}>
            Show the job
          </Button>
        )}
        <Button onClick={onClose} disabled={blocked}>{busy && !blocked ? 'Continue in the background' : done ? 'Close' : 'Cancel'}</Button>
        {done ? (
          <Button
            variant="contained"
            onClick={() => {
              setRun(null);
              setResult(null);
              setOneBook(null);
              setError(null);
            }}
          >
            Import more
          </Button>
        ) : (
          <Button variant="contained" onClick={() => void start()} disabled={busy || !path.trim()}>
            {busy ? 'Importing...' : 'Start import'}
          </Button>
        )}
      </DialogActions>
    </Dialog>
  );
}
