---
github.com/tempoxyz/mpp-go: patch
---

The Stripe charge server now writes each step of a Credential's charge record (reserve, release, pending, served) as one atomic `Update` of the record's key, as mppx does. A success is recorded as served in the same key instead of a separate `:served` key, a reservation whose lease ran out is rewritten as pending, an expired record is replaced by a new reservation, and the default in-memory store deletes pending and reserved records once they expire.
