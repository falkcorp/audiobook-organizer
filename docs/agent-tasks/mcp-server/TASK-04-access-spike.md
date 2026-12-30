<!-- file: docs/agent-tasks/mcp-server/TASK-04-access-spike.md -->
<!-- guid: 318d1431-0a2a-47bc-b743-9d955b6f6936 -->

# TASK-04: test the Cloudflare sign-in on a path

**Model:** Claude (needs the owner's Cloudflare account and a Claude account) · **Effort:** S · Not for an outside AI.

The whole outside route rests on this, and nothing in the docs we could read confirms it. No
app code. Use a throwaway echo server that prints request headers, behind a test hostname, never
the live app.

## Answer these

1. Can an Access application cover **one path** of a host that already has its own application,
   and does the narrower one win?
2. With Managed OAuth on for it, does an unauthenticated POST answer 401 with a
   `WWW-Authenticate` that Claude's custom connector can follow, although discovery documents
   normally live at the host's root?
3. Does the connector finish signing in on the web **and** the phone? Which redirect addresses
   must be allowed?
4. What reaches the server: is `Cf-Access-Jwt-Assertion` there, what are its `aud` and `email`,
   and what is in `Authorization`? (Core ignores a bearer that is neither an API key nor a
   session token, so an opaque one should be harmless. Confirm its real shape.)
5. How long does a sign-in last, and does it renew without the person?
6. Does an invited guest get in through the same policy, and does removing them cut it off?
7. Is that token refused on the host's other paths?

## Result

Write the answers, with no hosts, tags or tokens, into the plan's §8. If 1 to 4 fail, ask the
owner D4 and rewrite TASK-05 for the fallback. Remove the test application.
