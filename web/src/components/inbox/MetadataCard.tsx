// file: web/src/components/inbox/MetadataCard.tsx
// guid: c77dff02-e94f-45c1-b9ec-2aac35252e37
//
// One book beside the metadata match found for it, with the reasons the match
// was picked. The phone Apply screen and the review queue show the same card.

import { useState } from 'react';
import {
  Box,
  Button,
  Card,
  CardActions,
  CardContent,
  Checkbox,
  Chip,
  FormControlLabel,
  Stack,
  Typography,
} from '@mui/material';
import type { CandidateResult } from '../../services/api';
import { replaceableAuthors } from '../../mobile/applyQueue';
import { BookRowMenu } from '../common/BookRowMenu';
import { MatchWhy } from '../review/evidence/MatchWhy';
import { CompareTable, CoverPair } from './MatchCompare';
import { matchNeedsYou, type Needs } from './needs';
import { NeedsYou } from './NeedsYou';
import { useInboxNav } from './useInboxNav';

export interface MetadataCardProps {
  row: CandidateResult;
  busy: boolean;
  /** `dropAuthors`: current authors the reviewer chose to replace with the match's. */
  onApply: (dropAuthors: number[]) => void;
  onSkip: () => void;
  onNoMatch: () => void;
  /** Replaces the default reason, for a book that is here because an apply failed. */
  needs?: Needs;
  applyLabel?: string;
  /** The match list may be out of date (the ⋮ menu applied a match or started a search). */
  onChanged?: () => void;
}

export function MetadataCard(props: MetadataCardProps) {
  const { row, busy, onApply, onSkip, onNoMatch, applyLabel = 'Apply', onChanged } = props;
  const nav = useInboxNav();
  const c = row.candidate;
  const needs = props.needs ?? matchNeedsYou(row);
  const id = row.book.id;
  // Never ticked to start with: a likely narrator can also be a real co-author.
  const [replace, setReplace] = useState<Record<number, boolean>>({});
  const others = replaceableAuthors(row);
  const dropAuthors = others.filter((a) => replace[a.id]).map((a) => a.id);
  return (
    <Card variant="outlined" data-testid={`metadata-card-${id}`}>
      <CardContent sx={{ pb: 1 }}>
        <NeedsYou warn={needs.warn}>{needs.text}</NeedsYou>
        <Stack direction="row" spacing={1.5} sx={{ mb: 1 }}>
          <CoverPair now={row.book.cover_url} match={c?.cover_url} title={c?.title || row.book.title} />
          <Box sx={{ minWidth: 0, flex: 1 }}>
            <Stack direction="row" spacing={0.5} sx={{ flexWrap: 'wrap', rowGap: 0.5 }}>
              {c && <Chip size="small" label={c.source} />}
              {c && <Chip size="small" variant="outlined" label={`score ${Math.round(c.score * 100)}`} />}
              {row.stale && <Chip size="small" color="warning" variant="outlined" label="old match" />}
              {row.book.all_files_missing && <Chip size="small" color="error" label="files missing" />}
              {row.book.runtime_status === 'partial' && (
                <Chip size="small" color="warning" variant="outlined" label="length partly known" />
              )}
            </Stack>
            <Button size="small" sx={{ mt: 0.5, px: 0.5, minWidth: 0 }} onClick={() => nav.openBook(id)}>
              Book details
            </Button>
          </Box>
          {!nav.phone && (
            <Box>
              <BookRowMenu
                bookId={id}
                title={row.book.title}
                filePath={row.book.file_path}
                overrides={{ noMatch: onNoMatch }}
                onChanged={onChanged}
              />
            </Box>
          )}
        </Stack>
        {c ? <CompareTable row={row} /> : <Typography variant="body1">{row.book.title}</Typography>}
        {others.map((a) => (
          <FormControlLabel
            key={a.id}
            sx={{ display: 'flex', mt: 0.5 }}
            control={
              <Checkbox
                checked={dropAuthors.includes(a.id)}
                disabled={busy}
                onChange={(e) => setReplace((s) => ({ ...s, [a.id]: e.target.checked }))}
              />
            }
            label={`Replace author ${a.name}${a.narrator ? ' (usually a narrator)' : ''} with ${c?.author}`}
          />
        ))}
        <MatchWhy row={row} dropAuthors={dropAuthors} />
        <Typography
          variant="caption"
          color="text.secondary"
          sx={{ display: 'block', mt: 1, wordBreak: 'break-all' }}
        >
          {row.book.file_path}
        </Typography>
      </CardContent>
      <CardActions sx={{ flexWrap: 'wrap', gap: 1, '& > :not(style) ~ :not(style)': { ml: 0 } }}>
        <Button
          variant="contained"
          size="large"
          disabled={busy || !c || !row.candidate_hash}
          onClick={() => onApply(dropAuthors)}
          sx={{ flex: 1 }}
        >
          {applyLabel}
        </Button>
        <Button variant="outlined" size="large" disabled={busy} onClick={onSkip} sx={{ flex: 1 }}>
          Skip
        </Button>
        <Button size="small" disabled={busy} onClick={onNoMatch}>
          No match
        </Button>
        {nav.phone && (
          <Button size="small" sx={{ ml: 'auto' }} onClick={() => nav.openMatches(id)}>
            Other matches
          </Button>
        )}
      </CardActions>
    </Card>
  );
}
