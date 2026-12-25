package selection

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	"bnema.dev/libnefer/gui"
	"bnema.dev/libnefer/wayland"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/nefercap/internal/core"
	"github.com/bnema/nefercap/internal/ports"
)

var testWorkspaces = []ports.Workspace{
	{ID: 11, OutputID: 7, Active: true, Region: ports.Region{Y: 30, Width: 1920, Height: 1050}},
	{ID: 22, OutputID: 9, Active: true, Region: ports.Region{Y: 30, Width: 1280, Height: 690}},
}

// overlayPair is two sized overlays of one session, wired like Select does it,
// after the compositor reported the resting pointer.
func overlayPair(ws []ports.Workspace, active int) (a, b *model, ctx context.Context) {
	sess, ctx := testSession()
	sess.active, sess.pointed = active, true
	a = newModel(ports.Screenshot, testOutputs, 0, sess, false)
	b = newModel(ports.Screenshot, testOutputs, 1, sess, false)
	for _, m := range []*model{a, b} {
		m.toggle, m.wake = true, make(chan struct{}, 1)
		m.setWorkspaces(ws)
		sess.wakes = append(sess.wakes, m.wake)
	}
	a.resize(1920, 1080, 1)
	b.resize(1280, 720, 1)
	return a, b, ctx
}

// redraw does what an overlay's owner loop does when woken.
func redraw(m *model) {
	select {
	case <-m.wake:
		m.sync()
	default:
	}
}

func outcome(t *testing.T, s *session) core.PickResult {
	t.Helper()
	res, ok, err := s.outcome(context.Background())
	require.NoError(t, err)
	require.True(t, ok)
	return res
}

func TestWithActiveChoosesTheFirstActiveOverlay(t *testing.T) {
	s := New(ports.Screenshot, ports.VideoSettings{}, nil, false)
	for _, c := range []struct {
		id    uint32
		index int
		known bool
	}{{0, 0, false}, {7, 0, true}, {9, 1, true}, {42, 0, false}} {
		index, known := s.WithActive(c.id).activeIndex(testOutputs)
		assert.Equal(t, c.index, index, "output %d", c.id)
		assert.Equal(t, c.known, known, "output %d", c.id)
	}
	assert.Equal(t, wayland.KeyboardExclusive, keyboardMode(1, 1))
	assert.Equal(t, wayland.KeyboardOnDemand, keyboardMode(0, 1))
}

func TestTargetKeysFromAnyOverlayActOnTheActiveOne(t *testing.T) {
	for _, c := range []struct {
		key  string
		kind core.PickKind
	}{{"m", core.PickMonitor}, {"w", core.PickWorkspace}} {
		for _, enter := range []string{"Return", "KP_Enter"} {
			a, b, ctx := overlayPair(testWorkspaces, 1)
			a.input(key(c.key))
			require.Len(t, b.wake, 1, "the active overlay is woken")
			redraw(b)
			assert.Equal(t, c.kind, b.picker.Kind())
			assert.True(t, b.toast.on)
			assert.True(t, b.pulse.on)
			assert.Equal(t, core.PickRegion, a.picker.Kind())
			assert.False(t, a.toast.on)
			assert.False(t, a.pulse.on)

			a.input(key(enter))
			assert.NoError(t, ctx.Err(), "not decided until the active overlay applies it")
			redraw(b)
			assert.Error(t, ctx.Err(), "accepted from the wake path, no input needed")
			assert.Equal(t, endAccepted, b.end)
			res := outcome(t, b.sess)
			assert.Equal(t, uint32(9), res.OutputID)
			assert.Equal(t, c.kind, res.Kind)
			if c.kind == core.PickWorkspace {
				assert.Equal(t, uint64(22), res.WorkspaceID)
			}
		}
	}
}

