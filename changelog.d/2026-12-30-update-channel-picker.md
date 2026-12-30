### Fixed

#### Settings: pick the Nightly update channel, and see the one you picked

The update channel list in Settings offered only Stable and Develop, although releases have
three tracks: stable, nightly and bleeding edge. Nightly could not be chosen, and a server set
to nightly showed as Develop. The list now has all three, each with a line saying what it is,
and the config API gives the saved track back under its own name. A server saved as Develop or
prerelease shows as Bleeding edge, which is what the updater already read it as.
