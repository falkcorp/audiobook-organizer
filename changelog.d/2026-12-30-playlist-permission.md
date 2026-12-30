### Changed

- Playlist changes, in the web app and in Audiobookshelf apps, now need the `playlists.create` permission. Viewers have it from now on, so nobody with a standard role loses anything. An API key or custom role without it can no longer change playlists; give it `playlists.create` if it should.
