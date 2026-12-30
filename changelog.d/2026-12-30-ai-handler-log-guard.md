### Fixed

#### AI test messages go through the safe log

The AI connection test and the AI scan warning now use the app's own logger, which
cleans line breaks out of messages. This also fixes a check that was failing on main.
