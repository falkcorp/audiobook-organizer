// file: web/src/components/library/FloatingSelectionBar.tsx
// guid: 1ba8d5b4-7315-4703-90f3-4f389418067b
//
// Holds the selection's actions at the bottom of the window, over the list,
// for as long as books are selected. They used to replace the toolbar at the
// top of the page, a long way from the books being picked, and the page's own
// scrolling could carry them out of view.
//
// Render it as the last child of the scrolling list. It leaves a spacer there,
// as tall as the bar, so the last row can always be scrolled clear of it; the
// spacer's position and width are also what centre the bar on the list and
// not on the window, which includes the sidebar.

import { useLayoutEffect, useRef, useState, type ReactNode } from 'react';
import { Box, Paper } from '@mui/material';

const GAP = 16;

export function FloatingSelectionBar({ children }: { children: ReactNode }) {
  const spacerRef = useRef<HTMLDivElement>(null);
  const barRef = useRef<HTMLDivElement>(null);
  const [box, setBox] = useState<{ left: number; width: number; barHeight: number } | null>(null);

  useLayoutEffect(() => {
    const spacer = spacerRef.current;
    const bar = barRef.current;
    if (!spacer || !bar) return;
    const measure = () => {
      const r = spacer.getBoundingClientRect();
      const next = { left: r.left, width: r.width, barHeight: bar.offsetHeight };
      setBox((prev) =>
        prev &&
        prev.left === next.left &&
        prev.width === next.width &&
        prev.barHeight === next.barHeight
          ? prev
          : next
      );
    };
    measure();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(measure);
    observer.observe(spacer);
    observer.observe(bar);
    return () => observer.disconnect();
  }, []);

  return (
    <>
      <Box ref={spacerRef} aria-hidden="true" sx={{ height: (box?.barHeight ?? 0) + GAP }} />
      <Box
        sx={(theme) => ({
          position: 'fixed',
          bottom: GAP,
          left: box?.left ?? 0,
          width: box?.width || '100%',
          display: 'flex',
          justifyContent: 'center',
          // Above the list and the app bar, below drawers, menus and dialogs.
          zIndex: theme.zIndex.appBar + 1,
          // Only the bar itself takes clicks, not the strip beside it.
          pointerEvents: 'none',
        })}
      >
        <Paper
          ref={barRef}
          elevation={8}
          data-testid="floating-selection-bar"
          sx={{
            p: 1.5,
            maxWidth: '100%',
            pointerEvents: 'auto',
            border: 1,
            borderColor: 'primary.main',
          }}
        >
          {children}
        </Paper>
      </Box>
    </>
  );
}
