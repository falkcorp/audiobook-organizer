### Added

- **Chapters found in the audio.** The chapters job, now called "Fill missing
  chapters", takes `{"detect": true}` for books Audible has no usable chapter list
  for: the whisper worker finds the silences in the file, and a silence followed by
  a spoken "Chapter 7" starts a chapter. The set is stored only when the narrator's
  numbering runs through; otherwise it goes to the chapter review queue. A fitting
  Audible list whose narrator announces nothing is now accepted when its chapters
  start at the narration's pauses. Needs an updated whisper worker, which says
  `path_silences` on `/health`. (#5916)
