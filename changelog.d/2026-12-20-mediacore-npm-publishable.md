### Changed

#### The three @mediacore web packages can be published to npm

`@mediacore/api-client`, `@mediacore/ui-kit` and `@mediacore/shell` are no
longer marked private. Each one now sets `publishConfig.access: public`, a
license and a `repository` entry, so `npm publish` works and npm trusted
publishing can match them to this repository. The version stays 0.2.0, and no
publish workflow is added yet.
