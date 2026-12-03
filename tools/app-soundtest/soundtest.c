/*
 * libcargadgetd_app_soundtest.so — a tone generator, to test the audio path.
 *
 * It exists for one reason: the Android Auto audio path has three things that
 * can go wrong and are indistinguishable from the driver's seat - the channel
 * the phone opens, the audio focus it asks for, and the volume the car binds to
 * the stream. A player that makes an unmistakable sound, on demand, is the only
 * way to tell them apart. It generates the tone itself, so no decoder, no file
 * and no format negotiation are involved.
 *
 * Layout, because a plugin can only draw pixels:
 *   top half    - play triangle, bright green: touch to start the tone
 *   bottom half - stop square, dark red: touch to stop it
 *   middle strip- live oscilloscope trace while the tone runs
 *   corner      - small ticks: the tone is 440 Hz (one tick) or 1000 Hz (two)
 *
 * Touch the top twice to cycle 440 Hz -> 1000 Hz -> 440 Hz (see the ticks).
 *
 * Build (aarch64, from the repository root):
 *   aarch64-linux-gnu-gcc -shared -fPIC -O2 -I include \
 *       -o libcargadgetd_app_soundtest.so tools/app-soundtest/soundtest.c -lm
 * Install (root, the shell only loads from one directory):
 *   cp libcargadgetd_app_soundtest.so /usr/lib/cargadgetd/plugins/
 *
 * The packages that ship the real plugins build them the same way; this one is
 * deliberately kept in the repository so the test can be reproduced.
 */
#include <math.h>
#include <stdint.h>
#include <string.h>
#include <pthread.h>
#include <time.h>
#include <unistd.h>

/* before the single include: the host play/frame helpers live behind this
 * define, and the include guard would hide them on a second include. */
#define CARGADGETD_APP_IMPLEMENT_PLAY
#include "cg_app.h"

#define SOUNDTEST_RATE 48000

static const struct cargadgetd_host *g_host;
static int g_on;
static double g_phase;   /* sine phase, keeps the tone continuous across buffers */
static int g_freq = 440; /* 440 or 1000 */
static int g_w, g_h;
static struct timespec g_last;
static int g_have_last;

/* The tone must not depend on drawing. The shell only paints the app that is on
 * screen, so generating audio from draw() produced bursts: a recorded 15 s test
 * held eight pieces of 50-230 ms, with real holes between them. A thread of its
 * own keeps the sink fed whether the app is visible or not. */
static pthread_t g_thread;
static volatile int g_thread_on;
static int g_starts; /* how many times play was pressed: 2nd press cycles freq */

/* pixel: the host hands image.RGBA bytes, so little-endian word = 0xAABBGGRR */
static uint32_t px(uint8_t r, uint8_t g, uint8_t b)
{
	return 0xff000000u | ((uint32_t)b << 16) | ((uint32_t)g << 8) | r;
}

static void fill(uint32_t *rgba, int w, int y0, int y1, int stride, uint32_t c)
{
	int y, x;

	for (y = y0; y < y1; y++) {
		uint32_t *row = (uint32_t *)((uint8_t *)rgba + (size_t)y * stride);
		for (x = 0; x < w; x++)
			row[x] = c;
	}
}

static void draw_triangle(uint32_t *rgba, int w, int stride, int y0, int y1, uint32_t c)
{
	int y, x, cx = w / 2, half = (y1 - y0) / 2;

	for (y = y0; y < y1; y++) {
		uint32_t *row = (uint32_t *)((uint8_t *)rgba + (size_t)y * stride);
		int dy = (y - y0) - half;
		int span = half - (dy < 0 ? -dy : dy); /* widest at the vertical centre */
		int left = cx - half;
		for (x = left; x < left + span; x++) {
			if (x >= 0 && x < w)
				row[x] = c;
		}
	}
}

static void draw_square(uint32_t *rgba, int w, int stride, int y0, int y1, uint32_t c)
{
	int cy = (y0 + y1) / 2, side = (y1 - y0) * 2 / 5;
	int x0 = w / 2 - side / 2, x1 = x0 + side;
	int ys = cy - side / 2, ye = cy + side / 2;
	int y, x;

	for (y = ys; y < ye; y++) {
		uint32_t *row = (uint32_t *)((uint8_t *)rgba + (size_t)y * stride);
		for (x = x0; x < x1; x++)
			if (x >= 0 && x < w)
				row[x] = c;
	}
}

static void draw_trace(uint32_t *rgba, int w, int stride, int y0, int y1)
{
	int cy = (y0 + y1) / 2, amp = (y1 - y0) / 3, x;

	for (x = 0; x < w; x++) {
		double t = (double)x / (double)w * 8.0 * M_PI + g_phase;
		int y = cy - (int)(sin(t) * amp);
		uint32_t *row;

		if (y < y0 || y >= y1)
			continue;
		row = (uint32_t *)((uint8_t *)rgba + (size_t)y * stride);
		row[x] = px(0xf0, 0xf0, 0xf0);
	}
}

