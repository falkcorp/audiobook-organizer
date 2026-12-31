// file: web/src/components/review/LaneSwitch.tsx
// guid: 8e0cb84b-6ca3-48f6-9d08-fb0e20f18886
//
// Where you are on the Review page, and how to get elsewhere. The page is one
// queue; each lane is a section's full list, opened from the section's "Full
// view" or from this menu, with one button back to the queue. The menu names
// every list, because the queue leaves out a section with nothing waiting. It ends with the
// chapter list, a page of its own: a report, not a question the queue asks.

import { useState } from 'react';
import { Link as RouterLink } from 'react-router';
import { Button, Chip, Divider, ListItemText, Menu, MenuItem, Stack, Typography } from '@mui/material';
import ArrowBackIcon from '@mui/icons-material/ArrowBack';
import ArrowDropDownIcon from '@mui/icons-material/ArrowDropDown';
import { useReviewStore } from '../../stores/useReviewStore';
import { pagePaths } from '../../lib/pagePaths';
import { LANES, LANE_ORDER } from './lanes';
import type { ReviewLane, ReviewView } from './reviewActions';

export function LaneSwitch(props: {
  lane: ReviewView;
  onOpen: (lane: ReviewLane) => void;
  onBack: () => void;
}) {
  const { lane, onOpen, onBack } = props;
  const [anchor, setAnchor] = useState<HTMLElement | null>(null);
  const summary = useReviewStore((s) => s.summary);
  const waiting = (id: ReviewLane) =>
    summary?.sections.find((s) => s.id === id && s.state === 'ok')?.actionable ?? 0;
  const inQueue = lane === 'all';

  return (
    <Stack
      component="nav"
      aria-label="Review lists"
      direction="row"
      spacing={1}
      sx={{ alignItems: 'center', minHeight: 48 }}
    >
      {inQueue ? (
        <Typography variant="h6" component="h1">
          Review queue
        </Typography>
      ) : (
        <Button size="small" startIcon={<ArrowBackIcon />} onClick={onBack} data-testid="review-back">
          Review queue
        </Button>
      )}
      <Button
        size="small"
        variant={inQueue ? 'text' : 'outlined'}
        endIcon={<ArrowDropDownIcon />}
        onClick={(e) => setAnchor(e.currentTarget)}
        aria-haspopup="menu"
        aria-expanded={Boolean(anchor)}
        data-testid="lane-menu"
      >
        {inQueue ? 'Full lists' : LANES[lane].label}
      </Button>
      <Menu
        anchorEl={anchor}
        open={Boolean(anchor)}
        onClose={() => setAnchor(null)}
        slotProps={{ list: { 'aria-label': 'Full lists' } }}
      >
        {LANE_ORDER.map((id) => (
          <MenuItem
            key={id}
            selected={id === lane}
            aria-current={id === lane ? 'page' : undefined}
            data-testid={`lane-item-${id}`}
            onClick={() => {
              setAnchor(null);
              onOpen(id);
            }}
          >
            <ListItemText>{LANES[id].label}</ListItemText>
            {waiting(id) > 0 && (
              <Chip size="small" label={waiting(id).toLocaleString()} aria-label={`${waiting(id)} waiting`} sx={{ ml: 2 }} />
            )}
          </MenuItem>
        ))}
        <Divider component="li" />
        <MenuItem component={RouterLink} to={pagePaths.chapters} onClick={() => setAnchor(null)}>
          <ListItemText>Chapters</ListItemText>
        </MenuItem>
      </Menu>
    </Stack>
  );
}
