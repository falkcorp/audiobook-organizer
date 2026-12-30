// file: web/src/components/profile/FinishedBars.tsx
// guid: c5e0b9a4-2a6d-4f3d-8f0b-7b1f0d9e6a83

import { Box, Tooltip, Typography } from '@mui/material';
import type { ReadingCount } from '../../services/readingHistory';

const PLOT_HEIGHT = 120;

function books(n: number): string {
  return n === 1 ? '1 book' : `${n} books`;
}

/** Finished books per period: one bar each, the highest labelled, every value in its tooltip and to a screen reader. */
export function FinishedBars({
  title,
  counts,
  label,
  tick,
}: {
  title: string;
  counts: ReadingCount[];
  /** The period in full, for the tooltip. */
  label: (name: string) => string;
  /** The period under its bar; '' leaves it out. */
  tick: (name: string, index: number) => string;
}) {
  const max = Math.max(1, ...counts.map((c) => c.count));
  const peak = counts.findIndex((c) => c.count === max);
  return (
    <Box component="figure" sx={{ m: 0, minWidth: 0 }}>
      <Typography component="figcaption" variant="subtitle2" gutterBottom>
        {title}
      </Typography>
      <Box component="ul" sx={{ display: 'flex', gap: '2px', m: 0, p: 0, listStyle: 'none' }}>
        {counts.map((c, i) => (
          <Tooltip key={c.name} title={`${label(c.name)}: ${books(c.count)}`} arrow>
            <Box
              component="li"
              tabIndex={0}
              aria-label={`${label(c.name)}: ${books(c.count)}`}
              sx={{
                flex: '1 1 0',
                minWidth: 0,
                maxWidth: 48,
                '&:hover .bar, &:focus-visible .bar': { opacity: 0.75 },
              }}
            >
              <Box
                sx={{
                  height: PLOT_HEIGHT + 20,
                  display: 'flex',
                  flexDirection: 'column',
                  justifyContent: 'flex-end',
                  alignItems: 'center',
                  borderBottom: 1,
                  borderColor: 'divider',
                }}
              >
                {i === peak && (
                  <Typography variant="caption" color="text.secondary">
                    {c.count}
                  </Typography>
                )}
                <Box
                  className="bar"
                  sx={{
                    width: '100%',
                    maxWidth: 24,
                    height: (c.count / max) * PLOT_HEIGHT,
                    bgcolor: 'primary.main',
                    borderRadius: '4px 4px 0 0',
                  }}
                />
              </Box>
              <Typography
                variant="caption"
                color="text.secondary"
                component="div"
                aria-hidden
                sx={{ textAlign: 'center', whiteSpace: 'nowrap', overflow: 'visible', height: 20 }}
              >
                {tick(c.name, i)}
              </Typography>
            </Box>
          </Tooltip>
        ))}
      </Box>
    </Box>
  );
}
