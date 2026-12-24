package selection

import (
	"fmt"
	"image"
	"math"
	"strconv"

	"bnema.dev/libnefer/gui"

	"github.com/bnema/nefercap/internal/core"
	"github.com/bnema/nefercap/internal/ports"
)

// btnLeft is the Linux evdev BTN_LEFT code. The picker models the left button.
const btnLeft = 0x110

type endKind uint8

const (
	endNone     endKind = iota
	endAccepted         // this overlay recorded the accepted pick in the session
	endCanceled         // Escape, or a failure
)

// model is the state of one output's selector overlay. All methods run on that
// overlay's layerui owner loop (OnResize, OnInput and the view), so nothing
// here needs its own lock. Keys for another overlay and the decision leave
// through the shared session, never through this struct.
type model struct {
	base   ports.Mode // mode the selector started in
	mode   ports.Mode // current mode: base flipped by the session's Tab toggles
	toggle bool       // Tab switches shot <-> rec (all-in-one only)
	// noIndicator: the compositor cannot exclude a HUD from the video, so the
	// record footer says there is none.
	noIndicator bool
	seen        uint32 // session toggles already applied to mode
	// live: F turned the frozen screen off; seenFreezes is the session F
	// count already applied to it.
	live        bool
	seenFreezes uint32
	wake        chan struct{}
	outputs     []ports.Output
	index       int // the output this overlay covers; every output has its own model

	picker core.Picker
	sized  bool
	w, h   int
	scale  float64 // fractional output scale from OnResize; 0 before the first resize

	// The monitor grid belongs to the overlay, not the picker: Begin resets
	// the picker on a size change but the user's toggle must survive it.
	grid      bool
	gridLines [core.GridLineCount]frect // whole-monitor guides, logical units

	end  endKind
	sess *session // shared first-decision record; the only cross-overlay state

	// backdrop is the frozen screen drawn under everything, nil for a live
	// (transparent) overlay. It is never modified after the overlay starts.
	backdrop image.Image

	workspace       ports.Workspace // zero ID: none
	header          string          // static per surface
	footerText      string
	footerKind      core.PickKind
	footerMode      ports.Mode
	footerWorkspace bool
	footerLive      bool
	label           label

	// Key feedback: a toast and a border pulse, advanced by animate. fx counts
	// triggered effects so input reports them as a visible change.
	toast toast
	pulse pulse
	hud   hudFade
	fx    uint32
	edgeW float64   // border width this frame; edge outside a pulse
	anim  *animator // nil in tests: effects still advance, nothing wakes
}

func newModel(mode ports.Mode, outputs []ports.Output, index int, sess *session, grid bool) *model {
	m := &model{base: mode, mode: mode, footerMode: mode, outputs: outputs, index: index, sess: sess, grid: grid, header: headerText(outputs, index)}
	m.footerText = footerText(mode, core.PickRegion, false, false, false, m.freezeHint())
	return m
}

// otherMode is the mode a Tab switches to.
func otherMode(mode ports.Mode) ports.Mode {
	if mode == ports.Record {
		return ports.Screenshot
	}
	return ports.Record
}

// modeAfter is base after n toggles.
func modeAfter(base ports.Mode, n uint32) ports.Mode {
	if n%2 == 1 {
		return otherMode(base)
	}
	return base
}

// syncMode applies toggles made on any overlay. It never allocates.
func (m *model) syncMode() {
	if n := m.sess.toggles.Load(); n != m.seen {
		m.seen, m.mode = n, modeAfter(m.base, n)
		m.showToast(modeToast(m.mode), modeHold, false)
		m.pulseBorder()
	}
	if n := m.sess.freezes.Load(); n != m.seenFreezes {
		m.seenFreezes, m.live = n, n%2 == 1
		m.showToast(freezeToast(m.live), modeHold, false)
		m.pulseBorder()
	}
}

// frozen reports whether this overlay shows, and its screenshot captures, the
// frozen screen.
func (m *model) frozen() bool { return m.sess.canFreeze && !m.live }

// freezeHint is the F state the footer shows: none without a frozen screen
// or in record mode, which always captures the live screen.
func (m *model) freezeHint() freezeState {
	switch {
	case !m.sess.canFreeze || m.mode == ports.Record:
		return freezeOff
	case m.live:
		return freezeLive
	}
	return freezeOn
}

// resize is the OnResize callback. A logical size change (re)starts the
// picker; a scale-only change keeps the current pick. Either way the grid is
// laid out again on this output's physical pixels.
func (m *model) resize(w, h int, scale float64) {
	if m.sized && w == m.w && h == m.h {
		m.scale = scale
		m.layoutGrid()
		return
	}
	if err := m.picker.Begin(m.outputs[m.index].ID, w, h); err != nil {
		m.fail(fmt.Errorf("resize to %dx%d: %w", w, h, err))
		return
	}
	m.sized, m.w, m.h, m.scale = true, w, h, scale
	m.label.clear()
	m.picker.SetWorkspace(m.workspace.ID, m.workspace.Region)
	m.sess.hold(m.index, false) // Begin dropped any drag
	m.refreshFooter()
	m.layoutGrid()
}

