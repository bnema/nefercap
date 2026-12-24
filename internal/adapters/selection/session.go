package selection

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"sync"
	"sync/atomic"

	"github.com/bnema/nefercap/internal/adapters/uierrors"
	"github.com/bnema/nefercap/internal/core"
	"github.com/bnema/nefercap/internal/ports"
)

var errOverlayClosed = errors.New("selection: overlay closed by the compositor")

// keyQueue bounds the keys waiting for the active overlay. Repeats are not
// queued, so only a stalled overlay could fill it; further keys are dropped.
const keyQueue = 32

// keyPress is a per-output key waiting for the active overlay, with the Tab
// and F counts at the time it was typed.
type keyPress struct {
	name             string
	toggles, freezes uint32
}

// session is the only state the per-output overlays share. Each overlay owns
// its model and window on its own goroutine; they talk to each other only
// through this record and the shared cancel, never through window or picker
// state. One overlay is active: per-output keys typed on any overlay act on it.
type session struct {
	cancel context.CancelFunc

	// toggles counts Tab presses on any overlay; wakes redraw every overlay
	// after one. wakes is indexed like the outputs, set before the overlays
	// start and never changes.
	toggles atomic.Uint32
	wakes   []chan struct{}
	// freezes counts F presses on any overlay: each flips the frozen screen
	// on or off. canFreeze is set before the overlays start.
	freezes   atomic.Uint32
	canFreeze bool

	mu sync.Mutex
	// active is the index of the active overlay; dragging pins it. pointed is
	// set by the first pointer event, or from the start when the focused output
	// is unknown. inside has a bit per overlay that contains the pointer. kind is the target kind the user chose,
	// which the active overlay shows. keys is a ring of n presses starting at
	// head.
	active   int
	dragging bool
	pointed  bool
	inside   uint16 // MaxOutputs bits
	kind     core.PickKind
	keys     [keyQueue]keyPress
	head, n  int

	decided  bool
	accepted bool
	result   core.PickResult
	mode     ports.Mode // the mode the confirming overlay showed
	frozen   bool       // whether the confirming overlay showed the frozen screen
	errs     []error
}

func newSession(cancel context.CancelFunc) *session { return &session{cancel: cancel} }

// toggle flips the capture mode for every overlay and asks each to redraw.
// After the first decision it does nothing, so a late Tab on another overlay
// cannot change what was confirmed.
func (s *session) toggle() { s.flip(&s.toggles) }

// toggleFreeze flips the frozen screen for every overlay, like toggle.
func (s *session) toggleFreeze() {
	if s.canFreeze {
		s.flip(&s.freezes)
	}
}

// flip counts one press before the first decision and wakes every overlay.
func (s *session) flip(n *atomic.Uint32) {
	s.mu.Lock()
	decided := s.decided
	if !decided {
		n.Add(1)
	}
	s.mu.Unlock()
	if decided {
		return
	}
	for i := range s.wakes {
		s.wake(i)
	}
}

// wake asks overlay i to redraw without blocking.
func (s *session) wake(i int) {
	if i < len(s.wakes) {
		select {
		case s.wakes[i] <- struct{}{}:
		default:
		}
	}
}

// activate makes overlay i the active one after a pointer event on it, and
// reports whether i may handle the event. Another overlay's drag, or the
// decision, keeps the current one. So does the first motion of the session: it
// is the compositor reporting where the pointer rests under the new overlays,
// not a choice of the user, whose focus may be on another output.
//
// Keys still queued follow the change: waiting for the previous overlay would
// block the selector when that one gets no frames.
func (s *session) activate(i int, press bool) bool {
	s.mu.Lock()
	prev, resting := s.active, !s.pointed && !press
	s.pointed = true
	s.inside |= 1 << i
	if prev == i || s.decided || s.dragging || resting {
		ok := prev == i || resting && !s.decided && !s.dragging
		s.mu.Unlock()
		return ok
	}
	s.active = i
	s.mu.Unlock()
	s.wake(prev) // it gives up its target
	return true
}

// leave records that the pointer left overlay i, which ends its hold. Overlays
// have their own connections, so their events can be handled out of order: when
// i became active after the overlay the pointer is on, that one takes over. A
// leave without a pointer event before it, sent when the selector opens,
// changes nothing.
func (s *session) leave(i int) {
	s.mu.Lock()
	was := s.inside&(1<<i) != 0
	s.inside &^= 1 << i
	next := i
	if was && s.active == i && !s.decided {
		s.dragging = false
		if s.inside != 0 {
			next = bits.TrailingZeros16(s.inside)
			s.active = next
		}
	}
	s.mu.Unlock()
	if next != i {
		s.wake(i)
		s.wake(next)
	}
}

