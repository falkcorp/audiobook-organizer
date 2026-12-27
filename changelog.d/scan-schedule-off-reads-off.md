### Fixed

- A library scan schedule that is switched off no longer logs an error on every start. The settings read it as "no timer"; before, they could not hold the value and kept the default of every 6 hours in memory. The scan itself stayed off all along.
