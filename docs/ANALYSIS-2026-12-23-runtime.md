# GoProxy: running 24/7 and added delay, 2026-12-23

Two questions: what can stop or disturb GoProxy when it runs for weeks, and how
much time does it add to an answer? Measured on a running install against
Open-Design with the same key, then with a fake provider that breaks
connections, then by reading the code. Every problem below was seen in a failing
test, a measurement or a browser before it was fixed. Paths are relative to
`core/internal/`.

## A. Delay

GoProxy's own time before a request leaves the computer, with "Save request
bodies" on:

| Request | Before | Now |
|---|---|---|
| 390 KB | 332 ms | 42 ms |
| 1.2 MB (about 400k tokens) | 1108 ms | 137 ms |
| 2.9 MB | 3127 ms | 235 ms |

The search for secrets in the saved copy ran before the request was sent. It now
runs behind it (`store/body_queue.go`).

On the running install (5 requests each, from GoProxy's own records) a 400k-token
request left after 883 to 1039 ms before and after 61 to 86 ms now; 109k tokens
after 16 to 23 ms, a short question after 0.3 ms.

Time to the first word with the new version, middle of 4 to 13 requests, the
prompt in the provider's cache:

| Prompt | Directly | Through GoProxy |
|---|---|---|
| a short question | 0.89 s | 0.88 s |
| 109k tokens | 6.7 s | 6.6 s |
| 400k tokens | 19.9 s (16.5 to 22.1) | 21.4 s (20.8 to 21.5) |

The 400k-token rounds differ by several seconds with either way, so 1.5 s is not
a measured cost of GoProxy. 12 to 19 s of them is the upload. On
the measured line 4 to 9.5 % of the large packets to the internet were lost (none
to the router), so the sender slows down again and again. Open-Design refuses
compressed requests. GoProxy already opens one connection per request at a time:
with four uploads at once it needed 4 to 10 s, one shared connection 17 to 22 s.

What is left to gain is in the line, not in GoProxy: a better cable or modem, or
possibly the congestion control `bbr` of Linux, which does not slow down for
every lost packet (not tested here; `runbook.md` says how to try it).

## B. Stability

Endurance test: 12 clients, a provider that resets, answers 503, stays silent or
cuts streams in 45 % of the cases.

| | Before | Now |
|---|---|---|
| 502 at a client | 78 | 0 |
| 503 at a client | 52 | 0 |
| Answers cut in the middle | reported as an error | the same: repeating could run a tool twice |

| # | Problem | Now |
|---|---|---|
| 1 | A slow browser with a PC terminal could end the whole GoProxy | the browser is dropped, the shell goes on |
| 2 | A bug in any background task ended GoProxy | it is logged and the task goes on (`guard`) |
| 3 | When GoProxy hung, nothing noticed | systemd's watchdog restarts it after 3 minutes |
| 4 | A short outage of the line or the provider ended the request | it is waited out (`proxy/outage_wait.go`) |
| 5 | An answer that began after 240 s was cut off, upload time included; opencode and DSH give up after 5 minutes | the limit counts from the provider's headers; waiting clients get a sign of life after 2 minutes |
| 6 | Routing pause and preferred account were forgotten at a restart | restored |
| 7 | A full disk kept GoProxy from starting | it starts and says so |
| 8 | The daemon log and the hourly statistics grew without end | limited |
| 9 | After an outage, usage readings came back after up to 12 minutes | within a minute |
| 10 | Docker commands without a time limit could hold VPN accounts for good | limited |

## C. Requests that were changed for the worse

| # | Problem | Now |
|---|---|---|
| 11 | The client's whole reply limit was held back (DSH: 384,000 tokens), so old messages that fit were dropped | the reply limit is lowered first |
| 12 | The cut dropped the user's task | the first messages stay |
| 13 | A "too long" error taught a wrong token count | only the prompt's size counts, also after a restart |
| 14 | Repaired histories of code were 17 to 103 % larger | the same size |
| 15 | Aging ran after the size check; one result that could not be kept cancelled all | first, and per result |
| 16 | Command Code: broken tool arguments failed every later turn; a cut answer looked finished | passed on as text; an error |

## D. Web UI open for days

| # | Problem | Now |
|---|---|---|
| 17 | The login page emptied the password every 5 s | it asks nothing |
| 18 | Six open tabs blocked each other | a hidden tab gives its connection back after a minute |
| 19 | While GoProxy was down, a page made up to 1,370 calls in 5 s and still said "running" | a few calls, and the top bar says it |
| 20 | Typed settings disappeared when anything changed elsewhere | they stay until saved |
| 21 | New .ovpn file not saved, wrong order after dragging, Copy without https, double click created two | fixed |

## E. Known limits

- An answer that breaks off in the middle is reported to the client. Clients
  such as opencode ask again by themselves.
- Waiting actions of Remote PCs and kept terminals end when GoProxy restarts.
- A routing exception that names only deleted accounts is ignored without a note.
