# Long waits with many screenshots: design

## Why
On 2026-12-16 two vision agents in opencode failed again and again. opencode sends every
earlier screenshot again with each step (72 to 89 screenshots, 15 to 18 MB). The upload
took longer than opencode's own limit: it waits 300 s for the reply headers
(`headerTimeout`, "Timed out waiting for response headers"), then leaves. GoProxy logs 499
"client canceled" after exactly 300 s. GoProxy itself needs under 0.5 s for such a request.
The sign-in config GoProxy gives opencode does not set this limit, so the default applies.

## A. Wait for the first answer
- opencode's provider setting `headerTimeout` (milliseconds) is part of the sign-in config
  (`providers.<id>.settings.headerTimeout` in `console.ConfigDocument`).
- Default **600 s** (asked for by the user; 30 minutes was too long).
- General value: `settings.opencode.headerTimeoutSec` (0 or missing = 600; 60 to 3600).
  Settings, card "opencode", select "Wait for the first answer". It also covers computers
  that are signed in but are not in Remote PCs, such as the one GoProxy runs on.
- Per PC: `Machine.headerTimeoutSec` (0 or missing = the general value). Remote PC page,
  section "opencode": the same select with "Same as Settings (10 min)" first, and Save.
  Save works like Save in Models: store, restart opencode on that PC, check that the new
  value is live, show the result.
- Choices: 5, 10, 15, 20, 30 minutes; a value set through the API is shown as well.

## B. Shrink screenshots
- `settings.shrinkImages`: "" (off, the default), "medium" (longest side 1024 px, JPEG
  quality 60) or "small" (768 px, quality 60). Measured on 161 real screenshots of
  1280 x 720: 38 % and 25 % of the size.
- GoProxy rewrites images inside requests before it sends them to the provider. The same
  image always gives the same bytes, so the provider's prompt cache keeps working. The
  result is used only when it is at least 10 % smaller; whatever cannot be decoded is sent
  as it is. Results are kept in memory by content hash (at most 32 MB).
- Off by default: the model sees less fine detail.