static void *tone_thread(void *arg)
{
	(void)arg;
	while (g_thread_on) {
		if (g_on)
			pump_audio();
		else
			g_have_last = 0;
		usleep(10000); /* 10 ms */
	}
	return NULL;
}

void cargadgetd_app_soundtest_init(const struct cargadgetd_host *host)
{
	g_host = host;
	g_on = 0;
	g_phase = 0.0;
	if (!g_thread_on) {
		g_thread_on = 1;
		if (pthread_create(&g_thread, NULL, tone_thread, NULL) != 0)
			g_thread_on = 0; /* fall back to per-draw generation below */
	}
}

const char *cargadgetd_app_soundtest_name(void)
{
	return "Sound test";
}

/* the grid of buttons and the tone share one call: draw is the only periodic
 * hook the ABI offers, so the tone is topped up here, before painting. */
static void pump_audio(void);

void cargadgetd_app_soundtest_draw(uint32_t *rgba, int w, int h, int stride)
{
	int half = h / 2;
	int strip0, strip1;

	if (!g_thread_on)
		pump_audio(); /* no thread available: keep the old behaviour */
	g_w = w;
	g_h = h;
	if (!rgba || w <= 0 || h <= 0)
		return;

	strip0 = half - h / 10;
	strip1 = half + h / 10;

	fill(rgba, w, 0, strip0, stride, g_on ? px(0x2e, 0x7d, 0x32) : px(0x1b, 0x5e, 0x20));
	fill(rgba, w, strip0, strip1, stride, px(0x10, 0x10, 0x10));
	fill(rgba, w, strip1, h, stride, g_on ? px(0x5e, 0x1b, 0x1b) : px(0x8e, 0x2b, 0x2b));

	draw_triangle(rgba, w, stride, h / 20, strip0 - h / 20, px(0xe8, 0xf5, 0xe9));
	draw_square(rgba, w, stride, strip1 + h / 20, h - h / 20, px(0xf5, 0xe8, 0xe8));

	if (g_on)
		draw_trace(rgba, w, stride, strip0, strip1);

	/* frequency ticks, top-left corner: one = 440 Hz, two = 1000 Hz */
	{
		int ticks = (g_freq == 440) ? 1 : 2;
		int tw = w / 20, i, x;

		for (i = 0; i < ticks; i++) {
			uint32_t *row = (uint32_t *)rgba; /* first scanline */
			for (x = i * tw * 2; x < i * tw * 2 + tw && x < w; x++)
				row[x] = px(0xf0, 0xf0, 0x00);
		}
	}
}

void cargadgetd_app_soundtest_touch(int x, int y, int action)
{
	(void)x;
	if (action != 1) /* only on press */
		return;
	g_have_last = 0; /* start the clock for this run */
	if (y < g_h / 2) {
		g_starts++;
		if (g_starts % 2 == 0 && g_on)
			g_freq = (g_freq == 440) ? 1000 : 440;
		g_on = 1;
	} else {
		g_on = 0;
	}
}

void cargadgetd_app_soundtest_stop(void)
{
	g_on = 0;
	g_thread_on = 0;
}

/*
 * The shell calls draw once per frame; that is also the moment to top up the
 * mixer with one frame of audio. Generating exactly frame_ms of PCM keeps the
 * stream at real time, and the host resamples to whatever the head unit asked
 * for, so the tone is the same on a mono media channel and a stereo one.
 */
static void pump_audio(void)
{
	struct timespec now;
	int64_t delta_us;
	int frames, i;
	int16_t pcm[SOUNDTEST_RATE / 5 + 64];

	if (!g_on || !g_host)
		return;
	/* Generate by elapsed time, not by frames drawn: a late draw (the map
	 * repainting, a busy CPU) used to mean less audio than real time, so the
	 * sink starved and the tone came out in pieces. Capped at 200 ms so a long
	 * stall does not turn into a burst. */
	clock_gettime(CLOCK_MONOTONIC, &now);
	if (!g_have_last) {
		g_last = now;
		g_have_last = 1;
	}
	delta_us = (int64_t)(now.tv_sec - g_last.tv_sec) * 1000000 +
		   (int64_t)(now.tv_nsec - g_last.tv_nsec) / 1000;
	if (delta_us < 0)
		delta_us = 0;
	if (delta_us > 200000)
		delta_us = 200000;
	g_last = now;
	frames = (int)(delta_us * SOUNDTEST_RATE / 1000000);
	if (frames > (int)(sizeof(pcm) / sizeof(pcm[0])))
		frames = (int)(sizeof(pcm) / sizeof(pcm[0]));
	if (frames < 1)
		return;

	for (i = 0; i < frames; i++) {
		pcm[i] = (int16_t)(sin(g_phase) * 0.25 * 32767.0);
		g_phase += 2.0 * M_PI * (double)g_freq / (double)SOUNDTEST_RATE;
		if (g_phase > 2.0 * M_PI)
			g_phase -= 2.0 * M_PI;
	}
	cargadgetd_host_play(g_host, pcm, frames, 1, SOUNDTEST_RATE);
}
