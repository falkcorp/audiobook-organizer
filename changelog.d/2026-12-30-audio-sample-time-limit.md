### Fixed

#### The audio sample endpoint returns a clip

`GET /api/v1/audiobooks/:id/sample` gave ffmpeg 120 nanoseconds instead of 120 seconds, so every clip was empty. It would also have repeated the clip until the time limit. It now sends one clip, and a file that can't be read is an error response instead of an empty success.
