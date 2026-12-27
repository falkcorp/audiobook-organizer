// file: web/src/components/review/repairs/RepairsColumns.tsx
// guid: ed9c18e1-b742-4815-a623-1e53ff2943ce

/**
 * The columns of the one-line repairs rows: a sticky header whose labels sort
 * and whose edges drag, and the grid the rows line up to. Sorting is the
 * server's, over the whole list. Widths are remembered per browser.
 *
 * The grid is handed down as CSS variables, so dragging a column restyles the
 * container alone and does not re-render up to 500 rows.
 */

import { useRef, useState, type CSSProperties, type ReactNode } from 'react';
import { Box, Button, MenuItem, Stack, TableSortLabel, TextField, Typography } from '@mui/material';
import { REPAIR_SORT_KEYS, type RepairSortKey } from '../lanes/useRepairsLane';
import type { RepairsViewProps } from './RowParts';
import { isSkippedFilter } from './rowHelpers';

type ColumnKey = RepairSortKey | 'result';

interface Column {
  key: ColumnKey;
  label: string;
  /** Share of the free width until the reader drags a column. */
  fr: number;
  min: number;
}

const COLUMNS: readonly Column[] = [
  { key: 'title', label: 'Title', fr: 3, min: 120 },
  { key: 'author', label: 'Author', fr: 2, min: 80 },
  { key: 'change', label: 'Change', fr: 3, min: 100 },
  { key: 'reason', label: 'Reason', fr: 4, min: 100 },
  { key: 'risk', label: 'Risk', fr: 1, min: 84 },
  { key: 'result', label: 'Result', fr: 1, min: 110 },
];

const SORT_LABEL = Object.fromEntries(COLUMNS.map((c) => [c.key, c.label])) as Record<ColumnKey, string>;

const WIDTHS_KEY = 'repairs.columnWidths';
const MAX_WIDTH = 2000;
const KEY_STEP = 24;
const CHECKBOX_PX = 38;
const CHEVRON_PX = 34;
const GAP_PX = 8;

type Widths = Partial<Record<ColumnKey, number>>;

function readWidths(): Widths {
  try {
    const raw: unknown = JSON.parse(window.localStorage.getItem(WIDTHS_KEY) ?? '{}');
    const out: Widths = {};
    for (const c of COLUMNS) {
      const w = (raw as Record<string, unknown> | null)?.[c.key];
      if (typeof w === 'number' && Number.isFinite(w)) out[c.key] = clamp(c, w);
    }
    return out;
  } catch {
    return {};
  }
}

function writeWidths(w: Widths) {
  try {
    window.localStorage.setItem(WIDTHS_KEY, JSON.stringify(w));
  } catch {
    // Private window or blocked storage: the widths just aren't remembered.
  }
}

function clamp(c: Column, w: number): number {
  return Math.min(MAX_WIDTH, Math.max(c.min, Math.round(w)));
}

/** The grid every one-line row and the header share; the variables come from RepairsColumns. */
export const REPAIRS_ROW_GRID = {
  display: 'grid',
  gridTemplateColumns: 'var(--repairs-columns)',
  columnGap: `${GAP_PX}px`,
  alignItems: 'center',
  px: 1,
} as const;

function gridVars(widths: Widths, withCheckbox: boolean): CSSProperties {
  const tracks = COLUMNS.map((c) => (widths[c.key] ? `${widths[c.key]}px` : `minmax(${c.min}px, ${c.fr}fr)`));
  // Takes what fixed-width columns leave over, so the chevron stays at the right edge.
  const filler = COLUMNS.every((c) => widths[c.key]) ? 'minmax(0, 1fr)' : '0px';
  const template = [...(withCheckbox ? [`${CHECKBOX_PX}px`] : []), ...tracks, filler, `${CHEVRON_PX}px`];
  const min =
    COLUMNS.reduce((n, c) => n + (widths[c.key] ?? c.min), 0) +
    (withCheckbox ? CHECKBOX_PX : 0) +
    CHEVRON_PX +
    GAP_PX * (template.length - 1) +
    16;
  return { '--repairs-columns': template.join(' '), minWidth: min } as CSSProperties;
}

function Resizer({
  column,
  measure,
  onResize,
  onReset,
}: {
  column: Column;
  measure: () => Widths;
  onResize: (from: Widths, w: number, persist: boolean) => void;
  onReset: () => void;
}) {
  const start = useRef<{ x: number; from: Widths } | null>(null);
  const move = (x: number, persist: boolean) => {
    const s = start.current;
    if (s) onResize(s.from, (s.from[column.key] ?? column.min) + x - s.x, persist);
  };
  return (
    <Box
      role="separator"
      aria-orientation="vertical"
      aria-label={`Resize ${column.label} column`}
      title="Drag to resize; double-click to reset all widths"
      tabIndex={0}
      data-testid={`repairs-col-resize-${column.key}`}
      onPointerDown={(e) => {
        e.preventDefault();
        e.currentTarget.setPointerCapture(e.pointerId);
        start.current = { x: e.clientX, from: measure() };
      }}
      onPointerMove={(e) => move(e.clientX, false)}
      onPointerUp={(e) => {
        // A click without a drag (half of a double-click) fixes no widths.
        if (start.current && start.current.x !== e.clientX) move(e.clientX, true);
        start.current = null;
      }}
      onPointerCancel={() => {
        start.current = null;
      }}
      onDoubleClick={onReset}
      onKeyDown={(e) => {
        const step = e.key === 'ArrowLeft' ? -KEY_STEP : e.key === 'ArrowRight' ? KEY_STEP : 0;
        if (!step) return;
        e.preventDefault();
        const from = measure();
        onResize(from, (from[column.key] ?? column.min) + step, true);
      }}
      sx={{
        position: 'absolute',
        top: 0,
        bottom: 0,
        right: -GAP_PX,
        width: GAP_PX + 4,
        zIndex: 1,
        cursor: 'col-resize',
        touchAction: 'none',
        '&::after': {
          content: '""',
          position: 'absolute',
          top: 6,
          bottom: 6,
          left: '50%',
          width: '2px',
          bgcolor: 'divider',
        },
        '&:hover::after, &:focus-visible::after': { bgcolor: 'primary.main' },
        '&:focus-visible': { outline: 'none' },
      }}
    />
  );
}

