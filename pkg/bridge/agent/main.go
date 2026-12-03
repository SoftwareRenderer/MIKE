// Command sandbox-bridge is the in-container half of the sandbox bridge. It runs as
// /sandbox-bridge inside a gVisor container and services tool calls over the stdin and stdout of
// one "podman exec -i", using the framing of pkg/bridge/protocol. It has no listener and no port:
// the process lives exactly as long as the host-side exec. Logs go to stderr only, because stdout
// is the protocol.
package main

import (
	"log"
	"os"
	"os/signal"
	"syscall"

	"mike/pkg/logging"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.SetOutput(os.Stderr)

	// A socket would bring a deadline with it; the two pipes bring none, so nothing here is typed as
	// a connection.
	h := newHandler()
	h.closed.Store(false)

	// SIGTERM and SIGINT arrive when the host stops the exec; closing here also stops the language
	// server this bridge started.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		<-sigCh
		logging.For(logging.Bridge).Info("agent shutting down")
		h.close()
		os.Exit(0)
	}()

	h.handleConn(os.Stdin, os.Stdout)
}
