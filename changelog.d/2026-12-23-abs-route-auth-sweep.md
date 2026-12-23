### Security

#### Every Audiobookshelf route is now checked to refuse a forged sign-in

A new test walks every route the Audiobookshelf API registers, with the whole library surface wired. Each route that needs a signed-in caller must refuse a forged Cloudflare Access assertion even when a valid token comes with it. Only a short, named list of routes may answer without credentials: the reachability checks, the OpenID sign-in steps, covers and session audio streams, each public by design. A route added outside the sign-in check now fails the build. Until now this was proven only for the sign-in middleware in isolation, not for the routes behind it.
