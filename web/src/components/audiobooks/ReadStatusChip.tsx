// file: web/src/components/audiobooks/ReadStatusChip.tsx
// guid: 7c5d6e1f-8a9b-4a70-b8c5-3d7e0f1b9a99

import React, { useCallback, useEffect, useState } from 'react';
import {
  Box,
  Button,
  Chip,
  LinearProgress,
  Menu,
  MenuItem,
  TextField,
  Typography,
} from '@mui/material';
import {
  MenuBook as ReadingIcon,
  CheckCircle as FinishedIcon,
  Cancel as AbandonedIcon,
  RadioButtonUnchecked as UnstartedIcon,
} from '@mui/icons-material';
import {
  type ReadStatus,
  type UserBookState,
  READ_STATUS_LABELS,
  READ_STATUS_COLORS,
  getBookState,
  setBookStatus,
  clearBookStatus,
} from '../../services/readingApi';

interface ReadStatusChipProps {
  bookId: string;
  compact?: boolean;
}

const STATUS_ICONS: Record<ReadStatus, React.ReactNode> = {
  unstarted: <UnstartedIcon fontSize="small" />,
  in_progress: <ReadingIcon fontSize="small" />,
  finished: <FinishedIcon fontSize="small" />,
  abandoned: <AbandonedIcon fontSize="small" />,
};

/** The day of an instant on this computer's calendar, YYYY-MM-DD. */
function localDay(at: Date): string {
  const two = (n: number) => String(n).padStart(2, '0');
  return `${at.getFullYear()}-${two(at.getMonth() + 1)}-${two(at.getDate())}`;
}

export default function ReadStatusChip({ bookId, compact }: ReadStatusChipProps) {
  const [state, setState] = useState<UserBookState | null>(null);
  const [anchorEl, setAnchorEl] = useState<null | HTMLElement>(null);
  const [finishedOn, setFinishedOn] = useState('');
  const [dateError, setDateError] = useState('');

  useEffect(() => {
    getBookState(bookId)
      .then(setState)
      .catch(() => {});
  }, [bookId]);

  const status: ReadStatus = (state?.status as ReadStatus) || 'unstarted';
  const progressPct = state?.progress_pct ?? 0;

  const finishedAt = state?.finished_at;
  const handleClick = useCallback(
    (e: React.MouseEvent<HTMLElement>) => {
      setAnchorEl(e.currentTarget);
      setFinishedOn(finishedAt ? localDay(new Date(finishedAt)) : '');
      setDateError('');
    },
    [finishedAt]
  );

  const handleClose = useCallback(() => setAnchorEl(null), []);

  const handleSelect = useCallback(
    async (newStatus: ReadStatus | 'auto') => {
      setAnchorEl(null);
      try {
        if (newStatus === 'auto') {
          const updated = await clearBookStatus(bookId);
          setState(updated);
        } else {
          const updated = await setBookStatus(bookId, newStatus);
          setState(updated);
        }
      } catch {
        // silently fail — chip will show stale state
      }
    },
    [bookId]
  );

  const saveFinishedOn = useCallback(async () => {
    try {
      setState(await setBookStatus(bookId, 'finished', finishedOn));
      setAnchorEl(null);
    } catch (e) {
      setDateError(e instanceof Error ? e.message : 'The date could not be saved.');
    }
  }, [bookId, finishedOn]);

  return (
    <>
      <Chip
        icon={STATUS_ICONS[status] as React.ReactElement}
        label={
          compact
            ? undefined
            : status === 'in_progress'
              ? `${progressPct}%`
              : READ_STATUS_LABELS[status]
        }
        size="small"
        onClick={handleClick}
        sx={{
          bgcolor: READ_STATUS_COLORS[status] + '22',
          color: READ_STATUS_COLORS[status],
          borderColor: READ_STATUS_COLORS[status],
          cursor: 'pointer',
        }}
        variant="outlined"
      />
      {status === 'in_progress' && !compact && (
        <Box sx={{ width: 60, ml: 0.5, display: 'inline-flex', alignItems: 'center' }}>
          <LinearProgress
            variant="determinate"
            value={progressPct}
            sx={{ width: '100%', height: 4, borderRadius: 2 }}
          />
        </Box>
      )}
      <Menu anchorEl={anchorEl} open={Boolean(anchorEl)} onClose={handleClose}>
        {(['unstarted', 'in_progress', 'finished', 'abandoned'] as ReadStatus[]).map((s) => (
          <MenuItem key={s} selected={s === status} onClick={() => handleSelect(s)}>
            <Box sx={{ display: 'flex', alignItems: 'center', gap: 1 }}>
              {STATUS_ICONS[s]}
              <Typography variant="body2">{READ_STATUS_LABELS[s]}</Typography>
            </Box>
          </MenuItem>
        ))}
        {state?.status_manual && (
          <MenuItem onClick={() => handleSelect('auto')}>
            <Typography
              variant="body2"
              sx={{
                color: 'text.secondary',
              }}
            >
              Reset to auto-detected
            </Typography>
          </MenuItem>
        )}
        <Box
          component="li"
          // The menu takes keys to jump between its items.
          onKeyDown={(e: React.KeyboardEvent) => e.key !== 'Escape' && e.stopPropagation()}
          sx={{ display: 'flex', alignItems: 'flex-start', gap: 1, px: 2, pt: 1.5, pb: 1 }}
        >
          <TextField
            type="date"
            size="small"
            label="Finished on"
            value={finishedOn}
            onChange={(e) => setFinishedOn(e.target.value)}
            error={Boolean(dateError)}
            helperText={dateError || undefined}
            slotProps={{
              inputLabel: { shrink: true },
              htmlInput: { max: localDay(new Date()) },
            }}
          />
          <Button size="small" disabled={!finishedOn} onClick={saveFinishedOn} sx={{ mt: 0.5 }}>
            Save
          </Button>
        </Box>
      </Menu>
    </>
  );
}
