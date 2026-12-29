// Package replayledger is the server-side replay and settlement ledger every
// payment method records first use of a credential in.
//
// A method used to write its own replay keys, with their own TTLs and release
// rules. The ledger keeps the key formats and the stored JSON (mppx's
// "mppx:replay" claim and "mppx:stripe:*" charge records, so mppx and mpp-go
// servers sharing a Store read each other's keys) and owns the rules:
//
//   - A claim is made once per key: Ledger.Claim reports Claimed or Already,
//     and an owner ties the claim to one settlement attempt.
//   - An Attempt collects the claims one settlement makes and ends in exactly
//     one Outcome. Committed keeps them (the credential is spent, whether the
//     payment settled or can never settle), Unknown keeps them too, for
//     recovery, and is never released by the attempt, and Failed releases
//     only the claims the attempt owns, so a retry can settle.
//   - Records is the same ledger for a method whose claim is a state machine
//     with a lease (Stripe's reserved, pending and served charge records):
//     Reserve claims, Commit serves, MarkUnknown keeps the claim pending and
//     Release frees it.
package replayledger
