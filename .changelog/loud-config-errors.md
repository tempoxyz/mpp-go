---
github.com/tempoxyz/mpp-go: patch
---

Logged the cause of every 500 internal payment error through `log/slog`, and warned from the Tempo server's `New` when `Config.Recipient` is empty. `server.New` without a secret now names `MPP_SECRET_KEY`, and Tempo client policy errors carry their prefix once and give amounts in display and base units.
