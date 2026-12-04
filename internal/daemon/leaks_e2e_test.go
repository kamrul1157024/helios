package daemon

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	claude "github.com/kamrul1157024/helios/internal/provider/claude"
	"github.com/kamrul1157024/helios/internal/terminal"
)

// leakEnv is a real daemon built from this checkout, run under a scratch HOME
// with a fake claude on PATH. Nothing it does can reach the user's own
// ~/.helios, its ports, or its hosts.
type leakEnv struct {
	t        *testing.T
	home     string
	bin      string
	internal string
	public   string
	pubPort  int
	intPort  int
	daemon   *exec.Cmd
	kid      string
	priv     ed25519.PrivateKey
}

// hostPIDs are the processes behind one terminal: the ptyhost and its child.
type hostPIDs struct{ host, child int }

// TestE2ESessionsLeaveNoProcesses drives the real daemon through every way a
// session ends and checks the processes, not the bookkeeping: an ended
// session's ptyhost, agent and shells are gone, the daemon holds no zombies,
// and an idle session is untouched throughout — including across a restart,
// which is where a terminated session that kept its agent is finally settled.
// A host that /clear handed to a new session is that session's, and survives.
func TestE2ESessionsLeaveNoProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary and runs a daemon")
	}
	e := newLeakEnv(t)
	e.startDaemon()
	e.pair()

	idle, ended, deleted := e.newSession(), e.newSession(), e.newSession()
	cleared, restarted, kept := e.newSession(), e.newSession(), e.newSession()
	e.patchStatus(idle, "idle")
	idleShell, endedShell, deletedShell := e.openShell(idle), e.openShell(ended), e.openShell(deleted)
	keptShell := e.openShell(kept)

	e.post(e.internal+"/internal/sessions/"+ended.id+"/terminate", nil, http.StatusOK)
	e.request(http.MethodDelete, "/api/sessions/"+deleted.id, http.StatusOK)
	// The agent's exit hook files these as terminated while the fake agent
	// runs on: an agent that reports its end and does not exit.
	e.sessionEnd(cleared.id, "")
	e.sessionEnd(restarted.id, "")
	e.post(e.internal+"/internal/sessions/"+cleared.id+"/terminate", nil, http.StatusConflict)
	// /clear: the old session ends and a new one reports in from its host.
	next := kept.id + "-next"
	e.sessionEnd(kept.id, "clear")
	e.sessionStart(next, kept.id)
	e.post(e.internal+"/internal/sessions/"+kept.id+"/terminate", nil, http.StatusConflict)

	for _, gone := range []hostPIDs{ended.pids, deleted.pids, cleared.pids, endedShell, deletedShell} {
		e.waitGone(gone)
	}
	e.assertAlive(idle.pids, idleShell, restarted.pids, kept.pids, keptShell)
	e.assertNoZombies()

	e.restartDaemon()
	e.waitGone(restarted.pids)
	// Give reconciling time to act on anything it wrongly took for a leftover.
	time.Sleep(2 * time.Second)
	e.assertAlive(idle.pids, idleShell, kept.pids, keptShell)
	e.assertTerminal(next)
	e.assertNoZombies()
}

type liveSession struct {
	id   string
	pids hostPIDs
}

func newLeakEnv(t *testing.T) *leakEnv {
	t.Helper()
	// Rooted at /tmp: the socket path under it must fit in sun_path.
	home, err := os.MkdirTemp("/tmp", "hleak")
	if err != nil {
		t.Fatalf("temp home: %v", err)
	}
	e := &leakEnv{t: t, home: home, intPort: freePort(t), pubPort: freePort(t)}
	e.internal = fmt.Sprintf("http://127.0.0.1:%d", e.intPort)
	e.public = fmt.Sprintf("http://127.0.0.1:%d", e.pubPort)
	t.Cleanup(e.cleanup)

	e.bin = filepath.Join(home, "bin", "helios")
	build := exec.Command("go", "build", "-o", e.bin, "./cmd/helios")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build helios: %v\n%s", err, out)
	}
	fake := "#!/bin/sh\nexec sleep 3600\n"
	if err := os.WriteFile(filepath.Join(home, "bin", "claude"), []byte(fake), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	return e
}

func (e *leakEnv) heliosDir() string { return filepath.Join(e.home, ".helios") }

