### Fixed

- A new book whose tags name no series no longer gets its own title or album as its series, with or without "(Unabridged)" behind it. When the book lies in a numbered folder of a series (`Writer/Example Series/24 - Night Falls`), the series, the number and, if the tags hold only "Example 24", the title come from the folders. Books already in the library keep their series.
- Words the AI writes when it finds nothing in a file name ("not specified", "n/a", "unknown") are no longer stored as a new book's narrator, publisher, author or series, and the AI is now told to leave such values empty.
