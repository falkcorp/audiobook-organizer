// file: web/src/components/review/compare/CandidateCompareDrawer.tsx
// guid: a6f7b8c9-d0e1-2345-fabc-af6789012345
// CandidateCompareDrawer is a right-side Drawer that shows a full side-by-side
// comparison of the two books in a dedup candidate, plus the score breakdown.
// It fetches the breakdown data on open via GET /api/v1/dedup/candidates/:id/breakdown.
// Memory-leak discipline: AbortController on fetch, cleaned up on close/unmount.

import { useEffect, useRef, useState } from 'react';
import {
  Alert,
  Box,
  Button,
  Chip,
  CircularProgress,
  Divider,
  Drawer,
  IconButton,
  Stack,
  Tab,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableRow,
  Tabs,
  Tooltip,
  Typography,
} from '@mui/material';
import CloseIcon from '@mui/icons-material/Close';
import MergeIcon from '@mui/icons-material/MergeType';
import VisibilityOffIcon from '@mui/icons-material/VisibilityOff';
import OpenInNewIcon from '@mui/icons-material/OpenInNew';
import { useNavigate } from 'react-router';
import * as api from '../../../services/api';
import { mergePairAndWait } from '../../../utils/mergeJobOutcome';
import type {
  AcoustIDCompareResponse,
  DedupBookDetail,
  DedupCandidateBreakdownResponse,
  DedupSignal,
} from '../../../services/api';
import { ScoreBadgeRow } from './ScoreBadgeRow';
import { EvidencePanel } from '../evidence/EvidencePanel';
import { dedupEvidence } from '../evidence/adapters';
// One label map for every surface. This file kept its own near-duplicate until
// 2026-09-01; it had already drifted from the other two copies.
import { isPrimaryKind, signalLabel } from '../evidence/signalLabels';
import { FileInfoCompare } from './FileInfoCompare';
import { AudioSamplePair } from './AudioSamplePair';
import { FingerprintPair } from './FingerprintCanvas';
import { bookPath } from '../../../lib/pagePaths';

interface CandidateCompareDrawerProps {
  /** Candidate ID to load breakdown for, or null to close. */
  candidateId: number | null;
  onClose: () => void;
  /** Called after a successful merge action. */
  onMerged?: (candidateId: number, keepId?: string) => void;
  /** Called after a dismiss action. */
  onDismissed?: (candidateId: number) => void;
  /**
   * The active tab, when the owner holds it (so the address bar can say which tab
   * is open). Omit both props and the drawer keeps its own tab, which resets to the
   * first one each time a candidate opens.
   */
  tab?: number;
  onTabChange?: (tab: number) => void;
}

function formatBytes(bytes: number | undefined): string {
  if (bytes == null) return 'Unknown';
  if (bytes < 1024) return `${bytes}B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(0)}KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)}MB`;
}

function formatDuration(seconds: number | undefined): string {
  if (seconds == null) return 'Unknown';
  const h = Math.floor(seconds / 3600);
  const m = Math.floor((seconds % 3600) / 60);
  if (h > 0) return `${h}h ${m}m`;
  return `${m}m`;
}

function formatPartCount(count: number): string {
  return `${count} ${count === 1 ? 'part' : 'parts'}`;
}

function normalizeCompareValue(value: string): string {
  return value.trim().toLowerCase();
}

function totalFileSize(book: DedupBookDetail): number | undefined {
  const fileTotal = book.files?.reduce((sum, file) => sum + (file.file_size ?? 0), 0) ?? 0;
  return fileTotal > 0 ? fileTotal : book.file_size;
}

// describeRuntime renders the book's canonical runtime (server-computed sum
// over its files). A partial runtime is a lower bound and says so; it used to
// show Book.Duration, which for a multi-file book with unprobed chapters is
// the length of only the first file or two.
function describeRuntime(book: DedupBookDetail): string {
  const rt = book.runtime;
  if (!rt) return formatDuration(book.duration);
  const missing = rt.files_missing_unmatched ?? 0;
  const offDisk =
    missing > 0 ? `, ${missing} ${missing === 1 ? 'file' : 'files'} missing from disk` : '';
  const complete =
    rt.seconds > 0 &&
    (rt.source === 'book_aggregate' ||
      (rt.source === 'files' && rt.files_known === rt.files_counted));
  if (complete) return `${formatDuration(rt.seconds)}${offDisk ? ` (${offDisk.slice(2)})` : ''}`;
  if (rt.source === 'files' && rt.files_known > 0) {
    return `at least ${formatDuration(rt.seconds)} (${rt.files_known} of ${rt.files_counted} files measured${offDisk})`;
  }
  return 'Unknown';
}