func (e *leakEnv) startDaemon() {
	e.t.Helper()
	cmd := exec.Command(e.bin, "daemon", "start",
		"--internal-port", strconv.Itoa(e.intPort), "--public-port", strconv.Itoa(e.pubPort))
	cmd.Env = append(os.Environ(),
		"HOME="+e.home,
		"PATH="+filepath.Join(e.home, "bin")+":"+os.Getenv("PATH"),
		"SHELL=/bin/sh")
	cmd.Dir = e.home
	if err := cmd.Start(); err != nil {
		e.t.Fatalf("start daemon: %v", err)
	}
	e.daemon = cmd
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := http.Get(e.internal + "/internal/health"); err == nil {
			resp.Body.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	e.t.Fatal("daemon never answered its health check")
}

func (e *leakEnv) stopDaemon() {
	if e.daemon == nil {
		return
	}
	if err := e.daemon.Process.Signal(syscall.SIGTERM); err != nil {
		e.t.Logf("signal daemon: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- e.daemon.Wait() }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		if err := e.daemon.Process.Kill(); err != nil {
			e.t.Logf("kill daemon: %v", err)
		}
		<-done
	}
	e.daemon = nil
}

func (e *leakEnv) restartDaemon() {
	e.t.Helper()
	e.stopDaemon()
	e.startDaemon()
}

// cleanup stops the daemon and anything left under the scratch HOME. Every pid
// comes from a sidecar under that HOME and is checked against its command
// line, so nothing outside the test can be touched.
func (e *leakEnv) cleanup() {
	e.stopDaemon()
	cars, err := terminal.ListSidecars(e.heliosDir())
	if err != nil {
		e.t.Logf("list sidecars: %v", err)
	}
	for _, s := range cars {
		if terminal.IsHostProcess(s.PID, s.SessionID) {
			if err := syscall.Kill(s.PID, syscall.SIGKILL); err != nil {
				e.t.Logf("kill leftover host %d: %v", s.PID, err)
			}
		}
	}
	if err := os.RemoveAll(e.home); err != nil {
		e.t.Logf("remove scratch home: %v", err)
	}
}

// newSession starts a session through the API and returns it once its host's
// sidecar names both processes.
func (e *leakEnv) newSession() liveSession {
	e.t.Helper()
	var out struct {
		SessionID string `json:"session_id"`
	}
	e.post(e.internal+"/internal/sessions", map[string]any{"cwd": e.home, "prompt": "hi"}, http.StatusOK, &out)
	return liveSession{id: out.SessionID, pids: e.pidsOf(out.SessionID)}
}

func (e *leakEnv) openShell(s liveSession) hostPIDs {
	e.t.Helper()
	var out terminal.Terminal
	e.authed(http.MethodPost, "/api/sessions/"+s.id+"/terminals", http.StatusOK, &out)
	return e.pidsOf(out.ID)
}

func (e *leakEnv) pidsOf(id string) hostPIDs {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s, err := terminal.ReadSidecar(terminal.SidecarPath(e.heliosDir(), id))
		if err == nil && s.PID > 0 && s.ChildPID > 0 {
			return hostPIDs{host: s.PID, child: s.ChildPID}
		}
		time.Sleep(50 * time.Millisecond)
	}
	e.t.Fatalf("no sidecar for %s", id)
	return hostPIDs{}
}

func (e *leakEnv) patchStatus(s liveSession, status string) {
	e.t.Helper()
	e.send(http.MethodPatch, e.internal+"/internal/sessions/"+s.id, map[string]any{"status": status}, "", http.StatusOK, nil)
}

func (e *leakEnv) sessionEnd(id, reason string) {
	e.t.Helper()
	body := map[string]any{"session_id": id, "cwd": e.home, "reason": reason}
	e.post(e.internal+"/hooks/claude/session/end", body, http.StatusOK)
}

// sessionStart reports a session in from the host named host, with the header
// the installed hook sends.
func (e *leakEnv) sessionStart(id, host string) {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.internal+"/hooks/claude/session/start",
		strings.NewReader(fmt.Sprintf(`{"session_id":%q,"cwd":%q,"source":"clear"}`, id, e.home)))
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(claude.TerminalHeader, host)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("session start: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("session start = %d", resp.StatusCode)
	}
}

