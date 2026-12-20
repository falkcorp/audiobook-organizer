### Fixed

#### Owner-picked metadata applies no longer refuse every transcription-found book

A review-page apply of a candidate found by the book's audio-intro
transcription stayed `identity_stale` whenever speech recognition garbled the
title or author ("Robert Green" for Greene, "Recorded Books presents ..."), so
the owner's own picks came back "applied 0 of 9". A pin that saw the candidate
now answers the identity question; every other gate leg still runs. The run's
final line lists only non-zero counts, in plain words, and names each refused
book with its reason.
