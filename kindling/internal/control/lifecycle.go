package control

import (
	"maps"
	"sync"
)

// lifecycle is how far the process is towards exiting or switching to a newer
// build. Kindling.mu guards its fields, apart from once and the channels. It
// takes no lock itself, so admission can check it in the same critical section
// that starts a job.
type lifecycle struct {
	draining  bool // admission is closed
	switching bool // set only by a switch drain, never by an operator stop
	stopped   bool // the operator asked kindling to exit

	next          string       // the binary to run after the drain
	nextCommit    string       // the commit that produced next
	awaitingBuild map[int]bool // issues whose next step needs a newer build

	once    sync.Once
	drained chan struct{} // closed by the first drain
	stop    chan struct{} // closed by the operator stop
}

func newLifecycle() lifecycle {
	return lifecycle{awaitingBuild: map[int]bool{}, drained: make(chan struct{}), stop: make(chan struct{})}
}

// admits reports whether a new job may start.
func (l *lifecycle) admits() bool { return !l.draining && !l.switching }

// closing reports that a drain has closed admission or the operator has asked
// kindling to exit, after which a newer build is not taken up.
func (l *lifecycle) closing() bool { return l.stopped || l.draining }

func (l *lifecycle) closeAdmission() { l.draining = true }

// drain runs shut on the first call only and then closes drained.
func (l *lifecycle) drain(shut func()) {
	l.once.Do(func() {
		shut()
		close(l.drained)
	})
}

// beginSwitch marks the coming drain as one for a switch, and reports false
// after an operator stop.
func (l *lifecycle) beginSwitch() bool {
	if l.stopped {
		return false
	}
	l.switching = true
	return true
}

// abandon records the operator stop, which gives up any switch.
func (l *lifecycle) abandon() {
	if !l.stopped {
		l.stopped = true
		close(l.stop)
	}
}

// replaceWith chooses the binary to run after the drain, unless the operator
// has stopped kindling.
func (l *lifecycle) replaceWith(binary, commit string) {
	if !l.stopped {
		l.next, l.nextCommit = binary, commit
	}
}

// pendingSwitch returns the commit of the binary chosen to run next, if any.
func (l *lifecycle) pendingSwitch() (string, bool) {
	return l.nextCommit, l.next != "" && !l.stopped
}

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