// assertTerminal fails unless the daemon reports a terminal for a session.
func (e *leakEnv) assertTerminal(id string) {
	e.t.Helper()
	var out struct {
		Sessions []struct {
			SessionID string  `json:"session_id"`
			Terminal  *string `json:"terminal"`
		} `json:"sessions"`
	}
	e.send(http.MethodGet, e.internal+"/internal/sessions", nil, "", http.StatusOK, &out)
	for _, s := range out.Sessions {
		if s.SessionID == id {
			if s.Terminal == nil || *s.Terminal == "" {
				e.t.Errorf("session %s has no terminal after the restart", id)
			}
			return
		}
	}
	e.t.Errorf("session %s not listed", id)
}

// exists reports whether pid still has a process entry. A zombie still has
// one, so a pid that answers here has either not exited or not been reaped.
func exists(pid int) bool {
	return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

func (e *leakEnv) waitGone(p hostPIDs) {
	e.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if !exists(p.host) && !exists(p.child) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	e.t.Errorf("host %d (alive=%v) or child %d (alive=%v) outlived its session",
		p.host, exists(p.host), p.child, exists(p.child))
}

func (e *leakEnv) assertAlive(all ...hostPIDs) {
	e.t.Helper()
	for _, p := range all {
		if !exists(p.host) || !exists(p.child) {
			e.t.Errorf("host %d or child %d of a live session was stopped", p.host, p.child)
		}
	}
}

// assertNoZombies fails if any child of the daemon has exited unreaped.
func (e *leakEnv) assertNoZombies() {
	e.t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "ppid=,stat=,pid=").Output()
	if err != nil {
		e.t.Fatalf("ps: %v", err)
	}
	parent := strconv.Itoa(e.daemon.Process.Pid)
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] == parent && strings.HasPrefix(f[1], "Z") {
			e.t.Errorf("zombie child %s under the daemon", f[2])
		}
	}
}

// pair registers a device the way the apps do, so the public API can be called.
func (e *leakEnv) pair() {
	e.t.Helper()
	var created struct {
		Token string `json:"token"`
	}
	e.post(e.internal+"/internal/device/create", map[string]any{}, http.StatusOK, &created)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		e.t.Fatalf("generate key: %v", err)
	}
	e.kid, e.priv = fmt.Sprintf("e2e-leaks-%d", time.Now().UnixNano()), priv
	e.post(e.public+"/api/auth/pair", map[string]any{
		"token": created.Token, "kid": e.kid, "public_key": b64(pub),
	}, http.StatusOK)
	e.post(e.internal+"/internal/device/activate", map[string]any{"kid": e.kid}, http.StatusOK)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// token signs a short-lived JWT as the paired device.
func (e *leakEnv) token() string {
	header, err := json.Marshal(map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": e.kid})
	if err != nil {
		e.t.Fatalf("marshal header: %v", err)
	}
	now := time.Now().Unix()
	payload, err := json.Marshal(map[string]any{"iat": now, "exp": now + 3600, "sub": "helios-client"})
	if err != nil {
		e.t.Fatalf("marshal payload: %v", err)
	}
	input := b64(header) + "." + b64(payload)
	return input + "." + b64(ed25519.Sign(e.priv, []byte(input)))
}

func (e *leakEnv) post(url string, body any, want int, out ...any) {
	e.t.Helper()
	var dst any
	if len(out) > 0 {
		dst = out[0]
	}
	e.send(http.MethodPost, url, body, "", want, dst)
}

func (e *leakEnv) request(method, path string, want int) {
	e.t.Helper()
	e.authed(method, path, want, nil)
}

func (e *leakEnv) authed(method, path string, want int, out any) {
	e.t.Helper()
	e.send(method, e.public+path, nil, e.token(), want, out)
}

func (e *leakEnv) send(method, url string, body any, token string, want int, out any) {
	e.t.Helper()
	var rdr io.Reader = http.NoBody
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read %s %s: %v", method, url, err)
	}
	if resp.StatusCode != want {
		e.t.Fatalf("%s %s = %d, want %d: %s", method, url, resp.StatusCode, want, data)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			e.t.Fatalf("decode %s %s: %v: %s", method, url, err, data)
		}
	}
}
