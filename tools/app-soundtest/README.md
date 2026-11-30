# app-soundtest — a tone generator for the car

The Android Auto audio path has three failure modes that look identical from the
driver's seat: the audio channel the phone opens (that unit advertises media as
mono and system as stereo), the audio focus it asks for, and the volume the unit
binds to the stream. Only a sound you asked for, at a moment you chose, tells
them apart.

This plugin is that sound. It generates the tone itself, so there is no decoder,
no file and no format negotiation in the way.

## Use

The app appears in the shell's grid as **Sound test**.

| Zone | Action |
| --- | --- |
| top half (play triangle) | start the tone |
| bottom half (stop square) | stop it |
| top half, second press while playing | toggle 440 Hz / 1000 Hz |

Two small yellow ticks in the top-left corner show the frequency: one tick for
440 Hz, two for 1000 Hz. The middle strip shows a live trace while the tone runs.

## What to look for in the log

```
audio: opened (silence until an app plays)
audio focus request type=gain (1)
audio focus response body=08011000 state=1 granted=true
...
audio: 2s idle — focus released, the car keeps its own volume
```

The last line is the point: with no sound, the phone must not hold the audio
focus, or the unit keeps its volume knob on that stream and the driver loses
control of the car's own sources.

## Build and install

From the repository root:

```sh
aarch64-linux-gnu-gcc -shared -fPIC -O2 -Wall -Wextra -I include \
    -o out/libcargadgetd_app_soundtest.so tools/app-soundtest/soundtest.c -lm
devel-su cp out/libcargadgetd_app_soundtest.so /usr/lib/cargadgetd/plugins/
```

The shell loads every `libcargadgetd_app_<id>.so` in that directory at the start
of a session; the app shows up in the grid on the next connection.
