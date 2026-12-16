### Fixed

- CI: `scripts/ci/apt_install.sh` moves the runner's `packages.microsoft.com` apt source aside before `apt-get update`. That repo began answering 403 on the hosted ubuntu-26.04 image, which failed every attempt of the libtag install and with it boot-crash-matrix-abo, CodeQL Go and every other job that installs through the script. A file that also holds the Ubuntu archive is left alone; `APT_DROP_SOURCE_HOSTS=""` turns it off.