interface MetadataCompareRowProps {
  id: string;
  label: string;
  left: string;
  right: string;
}

function MetadataCompareRow({ id, label, left, right }: MetadataCompareRowProps) {
  const different = normalizeCompareValue(left) !== normalizeCompareValue(right);
  return (
    <Box
      data-testid={`metadata-row-${id}`}
      data-different={different ? 'true' : 'false'}
      sx={[
        {
          display: 'grid',
          gridTemplateColumns: { xs: '1fr', sm: '140px minmax(0, 1fr) minmax(0, 1fr)' },
          gap: { xs: 0.75, sm: 1 },
          alignItems: 'stretch',
          p: 1,
          borderRadius: 1,
        },
        different
          ? {
              bgcolor: 'warning.light',
            }
          : {
              bgcolor: 'transparent',
            },
        different
          ? {
              color: 'warning.contrastText',
            }
          : {
              color: 'inherit',
            },
      ]}
    >
      <Typography
        variant="caption"
        color={different ? 'inherit' : 'text.secondary'}
        sx={{
          fontWeight: 700,
        }}
      >
        {label}
      </Typography>
      <Typography variant="body2" sx={{ minWidth: 0, overflowWrap: 'anywhere' }}>
        {left}
      </Typography>
      <Typography variant="body2" sx={{ minWidth: 0, overflowWrap: 'anywhere' }}>
        {right}
      </Typography>
    </Box>
  );
}

interface MetadataComparePanelProps {
  bookA: DedupBookDetail;
  bookB: DedupBookDetail;
  signals: DedupSignal[];
}

function MetadataComparePanel({ bookA, bookB, signals }: MetadataComparePanelProps) {
  const rows: MetadataCompareRowProps[] = [
    {
      id: 'series',
      label: 'Series',
      left: bookA.series_name ?? (bookA.series_id != null ? `Series #${bookA.series_id}` : 'None'),
      right: bookB.series_name ?? (bookB.series_id != null ? `Series #${bookB.series_id}` : 'None'),
    },
    {
      id: 'narrator',
      label: 'Narrator',
      left: bookA.narrator ?? 'Unknown',
      right: bookB.narrator ?? 'Unknown',
    },
    {
      id: 'parts',
      label: 'Parts',
      left: formatPartCount(bookA.files?.length ?? 0),
      right: formatPartCount(bookB.files?.length ?? 0),
    },
    {
      id: 'duration',
      label: 'Duration',
      left: describeRuntime(bookA),
      right: describeRuntime(bookB),
    },
    {
      id: 'file-size',
      label: 'File size',
      left: formatBytes(totalFileSize(bookA)),
      right: formatBytes(totalFileSize(bookB)),
    },
  ];

  return (
    <Stack spacing={1.5} data-testid="metadata-compare-panel">
      <Stack
        direction="row"
        spacing={0.75}
        useFlexGap
        sx={{
          alignItems: 'center',
          flexWrap: 'wrap',
        }}
      >
        <Typography
          variant="caption"
          sx={{
            fontWeight: 700,
            color: 'text.secondary',
          }}
        >
          Signals fired
        </Typography>
        {signals.length > 0 ? (
          signals.map((signal) => (
            // `primary` is not on the wire; it is re-derived from the kind.
            // See isPrimaryKind -- the backend does not serialize the
            // primary/supporting split that score.go applies internally.
            <Tooltip key={signal.kind} title={signal.evidence}>
              <Chip
                label={signalLabel(signal.kind)}
                size="small"
                color={isPrimaryKind(signal.kind) ? 'primary' : 'default'}
                variant={isPrimaryKind(signal.kind) ? 'filled' : 'outlined'}
              />
            </Tooltip>
          ))
        ) : (
          <Typography
            variant="caption"
            sx={{
              color: 'text.disabled',
              fontStyle: 'italic',
            }}
          >
            No signal data available.
          </Typography>
        )}
      </Stack>

      <Box
        sx={{
          display: 'grid',
          gridTemplateColumns: { xs: '1fr', sm: '140px minmax(0, 1fr) minmax(0, 1fr)' },
          gap: { xs: 0.5, sm: 1 },
          px: 1,
        }}
      >
        <Box />
        <Typography
          variant="caption"
          sx={{
            color: 'text.secondary',
            fontWeight: 700,
          }}
        >
          Book A
        </Typography>
        <Typography
          variant="caption"
          sx={{
            color: 'text.secondary',
            fontWeight: 700,
          }}
        >
          Book B
        </Typography>
      </Box>

      <Stack spacing={0.5}>
        {rows.map((row) => (
          <MetadataCompareRow key={row.id} {...row} />
        ))}
      </Stack>
    </Stack>
  );
}

