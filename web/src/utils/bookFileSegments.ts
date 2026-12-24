// file: web/src/utils/bookFileSegments.ts
// guid: b080e91d-451b-4199-b5e8-4b3866084c7d

import type { BookFile, BookSegment } from '../services/api';

// The one projection of a GET /audiobooks/:id/files row onto the segment shape
// the version rows render. BookFile.duration is in SECONDS: do not divide it.
export const bookFileToSegment = (f: BookFile): BookSegment => ({
  id: f.id,
  file_path: f.file_path,
  format: f.format ?? '',
  size_bytes: f.file_size ?? 0,
  duration_seconds: f.duration ?? 0,
  track_number: f.track_number,
  total_tracks: f.track_count,
  active: !f.missing,
  missing: f.missing,
  file_exists: f.file_exists,
  file_check_error: f.file_check_error,
});