// layoutGrid derives the logical guide rectangles from exact physical lines:
// snapping happens in physical pixels, and only then is each edge divided by
// the scale, so the renderer's edge rounding returns the same whole pixels. An
// unusable scale draws no grid instead of ending the selection.
//
// The lines follow the output mode when it explains the surface, because that
// is the monitor the user sees: a fractional scale rounds the logical size, so
// the surface buffer can be a pixel larger than the mode and the compositor
// crops that pixel. Otherwise (unknown, stale or unrelated mode) they follow
// the surface buffer, core.MonitorGrid.
func (m *model) layoutGrid() {
	m.gridLines = [core.GridLineCount]frect{}
	lines, err := m.physicalGrid()
	if err != nil {
		return
	}
	for i, r := range lines {
		m.gridLines[i] = frect{
			float64(r.Min.X) / m.scale, float64(r.Min.Y) / m.scale,
			float64(r.Dx()) / m.scale, float64(r.Dy()) / m.scale,
		}
	}
}

// physicalGrid is the grid in physical pixels; see layoutGrid.
func (m *model) physicalGrid() (core.GridLines, error) {
	buffer, err := core.MonitorGrid(m.w, m.h, m.scale)
	if err != nil {
		return buffer, err
	}
	bw, _ := core.PhysicalExtent(m.w, m.scale)
	bh, _ := core.PhysicalExtent(m.h, m.scale)
	out := m.outputs[m.index]
	// A rotated output reports its mode unrotated, so try both orientations.
	for _, mode := range [2][2]int{{out.Width, out.Height}, {out.Height, out.Width}} {
		if modeFits(mode[0], m.w, bw, m.scale) && modeFits(mode[1], m.h, bh, m.scale) {
			if lines, err := core.MonitorGridPhysical(mode[0], mode[1]); err == nil {
				return lines, nil
			}
		}
	}
	return buffer, nil
}

// modeFits reports whether a physical mode extent is what the compositor shows
// of a surface axis: the logical size is the mode divided by the scale and
// rounded, and the buffer is the same size or one pixel larger, which the
// compositor crops instead of resampling. Anything else (an unknown or stale
// mode, a rounding gap, a buffer smaller than the mode) is not trusted.
func modeFits(mode, logical, buffer int, scale float64) bool {
	return mode > 0 && int(math.Round(float64(mode)/scale)) == logical && buffer-mode >= 0 && buffer-mode <= 1
}

// setWorkspaces keeps the workspace that is currently displayed on this
// output, and only that one. The picker acts instantly on a click or Enter, so
// offering a hidden workspace would highlight and capture something the user
// cannot see. Workspaces without an ID, on other outputs or not Active are
// never offered; with none, W does nothing.
func (m *model) setWorkspaces(ws []ports.Workspace) {
	m.workspace = ports.Workspace{}
	id := m.outputs[m.index].ID
	for _, w := range ws {
		if w.OutputID == id && w.ID != 0 && w.Active {
			m.workspace = w
			return
		}
	}
}

// fail ends this overlay with a failure that names its output.
func (m *model) fail(err error) {
	if m.end == endNone {
		m.end = endCanceled
		m.sess.fail(fmt.Errorf("output %s: %w", m.outputs[m.index].Name, err))
	}
}

// visible is everything the scene draws that input can change. Comparing two
// snapshots tells the framework whether a redraw is needed; it is a plain value
// and never allocates.
type visible struct {
	rect     ports.Region
	rec      bool
	dragging bool
	kind     core.PickKind
	grid     bool
	live     bool
	status   core.PickStatus
	fx       uint32
}

func (m *model) snapshot() visible {
	r, _ := m.picker.Rect()
	return visible{r, m.mode == ports.Record, m.picker.Dragging(), m.picker.Kind(), m.grid, m.live, m.picker.Status(), m.fx}
}

// sync brings this overlay up to date with the session: Tab and F, then the
// target and the handed-over keys. It never allocates when nothing changed.
func (m *model) sync() {
	m.syncMode()
	m.syncTarget()
	m.refresh()
}

