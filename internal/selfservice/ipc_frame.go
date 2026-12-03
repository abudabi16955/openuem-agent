package selfservice

import (
	"encoding/binary"
	"fmt"
	"io"
)

// maxFrameSize caps a single IPC frame so a corrupt or malicious length prefix
// cannot force an unbounded allocation. Catalog payloads and lazy icon
// responses stay well below this limit.
const maxFrameSize = 128 << 20 // 128 MiB

// framePayload prefixes a payload with its big-endian uint32 length.
func framePayload(payload []byte) []byte {
	frame := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(payload)))
	copy(frame[4:], payload)
	return frame
}

// readFrame reads one length-prefixed frame from r and returns its payload.
// It reads until the full frame is available, so callers no longer depend on a
// fixed-size buffer or on message-mode pipe semantics.
func readFrame(r io.Reader) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}

	length := binary.BigEndian.Uint32(header[:])
	if length > maxFrameSize {
		return nil, fmt.Errorf("ipc frame too large: %d bytes exceeds limit of %d", length, maxFrameSize)
	}

	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, fmt.Errorf("failed to read ipc frame payload: %w", err)
	}

	return payload, nil
}

// writeFrame writes one length-prefixed frame to w.
func writeFrame(w io.Writer, payload []byte) error {
	frame := framePayload(payload)
	for len(frame) > 0 {
		n, err := w.Write(frame)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		frame = frame[n:]
	}
	return nil
}
