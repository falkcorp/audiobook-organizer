// file: web/src/mobile/MobileApp.tsx
// guid: 54220891-10fe-401a-bfe1-962fad49ae70
//
// The phone-first admin shell mounted at /m (docs/plans/2026-12-06-mobile-admin-pwa.md).
// It renders OUTSIDE MainLayout: no desktop drawer, a bottom tab bar instead,
// and safe-area padding so the installed home-screen app clears the notch and
// the home indicator. Every screen talks to the same /api/v1 endpoints the
// desktop UI uses, through services/api.ts.
//
// An installed iOS home-screen app has no browser chrome, so no back button:
// the app bar carries one on every screen below a tab root. It steps back in
// this app's own history when there is some (a book opened from the review
// queue returns to the queue), and otherwise goes up to the tab that owns the
// page, so a deep link opened cold never strands the user.

import { Navigate, Route, Routes, useLocation, useNavigate } from 'react-router';
import {
  AppBar,
  Badge,
  BottomNavigation,
  BottomNavigationAction,
  Box,
  IconButton,
  Paper,
  Toolbar,
  Typography,
} from '@mui/material';
import ArrowBackIosNewIcon from '@mui/icons-material/ArrowBackIosNew';
import HomeIcon from '@mui/icons-material/Home';
import RateReviewIcon from '@mui/icons-material/RateReview';
import TimelineIcon from '@mui/icons-material/Timeline';
import { FeedbackButton } from '../components/feedback/FeedbackButton';
import { InboxView } from '../components/inbox/InboxView';
import { SECTIONS } from '../components/inbox/sections';
import { reviewBadgeCount, useReviewStore } from '../stores/useReviewStore';
import { MobileHome } from './screens/MobileHome';
import { MobileReviewQueue } from './screens/MobileReviewQueue';
import { MobileDedup } from './screens/MobileDedup';
import { MobileOps } from './screens/MobileOps';
import { MobileBookDetail } from './screens/MobileBookDetail';
import { MobileApply } from './screens/MobileApply';
import { MobileFind } from './screens/MobileFind';
import { activeTab, isTabRoot, MOBILE_BASE } from './paths';

const TABS = [
  { path: `${MOBILE_BASE}`, label: 'Home', icon: <HomeIcon /> },
  { path: `${MOBILE_BASE}/review`, label: 'Review', icon: <RateReviewIcon /> },
  { path: `${MOBILE_BASE}/ops`, label: 'Tasks', icon: <TimelineIcon /> },
] as const;

/** The screens below a tab, by path prefix; anything else is a book. */
const SUBPAGES = [
  { path: `${MOBILE_BASE}/review/metadata`, title: SECTIONS.metadata.label },
  { path: `${MOBILE_BASE}/review/dupes`, title: SECTIONS.dupes.label },
  { path: `${MOBILE_BASE}/review/regroup`, title: SECTIONS.regroup.label },
  { path: `${MOBILE_BASE}/books`, title: 'Find books' },
] as const;

export default function MobileApp() {
  const location = useLocation();
  const navigate = useNavigate();
  const tab = activeTab(location.pathname);
  const root = isTabRoot(location.pathname);
  const title = root
    ? (TABS.find((t) => t.path === tab)?.label ?? 'Admin')
    : (SUBPAGES.find((p) => location.pathname.startsWith(p.path))?.title ?? 'Book');
  const waiting = useReviewStore(reviewBadgeCount);

  const back = () => {
    // react-router's history index: 0 means this is the first entry the app
    // pushed (a cold start or a deep link), so there is nothing of ours to
    // go back to.
    const idx = (window.history.state as { idx?: number } | null)?.idx ?? 0;
    if (idx > 0) navigate(-1);
    else navigate(tab);
  };

  return (
    <Box
      sx={{
        // App.tsx's outer frame is 100vh with overflow hidden (the desktop
        // layout scrolls inside MainLayout), so this shell is its own scroller.
        flex: 1,
        width: '100%',
        height: '100dvh',
        overflowY: 'auto',
        WebkitOverflowScrolling: 'touch',
        display: 'flex',
        flexDirection: 'column',
        bgcolor: 'background.default',
      }}
    >
      <AppBar position="sticky" elevation={0} sx={{ pt: 'env(safe-area-inset-top)' }}>
        <Toolbar variant="dense" sx={{ gap: 0.5 }}>
          {!root && (
            <IconButton edge="start" color="inherit" aria-label="Back" onClick={back} sx={{ ml: -1 }}>
              <ArrowBackIosNewIcon fontSize="small" />
            </IconButton>
          )}
          <Typography variant="h6" component="h1" noWrap sx={{ flexGrow: 1 }}>
            {title}
          </Typography>
          <FeedbackButton />
        </Toolbar>
      </AppBar>

      <Box
        component="main"
        sx={{
          flex: 1,
          px: 1.5,
          py: 1.5,
          // Room for the fixed tab bar plus the home indicator.
          pb: 'calc(72px + env(safe-area-inset-bottom))',
        }}
      >
        <Routes>
          <Route index element={<MobileHome />} />
          <Route path="review" element={<InboxView />} />
          <Route path="review/metadata" element={<MobileApply />} />
          <Route path="review/regroup" element={<MobileReviewQueue />} />
          <Route path="review/dupes" element={<MobileDedup />} />
          {/* The tabs these two had before they joined the review queue. */}
          <Route path="apply" element={<Navigate to={`${MOBILE_BASE}/review/metadata`} replace />} />
          <Route path="dupes" element={<Navigate to={`${MOBILE_BASE}/review/dupes`} replace />} />
          <Route path="ops" element={<MobileOps />} />
          <Route path="books" element={<MobileFind />} />
          <Route path="book/:id" element={<MobileBookDetail />} />
          <Route path="*" element={<Navigate to={MOBILE_BASE} replace />} />
        </Routes>
      </Box>

      <Paper
        elevation={8}
        sx={{ position: 'fixed', left: 0, right: 0, bottom: 0, pb: 'env(safe-area-inset-bottom)' }}
      >
        <BottomNavigation value={tab} onChange={(_, value: string) => navigate(value)} showLabels>
          {TABS.map((t) => (
            <BottomNavigationAction
              key={t.path}
              value={t.path}
              label={t.label}
              icon={
                t.label === 'Review' ? (
                  <Badge badgeContent={waiting} max={999} color="primary">
                    {t.icon}
                  </Badge>
                ) : (
                  t.icon
                )
              }
              sx={{ minWidth: 0, px: 0.5 }}
            />
          ))}
        </BottomNavigation>
      </Paper>
    </Box>
  );
}