func TestGridAndRegionKeysActOnTheActiveOverlay(t *testing.T) {
	a, b, _ := overlayPair(nil, 1)
	a.input(key("g"))
	redraw(b)
	assert.True(t, b.grid)
	assert.False(t, a.grid)
	a.input(key("m"))
	a.input(key("r"))
	redraw(b)
	assert.Equal(t, core.PickRegion, b.picker.Kind())
	assert.Equal(t, toastRegion, b.toast.text)
}

func TestPointerMotionAndPressActivate(t *testing.T) {
	a, b, _ := overlayPair(nil, 0)
	assert.False(t, b.input(gui.Input{Kind: gui.InputPointerLeave}))
	b.input(gui.Input{Kind: gui.InputFocusIn})
	assert.Equal(t, 0, a.sess.active, "leave and focus do not activate")

	a.input(motion(5, 5))
	assert.Empty(t, b.wake, "motion on the active overlay wakes nobody")
	b.input(motion(5, 5))
	assert.Equal(t, 1, a.sess.active)
	assert.Len(t, a.wake, 1)
	a.input(button(5, 5, true))
	assert.Equal(t, 0, a.sess.active, "a press activates")
}

func TestRestingPointerDoesNotActivate(t *testing.T) {
	a, b, _ := overlayPair(testWorkspaces, 1)
	a.sess.pointed = false
	a.input(motion(300, 300)) // the enter of a pointer that did not move
	assert.Equal(t, 1, a.sess.active, "the focused output stays active")
	a.input(key("w"))
	redraw(b)
	assert.Equal(t, core.PickWorkspace, b.picker.Kind())
	a.input(motion(301, 300))
	assert.Equal(t, 0, a.sess.active, "a real motion activates")

	a, _, _ = overlayPair(nil, 1)
	a.sess.pointed = false
	a.input(button(300, 300, true))
	assert.Equal(t, 0, a.sess.active, "a press is always a choice")
}

func TestRestingPointerActivatesWithoutAKnownFocus(t *testing.T) {
	a, b, _ := overlayPair(nil, 0) // pointed, as Select sets it for an unknown focus
	b.input(motion(300, 300))
	a.input(key("m"))
	redraw(b)
	assert.Equal(t, core.PickMonitor, b.picker.Kind())
	assert.Equal(t, core.PickRegion, a.picker.Kind())
}

func TestLateEventsOfTheOverlayThePointerLeft(t *testing.T) {
	leave := gui.Input{Kind: gui.InputPointerLeave}
	a, b, _ := overlayPair(nil, 1)
	b.input(motion(5, 5))
	a.input(motion(5, 5))
	b.input(motion(6, 6)) // handled after the pointer reached a
	require.Equal(t, 1, a.sess.active)
	b.input(leave)
	assert.Equal(t, 0, a.sess.active)
	assert.NotEmpty(t, a.wake)

	a.input(leave)
	assert.Equal(t, 0, a.sess.active, "a pointer on no overlay keeps the last one")
}

func TestLostPointerReleasesTheDragHold(t *testing.T) {
	a, b, _ := overlayPair(nil, 0)
	a.input(button(10, 10, true))
	a.input(motion(200, 200))
	a.input(gui.Input{Kind: gui.InputPointerLeave})
	a.input(key("g")) // a key does not take the hold again
	b.input(motion(5, 5))
	assert.Equal(t, 1, a.sess.active)

	// Back without a button: no region grows, and a click picks the monitor.
	a.input(motion(500, 500))
	assert.False(t, a.picker.Dragging())
	a.input(button(600, 600, true))
	a.input(button(600, 600, false))
	res := outcome(t, a.sess)
	assert.Equal(t, core.PickMonitor, res.Kind)
	assert.Equal(t, uint32(7), res.OutputID)
}

func TestTargetKeyIgnoredWhilePressed(t *testing.T) {
	a, _, _ := overlayPair(testWorkspaces, 0)
	a.input(button(10, 10, true)) // not a drag yet
	a.input(key("w"))
	assert.Equal(t, core.PickRegion, a.picker.Kind())
	assert.False(t, a.toast.on, "nothing changed, so nothing is announced")
}

