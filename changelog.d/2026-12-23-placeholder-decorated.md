### Changed

#### One check for a decorated "Unknown Author"

Five places in the scanner and tag reader stripped a trailing marker such as
"(Unabridged)" before asking whether a name was the "Unknown Author"
placeholder, and one of them had already been missed once. They now share
`authorname.IsPlaceholderDecorated`. No behavior change.
