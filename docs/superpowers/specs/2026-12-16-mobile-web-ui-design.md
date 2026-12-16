# Web UI on phones: design and tasks

Asked for on 2026-12-16 ("adopt web ui to mobile phones, do deep investigation").

## What was measured (390 x 844, realistic data)
| Page | Screens | Finding |
|---|---|---|
| Statistics | 4.5 | 6 tables 640 to 980 px wide: two or three columns visible |
| Models | 3.5 | price table 873 px wide; 156 tags of 9.5 px |
| Settings | 8.9 | one long page; label columns squeezed to 60 px; 26 fields make iOS zoom |
| Sessions | 2.5 | info button 23 x 15 px; the second line is cut in all 14 rows |
| PC page | 3.0 | 39 checkboxes with a 17 px target |
| all | | title twice; menu needs two taps; text of 10 to 11.5 px; button text left-aligned |

## Principles
- One breakpoint for phones: `@media (max-width: 720px), (max-height: 500px) and (pointer: coarse)`.
  All new rules go to `web/mobile.css` (own section per task), loaded after `styles.css`.
  Desktop looks exactly as before.
- Same DOM for both where possible; JS only for what CSS cannot do.
- Text at least 12 px, fields 16 px (iOS then does not zoom), touch targets at least 44 px
  high, nothing scrolls sideways except the terminal and log text.
- Strict Content-Security-Policy stays: no inline styles or handlers.

## Tasks
**M1 shell and basics.** Bottom tab bar: Dashboard, Sessions, Statistics, Remote PCs,
More (opens the existing drawer with the rest). The page's own title is hidden, the top
bar keeps it. Safe areas (notch, home bar), `theme-color`, a web app manifest with icons
("Add to Home Screen" opens GoProxy without browser bars). Base rules for text, fields,
buttons. Dialogs become sheets from the bottom with a fixed button row, and stay above
the on-screen keyboard. Terminal: fits the space above the keyboard, more keys (arrows
left and right, Ctrl+C, paste).

**M2 data pages.** Statistics: every table row becomes a card, the name on top and
label-value pairs below, the most important three visible and the rest after a tap;
sorting through a select. Charts use the full width. Models: one card per model with the
best price and provider, other prices after a tap, a search field, tags of readable size.
Sessions: the second line wraps, the info target is 44 px. Dashboard: polish.

**M3 settings and accounts.** Settings: a list of sections; each opens and closes with a
tap, all closed at first, the open ones stay open across redraws; grouped as Connection,
Accounts and quota, AI access and PCs, Storage, Advanced. Labels stand above their fields.
Accounts: "Move up" and "Move down" in the menu of each account (dragging does not work by
touch); cards without squeezed text. Remote PC page: sections in the same style, big
checkbox targets.

## Check
The audit script of the investigation must report: no sideways scrolling, no target under
40 px, no field under 16 px, no text under 12 px, Settings at most 2 screens when closed;
the desktop screenshots unchanged.