const AUDIO_SEGMENT_LABELS: Record<string, string> = {
  seg0: 'Intro',
  seg1: 'Body 1',
  seg2: 'Body 2',
  seg3: 'Body 3',
  seg4: 'Body 4',
  seg5: 'Body 5',
  seg6: 'Outro',
};

interface AudioMatchSectionProps {
  bookAId: string;
  bookBId: string;
}

// On-demand audio comparison. Nothing is fetched until the button is clicked:
// the comparison reads the stored fingerprints of both books and is not needed
// to judge most pairs. Remount with a new key when the pair changes.
function AudioMatchSection({ bookAId, bookBId }: AudioMatchSectionProps) {
  const [result, setResult] = useState<AcoustIDCompareResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const abortRef = useRef<AbortController | null>(null);

  useEffect(() => () => abortRef.current?.abort(), []);

  const check = () => {
    abortRef.current?.abort();
    const ctrl = new AbortController();
    abortRef.current = ctrl;
    setLoading(true);
    setError(null);
    setResult(null);
    api
      .compareAcoustID(bookAId, bookBId, { signal: ctrl.signal })
      .then((resp) => {
        if (!ctrl.signal.aborted) setResult(resp);
      })
      .catch((err: unknown) => {
        if (!ctrl.signal.aborted) {
          setError(err instanceof Error ? err.message : 'Audio comparison failed');
        }
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setLoading(false);
      });
  };

  const hasAnySegments = result ? result.segment_scores.some((s) => s.hash_a || s.hash_b) : false;

  return (
    <Box sx={{ mt: 3 }} data-testid="audio-match-section">
      <Divider sx={{ mb: 2 }} />
      <Typography variant="subtitle2" gutterBottom>
        Audio match
      </Typography>
      <Stack direction="row" spacing={1} sx={{ alignItems: 'center', mb: 1 }}>
        <Button
          size="small"
          variant="outlined"
          onClick={check}
          disabled={loading}
          data-testid="audio-match-check-btn"
        >
          Check audio match
        </Button>
        {loading && <CircularProgress size={18} data-testid="audio-match-loading" />}
      </Stack>
      {error && (
        <Alert severity="error" data-testid="audio-match-error">
          {error}
        </Alert>
      )}
      {result && (
        <Box data-testid="audio-match-result">
          <Chip
            size="small"
            sx={{ mb: 1 }}
            label={
              hasAnySegments
                ? `${Math.round(result.overall_score * 100)}% match`
                : 'No fingerprint data'
            }
            color={
              !hasAnySegments
                ? 'default'
                : result.overall_score >= 0.85
                  ? 'error'
                  : result.overall_score >= 0.6
                    ? 'warning'
                    : 'default'
            }
          />
          {!hasAnySegments && (
            <Typography variant="caption" sx={{ color: 'text.secondary', display: 'block' }}>
              One or both of these books has no stored audio fingerprints, so there is nothing to
              compare.
            </Typography>
          )}
          {hasAnySegments && (
            <TableContainer>
              <Table size="small">
                <TableHead>
                  <TableRow>
                    <TableCell>Segment</TableCell>
                    <TableCell align="center">Book A</TableCell>
                    <TableCell align="center">Book B</TableCell>
                    <TableCell align="center">Match</TableCell>
                  </TableRow>
                </TableHead>
                <TableBody>
                  {result.segment_scores.map((seg) => (
                    <TableRow key={seg.segment}>
                      <TableCell>
                        <strong>{AUDIO_SEGMENT_LABELS[seg.segment] ?? seg.segment}</strong>
                      </TableCell>
                      <TableCell align="center">
                        {seg.hash_a ? 'fingerprinted' : <em>not fingerprinted</em>}
                      </TableCell>
                      <TableCell align="center">
                        {seg.hash_b ? 'fingerprinted' : <em>not fingerprinted</em>}
                      </TableCell>
                      <TableCell align="center">
                        {!seg.hash_a || !seg.hash_b ? (
                          <Chip label="n/a" size="small" variant="outlined" />
                        ) : seg.match ? (
                          <Chip label="✓ match" size="small" color="success" />
                        ) : (
                          <Chip label="✗ differ" size="small" color="error" />
                        )}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </TableContainer>
          )}
        </Box>
      )}
    </Box>
  );
}

export function CandidateCompareDrawer({
  candidateId,
  onClose,
  onMerged,
  onDismissed,
  tab,
  onTabChange,
}: CandidateCompareDrawerProps) {
  const navigate = useNavigate();
  const [data, setData] = useState<DedupCandidateBreakdownResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [actionLoading, setActionLoading] = useState<string | null>(null);
  const [localTab, setLocalTab] = useState(0);
  const controlled = tab !== undefined && onTabChange !== undefined;
  const activeTab = controlled ? tab : localTab;
  const setActiveTab = controlled ? onTabChange : setLocalTab;
  const [fpData, setFpData] = useState<AcoustIDCompareResponse | null>(null);
  const [fpLoading, setFpLoading] = useState(false);
  const abortRef = useRef<AbortController | null>(null);
  const fpAbortRef = useRef<AbortController | null>(null);

  // Fetch breakdown whenever candidateId changes.
  useEffect(() => {
    if (candidateId == null) {
      setData(null);
      setError(null);
      return;
    }

    // Cancel any prior in-flight request.
    abortRef.current?.abort();
    const ctrl = new AbortController();
    abortRef.current = ctrl;

    setLoading(true);
    setError(null);
    setData(null);
    // Controlled: the owner keys the tab to the candidate, so it is already right.
    setLocalTab(0);
    setFpData(null);

    api
      .getDedupCandidateBreakdown(candidateId, ctrl.signal)
      .then((resp: DedupCandidateBreakdownResponse) => {
        if (!ctrl.signal.aborted) {
          setData(resp);
        }
      })
      .catch((err: unknown) => {
        if (!ctrl.signal.aborted) {
          setError(err instanceof Error ? err.message : 'Failed to load breakdown');
        }
      })
      .finally(() => {
        if (!ctrl.signal.aborted) {
          setLoading(false);
        }
      });

    return () => {
      ctrl.abort();
    };
  }, [candidateId]);

  // Cleanup on unmount.
  useEffect(() => {
    return () => {
      abortRef.current?.abort();
      fpAbortRef.current?.abort();
    };
  }, []);

  // Lazy-load fingerprint comparison when the Fingerprint tab (index 3) is first opened.
  useEffect(() => {
    const bA = data?.book_a;
    const bB = data?.book_b;
    if (activeTab !== 3 || !bA || !bB || fpData || fpLoading) return;
    fpAbortRef.current?.abort();
    const ctrl = new AbortController();
    fpAbortRef.current = ctrl;
    setFpLoading(true);
    api
      .compareAcoustID(bA.id, bB.id)
      .then((resp) => {
        if (!ctrl.signal.aborted) setFpData(resp);
      })
      .catch(() => {
        /* non-critical: fingerprint view stays empty */
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setFpLoading(false);
      });
    return () => ctrl.abort();
  }, [activeTab, data, fpData, fpLoading]);

  const handleMerge = async (keepId?: string) => {
    if (!candidateId) return;
    const key = keepId ? `merge:${keepId}` : 'merge';
    setActionLoading(key);
    try {
      // Waits for the merge run, so a refused merge stays on screen here.
      await mergePairAndWait(candidateId, keepId);
      onMerged?.(candidateId, keepId);
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Merge failed');
    } finally {
      setActionLoading(null);
    }
  };

  const handleDismiss = async () => {
    if (!candidateId) return;
    setActionLoading('dismiss');
    try {
      await api.rejectDedupCandidate(candidateId);
      onDismissed?.(candidateId);
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Dismiss failed');
    } finally {
      setActionLoading(null);
    }
  };

  const candidate = data?.candidate;
  const bookA = data?.book_a;
  const bookB = data?.book_b;

  return (
    <Drawer
      anchor="right"
      open={candidateId != null}
      onClose={onClose}
      data-testid="candidate-compare-drawer"
      slotProps={{
        paper: { sx: { width: { xs: '100%', sm: 640, md: 780 }, p: 0 } },
      }}
    >
      {/* Header */}
      <Box
        sx={{
          display: 'flex',
          alignItems: 'center',
          px: 2,
          py: 1.5,
          borderBottom: 1,
          borderColor: 'divider',
          gap: 1,
        }}
      >
        <Typography
          variant="subtitle1"
          sx={{
            fontWeight: 600,
            flex: 1,
          }}
        >
          Candidate #{candidateId}
        </Typography>
        {candidate && (
          <ScoreBadgeRow band={candidate.band} score={candidate.score} layer={candidate.layer} />
        )}
        <Tooltip title="Close">
          <IconButton size="small" onClick={onClose} aria-label="close drawer">
            <CloseIcon />
          </IconButton>
        </Tooltip>
      </Box>

      {/* Content */}
      <Box sx={{ flex: 1, overflow: 'auto', p: 2 }}>
        {loading && (
          <Box sx={{ display: 'flex', justifyContent: 'center', py: 4 }}>
            <CircularProgress />
          </Box>
        )}
        {error && (
          <Alert severity="error" onClose={() => setError(null)} sx={{ mb: 2 }}>
            {error}
          </Alert>
        )}

        {data && !loading && (
          <>
            {candidate?.source === 'manual' && (
              <Alert severity="info" sx={{ mb: 2 }} data-testid="drawer-pinned-notice">
                <Typography variant="body2" sx={{ fontWeight: 600 }}>
                  Pinned for human review
                  {candidate.source_note ? `: ${candidate.source_note}` : ''}
                </Typography>
                <Typography variant="body2">
                  Automated passes do not merge, dismiss or re-score this pair.
                </Typography>
                {candidate.ai_advice_verdict && (
                  <Typography variant="body2" sx={{ mt: 1 }} data-testid="drawer-ai-advice">
                    AI advice (not applied):{' '}
                    <strong>
                      {candidate.ai_advice_verdict === 'duplicate'
                        ? 'duplicate'
                        : candidate.ai_advice_verdict === 'not_duplicate'
                          ? 'not a duplicate'
                          : candidate.ai_advice_verdict}
                    </strong>
                    {candidate.ai_advice_reason ? ` — ${candidate.ai_advice_reason}` : ''}
                  </Typography>
                )}
              </Alert>
            )}
            {/* Action bar */}
            <Stack
              direction="row"
              spacing={1}
              useFlexGap
              sx={{
                flexWrap: 'wrap',
                mb: 2,
              }}
            >
              {candidate?.status === 'pending' && (
                <>
                  <Tooltip title="Merge — auto-pick primary">
                    <span>
                      <Button
                        variant="contained"
                        color="primary"
                        size="small"
                        startIcon={
                          actionLoading === 'merge' ? <CircularProgress size={14} /> : <MergeIcon />
                        }
                        disabled={actionLoading != null}
                        onClick={() => handleMerge()}
                        data-testid="drawer-merge-btn"
                      >
                        Merge
                      </Button>
                    </span>
                  </Tooltip>
                  {bookA && (
                    <Tooltip title={`Keep "${bookA.title}" as primary`}>
                      <span>
                        <Button
                          variant="outlined"
                          size="small"
                          disabled={actionLoading != null}
                          onClick={() => handleMerge(bookA.id)}
                        >
                          Keep A
                        </Button>
                      </span>
                    </Tooltip>
                  )}
                  {bookB && (
                    <Tooltip title={`Keep "${bookB.title}" as primary`}>
                      <span>
                        <Button
                          variant="outlined"
                          size="small"
                          disabled={actionLoading != null}
                          onClick={() => handleMerge(bookB.id)}
                        >
                          Keep B
                        </Button>
                      </span>
                    </Tooltip>
                  )}
                  <Button
                    variant="outlined"
                    color="inherit"
                    size="small"
                    startIcon={
                      actionLoading === 'dismiss' ? (
                        <CircularProgress size={14} />
                      ) : (
                        <VisibilityOffIcon />
                      )
                    }
                    disabled={actionLoading != null}
                    onClick={handleDismiss}
                    data-testid="drawer-dismiss-btn"
                  >
                    Dismiss
                  </Button>
                  {bookA && bookB && (
                    <AudioSamplePair
                      bookA={bookA}
                      bookB={bookB}
                      onKeep={(winnerId: string | undefined) => handleMerge(winnerId)}
                    />
                  )}
                </>
              )}
              {/* Deep-link buttons to book detail pages */}
              {bookA && (
                <Tooltip title={`Open "${bookA.title}" in library`}>
                  <IconButton
                    size="small"
                    onClick={() => navigate(bookPath(bookA.id))}
                    aria-label={`Open book A: ${bookA.title}`}
                  >
                    <OpenInNewIcon fontSize="small" />
                  </IconButton>
                </Tooltip>
              )}
            </Stack>

            <Divider sx={{ mb: 2 }} />

            {/* Tabs: Files | Score Breakdown | Metadata | Fingerprint */}
            <Tabs
              value={activeTab}
              onChange={(_: unknown, v: number) => setActiveTab(v)}
              sx={{ mb: 2, borderBottom: 1, borderColor: 'divider' }}
            >
              <Tab label="Files" data-testid="drawer-tab-files" />
              <Tab label="Score Breakdown" data-testid="drawer-tab-breakdown" />
              <Tab label="Metadata" data-testid="drawer-tab-metadata" />
              <Tab label="Fingerprint" data-testid="drawer-tab-fingerprint" />
            </Tabs>

            {activeTab === 0 && bookA && bookB && <FileInfoCompare bookA={bookA} bookB={bookB} />}
            {activeTab === 0 && (!bookA || !bookB) && (
              <Typography
                variant="body2"
                sx={{
                  color: 'text.secondary',
                }}
              >
                Book details unavailable.
              </Typography>
            )}

            {activeTab === 1 && candidate?.score_breakdown && (
              <EvidencePanel evidence={dedupEvidence(candidate.score_breakdown)} />
            )}
            {activeTab === 1 && !candidate?.score_breakdown && (
              <Typography
                variant="body2"
                sx={{
                  color: 'text.secondary',
                  fontStyle: 'italic',
                }}
              >
                No score breakdown available (pre-T015 candidate — run rescore to backfill).
              </Typography>
            )}

            {activeTab === 2 && bookA && bookB && (
              <MetadataComparePanel
                bookA={bookA}
                bookB={bookB}
                signals={candidate?.score_breakdown?.signals ?? []}
              />
            )}
            {activeTab === 2 && (!bookA || !bookB) && (
              <Typography
                variant="body2"
                sx={{
                  color: 'text.secondary',
                }}
              >
                Book metadata unavailable.
              </Typography>
            )}

            {activeTab === 3 && (
              <Box
                sx={{
                  display: 'flex',
                  flexDirection: 'column',
                  alignItems: 'center',
                  gap: 2,
                  pt: 1,
                }}
              >
                {fpLoading && <CircularProgress size={32} />}
                {!fpLoading && fpData && fpData.segment_scores.length > 0 && (
                  <FingerprintPair
                    hashA={fpData.segment_scores[0]?.hash_a ?? ''}
                    hashB={fpData.segment_scores[0]?.hash_b ?? ''}
                    width={220}
                    rows={64}
                  />
                )}
                {!fpLoading && !fpData && (
                  <Typography
                    variant="body2"
                    sx={{
                      color: 'text.secondary',
                      fontStyle: 'italic',
                    }}
                  >
                    No fingerprint data — run acoustid.scan to generate fingerprints first.
                  </Typography>
                )}
              </Box>
            )}

            {bookA && bookB && (
              <AudioMatchSection
                key={`${bookA.id}:${bookB.id}`}
                bookAId={bookA.id}
                bookBId={bookB.id}
              />
            )}
          </>
        )}
      </Box>
    </Drawer>
  );
}
