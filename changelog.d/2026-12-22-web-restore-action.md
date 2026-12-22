### Added

- A run that failed badly now shows "Restore database to before this run (taken
  HH:MM)" on its Activity detail and a Restore button on its entry in the
  notification bell. The dialog says when the restore point was taken, lists any
  other runs the restore would also undo, and says whether file moves are
  reverted first. You type the run id to confirm. After you confirm it shows
  that the server is restarting. If a file could not be put back, it lists
  those files and says nothing was restored. It needs an owner or admin
  signed in on the web; an API key is told so.
