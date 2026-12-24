package wayland

import (
	"context"
	"fmt"

	core "bnema.dev/go-wayland-bindings/client/wayland"
	"bnema.dev/go-wayland-bindings/client/wlrlayershell"
)

const (
	// Version 1 has everything the probe needs and the fewest events.
	compositorVersion = 1
	layerShellVersion = 1
	probeNamespace    = "nefercap-probe"
)

// focusState holds the optional globals of FocusedOutput, bound on first use.
type focusState struct {
	compositor *core.Compositor
	layerShell *wlrlayershell.LayerShell
}

// FocusedOutput returns the ID (ports.Output.ID) of the output the compositor
// would place a new surface on, or 0 when it does not tell.
//
// It creates a layer surface without an output, which lets the compositor
// choose one, and reads the wl_surface.enter sent before the surface is ever
// committed: nothing is shown. A compositor without wl_compositor or
// wlr-layer-shell, or one that sends enter only once a surface is mapped,
// gives 0.
func (s *Source) FocusedOutput(ctx context.Context) (uint32, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if err := s.begin(ctx); err != nil {
		return 0, err
	}
	id, err := s.focusedOutput()
	if err = s.finish(ctx, err); err != nil {
		return 0, err
	}
	return id, nil
}

func (s *Source) focusedOutput() (id uint32, err error) {
	// Every output must be bound before the compositor can name it.
	if err := s.settle(); err != nil {
		return 0, err
	}
	if ok, err := s.bindFocus(); err != nil || !ok {
		return 0, err
	}
	surface, err := s.focus.compositor.CreateSurface()
	if err != nil {
		return 0, s.probeFailed("create surface", err)
	}
	defer func() {
		if derr := surface.Destroy(); derr != nil && err == nil {
			id, err = 0, s.probeFailed("destroy surface", derr)
		}
	}()
	var entered uint32 // wl_output proxy ID
	surface.OnEnter(func(output uint32) { entered = output })
	layer, err := s.focus.layerShell.GetLayerSurface(surface, nil, wlrlayershell.LAYER_BACKGROUND, probeNamespace)
	if err != nil {
		return 0, s.probeFailed("get layer surface", err)
	}
	// Deferred last, so it runs first: the role goes before its surface.
	defer func() {
		if derr := layer.Destroy(); derr != nil && err == nil {
			id, err = 0, s.probeFailed("destroy layer surface", derr)
		}
	}()
	if err := s.roundtrip(); err != nil {
		return 0, err
	}
	if o := s.byProxy[entered]; o != nil {
		return o.id, nil
	}
	return 0, nil
}

// bindFocus binds the probe's globals once and reports whether the compositor
// has both.
func (s *Source) bindFocus() (bool, error) {
	if s.focus.compositor == nil {
		c := core.NewCompositor(s.wl)
		ok, err := s.bindOptional(core.CompositorInterface, compositorVersion, c)
		if err != nil {
			s.terminate()
			return false, err
		}
		if !ok {
			return false, nil
		}
		s.focus.compositor = c
	}
	if s.focus.layerShell == nil {
		l := wlrlayershell.NewLayerShell(s.wl)
		ok, err := s.bindOptional(wlrlayershell.LayerShellInterface, layerShellVersion, l)
		if err != nil {
			s.terminate()
			return false, err
		}
		if !ok {
			return false, nil
		}
		s.focus.layerShell = l
	}
	return true, nil
}

// probeFailed ends the Source after a request could not be sent: the
// connection is unusable, or the probe's objects could not be released. A
// Source that is already terminal reports the failure that ended it.
func (s *Source) probeFailed(what string, err error) error {
	s.terminate()
	return fmt.Errorf("wayland: focus probe: %s: %w", what, err)
}