func TestDigitIgnoredDuringADragOnAnyOverlay(t *testing.T) {
	a, b, ctx := overlayPair(nil, 0)
	a.input(button(10, 10, true))
	a.input(motion(200, 200))
	a.input(key("2"))
	b.input(key("2"))
	assert.NoError(t, ctx.Err())
	assert.Equal(t, endNone, b.end)
}

func TestHandoverMovesTheTargetKindWithoutFeedback(t *testing.T) {
	a, b, _ := overlayPair(testWorkspaces, 0)
	a.input(key("w"))
	require.Equal(t, core.PickWorkspace, a.picker.Kind())

	assert.True(t, b.input(motion(10, 10)), "the highlight appears")
	redraw(a)
	assert.Equal(t, core.PickWorkspace, b.picker.Kind())
	assert.Equal(t, "1280 × 690", b.label.text)
	assert.False(t, b.toast.on, "no toast on handover")
	assert.False(t, b.pulse.on)
	assert.Equal(t, core.PickRegion, a.picker.Kind())
	assert.Empty(t, a.label.text)
	assert.False(t, a.toast.on, "the target toast leaves with the target")
	assert.False(t, a.pulse.on)
}

func TestHandoverFallsBackToMonitorWithoutAWorkspace(t *testing.T) {
	a, b, _ := overlayPair(testWorkspaces[:1], 0)
	a.input(key("w"))
	b.input(motion(10, 10))
	redraw(a)
	assert.Equal(t, core.PickMonitor, b.picker.Kind())
	assert.False(t, b.toast.on)
	a.input(motion(10, 10))
	assert.Equal(t, core.PickWorkspace, a.picker.Kind(), "the chosen kind survives the fallback")

	b.input(motion(11, 11))
	b.input(button(11, 11, true))
	b.input(button(11, 11, false))
	res := outcome(t, b.sess)
	assert.Equal(t, uint32(9), res.OutputID)
	assert.Equal(t, core.PickMonitor, res.Kind)
}

func TestResizeKeepsTheActiveTarget(t *testing.T) {
	a, _, _ := overlayPair(nil, 0)
	a.input(key("m"))
	a.resize(1280, 720, 1)
	a.sync()
	assert.Equal(t, core.PickMonitor, a.picker.Kind())
}

func TestRapidKeysApplyInOrder(t *testing.T) {
	a, b, _ := overlayPair(testWorkspaces, 1)
	a.input(key("w"))
	a.input(key("Tab"))
	a.input(key("Return"))
	redraw(b)
	res := outcome(t, b.sess)
	assert.Equal(t, core.PickWorkspace, res.Kind)
	assert.Equal(t, uint32(9), res.OutputID)
	assert.Equal(t, uint64(22), res.WorkspaceID)
	assert.Equal(t, ports.Record, b.sess.acceptedMode())
}

func TestLaterKeysDoNotOvertakeAHandedOverReturn(t *testing.T) {
	a, b, _ := overlayPair(nil, 1)
	a.input(key("m"))
	a.input(key("Return"))
	a.input(key("Tab"))
	a.input(key("1"))
	redraw(b)
	res := outcome(t, b.sess)
	assert.Equal(t, uint32(9), res.OutputID)
	assert.Equal(t, ports.Screenshot, b.sess.acceptedMode(), "Tab came after Return")
}

func TestHandedOverKeysFollowTheActiveOverlay(t *testing.T) {
	a, b, _ := overlayPair(nil, 1)
	a.input(key("m"))
	a.input(key("Return"))
	a.input(motion(1, 1)) // the pointer returns before b drew
	res := outcome(t, a.sess)
	assert.Equal(t, uint32(7), res.OutputID)
	redraw(b)
	assert.Equal(t, endNone, b.end)
}

