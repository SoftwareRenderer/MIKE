package sandbox

// Publishing through the relay, live: a real networked container, a real relay child process, and
// bytes crossing the published host port into a listener inside the guest and back. The unit lane
// proves the plane; this proves the child, its pin, and the runtime's guest addressing at once.

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"mike/backend/testutil/sandboxcheck"
	"mike/backend/types"
	"mike/pkg/sandboxruntime"
)

// liveListenerSrc is the guest-side server: echo one line per connection, forever. Static so the
// container needs nothing the base image lacks.
const liveListenerSrc = `package main

import (
	"bufio"
	"fmt"
	"net"
	"os"
)

func main() {
	ln, err := net.Listen("tcp", "0.0.0.0:"+os.Args[1])
	if err != nil {
		panic(err)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			panic(err)
		}
		go func(c net.Conn) {
			defer c.Close()
			line, _ := bufio.NewReader(c).ReadString('\n')
			fmt.Fprintf(c, "MIKE %s", line)
		}(c)
	}
}
`

func TestRelayPublishesAPortLive(t *testing.T) {
	sandboxcheck.Require(t, BaseImage)

	// The relay child is a mode of the server binary, so the live lane needs the real one built
	// from this tree — a test binary carries no --netrelay mode.
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	buildDir := t.TempDir()
	serverBin := filepath.Join(buildDir, "mike")
	build := exec.Command("go", "build", "-o", serverBin, ".")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the server binary for the relay mode: %v\n%s", err, out)
	}
	listenerSrc := filepath.Join(buildDir, "listen.go")
	if err := os.WriteFile(listenerSrc, []byte(liveListenerSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	listenerBin := filepath.Join(buildDir, "listen")
	build = exec.Command("go", "build", "-o", listenerBin, listenerSrc)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the guest listener: %v\n%s", err, out)
	}

	sm := NewSandboxManager(sandboxruntime.Boot{AgentPath: findAgentBinary(t), RelayExePath: serverBin})
	taskID := "test-relay-live"
	// The guest's root filesystem is read-only; the task worktree is not, so the listener rides in
	// there and runs from its mount point.
	worktree := taskWorktreeDir(t)
	raw, err := os.ReadFile(listenerBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "listen"), raw, 0o755); err != nil {
		t.Fatal(err)
	}
	assigned, err := sm.Create(taskID, worktree, &types.Project{Name: "live-proj"}, SandboxOpts{
		ForwardPorts: []types.PortForward{{ContainerPort: 8099}},
	})
	if err != nil {
		t.Fatalf("create networked container with a published port: %v", err)
	}
	t.Cleanup(func() { _ = sm.Stop(taskID) })
	if len(assigned) != 1 || assigned[0].ContainerPort != 8099 || assigned[0].HostPort < 1 {
		t.Fatalf("assigned ports = %+v, want the relay's answer for container port 8099", assigned)
	}

	if out, err := sm.Exec(taskID, "nohup /home/sandbox/live-proj/listen 8099 >/dev/null 2>&1 & sleep 0.2"); err != nil {
		t.Fatalf("start the guest listener: %v (%s)", err, out)
	}

	// The guest half comes up after the create: retry the whole exchange, not just the connect —
	// early connections are the boot window the SYN retransmits cover.
	deadline := time.Now().Add(30 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		lastErr = oneRoundTrip(t, fmt.Sprintf("127.0.0.1:%d", assigned[0].HostPort))
		if lastErr == nil {
			// And the panel's ledger must have seen the exchange: the relay is the only meter.
			// Snapshots ride a 2 s push, so give the newest one a moment to arrive.
			seen := false
			for try := 0; try < 12 && !seen; try++ {
				sm.mu.Lock()
				snap, ok := sm.netSnap[taskID]
				sm.mu.Unlock()
				seen = ok && snap.RxTotal|snap.TxTotal > 0
				if !seen {
					time.Sleep(500 * time.Millisecond)
				}
			}
			if !seen {
				t.Errorf("the exchange crossed but the ledger counted nothing")
			}
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("the published port never answered: %v", lastErr)
}

func oneRoundTrip(t *testing.T, addr string) error {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("ping\n")); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if line != "MIKE ping\n" {
		return fmt.Errorf("answer %q, want \"MIKE ping\\n\"", line)
	}
	return nil
}
