package wayland

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bnema/nefercap/internal/adapters/wayland/testserver"
	"github.com/bnema/nefercap/internal/ports"
)

var focusOutputs = []testserver.OutputSpec{
	{Name: "A-1", Width: 8, Height: 4, Scale: 1},
	{Name: "B-2", Width: 16, Height: 8, Scale: 2},
}

// requireUsable checks that the Source still lists and captures.
func requireUsable(t *testing.T, s *Source) {
	t.Helper()
	outs, err := s.Outputs(context.Background())
	require.NoError(t, err)
	require.Len(t, outs, 2)
	_, err = s.Workspaces(context.Background())
	require.NoError(t, err)
	f, err := s.Capture(context.Background(), ports.Target{OutputID: outs[1].ID})
	require.NoError(t, err)
	require.Equal(t, [2]int{16, 8}, [2]int{f.Width, f.Height})
}

func TestFocusedOutput(t *testing.T) {
	s, srv := newSource(t, testserver.Config{Outputs: focusOutputs, LayerShell: true, FocusedOutput: "B-2"})
	outs, err := s.Outputs(context.Background())
	require.NoError(t, err)

	for range 2 {
		id, err := s.FocusedOutput(context.Background())
		require.NoError(t, err)
		require.Equal(t, outs[1].ID, id)
	}

	requireUsable(t, s) // its round trips also flush the destructors
	st := srv.Stats()
	require.Equal(t, 1, st.CompositorBinds, "the globals are reused")
	require.Equal(t, 1, st.LayerShellBinds)
	require.Equal(t, 2, st.Surfaces)
	require.Equal(t, 2, st.LayerSurfaces)
	require.Equal(t, []string{"layer", "surface", "layer", "surface"}, st.Destroyed)
	require.Zero(t, st.Commits, "nothing may be shown")
	require.Zero(t, st.Attaches)
	require.True(t, st.LayerNullOutput)
	require.Equal(t, "nefercap-probe", st.LayerNamespace)
}

func TestFocusedOutputUnknown(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg    testserver.Config
		probes int
	}{
		"no layer shell": {cfg: testserver.Config{FocusedOutput: "B-2"}},
		"no compositor":  {cfg: testserver.Config{NoCompositor: true, LayerShell: true, FocusedOutput: "B-2"}},
		"no enter":       {cfg: testserver.Config{LayerShell: true}, probes: 2},
	} {
		t.Run(name, func(t *testing.T) {
			tc.cfg.Outputs = focusOutputs
			s, srv := newSource(t, tc.cfg)
			for range 2 {
				id, err := s.FocusedOutput(context.Background())
				require.NoError(t, err)
				require.Zero(t, id)
			}
			requireUsable(t, s)
			st := srv.Stats()
			require.Equal(t, tc.probes, st.LayerSurfaces)
			require.Len(t, st.Destroyed, 2*tc.probes)
			require.Zero(t, st.Commits)
		})
	}
}

func TestFocusedOutputCancelledContext(t *testing.T) {
	s, srv := newSource(t, testserver.Config{LayerShell: true})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	id, err := s.FocusedOutput(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, id)
	require.Zero(t, srv.Stats().Surfaces)
	_, err = s.FocusedOutput(context.Background())
	require.ErrorIs(t, err, ports.ErrClosed)
}

// The compositor's answer to the probe comes after the cancellation.
func TestFocusedOutputCancelledDuringTheProbe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, srv := newSource(t, testserver.Config{LayerShell: true, LayerCreated: cancel})
	_, err := s.FocusedOutput(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, srv.Stats().LayerSurfaces)
	_, err = s.FocusedOutput(context.Background())
	require.ErrorIs(t, err, ports.ErrClosed)
}
