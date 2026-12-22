// file: web/src/components/inbox/MatchCompare.tsx
// guid: bafacbaf-32cc-46bf-8202-6316878856a2

import { Box, Stack, Table, TableBody, TableCell, TableRow, Typography } from '@mui/material';
import type { CandidateResult } from '../../services/api';
import { compareRows } from '../../mobile/applyQueue';
import { CoverThumb } from '../../mobile/components';

const COVER_SX = { width: 72, height: 72, objectFit: 'cover', borderRadius: 1 } as const;

// The book's current cover beside the match's, each tappable to view full
// screen, so the owner can judge which is better before applying. Shows
// nothing when neither side has a cover.
export function CoverPair(props: { now?: string; match?: string; title: string }) {
  const { now, match, title } = props;
  if (!now && !match) return null;
  const side = (label: string, src: string | undefined, alt: string) => (
    <Stack spacing={0.25} sx={{ alignItems: 'center', flexShrink: 0 }}>
      {src ? (
        <CoverThumb src={src} label={alt} sx={COVER_SX} />
      ) : (
        <Box sx={{ ...COVER_SX, bgcolor: 'action.hover', display: 'flex', alignItems: 'center', justifyContent: 'center' }}>
          <Typography variant="caption" color="text.secondary">
            none
          </Typography>
        </Box>
      )}
      <Typography variant="caption" color="text.secondary">
        {label}
      </Typography>
    </Stack>
  );
  return (
    <Stack direction="row" spacing={1} sx={{ flexShrink: 0 }}>
      {side('Now', now, `Current cover of ${title}`)}
      {side('Match', match, `Match cover of ${title}`)}
    </Stack>
  );
}

export function CompareTable({ row }: { row: CandidateResult }) {
  return (
    <Table size="small" sx={{ '& td': { px: 0.5, py: 0.5, verticalAlign: 'top', wordBreak: 'break-word' } }}>
      <TableBody>
        <TableRow>
          <TableCell sx={{ width: 72 }} />
          <TableCell>
            <Typography variant="caption" color="text.secondary">
              Now
            </Typography>
          </TableCell>
          <TableCell>
            <Typography variant="caption" color="text.secondary">
              Match
            </Typography>
          </TableCell>
        </TableRow>
        {compareRows(row).map((r) => (
          <TableRow key={r.label}>
            <TableCell>
              <Typography variant="caption" color="text.secondary">
                {r.label}
              </Typography>
            </TableCell>
            <TableCell>
              <Typography variant="body2" color={r.current ? 'text.primary' : 'text.disabled'}>
                {r.current || '—'}
              </Typography>
            </TableCell>
            <TableCell>
              <Typography
                variant="body2"
                sx={{ fontWeight: r.changed ? 600 : 400 }}
                color={r.changed ? 'primary.main' : r.candidate ? 'text.primary' : 'text.disabled'}
              >
                {r.candidate || '—'}
              </Typography>
            </TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}
