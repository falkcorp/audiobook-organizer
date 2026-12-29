### Fixed

- A scan imports a file put at a path that a trashed book still records, when its length shows it is other audio (more than 30 seconds and 1% apart). Until now it was held back for as long as the old book lay in the trash. The trashed book stays in the trash with its files marked missing, so restoring it never plays the new audio and purging it never deletes the new file. A file of the same length can be the old one after a tag change, so it is still left alone and listed for review.
