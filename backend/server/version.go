package server

// Version is the binary's identity, set at build time by ldflags. The default value names an untagged or
// development build.
//
//	go build -ldflags "-X mike/backend/server.Version=v0.7.0" -o mike .
var Version = "dev"