// syncTarget makes the active overlay show the chosen target kind and apply
// the queued keys; every other overlay shows the default and drops its target
// feedback. The keys are applied under the session lock, so the active overlay
// cannot change between a key and its effect.
func (m *model) syncTarget() {
	if !m.sized || m.end != endNone {
		return
	}
	s := m.sess
	s.mu.Lock()
	if s.decided {
		s.mu.Unlock()
		return
	}
	if s.active != m.index {
		s.mu.Unlock()
		m.showKind(core.PickRegion)
		if m.toast.on && m.toast.target {
			m.toast.on, m.pulse.on = false, false
			m.fx++
		}
		return
	}
	m.showKind(s.kind)
	for s.n > 0 && m.end == endNone {
		m.apply(s.popLocked())
	}
	s.mu.Unlock()
	if m.end == endAccepted {
		s.cancel()
	}
}

// showKind switches the picker target without feedback. A workspace falls
// back to the monitor on an output without one.
func (m *model) showKind(kind core.PickKind) {
	switch kind {
	case core.PickRegion:
		m.picker.SelectRegion()
	case core.PickWorkspace:
		if _, _, ok := m.picker.Workspace(); ok {
			m.picker.SelectWorkspace()
			return
		}
		fallthrough
	default:
		m.picker.SelectMonitor()
	}
}

// apply performs one queued key on the active overlay. The session is locked.
func (m *model) apply(k keyPress) {
	switch k.name {
	case "m", "M":
		m.chooseTarget(core.PickMonitor)
	case "w", "W":
		m.chooseTarget(core.PickWorkspace)
	case "r", "R":
		m.chooseTarget(core.PickRegion)
	case "g", "G":
		m.grid = !m.grid
	case "Return", "KP_Enter":
		if m.picker.Confirm() {
			r, _ := m.picker.Result()
			m.decide(r, k)
		}
	default:
		if i, ok := outputKey(k.name, len(m.outputs)); ok && !m.picker.Dragging() {
			m.decide(core.PickResult{OutputID: m.outputs[i].ID, Kind: core.PickMonitor}, k)
		}
	}
}

// chooseTarget applies a target key and shares the resulting kind. The session
// is locked.
func (m *model) chooseTarget(kind core.PickKind) {
	if !m.picker.Dragging() {
		m.selectTarget(kind)
		m.sess.kind = m.picker.Kind()
	}
}

// decide accepts r with the mode and frozen state in force when k was typed.
// The session is locked; syncTarget cancels after unlocking.
func (m *model) decide(r core.PickResult, k keyPress) {
	m.end = endAccepted
	m.sess.acceptLocked(r, modeAfter(m.base, k.toggles), m.sess.canFreeze && k.freezes%2 == 0)
}

// input is the OnInput callback. It reports whether the drawn state changed,
// so pointer motion that moves nothing visible (hover, a clamped edge, axis
// events, other buttons, key releases and repeats) costs no redraw. Accepting
// or canceling reports true: the overlay is closing. It allocates only when the
// dimension label text changes.
func (m *model) input(ev gui.Input) bool {
	if m.end != endNone || !m.sized {
		return false
	}
	// The pointer chooses the active overlay. While another overlay's drag
	// holds it, this one ignores the pointer.
	press := ev.Kind == gui.InputPointerPress
	if (press || ev.Kind == gui.InputPointerMotion) && !m.sess.activate(m.index, press) {
		return false
	}
	before, endBefore := m.snapshot(), m.end
	m.sync()
	if m.end != endNone { // a handed-over key decided first
		return true
	}
	switch ev.Kind {
	case gui.InputPointerMotion:
		m.picker.MouseMove(ev.X, ev.Y)
	case gui.InputPointerPress:
		if ev.Button == btnLeft {
			m.picker.MouseDown(ev.X, ev.Y)
		}
	case gui.InputPointerRelease:
		if ev.Button == btnLeft {
			m.picker.MouseUp(ev.X, ev.Y)
		}
	case gui.InputKey:
		if ev.Pressed && !ev.Repeat && ev.Modifiers&gui.ModCtrl == 0 {
			m.key(keyName(ev.Keysym))
		}
	}
	m.settle()
	m.sess.hold(m.index, m.picker.Dragging())
	return m.end != endBefore || m.snapshot() != before
}

func (m *model) key(name string) {
	switch name {
	case "Escape":
		m.picker.Cancel()
	case "m", "M", "w", "W", "r", "R", "g", "G", "Return", "KP_Enter":
		m.sess.send(m.index, name)
		m.syncTarget()
	case "f", "F":
		if m.freezeHint() != freezeOff {
			m.sess.toggleFreeze()
			m.syncMode()
		}
	case "Tab":
		if m.toggle {
			m.sess.toggle()
			m.syncMode()
		}
	default:
		// A digit picks that whole monitor from any overlay, without reopening.
		if i, ok := outputKey(name, len(m.outputs)); ok && !m.picker.Dragging() &&
			m.sess.pickOutput(name, core.PickResult{OutputID: m.outputs[i].ID, Kind: core.PickMonitor}, m.mode, m.frozen()) {
			m.end = endAccepted
		}
	}
}

