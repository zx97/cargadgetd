# Car feature scope

What the projection offers today, what is missing, and where each missing piece
would have to be written. The point of this page is that "we should add the
dialer" means three different things depending on which of the three layers owns
the feature.

## The three layers

| Layer | Code | Who can change it here |
| --- | --- | --- |
| **Daemon** | this repository (`internal/session`, `cmd/cargadgetd`) | yes |
| **Apps** | `libcargadgetd_app_<id>.so` plugins (hello, maps, link, settings, soundtest) | yes, for a *new* plugin; the shipped ones are built outside the repository |
| **Shell** | `libcargadgetd_shell_<id>.so` — the grid, clock, banner, theme, layout | **no**: source is outside the repository |

## What exists

| Feature | Layer | State |
| --- | --- | --- |
| Wireless bring-up, AAP, video, touch | daemon | working on two units |
| Media audio (channel + focus) | daemon | corrected 2026-12-01: the sink numbering was wrong and opened the guidance channel |
| Phone audio captured to the car | daemon (`loopback`) | working (`music.loopback: true`) |
| Map tile, GPS position | app (`maps`) | working |
| Start on car connect, stop after | daemon (`cargadgetd-autostart`) | added 2026-12-01 |
| Sound test (tone) | app (`soundtest`) | added 2026-12-01, in `tools/app-soundtest` |

## What is missing, and where it belongs

| Item | Layer | Blocker / next step |
| --- | --- | --- |
| **Route drawn in the projection + turn card** | app (`maps`) | needs the `maps` plugin source. The route itself is available: OSM Scout Server answers `/v2/route` with maneuvers and a shape |
| **Turn-by-turn on the instrument cluster** | daemon (AAP `NavigationStatus`, `0x8003`) | implementable now as a service + messages; needs a route source and an unknown-support unit to verify |
| **Now playing on the cluster** (title, artist, cover, state) | daemon (AAP) + daemon (MPRIS) | implementable; support unknown on our units; display-only |
| **Dialer** (contacts, recents, keypad, place call) | app (new plugin) + daemon helper | the UI is a new plugin; call control goes through the `voicecall` D-Bus daemon; contact names need a root helper verb (`gadgetctl -contacts`) because Sailfish keeps them in a database an ordinary app cannot read |
| **Day/night theme** | shell | **blocked**: the shell plugin draws it, and its source is not in this repository |
| **Layout on 800×480** | shell | **blocked** for the same reason |

## What unblocks the blocked items

- `maps` plugin source → route drawing, turn card, and the data for cluster TBT.
- `shell` plugin source → theme following the car's day/night signal, and a
  layout that reflows on a 480-pixel-high screen.

Without those two repositories, the daemon-side services (navigation status,
now playing, dialer backend) can still be written and tested, but nothing can be
drawn from them.
