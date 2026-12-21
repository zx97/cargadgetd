//go:build linux

package main

/*
#include <signal.h>
#include <string.h>

// A plain C handler: the Go runtime's signal trampoline reads the goroutine
// pointer from thread-local storage, which is garbage on threads created by C
// libraries (libhybris, PulseAudio, droidmedia). A signal that lands on such a
// thread crashed the trampoline (core.cargadgetd-md: SIGSEGV at 0x48 inside
// runtime.sigtrampgo, after SIGCHLD arrived while a C thread was in
// pthread_sigmask). Caught signals reset to default across exec, so children
// are unaffected.
static void cg_noop_signal(int sig) { (void)sig; }

static void cg_set_noop(int sig) {
	struct sigaction sa;
	memset(&sa, 0, sizeof(sa));
	sa.sa_handler = cg_noop_signal;
	sigemptyset(&sa.sa_mask);
	sa.sa_flags = SA_RESTART | SA_NOCLDSTOP;
	sigaction(sig, &sa, NULL);
}

static void cg_quiet_host_signals(void) {
	// SIGCHLD is raised for every child that exits (pactl, parec) and the
	// kernel delivers it to an arbitrary thread. SIGPIPE can hit a C thread
	// writing to a closed socket.
	cg_set_noop(SIGCHLD);
	cg_set_noop(SIGPIPE);
}
*/
import "C"

// quietHostSignals replaces the Go runtime's handlers for the signals a
// foreign thread can receive with a no-op C handler. Call once, first thing in
// main.
func quietHostSignals() { C.cg_quiet_host_signals() }