// selectTarget switches the picker target and confirms it with a toast and a
// border pulse, even when the target was already selected. W without a
// workspace on this output falls back to the monitor and says so. A drag in
// progress keeps its target and shows nothing.
func (m *model) selectTarget(kind core.PickKind) {
	if m.picker.Dragging() {
		return
	}
	if kind == core.PickWorkspace {
		if _, _, ok := m.picker.Workspace(); !ok {
			m.picker.SelectMonitor()
			m.showToast(toastNoWS, warnHold, true)
			m.toast.target = true
			m.pulseBorder()
			return
		}
	}
	switch kind {
	case core.PickMonitor:
		m.picker.SelectMonitor()
	case core.PickWorkspace:
		m.picker.SelectWorkspace()
	default:
		m.picker.SelectRegion()
	}
	m.showToast(targetToast(kind), targetHold, false)
	m.toast.target = true
	m.pulseBorder()
}

// keyName is the xkb name of the keysyms the selector handles, "" for the
// others. Latin-1 keysyms are their code points. It never allocates.
func keyName(sym uint32) string {
	switch sym {
	case 0xff1b:
		return "Escape"
	case 0xff09:
		return "Tab"
	case 0xff0d:
		return "Return"
	case 0xff8d:
		return "KP_Enter"
	}
	if sym >= '1' && sym <= '9' || sym >= 'A' && sym <= 'Z' || sym >= 'a' && sym <= 'z' {
		return asciiNames[sym-'1' : sym-'1'+1]
	}
	return ""
}

// asciiNames holds every character from '1' to 'z', so a one-character key
// name is a substring of it.
const asciiNames = "123456789:;<=>?@ABCDEFGHIJKLMNOPQRSTUVWXYZ[\\]^_`abcdefghijklmnopqrstuvwxyz"

// outputKey maps "1".."9" to an output index below n.
func outputKey(name string, n int) (int, bool) {
	if len(name) != 1 || name[0] < '1' || name[0] > '9' {
		return 0, false
	}
	i := int(name[0] - '1')
	return i, i < n
}

// refreshFooter rebuilds the footer only when the mode, target kind,
// workspace or frozen state changes.
func (m *model) refreshFooter() {
	kind := m.picker.Kind()
	_, _, workspace := m.picker.Workspace()
	if kind != m.footerKind || workspace != m.footerWorkspace || m.mode != m.footerMode || m.live != m.footerLive {
		m.footerKind, m.footerWorkspace, m.footerMode, m.footerLive = kind, workspace, m.mode, m.live
		m.footerText = footerText(m.mode, kind, workspace, m.toggle, m.noIndicator, m.freezeHint())
	}
}

// settle mirrors the picker's terminal state reached by the pointer or
// Escape, and refreshes the texts.
func (m *model) settle() {
	m.refresh()
	if m.end != endNone {
		return
	}
	switch m.picker.Status() {
	case core.PickAccepted:
		r, _ := m.picker.Result()
		m.end = endAccepted
		m.sess.accept(r, m.mode, m.frozen())
	case core.PickCanceled:
		m.end = endCanceled
		m.sess.abort()
	}
}

// refresh brings the footer and the size label up to date with the picker.
func (m *model) refresh() {
	if !m.sized {
		return
	}
	m.refreshFooter()
	if r, ok := m.picker.Rect(); ok {
		m.label.set(r.Width, r.Height)
	} else if m.picker.Kind() == core.PickMonitor {
		m.label.set(m.w, m.h)
	} else if _, r, ok := m.picker.Workspace(); ok && m.picker.Kind() == core.PickWorkspace {
		m.label.set(r.Width, r.Height)
	} else {
		m.label.clear()
	}
}

// label caches the "W × H" text so it is rebuilt only when the size changes.
type label struct {
	w, h int
	text string
	buf  []byte
}

func (l *label) set(w, h int) {
	if l.text != "" && l.w == w && l.h == h {
		return
	}
	l.w, l.h = w, h
	b := strconv.AppendInt(l.buf[:0], int64(w), 10)
	b = append(b, " × "...)
	b = strconv.AppendInt(b, int64(h), 10)
	l.buf = b
	l.text = string(b)
}

func (l *label) clear() { l.text = "" }

// headerText names the output and, with several outputs, the digit keys that
// pick a whole monitor.
func headerText(outputs []ports.Output, index int) string {
	b := append([]byte(nil), outputs[index].Name...)
	if n := len(outputs); n > 1 {
		b = append(b, " · "...)
		b = strconv.AppendInt(b, int64(index+1), 10)
		b = append(b, '/')
		b = strconv.AppendInt(b, int64(n), 10)
		b = append(b, " · keys 1-"...)
		b = strconv.AppendInt(b, int64(n), 10)
		b = append(b, " pick monitor"...)
	}
	return string(b)
}