/** Lays its rows out in the shared columns; `header` adds the sort and resize header. */
export function RepairsColumns({
  repairs,
  header = false,
  children,
}: { header?: boolean; children: ReactNode } & RepairsViewProps) {
  const [widths, setWidths] = useState<Widths>(readWidths);
  const cells = useRef<Partial<Record<ColumnKey, HTMLElement | null>>>({});
  const withCheckbox = !isSkippedFilter(repairs.filter);
  const { sort, setSort } = repairs;

  // The first drag fixes every column at the width it has on screen, so the
  // edge being dragged follows the pointer instead of the others reflowing.
  const measure = (): Widths =>
    Object.fromEntries(
      COLUMNS.map((c) => [c.key, clamp(c, cells.current[c.key]?.getBoundingClientRect().width ?? c.min)])
    );
  const resize = (column: Column) => (from: Widths, w: number, persist: boolean) => {
    const next = { ...from, [column.key]: clamp(column, w) };
    setWidths(next);
    if (persist) writeWidths(next);
  };
  const reset = () => {
    setWidths({});
    writeWidths({});
  };
  // Ascending, descending, then back to the trial's own order.
  const cycle = (key: RepairSortKey) => {
    if (sort?.key !== key) setSort({ key, dir: 'asc' });
    else setSort(sort.dir === 'asc' ? { key, dir: 'desc' } : null);
  };

  return (
    <Box style={gridVars(widths, withCheckbox)}>
      {header && (
        <Box
          data-testid="repairs-columns-header"
          sx={{
            ...REPAIRS_ROW_GRID,
            position: 'sticky',
            top: 0,
            zIndex: 2,
            minHeight: 36,
            bgcolor: 'background.default',
            borderBottom: 1,
            borderColor: 'divider',
          }}
        >
          {withCheckbox && <span />}
          {COLUMNS.map((c) => (
            <Box
              key={c.key}
              ref={(el: HTMLElement | null) => {
                cells.current[c.key] = el;
              }}
              sx={{ position: 'relative', minWidth: 0, alignSelf: 'stretch', display: 'flex', alignItems: 'center' }}
            >
              {c.key === 'result' ? (
                <Typography variant="subtitle2">{c.label}</Typography>
              ) : (
                <TableSortLabel
                  active={sort?.key === c.key}
                  direction={sort?.key === c.key ? sort.dir : 'asc'}
                  onClick={() => cycle(c.key as RepairSortKey)}
                  aria-label={`Sort by ${c.label}${
                    sort?.key === c.key ? (sort.dir === 'asc' ? ', now ascending' : ', now descending') : ''
                  }`}
                  data-testid={`repairs-sort-${c.key}`}
                  sx={{ typography: 'subtitle2' }}
                >
                  {c.label}
                </TableSortLabel>
              )}
              <Resizer column={c} measure={measure} onResize={resize(c)} onReset={reset} />
            </Box>
          ))}
        </Box>
      )}
      {children}
    </Box>
  );
}

/** The same sort for the views that have no column header. */
export function RepairsSortControl({ repairs }: RepairsViewProps) {
  const { sort, setSort } = repairs;
  return (
    <Stack direction="row" spacing={1} sx={{ alignItems: 'center', px: 2, py: 1 }}>
      <TextField
        select
        size="small"
        label="Sort by"
        value={sort?.key ?? ''}
        onChange={(e) => {
          const key = REPAIR_SORT_KEYS.find((k) => k === e.target.value);
          setSort(key ? { key, dir: sort?.dir ?? 'asc' } : null);
        }}
        slotProps={{ inputLabel: { shrink: true }, select: { displayEmpty: true } }}
        sx={{ minWidth: 150 }}
      >
        <MenuItem value="">Trial order</MenuItem>
        {REPAIR_SORT_KEYS.map((k) => (
          <MenuItem key={k} value={k}>
            {SORT_LABEL[k]}
          </MenuItem>
        ))}
      </TextField>
      {sort && (
        <Button
          size="small"
          onClick={() => setSort({ key: sort.key, dir: sort.dir === 'asc' ? 'desc' : 'asc' })}
          data-testid="repairs-sort-direction"
        >
          {sort.dir === 'asc' ? 'Ascending' : 'Descending'}
        </Button>
      )}
    </Stack>
  );
}
