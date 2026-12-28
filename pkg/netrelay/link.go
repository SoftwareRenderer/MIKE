package netrelay

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
)

// The proxy link is runsc's --network-proxy-path contract: one SOCK_SEQPACKET Unix socket. Each
// read is exactly one raw IPv4 frame the sandbox's primary interface sent; each write is exactly
// one frame delivered to it. SEQPACKET's message boundaries are the whole framing — a stream
// would merge or split packets.

// proxyMaxFrame bounds one frame: the largest IPv4 packet that can exist.
const proxyMaxFrame = 65536

// ProxyListener is the bound socket runsc dials.
type ProxyListener struct {
	fd   int
	path string
}

// ListenProxy binds the socket at path. The directory must already exist with 0700 (the caller
// owns the per-container tree); a stale socket from a dead run is replaced, because bind answers
// EADDRINUSE for a name no one listens on.
func ListenProxy(path string) (*ProxyListener, error) {
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_SEQPACKET|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("netrelay: seqpacket socket: %w", err)
	}
	if err := syscall.Unlink(path); err != nil && !errors.Is(err, syscall.ENOENT) {
		syscall.Close(fd)
		return nil, fmt.Errorf("netrelay: clear stale proxy socket: %w", err)
	}
	// The kernel's sun_path bound (108 bytes, NUL included).
	if len(path) >= 108 {
		syscall.Close(fd)
		return nil, fmt.Errorf("netrelay: proxy socket path %q too long for a Unix socket", path)
	}
	if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}); err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("netrelay: bind proxy socket %q: %w", path, err)
	}
	if err := syscall.Listen(fd, 1); err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("netrelay: listen proxy socket: %w", err)
	}
	return &ProxyListener{fd: fd, path: path}, nil
}

// Accept waits for the sandbox's runsc to attach. Backlog 1: the child reads one connection to
// its end and never accepts a second.
func (l *ProxyListener) Accept() (*ProxyConn, error) {
	cfd, _, err := syscall.Accept(l.fd)
	if err != nil {
		return nil, fmt.Errorf("netrelay: accept sandbox: %w", err)
	}
	return &ProxyConn{fd: cfd}, nil
}

func (l *ProxyListener) Close() error {
	err := syscall.Close(l.fd)
	_ = os.Remove(l.path)
	return err
}

// ProxyConn is the attached sandbox's frame pipe.
type ProxyConn struct {
	fd int
}

// ReadFrame takes one frame and reports whether the kernel truncated it (MSG_TRUNC): a truncated
// frame is a link-level fault, never a half-packet to be parsed.
func (c *ProxyConn) ReadFrame() ([]byte, bool, error) {
	buf := make([]byte, proxyMaxFrame)
	oob := make([]byte, 64)
	n, _, flags, _, err := syscall.Recvmsg(c.fd, buf, oob, 0)
	if err != nil {
		return nil, false, err
	}
	if flags&syscall.MSG_TRUNC != 0 {
		return nil, true, nil
	}
	return buf[:n], false, nil
}

// WriteFrame submits exactly one frame to the sandbox.
func (c *ProxyConn) WriteFrame(frame []byte) error {
	if len(frame) > proxyMaxFrame {
		return fmt.Errorf("netrelay: outbound frame of %d bytes exceeds the link", len(frame))
	}
	return syscall.Sendto(c.fd, frame, 0, nil)
}

// PeerCred answers the kernel-side identity of the connecting process.
func (c *ProxyConn) PeerCred() (*syscall.Ucred, error) {
	cred, err := syscall.GetsockoptUcred(c.fd, syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	if err != nil {
		return nil, fmt.Errorf("netrelay: peer credentials: %w", err)
	}
	return cred, nil
}

// Close shuts down the link before closing its descriptor so a goroutine blocked in ReadFrame
// wakes up instead of remaining in recvmsg after the descriptor has been closed.
func (c *ProxyConn) Close() error {
	_ = syscall.Shutdown(c.fd, syscall.SHUT_RDWR)
	return syscall.Close(c.fd)
}

// ExpectedPeer is what the attached process must prove before a single frame is honoured.
type ExpectedPeer struct {
	// UID is the server's own uid: the sandbox's runsc is our child podman spawned, same user.
	UID int
	// SocketPath is this container's proxy socket: the peer's argv must carry exactly
	// `--network-proxy-path=<SocketPath>`, which proves the attach was MIKE's own create and not
	// some other sandbox pointed at this socket.
	SocketPath string
	// RunscPath is the runtime binary the create pinned; the peer's argv must name it.
	RunscPath string
}

// readPeerCmdline reads the attaching process's command line. The override is atomic because a
// test installs and removes it while a child goroutine may be verifying.
var cmdlineOverride atomic.Pointer[func(pid int) ([]byte, error)]

func readPeerCmdline(pid int) ([]byte, error) {
	if o := cmdlineOverride.Load(); o != nil {
		return (*o)(pid)
	}
	return os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
}

// VerifyPeer judges the attached process: same uid (the SO_PEERCRED the kernel stamped, which a
// connector cannot forge), the pinned runsc binary, and MIKE's own proxy-path argument pointing at
// this socket. It runs after accept and before the first frame; a refusal is fatal to the child,
// which is fatal to the container.
//
// The peer is proven to be *a* runsc MIKE started pointing at *this* socket — the strong claim
// available: runsc carries no MIKE token, and a same-uid forger has its own host, not this one's
// boundary.
func VerifyPeer(conn *ProxyConn, expect ExpectedPeer) error {
	cred, err := conn.PeerCred()
	if err != nil {
		return err
	}
	if int(cred.Uid) != expect.UID {
		return fmt.Errorf("netrelay: sandbox attached from uid %d, not ours (%d)", cred.Uid, expect.UID)
	}
	raw, err := readPeerCmdline(int(cred.Pid))
	if err != nil {
		return fmt.Errorf("netrelay: cannot read the attaching process's command line: %w", err)
	}
	args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	if len(args) == 0 || args[0] == "" {
		return errors.New("netrelay: attaching process has no command line")
	}
	if !sameFile(args[0], expect.RunscPath) {
		return fmt.Errorf("netrelay: sandbox was started by %q, not the pinned runtime %q", args[0], expect.RunscPath)
	}
	want := "--network-proxy-path=" + expect.SocketPath
	if !slices.Contains(args[1:], want) {
		return fmt.Errorf("netrelay: attaching runtime does not name this container's proxy socket")
	}
	return nil
}

// sameFile compares command-line paths. Podman may spell the runtime's path through a symlink, so
// the resolved forms must agree before an unresolved mismatch refuses anything.
func sameFile(a, b string) bool {
	if a == b {
		return true
	}
	ra, err1 := executableOf(a)
	rb, err2 := executableOf(b)
	return err1 == nil && err2 == nil && ra == rb
}

func executableOf(name string) (string, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// DNSServersOrRead answers the configured servers, or the host's own resolver configuration.
func DNSServersOrRead(configured []netip.AddrPort, resolvConf string) []netip.AddrPort {
	if len(configured) > 0 {
		return configured
	}
	return ResolversFromResolvConf(resolvConf)
}
