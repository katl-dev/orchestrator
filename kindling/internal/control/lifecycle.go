package control

import (
	"context"
	"maps"
)

// lifecycle is how far the process is towards exiting or switching to a newer
// build. Kindling.mu guards its fields. It
// takes no lock itself, so admission can check it in the same critical section
// that starts a job.
type lifecycle struct {
	draining bool // admission is closed
	stopped  bool // the operator asked kindling to exit

	next          string       // the binary to run after the drain
	awaitingBuild map[int]bool // issues whose next step needs a newer build

	cancelWork context.CancelFunc
}

func newLifecycle() lifecycle {
	return lifecycle{awaitingBuild: map[int]bool{}}
}

// admits reports whether a new job may start.
func (l *lifecycle) admits() bool { return !l.draining }

// closing reports that a drain has closed admission or the operator has asked
// kindling to exit, after which a newer build is not taken up.
func (l *lifecycle) closing() bool { return l.stopped || l.draining }

func (l *lifecycle) closeAdmission() {
	l.draining = true
	if l.cancelWork != nil {
		l.cancelWork()
	}
}

// abandon records the operator stop, which gives up any switch.
func (l *lifecycle) abandon() { l.stopped = true }

// successor is the binary to run in place of this one, or "" after a stop.
func (l *lifecycle) successor() string {
	if l.stopped {
		return ""
	}
	return l.next
}

func (l *lifecycle) noteBuild(n int, needed bool) {
	if needed {
		l.awaitingBuild[n] = true
	} else {
		delete(l.awaitingBuild, n)
	}
}

func (l *lifecycle) forgetUnselected(selected map[int]bool) {
	maps.DeleteFunc(l.awaitingBuild, func(n int, _ bool) bool { return !selected[n] })
}

func (l *lifecycle) buildAwaited() bool { return len(l.awaitingBuild) > 0 }
