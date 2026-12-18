### Changed

#### Save batch metadata before writing audiobook files

Batch apply saves eligible changes before waiting for audio file slots.
It rejects conflicting rename destinations before saving and tracks pending
file writes separately so a restarted job can finish them.
