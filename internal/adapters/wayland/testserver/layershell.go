package testserver

import (
	"testing"

	"bnema.dev/go-wayland-bindings/server/wayland"
	"bnema.dev/go-wayland-bindings/server/wlrlayershell"
	"bnema.dev/go-wayland-bindings/server/xdgshell"
	"bnema.dev/purego-libwayland/server"
)

type compositorHandler struct{ s *Server }

func (h compositorHandler) CreateSurface(self *wayland.Compositor, id uint32) {
	res, err := wayland.NewSurface(self.Client(), int32(self.Version()), id, surfaceHandler(h))
	if err != nil {
		return
	}
	h.s.stats.Surfaces++
	res.OnDestroy = func() { h.s.stats.Destroyed = append(h.s.stats.Destroyed, "surface") }
}
func (compositorHandler) CreateRegion(*wayland.Compositor, uint32) {}
func (compositorHandler) Release(*wayland.Compositor)              {}

type surfaceHandler struct{ s *Server }

func (h surfaceHandler) Attach(*wayland.Surface, *wayland.Buffer, int32, int32)  { h.s.stats.Attaches++ }
func (h surfaceHandler) Commit(*wayland.Surface)                                 { h.s.stats.Commits++ }
func (surfaceHandler) Destroy(*wayland.Surface)                                  {}
func (surfaceHandler) Damage(*wayland.Surface, int32, int32, int32, int32)       {}
func (surfaceHandler) Frame(*wayland.Surface, uint32)                            {}
func (surfaceHandler) SetOpaqueRegion(*wayland.Surface, *wayland.Region)         {}
func (surfaceHandler) SetInputRegion(*wayland.Surface, *wayland.Region)          {}
func (surfaceHandler) SetBufferTransform(*wayland.Surface, int32)                {}
func (surfaceHandler) SetBufferScale(*wayland.Surface, int32)                    {}
func (surfaceHandler) DamageBuffer(*wayland.Surface, int32, int32, int32, int32) {}
func (surfaceHandler) Offset(*wayland.Surface, int32, int32)                     {}
func (surfaceHandler) GetRelease(*wayland.Surface, uint32)                       {}

func (s *Server) addLayerShell(t testing.TB, must func(error)) {
	must(wlrlayershell.NewZwlrLayerShellV1Global(s.d, 4, func(c server.Client, v, id uint32) {
		s.stats.LayerShellBinds++
		if _, err := wlrlayershell.NewZwlrLayerShellV1(c, int32(v), id, layerShell{s}); err != nil {
			t.Error(err)
		}
	}))
}

type layerShell struct{ s *Server }

func (h layerShell) GetLayerSurface(self *wlrlayershell.ZwlrLayerShellV1, id uint32, surface *wayland.Surface, out *wayland.Output, _ uint32, namespace string) {
	s := h.s
	res, err := wlrlayershell.NewZwlrLayerSurfaceV1(self.Client(), int32(self.Version()), id, layerSurfaceHandler{})
	if err != nil {
		return
	}
	s.stats.LayerSurfaces++
	if s.cfg.LayerCreated != nil {
		s.cfg.LayerCreated()
	}
	s.stats.LayerNamespace, s.stats.LayerNullOutput = namespace, out == nil
	res.OnDestroy = func() { s.stats.Destroyed = append(s.stats.Destroyed, "layer") }
	if out != nil {
		return
	}
	for _, o := range s.outputs {
		if o.removed || o.spec.Name != s.cfg.FocusedOutput {
			continue
		}
		for _, r := range o.res {
			if r.Client() == surface.Client() {
				surface.SendEnter(r)
			}
		}
	}
}
func (layerShell) Destroy(*wlrlayershell.ZwlrLayerShellV1) {}

type layerSurfaceHandler struct{}

func (layerSurfaceHandler) SetSize(*wlrlayershell.ZwlrLayerSurfaceV1, uint32, uint32)   {}
func (layerSurfaceHandler) SetAnchor(*wlrlayershell.ZwlrLayerSurfaceV1, uint32)         {}
func (layerSurfaceHandler) SetExclusiveZone(*wlrlayershell.ZwlrLayerSurfaceV1, int32)   {}
func (layerSurfaceHandler) GetPopup(*wlrlayershell.ZwlrLayerSurfaceV1, *xdgshell.Popup) {}
func (layerSurfaceHandler) AckConfigure(*wlrlayershell.ZwlrLayerSurfaceV1, uint32)      {}
func (layerSurfaceHandler) Destroy(*wlrlayershell.ZwlrLayerSurfaceV1)                   {}
func (layerSurfaceHandler) SetLayer(*wlrlayershell.ZwlrLayerSurfaceV1, uint32)          {}
func (layerSurfaceHandler) SetExclusiveEdge(*wlrlayershell.ZwlrLayerSurfaceV1, uint32)  {}
func (layerSurfaceHandler) SetMargin(*wlrlayershell.ZwlrLayerSurfaceV1, int32, int32, int32, int32) {
}
func (layerSurfaceHandler) SetKeyboardInteractivity(*wlrlayershell.ZwlrLayerSurfaceV1, uint32) {}
