### Fixed

- Cloudflare Access token check parses tokens with go-jose's `ParseSignedCompact` (a JWT is always compact). The `ParseSigned` call has been deprecated since the go-jose 4.1.8 bump, which put staticcheck (Woodpecker checks-lint) red on main.
