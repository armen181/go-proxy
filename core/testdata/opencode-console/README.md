# opencode 2.5.1 Console sign-in: recorded request shapes

Recorded on 2026-12-16 from a real opencode 2.5.1, run in an isolated profile
against a fake Console server (`opencode auth login opencode --method device
--answer server=http://127.0.0.1:48750/console`, then `opencode run`).
Tokens are fake test values. `requests.json` lists the calls in order;
GoProxy's `internal/console` tests replay them.
