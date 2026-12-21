### Fixed

#### Audiobooks cut into time-range pieces import as one book

Files named by a splitting tool ("Outbound Flight_063m_07s_64h__126m_15s_28h.mp3")
say where they sit in the recording, but no import rule read that. Eleven Star
Wars audiobooks stood in the library as one "book" per hour of audio, titled
"056m_16s_43h__112m_32s_86h - Unknown Author". Pieces of one recording whose
ranges fit together are now one book, in order, named after the recording
instead of the piece. A recording delivered in numbered parts is joined too.
Existing rows are not merged by a rescan.

#### A book's path is never a folder it shares with other books

- A multi-file book found next to other books keeps its first file as its path.
  It used to take the folder, so two loose copies of "Bastion" were filed at the
  import folder itself, under the title of another file there.
- Splitting a book whose remaining files lie under two authors no longer sets
  its path to the library root.
