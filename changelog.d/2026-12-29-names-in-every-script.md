### Fixed

#### Authors written in Georgian, Cyrillic, Greek, CJK and other scripts are recognized

Every Georgian author was refused as a person's name, because Unicode calls the
normal Georgian letters lowercase. The folder parser also refused any author
whose name does not start with A to Z, such as `Émile Zola` or
`Александр Пушкин`. Both now read such names. Armenian and the other scripts
with capitals still need a capital at the start of a name, as Latin does.
