---
github.com/tempoxyz/mpp-go: patch
---

Add `CredentialGrace` to `server.IntentHooks`, so an intent built with `server.NewIntent` can accept a Credential for a payment made in time but presented after its Challenge expires, as mppx's `credentialGraceMs` on `Method.toServer`. The length is bound to each Challenge when it is issued. Of composed offers with the same terms, a Credential now goes to the one that issues Challenges with its grace.
