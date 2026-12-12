package copilot

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guigui42/paperlens/internal/search"
	sdk "github.com/microsoft/copilot-sdk/go/v2"
	"github.com/microsoft/copilot-sdk/go/v2/rpc"
)

// runtimeServer is an official `copilot-runtime --server` on loopback with a
// random connection token and no GitHub credential.
type runtimeServer struct {
	t           *testing.T
	bin, home   string
	token       string
	port        int
	cmd         *exec.Cmd
	exited      chan struct{}
	stopProcess sync.Once
}

// remoteRuntimeTest skips unless PAPERLENS_TEST_RUNTIME_SERVER names the
// copilot-runtime binary from the pinned runtime package.
func remoteRuntimeTest(t *testing.T) *runtimeServer {
	t.Helper()
	bin := os.Getenv("PAPERLENS_TEST_RUNTIME_SERVER")
	if bin == "" {
		t.Skip("set PAPERLENS_TEST_RUNTIME_SERVER to a copilot-runtime binary to test remote mode")
	}
	shortenRemoteBounds(t)
	b := make([]byte, 16)
	rand.Read(b)
	s := &runtimeServer{t: t, bin: bin, home: t.TempDir(), token: hex.EncodeToString(b), port: freePort(t)}
	s.start()
	t.Cleanup(s.kill)
	return s
}

func shortenRemoteBounds(t *testing.T) {
	every, backoffMin, backoffMax, retry := livenessEvery, recoverBackoffMin, recoverBackoffMax, reconcileRetry
	livenessEvery, recoverBackoffMin, recoverBackoffMax, reconcileRetry = 100*time.Millisecond, 50*time.Millisecond, 200*time.Millisecond, time.Second
	t.Cleanup(func() {
		livenessEvery, recoverBackoffMin, recoverBackoffMax, reconcileRetry = every, backoffMin, backoffMax, retry
	})
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func (s *runtimeServer) start() {
	s.t.Helper()
	// The production flags, without a GitHub credential in the environment.
	s.cmd = exec.Command(s.bin, "--server", "--host", "127.0.0.1", "--port", strconv.Itoa(s.port), "--session-idle-timeout", "300", "--log-level", "error",
		"--no-auto-update", "--no-auto-login", "--auth-token-env", "COPILOT_GITHUB_TOKEN")
	s.cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + s.home, "COPILOT_HOME=" + s.home, "COPILOT_CONNECTION_TOKEN=" + s.token,
		"COPILOT_TELEMETRY_DISABLED=true", "COPILOT_GITHUB_TELEMETRY_DISABLED=true", "COPILOT_RUNTIME_PROCESS_FILE_LOGGING=0"}
	if err := s.cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	s.exited, s.stopProcess = make(chan struct{}), sync.Once{}
	go func(cmd *exec.Cmd, exited chan struct{}) { cmd.Wait(); close(exited) }(s.cmd, s.exited)
	deadline := time.Now().Add(30 * time.Second)
	for {
		if c, err := net.DialTimeout("tcp", s.addr(), time.Second); err == nil {
			c.Close()
			return
		}
		select {
		case <-s.exited:
			s.t.Fatal("copilot-runtime exited at startup")
		default:
		}
		if time.Now().After(deadline) {
			s.t.Fatal("copilot-runtime did not listen")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// kill ends the server abruptly, as a crash or container kill would.
func (s *runtimeServer) kill() {
	s.stopProcess.Do(func() {
		s.cmd.Process.Kill()
		<-s.exited
	})
}

func (s *runtimeServer) addr() string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(s.port)) }

func (s *runtimeServer) remote() Remote {
	return Remote{Host: "127.0.0.1", Port: s.port, Token: s.token}
}

// client is an independent connection, as another process would have.
func (s *runtimeServer) client(t *testing.T) *sdk.Client {
	t.Helper()
	r := s.remote()
	c := sdk.NewClient(&sdk.ClientOptions{Runtime: sdk.TCPConnection{Host: r.Host, Port: r.Port, ConnectionToken: r.Token}, Mode: sdk.ModeEmpty})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.ForceStop)
	return c
}

