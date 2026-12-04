package terminal

import (
	"os"
	"testing"
)

// After /clear the new session reports in from the old session's host, which
// the old session's exit hook has just forgotten. The alias must bring the
// host back and route the new id to it.
func TestAliasRoutesToAForgottenHost(t *testing.T) {
	e := newRegistryEnv(t)
	e.add("old", 0)
	e.reg.Forget("old")

	if err := e.reg.Alias("new", "old"); err != nil {
		t.Fatalf("alias: %v", err)
	}
	sock, ok := e.reg.Socket("new")
	if !ok || sock != SocketPath(e.dir, "old") {
		t.Errorf("Socket(new) = %q, %v; want the old host's socket", sock, ok)
	}
	if !e.reg.IsWarm("new") {
		t.Error("IsWarm(new) = false for a session in a live host")
	}
	if e.reg.HostOf("new") != "old" {
		t.Errorf("HostOf(new) = %q, want old", e.reg.HostOf("new"))
	}
}

// Ending the new session ends the host it runs in, even though the host is
// named for another session.
func TestEvictThroughAliasStopsTheHost(t *testing.T) {
	e := newRegistryEnv(t)
	e.add("old", 0)
	victim := startFakeHost(t, "old")
	if err := WriteSidecar(e.dir, Sidecar{SessionID: "old", PID: victim.Process.Pid}); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	if err := e.reg.Alias("new", "old"); err != nil {
		t.Fatalf("alias: %v", err)
	}

	if err := e.reg.Evict("new"); err != nil {
		t.Fatalf("evict: %v", err)
	}
	waitExit(t, victim, "the host outlived the eviction of the session running in it")
	if _, err := os.Stat(SidecarPath(e.dir, "old")); !os.IsNotExist(err) {
		t.Error("host files left behind")
	}
	if _, ok := e.reg.Socket("new"); ok {
		t.Error("alias survived its host")
	}
}

func TestAliasRefusesADeadHost(t *testing.T) {
	e := newRegistryEnv(t)
	if err := e.reg.Alias("new", "nobody"); err == nil {
		t.Error("aliased a session to a host that is not running")
	}
}