func TestUnsizedActiveOverlayKeepsTheKeys(t *testing.T) {
	sess, ctx := testSession()
	sess.active = 1
	a := newModel(ports.Screenshot, testOutputs, 0, sess, false)
	b := newModel(ports.Screenshot, testOutputs, 1, sess, false)
	a.resize(1920, 1080, 1)
	a.input(key("m"))
	a.input(key("Return"))
	b.sync()
	require.NoError(t, ctx.Err())
	b.resize(1280, 720, 1)
	b.sync()
	assert.Equal(t, uint32(9), outcome(t, sess).OutputID)
}

func TestDragKeepsItsOverlayActive(t *testing.T) {
	a, b, _ := overlayPair(nil, 0)
	a.input(button(10, 10, true))
	a.input(motion(200, 200))
	require.True(t, a.picker.Dragging())
	assert.False(t, b.input(motion(5, 5)))
	b.input(button(5, 5, true))
	assert.Equal(t, 0, a.sess.active)
	b.input(key("m"))
	redraw(a)
	assert.True(t, a.picker.Dragging())

	a.input(button(12, 12, false)) // too small: discarded, picking continues
	require.Equal(t, endNone, a.end)
	b.input(motion(5, 5))
	assert.Equal(t, 1, a.sess.active)
}

func TestDragClaimsActiveAfterALateEvent(t *testing.T) {
	a, b, _ := overlayPair(nil, 0)
	a.input(button(10, 10, true))
	b.input(motion(5, 5)) // handled late, after the press on a
	b.input(key("g"))
	a.input(motion(200, 200))
	assert.Equal(t, 0, a.sess.active)
	assert.NotEmpty(t, a.wake)
	assert.False(t, b.input(motion(6, 6)))
}

func TestResizeEndsTheDragHold(t *testing.T) {
	a, b, _ := overlayPair(nil, 0)
	a.input(button(10, 10, true))
	a.input(motion(200, 200))
	a.resize(1280, 720, 1)
	b.input(motion(5, 5))
	assert.Equal(t, 1, a.sess.active)
}

func TestNothingMovesAfterTheDecision(t *testing.T) {
	a, b, _ := overlayPair(nil, 0)
	a.input(key("m"))
	a.input(key("Return"))
	b.input(motion(5, 5))
	b.input(key("r"))
	assert.Equal(t, 0, a.sess.active)
	assert.Equal(t, core.PickRegion, b.picker.Kind())
	assert.Equal(t, uint32(7), outcome(t, a.sess).OutputID)
}

// Each overlay runs on its own goroutine while keys typed on one race with the
// pointer activating either; the result must be the workspace of whichever
// overlay ended up active.
func TestConcurrentActivationAndKeys(t *testing.T) {
	for range 200 {
		synctest.Test(t, concurrentActivationAndKeys) // a lost wakeup is a deadlock
	}
}

func concurrentActivationAndKeys(t *testing.T) {
	a, b, ctx := overlayPair(testWorkspaces, 1)
	var wg sync.WaitGroup
	own := func(m *model, events []gui.Input) {
		wg.Go(func() {
			for _, ev := range events {
				redraw(m)
				m.input(ev)
			}
			for {
				select {
				case <-ctx.Done():
					return
				case <-m.wake:
					m.sync()
				}
			}
		})
	}
	own(a, []gui.Input{key("m"), motion(1, 1), key("g"), key("r"), motion(2, 2), key("w"), key("Return")})
	own(b, []gui.Input{motion(1, 1), motion(2, 2), motion(3, 3), motion(4, 4)})
	wg.Wait()
	res := outcome(t, a.sess)
	require.Equal(t, core.PickWorkspace, res.Kind)
	require.Equal(t, testWorkspaces[a.sess.active].OutputID, res.OutputID)
	require.Equal(t, testWorkspaces[a.sess.active].ID, res.WorkspaceID)
}