// absent asserts, read-only, that the server reports the session gone and no
// Paperlens session left. The server can take over a second to list a new
// session, so it checks again after that lag; a session present at either
// check fails.
func (s *runtimeServer) absent(t *testing.T, id string) {
	t.Helper()
	c := s.client(t)
	for i := 0; i < 2; i++ {
		if i > 0 {
			time.Sleep(1500 * time.Millisecond)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		m, err := c.GetSessionMetadata(ctx, id)
		if err != nil || m != nil {
			cancel()
			t.Fatal("session metadata still on the shared runtime", id, m, err)
		}
		sessions, err := c.ListSessions(ctx, nil)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range sessions {
			if m.SessionID == id || searchSessionID.MatchString(m.SessionID) || checkSessionID.MatchString(m.SessionID) {
				t.Fatal("Paperlens session remains on the shared runtime", m.SessionID)
			}
		}
	}
}

func (s *runtimeServer) listed(t *testing.T, id string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sessions, err := s.client(t).ListSessions(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(sessions, func(m sdk.SessionMetadata) bool { return m.SessionID == id })
}

// remoteSearchAgent is a remote-mode agent with a pre-seeded model cache, so
// no GitHub credential or model listing is needed.
func remoteSearchAgent(t *testing.T, r Remote) *Agent {
	t.Helper()
	a := &Agent{Remote: &r, Model: "gpt-5.4"}
	if err := a.Prepare(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	a.storeModel(modelEntry{}, time.Now())
	return a
}

func waitUntil(t *testing.T, what string, timeout time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// rankOnce runs one search through Begin and Rank. Without a credential the
// session is created, verified and sent its prompt (so the server persists
// it), then inference fails; the session must still be deleted.
func rankOnce(t *testing.T, a *Agent) (id string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// A failed inference clears the model cache; re-seed it for each search.
	a.storeModel(modelEntry{}, time.Now())
	r, err := a.Begin(ctx)
	if err != nil {
		return "", err
	}
	id = r.(*run).id
	_, err = r.Rank(ctx, "synthetic query", emptyTools{})
	return id, errors.Join(err, r.Close())
}

func TestRemoteRuntimeLifecycle(t *testing.T) {
	s := remoteRuntimeTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	version, err := SmokeRemote(ctx, s.remote())
	if err != nil || version == "" {
		t.Fatal("remote runtime-check failed", err)
	}
	wrong := s.remote()
	wrong.Token = "wrong-" + wrong.Token
	if _, err = SmokeRemote(ctx, wrong); err == nil {
		t.Fatal("a wrong connection token was accepted")
	}
	a := remoteSearchAgent(t, s.remote())
	if err = a.Warm(ctx); err != nil || a.AIState() != "enabled (remote runtime)" {
		t.Fatal(a.AIState(), err)
	}
	for i := 0; i < 2; i++ {
		id, err := rankOnce(t, a)
		if !errors.Is(err, search.ErrAIInference) {
			t.Fatal("restricted remote session did not reach inference", err)
		}
		if a.unhealthy.Load() || len(a.trackedIDs()) != 0 {
			t.Fatal("verified remote teardown disabled AI", a.AIState())
		}
		s.absent(t, id)
		if _, err = a.shared.Ping(ctx, "synthetic lifecycle check"); err != nil {
			t.Fatal("shared runtime stopped answering after a search", err)
		}
	}
}

// TestRemoteHelperClient is the client process killed by
// TestRemoteRuntimeOrphanFromKilledClient. It prints its session ID once the
// prompt is sent, then waits to be killed.
func TestRemoteHelperClient(t *testing.T) {
	if os.Getenv("PAPERLENS_REMOTE_HELPER") == "" {
		t.Skip("helper process")
	}
	port, _ := strconv.Atoi(os.Getenv("PAPERLENS_REMOTE_HELPER_PORT"))
	c := sdk.NewClient(&sdk.ClientOptions{Runtime: sdk.TCPConnection{Host: "127.0.0.1", Port: port, ConnectionToken: os.Getenv("PAPERLENS_REMOTE_HELPER_TOKEN")}, Mode: sdk.ModeEmpty})
	ctx := context.Background()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	config := sessionConfig(ctx, "", "gpt-5.4", emptyTools{})
	config.SessionID = sessionID()
	config.Name = config.SessionID
	session, err := c.CreateSession(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	persistOrphan(ctx, t, session, config.SessionID)
	if _, err = session.Send(ctx, sdk.MessageOptions{Prompt: "synthetic prompt"}); err != nil {
		t.Fatal(err)
	}
	fmt.Println("SESSION", config.SessionID)
	select {}
}

// persistOrphan names a synthetic orphan so the server persists and lists it.
// Runtime 1.0.125 rejects a credential-free send before recording the prompt
// and ignores the create-time name, so neither persists the session by itself.
func persistOrphan(ctx context.Context, t *testing.T, session *sdk.Session, name string) {
	t.Helper()
	if _, err := session.RPC.Name.Set(ctx, &rpc.NameSetRequest{Name: name}); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteRuntimeOrphanFromKilledClient(t *testing.T) {
	s := remoteRuntimeTest(t)
	helper := exec.Command(os.Args[0], "-test.run=^TestRemoteHelperClient$", "-test.v")
	helper.Env = append(os.Environ(), "PAPERLENS_REMOTE_HELPER=1", "PAPERLENS_REMOTE_HELPER_PORT="+strconv.Itoa(s.port), "PAPERLENS_REMOTE_HELPER_TOKEN="+s.token)
	out, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = helper.Start(); err != nil {
		t.Fatal(err)
	}
	defer helper.Process.Kill()
	ids := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(out)
		for scanner.Scan() {
			if id, ok := strings.CutPrefix(scanner.Text(), "SESSION "); ok {
				ids <- id
			}
		}
		io.Copy(io.Discard, out)
	}()
	var id string
	select {
	case id = <-ids:
	case <-time.After(30 * time.Second):
		t.Fatal("helper client did not create a session")
	}
	waitUntil(t, "the orphan's prompt to persist", 10*time.Second, func() bool { return s.listed(t, id) })
	helper.Process.Kill()
	helper.Wait()
	if !s.listed(t, id) {
		t.Fatal("the killed client's session disappeared by itself; the test proves nothing")
	}
	// A restarted Paperlens reconciles before enabling AI.
	a := remoteSearchAgent(t, s.remote())
	if err = a.Warm(context.Background()); err != nil || a.unhealthy.Load() {
		t.Fatal(a.AIState(), err)
	}
	s.absent(t, id)
}

// dropProxy forwards to the server and, once armed, drops the connection
// carrying the next session.create after forwarding it, so the server may
// create the session while the client never sees the reply.
type dropProxy struct {
	l       net.Listener
	target  string
	armed   atomic.Bool
	dropped atomic.Bool
}

func newDropProxy(t *testing.T, target string) *dropProxy {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &dropProxy{l: l, target: target}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	return p
}

func (p *dropProxy) port() int { return p.l.Addr().(*net.TCPAddr).Port }

func (p *dropProxy) serve(client net.Conn) {
	upstream, err := net.Dial("tcp", p.target)
	if err != nil {
		client.Close()
		return
	}
	var silenced atomic.Bool
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := upstream.Read(buf)
			if n > 0 && !silenced.Load() {
				client.Write(buf[:n])
			}
			if err != nil {
				client.Close()
				return
			}
		}
	}()
	buf := make([]byte, 64<<10)
	for {
		n, err := client.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			drop := p.armed.Load() && bytes.Contains(chunk, []byte(`"session.create"`))
			if drop {
				silenced.Store(true)
			}
			upstream.Write(chunk)
			if drop && p.armed.CompareAndSwap(true, false) {
				time.Sleep(300 * time.Millisecond)
				p.dropped.Store(true)
				client.Close()
				upstream.Close()
				return
			}
		}
		if err != nil {
			upstream.Close()
			return
		}
	}
}

func TestRemoteRuntimeConnectionDroppedDuringCreate(t *testing.T) {
	s := remoteRuntimeTest(t)
	proxy := newDropProxy(t, s.addr())
	via := s.remote()
	via.Port = proxy.port()
	a := remoteSearchAgent(t, via)
	if err := a.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
	proxy.armed.Store(true)
	id, err := rankOnce(t, a)
	if !proxy.dropped.Load() || err == nil {
		t.Fatal("create was not interrupted", err)
	}
	// Either teardown confirmed the deletion itself, or AI was disabled and
	// recovery reconciled; both end with AI on and nothing left behind.
	waitUntil(t, "AI to be enabled again", 20*time.Second, func() bool { return !a.unhealthy.Load() })
	s.absent(t, id)
	if id, err = rankOnce(t, a); !errors.Is(err, search.ErrAIInference) {
		t.Fatal("AI did not work after the dropped connection", err)
	}
	s.absent(t, id)
}

func TestRemoteRuntimeServerRestart(t *testing.T) {
	s := remoteRuntimeTest(t)
	a := remoteSearchAgent(t, s.remote())
	if err := a.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A session left behind by an earlier Paperlens, persisted in the server
	// home that survives this restart.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	orphan := s.client(t)
	config := sessionConfig(ctx, "", "gpt-5.4", emptyTools{})
	config.SessionID = sessionID()
	config.Name = config.SessionID
	session, err := orphan.CreateSession(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	persistOrphan(ctx, t, session, config.SessionID)
	session.SendAndWait(ctx, sdk.MessageOptions{Prompt: "synthetic prompt"})
	if !s.listed(t, config.SessionID) {
		t.Fatal("orphan not persisted")
	}
	orphan.ForceStop()

	s.kill()
	waitUntil(t, "AI to be disabled", 10*time.Second, func() bool { return a.unhealthy.Load() })
	if _, err = a.Begin(ctx); !errors.Is(err, search.ErrAIUnavailable) {
		t.Fatal("search admitted while the shared runtime is down", err)
	}
	if a.Failed() {
		t.Fatal("remote runtime loss would end the process")
	}
	s.start()
	waitUntil(t, "AI to recover without a restart", 30*time.Second, func() bool { return !a.unhealthy.Load() })
	s.absent(t, config.SessionID)
	id, err := rankOnce(t, a)
	if !errors.Is(err, search.ErrAIInference) {
		t.Fatal("AI did not work after the runtime restarted", err)
	}
	s.absent(t, id)
}
