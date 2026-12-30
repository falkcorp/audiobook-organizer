### Added

- AI apps can connect to the library over MCP at `/api/v1/mcp` and look up books with three tools: `whoami`, `find_books` and `get_book`. Off until `modules.books.mcp.enabled` is set. Each tool is offered only to someone who may do the same in the web app, and hidden books stay hidden. (#6037)
