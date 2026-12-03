package main

import (
	"fmt"
	"io"
	"os"

	"mike/pkg/bridge/protocol"
)

// readChunkSize is the payload size of one read chunk.
const readChunkSize = 64 * 1024 // 64KB

// handleRead sends the bytes of a file as Chunk frames, then a Result carrying the total size.
func handleRead(h *handler, out io.Writer, req *protocol.Request) error {
	p, err := toolParams(req, "read", func(p *protocol.ReadParams) string { return p.Path })
	if err != nil {
		return err
	}

	f, err := os.Open(p.Path)
	if err != nil {
		return fmt.Errorf("open %s: %w", p.Path, err)
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", p.Path, err)
	}

	totalSize := stat.Size()
	if totalSize > protocol.MaxReadBytes {
		return fmt.Errorf("%w: %s is %d bytes, limit %d", protocol.ErrResponseTooLarge, p.Path, totalSize, protocol.MaxReadBytes)
	}

	buf := make([]byte, readChunkSize)
	remaining := totalSize
	for remaining > 0 {
		toRead := int64(len(buf))
		if toRead > remaining {
			toRead = remaining
		}
		n, err := f.Read(buf[:toRead])
		if err != nil {
			return fmt.Errorf("read %s: %w", p.Path, err)
		}
		if n == 0 {
			break
		}

		chunk := protocol.NewChunk(req.MsgID, buf[:n])
		if err := h.writeFrame(out, chunk); err != nil {
			return fmt.Errorf("send chunk: %w", err)
		}
		remaining -= int64(n)
	}

	result := protocol.NewResult(req.MsgID, protocol.NewUint64Result(uint64(totalSize)))
	return h.writeFrame(out, result)
}
