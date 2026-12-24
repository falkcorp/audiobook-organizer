// file: web/src/types/index.ts
// guid: 0d1e2f3a-4b5c-6d7e-8f9a-0b1c2d3e4f5a

// Audiobook (Book) type
export interface Audiobook {
  id: string;
  title: string;
  author?: string;
  narrator?: string;
  series?: string;
  series_number?: number;
  genre?: string;
  year?: number;
  print_year?: number;
  audiobook_release_year?: number;
  language?: string;
  publisher?: string;
  edition?: string;
  isbn10?: string;
  isbn13?: string;
  asin?: string;
  description?: string;
  track_number?: string;
  total_tracks?: number;
  disk_number?: string;
  total_disks?: number;
  duration_seconds?: number;
  file_path: string;
  original_filename?: string;
  cover_path?: string;
  cover_url?: string;
  itunes_path?: string;
  narrators_json?: string;
  file_size_bytes?: number;
  format?: string;
  bitrate_kbps?: number;

  // Media info fields (parsed from file)
  codec?: string;
  sample_rate_hz?: number;
  channels?: number;
  bit_depth?: number;
  quality?: string; // e.g., '320kbps AAC', '128kbps MP3', 'FLAC Lossless'

  // Version management
  is_primary_version?: boolean;
  version_group_id?: string; // Links multiple versions of same book
  version_notes?: string; // e.g., 'Remastered 2020', 'Original Recording'
  file_hash?: string;
  original_file_hash?: string;
  organized_file_hash?: string;
  library_state?: string;
  quantity?: number;
  marked_for_deletion?: boolean;
  marked_for_deletion_at?: string;
  // Trash listing only (GET /audiobooks/soft-deleted): a user still has
  // listening progress on this trashed book, which the nightly purge keeps
  // it for when no live version exists to carry the progress to.
  has_progress?: boolean;
  // Short per-user description, e.g. "reader: finished; bob: 42%, at 1:02:03".
  // Only the viewer's own progress unless they may manage users; the others
  // are counted in progress_other_users.
  progress_summary?: string;
  // How many other users' progress progress_summary leaves out.
  progress_other_users?: number;
  // The progress could not be read: has_progress is then not an answer.
  progress_unknown?: boolean;
  // A copy of this book that Audiobookshelf lists exists: the purge moves
  // the progress there and then purges this book.
  listed_copy_id?: string;
  // Whether such a copy exists could not be checked.
  listed_copy_unknown?: boolean;
  // The nightly purge would take this book now (past the retention period).
  purge_eligible?: boolean;
  // The library_state a trash path overwrote with "deleted", put back by a
  // restore. Absent on a live book.
  pre_trash_library_state?: string;
  quarantine_reason?: string;
  // Only the owner (users.manage) sees a book hidden from others.
  hidden_from_others?: boolean;
  // User ids the owner shared this book with: they see it although it is
  // hidden or explicit.
  shared_with?: string[];
  // Explicit content (Audible's adult flag, or the owner's own setting).
  explicit?: boolean;
  // "owner" once the owner set explicit by hand; Audible refreshes then leave it alone.
  explicit_set_by?: string;
  quarantined_at?: string;
  organize_error?: string;
  metadata_review_status?: string; // null, "pending", "matched", "no_match", "audio_confirmed", "auto_filled"
  metadata_updated_at?: string;
  last_written_at?: string;

  // User ratings (RATE-1/RATE-2)
  user_rating_overall?: number | null;
  user_rating_story?: number | null;
  user_rating_performance?: number | null;
  user_rating_notes?: string | null;

  // Fingerprinting fields
  fingerprint_status?: 'none' | 'partial' | 'complete';
  fingerprinted_file_count?: number;
  total_file_count?: number;
  coverage_percent?: number;
  last_fingerprinted_at?: string; // ISO timestamp

  created_at: string;
  updated_at: string;
  work_id?: string;
  tags?: string[];
}

// Alias for backend compatibility
export type Book = Audiobook;

// Work type
export interface Work {
  id: string;
  title: string;
  author?: string;
  series?: string;
  series_position?: number;
  description?: string;
  original_language?: string;
  first_published_year?: number;
  created_at: string;
  updated_at: string;
}

// Author type
export interface Author {
  id: string;
  name: string;
  biography?: string;
  birth_year?: number;
  death_year?: number;
  created_at: string;
  updated_at: string;
}

// Series type
export interface Series {
  id: string;
  title: string;
  description?: string;
  total_books?: number;
  created_at: string;
  updated_at: string;
}

