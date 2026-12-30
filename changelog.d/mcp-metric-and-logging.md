### Fixed

#### AI tool log lines go through the shared logger

The AI endpoint and the reading-history download logged directly; their lines now
pass the same clean-up as every other log line. The count of AI tool calls
(`audiobook_organizer_mcp_tool_calls_total`) is in the metrics contract.
