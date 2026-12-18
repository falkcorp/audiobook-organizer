### Fixed

#### Make startup and canceled requests easier to diagnose

Startup logs identify the build and update channel. The metadata review
endpoint returns 499 when the client disconnects. Library discovery logs
operator cancellations, shutdowns and scan stand-downs at INFO.