// hold records whether overlay i has a drag in progress. A drag makes its
// overlay active, even if a late event from another one was handled since its
// press.
func (s *session) hold(i int, dragging bool) {
	s.mu.Lock()
	prev := s.active
	switch {
	case s.decided:
	case dragging:
		s.active, s.dragging = i, true
	case prev == i:
		s.dragging = false
	}
	claimed := s.active != prev
	s.mu.Unlock()
	if claimed {
		s.wake(prev)
		s.wake(i) // for keys queued meanwhile
	}
}

// send queues a per-output key typed on overlay from and wakes the active
// overlay if that is another one; from applies its own in syncTarget.
func (s *session) send(from int, name string) {
	s.mu.Lock()
	if s.decided {
		s.mu.Unlock()
		return
	}
	s.pushLocked(name)
	to := s.active
	s.mu.Unlock()
	if to != from {
		s.wake(to)
	}
}

func (s *session) pushLocked(name string) {
	if s.n < keyQueue {
		s.keys[(s.head+s.n)%keyQueue] = keyPress{name, s.toggles.Load(), s.freezes.Load()}
		s.n++
	}
}

func (s *session) popLocked() keyPress {
	k := s.keys[s.head]
	s.head, s.n = (s.head+1)%keyQueue, s.n-1
	return k
}

// pickOutput accepts a digit's monitor at once and reports true. Behind keys
// still waiting for the active overlay the digit queues instead, so that it
// cannot overtake a Return. During a drag on any overlay it does nothing.
func (s *session) pickOutput(name string, r core.PickResult, mode ports.Mode, frozen bool) bool {
	s.mu.Lock()
	if s.dragging {
		s.mu.Unlock()
		return false
	}
	if s.n > 0 {
		if !s.decided {
			s.pushLocked(name)
		}
		to := s.active
		s.mu.Unlock()
		s.wake(to)
		return false
	}
	s.acceptLocked(r, mode, frozen)
	s.mu.Unlock()
	s.cancel()
	return true
}

// accept records the first decision, with the mode and frozen state its
// overlay showed, and ends every overlay.
func (s *session) accept(r core.PickResult, mode ports.Mode, frozen bool) {
	s.mu.Lock()
	s.acceptLocked(r, mode, frozen)
	s.mu.Unlock()
	s.cancel()
}

func (s *session) acceptLocked(r core.PickResult, mode ports.Mode, frozen bool) {
	if !s.decided {
		s.decided, s.accepted, s.result, s.mode, s.frozen = true, true, r, mode, frozen
	}
}

// abort records the first decision as "no selection" and ends every overlay.
func (s *session) abort() {
	s.mu.Lock()
	s.decided = true
	s.mu.Unlock()
	s.cancel()
}

// fail records a real error, which rejects the selection, and ends every overlay.
func (s *session) fail(err error) {
	s.mu.Lock()
	s.decided = true
	s.errs = append(s.errs, err)
	s.mu.Unlock()
	s.cancel()
}

func (s *session) isDecided() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.decided
}

// runEnded classifies one overlay's Run result with uierrors.Ended. The state
// it depends on (decided, parent error) is read once, so a context that ends
// meanwhile cannot flip the answer. An overlay that ended with no decision and
// a live parent was removed by the compositor, which is a failure, and any real
// error reported with it is kept. Failures name the output.
func (s *session) runEnded(parent context.Context, output string, runErr error) {
	perr := parent.Err()
	explained := perr != nil || s.isDecided()
	if err := uierrors.Ended(runErr, explained, perr, errOverlayClosed); err != nil {
		s.fail(fmt.Errorf("selection: output %s: %w", output, err))
	}
}

// outcome is read after every overlay has returned. The caller's context wins;
// then real errors; then the decision.
func (s *session) outcome(parent context.Context) (core.PickResult, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if perr := parent.Err(); perr != nil {
		return core.PickResult{}, false, errors.Join(append([]error{perr}, s.errs...)...)
	}
	if len(s.errs) > 0 {
		return core.PickResult{}, false, errors.Join(s.errs...)
	}
	return s.result, s.accepted, nil
}

// acceptedMode is the mode recorded by accept.
func (s *session) acceptedMode() ports.Mode {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mode
}

// acceptedFrozen is the frozen state recorded by accept.
func (s *session) acceptedFrozen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frozen
}
