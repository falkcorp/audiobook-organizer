### Tests

#### Tag writes to an MP4 file called .mp3 can't land in its sound

A few M4A files named .mp3 were damaged long ago when TagLib took a chance "ID3" inside the sound for the file's tag and wrote there. New tests reproduce that with the real writer and confirm the audio check refuses the write and leaves the file as it was.
