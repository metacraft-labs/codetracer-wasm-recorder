package wasmsnapshot_test

import (
	"context"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/internal/platform"
	"github.com/tetratelabs/wazero/internal/testing/require"
	"github.com/tetratelabs/wazero/internal/wasmsnapshot"
)

// TestRestoreRefusesAnEngineThatOwnsItsGlobals: a snapshot restores globals
// by writing `GlobalInstance.Val`, which the interpreter reads but the
// optimizing compiler does not — it keeps its own copy. Restoring into a
// compiler-backed instance would therefore "succeed" while leaving every
// global at its fresh-instantiation value, and the replay resumed from it
// would describe an execution that never happened. It is refused instead.
//
// The snapshot is captured from an interpreter instance, where capture is
// legal, and handed to a compiler instance of the same module.
func TestRestoreRefusesAnEngineThatOwnsItsGlobals(t *testing.T) {
	if !platform.CompilerSupported() {
		t.Skip("the optimizing compiler is not supported on this platform")
	}
	ctx := context.Background()
	interp := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter())
	defer func() { _ = interp.Close(ctx) }()
	compiled := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigCompiler())
	defer func() { _ = compiled.Close(ctx) }()

	live := instantiate(t, ctx, interp, "live")
	callOne(t, ctx, live, "bump", 0xaaaa)
	snap, err := wasmsnapshot.Capture(live, 1)
	require.NoError(t, err)

	target := instantiate(t, ctx, compiled, "target")
	err = snap.Restore(target)
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "owns its globals"),
		"refused for the wrong reason: %v", err)

	// Capture refuses the same engine, for the same reason: what it would
	// read from `GlobalInstance.Val` is not the engine's live value.
	_, err = wasmsnapshot.Capture(target, 0)
	require.Error(t, err)
	require.True(t, strings.Contains(err.Error(), "owns its globals"),
		"capture refused for the wrong reason: %v", err)
}