// User type
export interface User {
  id: string;
  name: string;
  email: string;
}

// API Error type
export interface ApiError {
  message: string;
  code?: string;
  details?: Record<string, unknown>;
}

// Sort field enum for type safety
export enum SortField {
  Title = 'title',
  Author = 'author',
  Year = 'year',
  Series = 'series',
  CreatedAt = 'created_at',
  // When the user added the book (server: Book.EffectiveAddedAt). Differs from
  // created_at, the row's creation time, on an organize copy.
  AddedAt = 'added_at',
  Narrator = 'narrator',
  Genre = 'genre',
  Language = 'language',
  Publisher = 'publisher',
  Format = 'format',
  Duration = 'duration_seconds',
  Bitrate = 'bitrate_kbps',
  Codec = 'codec',
  FileSize = 'file_size_bytes',
  UpdatedAt = 'updated_at',
  LibraryState = 'library_state',
  SeriesPosition = 'series_position',
}

// Sort order enum for type safety
export enum SortOrder {
  Ascending = 'asc',
  Descending = 'desc',
}

// Filter options for audiobook queries
export interface FilterOptions {
  search?: string;
  author?: string;
  series?: string;
  genre?: string;
  language?: string;
  libraryState?: string;
  tags?: string[];
  sortBy?: SortField;
  sortOrder?: SortOrder;
  showFailed?: boolean;
  hasFileErrors?: boolean;
  fingerprintStatus?: 'complete' | 'partial' | 'none';
  coveragePercentMin?: number;
  coveragePercentMax?: number;
  // Quick-filter presets (from header kebab menu)
  missingCovers?: boolean;
  inImportPath?: boolean;
  noIsbn?: boolean;
  duplicatesFlagged?: boolean;
  // versionGroupId drives the "other versions of this book" link
  // (BookDetailVersionGroup.tsx, TASK-169): a plain field-filter, not a
  // dedicated int param like author/series.
  versionGroupId?: string;
  // isPrimaryVersion mirrors the wire param name (not the FilterOptions
  // camelCase convention) because it toggles the SAME default the API layer
  // applies unconditionally (api.ts getBooks: `is_primary_version=true`).
  // Explicit `false` tells getBooks to omit that default so a version-group
  // filter can surface non-primary siblings; `undefined` preserves today's
  // primary-only behavior everywhere else.
  isPrimaryVersion?: boolean;
  // seriesId drives the book-detail Series link (BookDetailInfoTab.tsx,
  // TASK-167). It is the server's dedicated exact-match `series_id` param,
  // NOT the `series` field filter above: that one is a case-insensitive
  // substring match on the series name, so "Dune" would also list
  // "Dune Chronicles".
  seriesId?: number;
}

// QuickQuery is one entry returned by GET /api/v1/library/quick-queries.
export interface QuickQuery {
  id: string;
  label: string;
  count: number;
  filter: Partial<FilterOptions>;
}

// Pagination parameters
export interface PaginationParams {
  page: number;
  limit: number;
}

// Paginated response wrapper
export interface PaginatedResponse<T> {
  data: T[];
  total: number;
  page: number;
  limit: number;
  has_more: boolean;
}

// BookFile type (file-level representation with fingerprinting fields)
export interface BookFile {
  id: string;
  book_id: string;
  file_path: string;
  original_filename?: string;
  itunes_path?: string;
  track_number?: number;
  track_count?: number;
  disc_number?: number;
  disc_count?: number;
  title?: string;
  format?: string;
  codec?: string;
  duration?: number;
  file_size?: number;
  bitrate_kbps?: number;
  sample_rate_hz?: number;
  channels?: number;
  bit_depth?: number;
  file_hash?: string;
  download_hash?: string;
  original_file_hash?: string;
  post_metadata_hash?: string;
  // Acoustic fingerprint segments (0=intro, 1-5=body, 6=outro)
  acoustid_seg0?: string;
  acoustid_seg1?: string;
  acoustid_seg2?: string;
  acoustid_seg3?: string;
  acoustid_seg4?: string;
  acoustid_seg5?: string;
  acoustid_seg6?: string;
  fingerprint_failed_at?: string | null;
  fingerprint_failure_reason?: string | null;
  fingerprint_failure_detail?: string | null;
  fingerprint_diagnostic_json?: string | null;
  organize_method?: string;
  skip_scan?: boolean;
  missing: boolean;
  created_at: string;
  updated_at: string;
}
