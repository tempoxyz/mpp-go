---
github.com/tempoxyz/mpp-go: patch
---

A payment Transport now refuses every request sent below another payment Transport with the context that Transport forwarded, whatever its method, origin, path or headers, so a RoundTripper that rewrites the request no longer lets an inner Transport pay outside the outer one's limits and hooks. A new request built from the forwarded context, such as one a handler called in process sends to an upstream API, is refused too: send it with a context that is not derived from the forwarded one.
