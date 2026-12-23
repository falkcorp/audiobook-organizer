// file: web/src/mobile/screens/MobileFind.tsx
// guid: 88441c63-9835-42d7-aab8-f4c4480fe9c6
//
// Find any book in the library from the phone. The box takes the Library's
// search grammar (plain words, author:"Name", series:X, ident:missing, ...),
// and a row of quick searches covers the common "which books still need
// work" questions. The query lives in the URL (?q=), so Back from a book
// returns to the same results. With no query it lists the newest books.
// Tapping a row opens the book's page, where its metadata can be searched
// and applied.

import { useState } from 'react';
import { useNavigate, useSearchParams } from 'react-router';
import { Box, Button, Chip, CircularProgress, Stack, Typography } from '@mui/material';
import { getBooks, type Book } from '../../services/api';
import { formatDuration } from '../../utils/mediaFormat';
import { LoadFrame } from '../components';
import { SearchBox } from '../FilterPanel';
import { bookCoverSrc } from '../covers';
import { errorText, useLoad } from '../useLoad';
import { MOBILE_BASE } from '../paths';

const PAGE = 30;

/** Quick searches, in the Library grammar (components/audiobooks/SearchBar.tsx lists them all). */
const QUICK_SEARCHES: Array<{ label: string; q: string }> = [
  { label: 'No metadata yet', q: 'ident:missing' },
  { label: 'Has matches to review', q: 'ident:has_candidates' },
  { label: 'Marked no match', q: 'ident:held' },
  { label: 'No cover', q: 'has_cover:no' },
  { label: 'Not written to files', q: 'review:matched -has_written:yes' },
];

function Thumb({ b }: { b: Book }) {
  const [ok, setOk] = useState(true);
  const sx = { width: 48, height: 48, borderRadius: 1, flexShrink: 0 } as const;
  return ok ? (
    <Box
      component="img"
      src={bookCoverSrc(b)}
      alt=""
      loading="lazy"
      onError={() => setOk(false)}
      sx={{ ...sx, objectFit: 'cover' }}
    />
  ) : (
    <Box sx={{ ...sx, bgcolor: 'action.hover' }} />
  );
}

function BookRow({ b }: { b: Book }) {
  const navigate = useNavigate();
  const sub = [
    b.author_name,
    b.series_name
      ? `${b.series_name}${b.series_position ? ` #${b.series_position}` : ''}`
      : undefined,
    b.duration ? formatDuration(b.duration) : undefined,
  ].filter(Boolean);
  return (
    <Box
      component="li"
      role="button"
      tabIndex={0}
      onClick={() => navigate(`${MOBILE_BASE}/book/${encodeURIComponent(b.id)}`)}
      onKeyDown={(e) => {
        if (e.key === 'Enter') navigate(`${MOBILE_BASE}/book/${encodeURIComponent(b.id)}`);
      }}
      sx={{
        display: 'flex',
        gap: 1.25,
        p: 1,
        borderRadius: 1,
        bgcolor: 'action.hover',
        cursor: 'pointer',
        minWidth: 0,
      }}
    >
      <Thumb key={b.id} b={b} />
      <Box sx={{ minWidth: 0 }}>
        <Typography
          variant="body2"
          sx={{ fontWeight: 600, lineHeight: 1.3, wordBreak: 'break-word' }}
        >
          {b.title || '(no title)'}
        </Typography>
        {sub.length > 0 && (
          <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
            {sub.join(' · ')}
          </Typography>
        )}
        {b.narrator && (
          <Typography variant="caption" color="text.secondary" sx={{ display: 'block' }}>
            Read by {b.narrator}
          </Typography>
        )}
      </Box>
    </Box>
  );
}

export function MobileFind() {
  const [params, setParams] = useSearchParams();
  const q = params.get('q') ?? '';
  const setQ = (next: string) =>
    setParams(next.trim() ? { q: next.trim() } : {}, { replace: true });
  const first = useLoad(
    (signal) =>
      getBooks(
        PAGE,
        0,
        q ? { search: q, signal } : { sortBy: 'created_at', sortOrder: 'desc', signal }
      ),
    [q]
  );
  // Further pages, appended; reset whenever the query changes.
  const [more, setMore] = useState<{ q: string; items: Book[] }>({ q: '', items: [] });
  const [moreBusy, setMoreBusy] = useState(false);
  const [moreError, setMoreError] = useState<string>();
  const extra = more.q === q ? more.items : [];
  const items = [...(first.data?.items ?? []), ...extra];
  const total = first.data?.count;
  const lastPageFull =
    extra.length > 0 ? extra.length % PAGE === 0 : (first.data?.items.length ?? 0) === PAGE;
  const canMore = total !== undefined ? items.length < total : lastPageFull;

  const loadMore = async () => {
    setMoreBusy(true);
    setMoreError(undefined);
    try {
      const page = await getBooks(
        PAGE,
        items.length,
        q ? { search: q } : { sortBy: 'created_at', sortOrder: 'desc' }
      );
      setMore({ q, items: [...extra, ...page.items] });
    } catch (e) {
      setMoreError(errorText(e));
    } finally {
      setMoreBusy(false);
    }
  };

  return (
    <Stack spacing={1.5}>
      <SearchBox
        label="Search the library"
        placeholder='title, author:"Name", series:X'
        value={q}
        onChange={setQ}
      />
      <Stack direction="row" spacing={0.5} useFlexGap sx={{ flexWrap: 'wrap' }}>
        {QUICK_SEARCHES.map((s) => (
          <Chip
            key={s.q}
            size="small"
            label={s.label}
            color={q === s.q ? 'primary' : 'default'}
            onClick={() => setQ(q === s.q ? '' : s.q)}
          />
        ))}
      </Stack>
      <Typography variant="body2" color="text.secondary">
        {first.data
          ? q
            ? `${(total ?? items.length).toLocaleString()} book${total === 1 ? '' : 's'} found`
            : 'Newest books'
          : ' '}
      </Typography>
      <LoadFrame
        loading={first.loading}
        error={first.error}
        empty={items.length === 0}
        emptyText={q ? 'No books match.' : 'The library is empty.'}
        onRetry={first.reload}
      >
        <Stack spacing={0.75} component="ol" sx={{ listStyle: 'none', p: 0, m: 0 }}>
          {items.map((b) => (
            <BookRow key={b.id} b={b} />
          ))}
        </Stack>
        {moreError && (
          <Typography variant="caption" color="error">
            {moreError}
          </Typography>
        )}
        {canMore && (
          <Button disabled={moreBusy} onClick={() => void loadMore()}>
            {moreBusy ? <CircularProgress size={20} /> : 'Show more'}
          </Button>
        )}
      </LoadFrame>
    </Stack>
  );
}
