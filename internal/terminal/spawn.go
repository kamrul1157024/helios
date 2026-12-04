package terminal

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"syscall"
)

// SpawnHost starts a detached `helios ptyhost` for a session.
//
// Setsid makes the host its own session leader, so it outlives whatever
// spawned it. That is the whole point of a separate process: restarting the
// daemon must not SIGHUP live agent sessions, which is a failure mode tmux
// avoided only by being a separate server.
//
// The host is waited on, not released. Setsid already detaches it; a released
// child that exits while its parent lives is a zombie for the parent's whole
// lifetime, and a daemon that runs for weeks collected hundreds of them.
//
// Empty argv resumes the session's agent; otherwise argv is executed as given.
// The host runs it directly rather than through a shell, so the caller's
// environment is what the agent gets and nothing re-reads the user's rc file.
func SpawnHost(heliosDir, sessionID, cwd string, argv []string, env map[string]string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve helios binary: %w", err)
	}

	logDir := filepath.Join(heliosDir, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}
	logFile, err := os.OpenFile(filepath.Join(logDir, "ptyhost.log"),
		os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		logFile = nil
	}
	defer func() {
		if logFile != nil {
			logFile.Close()
		}
	}()

	cmd := exec.Command(exe, hostArgs(sessionID, cwd, argv, env)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin = nil
	if logFile != nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	if cwd != "" {
		// Checked up front because exec blames the binary for a missing Dir:
		// a deleted working directory surfaces as "fork/exec
		// /usr/local/bin/helios: no such file or directory", which sends
		// whoever reads it hunting for a broken install.
		if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
			return fmt.Errorf("working directory does not exist: %s", cwd)
		}
		cmd.Dir = cwd
	}
	return startReaped(cmd)
}

// startReaped starts cmd and waits for it in the background, so the kernel can
// release its process entry the moment it exits. If this process exits first,
// the child is reparented and nothing is lost.
func startReaped(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start ptyhost: %w", err)
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			log.Printf("terminal: ptyhost %d exited: %v", cmd.Process.Pid, err)
		}
	}()
	return nil
}

// hostArgs renders the ptyhost command line for a session. Each element of
// argv gets its own flag, so no part of the command is ever parsed as text.
func hostArgs(sessionID, cwd string, argv []string, env map[string]string) []string {
	args := []string{"ptyhost", sessionID}
	if cwd != "" {
		args = append(args, "--cwd", cwd)
	}
	if len(argv) > 0 {
		args = append(args, "--cmd", argv[0])
		for _, a := range argv[1:] {
			args = append(args, "--arg", a)
		}
	}
	// Sorted so the command line is stable, which keeps a test that compares
	// it from depending on map order.
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--env", k+"="+env[k])
	}
	return args
}
