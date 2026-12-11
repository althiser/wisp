package docker

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Docker's multiplexed exec stream (Tty=false): each frame is an 8-byte
// header [stream, 0, 0, 0, size uint32 big-endian] and size bytes of
// payload. Stream 0 is stdin echoed (treated as stdout), 1 stdout, 2
// stderr, 3 systemerr (the engine reports an error; the payload is the
// message).

const maxSystemErr = 64 << 10

// writeError is a failure of the caller's writer, kept apart from read
// failures so Exec returns it as the caller's own error.
type writeError struct{ err error }

func (w *writeError) Error() string { return "writing exec output: " + w.err.Error() }
func (w *writeError) Unwrap() error { return w.err }

// streamError is a systemerr frame.
type streamError struct{ msg string }

func (s *streamError) Error() string { return "engine error in stream: " + s.msg }

// demux copies frames from r to stdout and stderr, holding no more than one
// copy buffer at a time. It returns the payload bytes per stream. A clean
// end of stream between frames is success; an end inside a frame is
// io.ErrUnexpectedEOF.
func demux(r io.Reader, stdout, stderr io.Writer) (outN, errN int64, err error) {
	var hdr [8]byte
	buf := make([]byte, 256<<10)
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if err == io.EOF {
				return outN, errN, nil
			}
			return outN, errN, fmt.Errorf("demux: reading frame header: %w", err)
		}
		size := int64(binary.BigEndian.Uint32(hdr[4:8]))
		var dst io.Writer
		var n *int64
		switch hdr[0] {
		case 0, 1:
			dst, n = stdout, &outN
		case 2:
			dst, n = stderr, &errN
		case 3:
			msg := make([]byte, min(size, maxSystemErr))
			if _, err := io.ReadFull(r, msg); err != nil {
				return outN, errN, fmt.Errorf("demux: reading systemerr frame: %w", err)
			}
			return outN, errN, &streamError{string(msg)}
		default:
			return outN, errN, fmt.Errorf("demux: unknown stream type %d (stream is not multiplexed)", hdr[0])
		}
		for size > 0 {
			m, rerr := r.Read(buf[:min(size, int64(len(buf)))])
			if m > 0 {
				w, werr := dst.Write(buf[:m])
				*n += int64(w)
				if werr == nil && w < m {
					werr = io.ErrShortWrite
				}
				if werr != nil {
					return outN, errN, &writeError{werr}
				}
				size -= int64(m)
			}
			if rerr != nil {
				if size == 0 && rerr == io.EOF {
					break
				}
				if rerr == io.EOF {
					rerr = io.ErrUnexpectedEOF
				}
				return outN, errN, fmt.Errorf("demux: reading frame: %w", rerr)
			}
		}
	}
}

// tailBuffer keeps the last max bytes written.
type tailBuffer struct {
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	if len(p) >= t.max {
		t.b = append(t.b[:0], p[len(p)-t.max:]...)
		return len(p), nil
	}
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append(t.b[:0], t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b) }

var errNotCommand = errors.New("docker: exec refused: only this package's own commands can run (see Command)")
