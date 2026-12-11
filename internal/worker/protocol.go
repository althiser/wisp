package worker

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// ProtocolVersion is the version both sides announce in the handshake. A
// main process and a worker with different versions refuse each other.
const ProtocolVersion = 1

const (
	// maxFrame bounds one frame (type byte plus payload). Start requests
	// carry a whole environment block (at most 32,767 UTF-16 units on
	// Windows), so 1 MiB is ample.
	maxFrame = 1 << 20
	// chunkSize is the largest piece of output the worker sends at once.
	chunkSize = 32 << 10
	// window is the output credit per process: the worker never has more
	// than this many bytes of a process's output sent but not yet
	// acknowledged, so the main process never queues more than this per
	// process, and a child that out-prints its log writer blocks in its own
	// write call instead of filling memory.
	window = 256 << 10
	// ackThreshold batches acknowledgements.
	ackThreshold = window / 4
)

// Stream identifies an output stream in a data event.
const (
	streamStdout = 1
	streamStderr = 2
)

type msgType byte

// Frame types. Worker to main below 64, main to worker from 64. The layout
// of hello and welcome must never change, so that any two versions can at
// least tell each other their version.
const (
	tHello       msgType = 1 // worker -> main, first frame
	tCreated     msgType = 2 // process exists, suspended, in the worker's job
	tStarted     msgType = 3 // process resumed
	tStartFailed msgType = 4
	tData        msgType = 5
	tExited      msgType = 6 // output complete, worker is done with the process
	tListReply   msgType = 7

	tWelcome  msgType = 64 // main -> worker, reply to hello
	tStart    msgType = 65
	tResume   msgType = 66 // main has the process in its own job: run it
	tAbort    msgType = 67 // kill a created-but-not-resumed process
	tKill     msgType = 68 // kill a process tree
	tAck      msgType = 69 // output credit returned
	tList     msgType = 70
	tShutdown msgType = 71
)

type message interface{ kind() msgType }

type helloMsg struct {
	Version uint16
	PID     uint32
}
type welcomeMsg struct{ Version uint16 }
type startMsg struct {
	ID             uint64
	Path, Dir      string
	Args, Env      []string
	Stdout, Stderr bool
}
type createdMsg struct {
	ID  uint64
	PID uint32
}
type startedMsg struct{ ID uint64 }
type startFailedMsg struct {
	ID  uint64
	Err string
}
type dataMsg struct {
	ID     uint64
	Stream uint8
	B      []byte
}
type exitedMsg struct {
	ID   uint64
	Code uint32
}
type resumeMsg struct{ ID uint64 }
type abortMsg struct{ ID uint64 }
type killMsg struct{ ID uint64 }
type ackMsg struct {
	ID uint64
	N  uint32
}
type listMsg struct{ Req uint64 }
type listReplyMsg struct {
	Req   uint64
	Procs []WorkerProcess
}
type shutdownMsg struct{}

func (helloMsg) kind() msgType       { return tHello }
func (welcomeMsg) kind() msgType     { return tWelcome }
func (startMsg) kind() msgType       { return tStart }
func (createdMsg) kind() msgType     { return tCreated }
func (startedMsg) kind() msgType     { return tStarted }
func (startFailedMsg) kind() msgType { return tStartFailed }
func (dataMsg) kind() msgType        { return tData }
func (exitedMsg) kind() msgType      { return tExited }
func (resumeMsg) kind() msgType      { return tResume }
func (abortMsg) kind() msgType       { return tAbort }
func (killMsg) kind() msgType        { return tKill }
func (ackMsg) kind() msgType         { return tAck }
func (listMsg) kind() msgType        { return tList }
func (listReplyMsg) kind() msgType   { return tListReply }
func (shutdownMsg) kind() msgType    { return tShutdown }

// WorkerProcess is one process tree as the worker sees it (from the
// worker's own job for that tree), returned by [Runner.Processes].
type WorkerProcess struct {
	PID             uint32
	Processes       uint32 // live processes in the tree
	CPUNanos        uint64
	CommitBytes     uint64
	PeakCommitBytes uint64
}

// encodeFrame returns the complete frame for m: a 4-byte little-endian
// length, the type byte and the payload.
func encodeFrame(m message) ([]byte, error) {
	e := enc{b: make([]byte, 5, 64)}
	e.b[4] = byte(m.kind())
	switch m := m.(type) {
	case helloMsg:
		e.u16(m.Version)
		e.u32(m.PID)
	case welcomeMsg:
		e.u16(m.Version)
	case startMsg:
		e.uv(m.ID)
		e.str(m.Path)
		e.str(m.Dir)
		e.strs(m.Args)
		e.strs(m.Env)
		e.boolean(m.Stdout)
		e.boolean(m.Stderr)
	case createdMsg:
		e.uv(m.ID)
		e.u32(m.PID)
	case startedMsg:
		e.uv(m.ID)
	case startFailedMsg:
		e.uv(m.ID)
		e.str(m.Err)
	case dataMsg:
		e.uv(m.ID)
		e.b = append(e.b, m.Stream)
		e.bytes(m.B)
	case exitedMsg:
		e.uv(m.ID)
		e.u32(m.Code)
	case resumeMsg:
		e.uv(m.ID)
	case abortMsg:
		e.uv(m.ID)
	case killMsg:
		e.uv(m.ID)
	case ackMsg:
		e.uv(m.ID)
		e.u32(m.N)
	case listMsg:
		e.uv(m.Req)
	case listReplyMsg:
		e.uv(m.Req)
		e.uv(uint64(len(m.Procs)))
		for _, p := range m.Procs {
			e.u32(p.PID)
			e.u32(p.Processes)
			e.uv(p.CPUNanos)
			e.uv(p.CommitBytes)
			e.uv(p.PeakCommitBytes)
		}
	case shutdownMsg:
	default:
		return nil, fmt.Errorf("encode: unknown message %T", m)
	}
	n := len(e.b) - 4
	if n > maxFrame {
		return nil, fmt.Errorf("encode: %T frame of %d bytes exceeds %d", m, n, maxFrame)
	}
	binary.LittleEndian.PutUint32(e.b[:4], uint32(n))
	return e.b, nil
}

var errProtocol = errors.New("worker protocol error")

// readFrame reads and decodes one frame.
func readFrame(r io.Reader) (message, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[:])
	if n == 0 || n > maxFrame {
		return nil, fmt.Errorf("%w: frame length %d", errProtocol, n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return decode(body)
}

func decode(body []byte) (message, error) {
	d := dec{b: body[1:]}
	var m message
	switch msgType(body[0]) {
	case tHello:
		m = helloMsg{Version: d.u16(), PID: d.u32()}
	case tWelcome:
		m = welcomeMsg{Version: d.u16()}
	case tStart:
		s := startMsg{ID: d.uv(), Path: d.str(), Dir: d.str(), Args: d.strs(), Env: d.strs()}
		s.Stdout, s.Stderr = d.boolean(), d.boolean()
		m = s
	case tCreated:
		m = createdMsg{ID: d.uv(), PID: d.u32()}
	case tStarted:
		m = startedMsg{ID: d.uv()}
	case tStartFailed:
		m = startFailedMsg{ID: d.uv(), Err: d.str()}
	case tData:
		dm := dataMsg{ID: d.uv(), Stream: d.u8(), B: d.bytes()}
		if d.err == nil && (dm.Stream != streamStdout && dm.Stream != streamStderr || len(dm.B) == 0 || len(dm.B) > chunkSize) {
			d.fail("bad data frame")
		}
		m = dm
	case tExited:
		m = exitedMsg{ID: d.uv(), Code: d.u32()}
	case tResume:
		m = resumeMsg{ID: d.uv()}
	case tAbort:
		m = abortMsg{ID: d.uv()}
	case tKill:
		m = killMsg{ID: d.uv()}
	case tAck:
		m = ackMsg{ID: d.uv(), N: d.u32()}
	case tList:
		m = listMsg{Req: d.uv()}
	case tListReply:
		lr := listReplyMsg{Req: d.uv()}
		n := d.count(4 + 4 + 3)
		for i := 0; i < n && d.err == nil; i++ {
			lr.Procs = append(lr.Procs, WorkerProcess{PID: d.u32(), Processes: d.u32(),
				CPUNanos: d.uv(), CommitBytes: d.uv(), PeakCommitBytes: d.uv()})
		}
		m = lr
	case tShutdown:
		m = shutdownMsg{}
	default:
		return nil, fmt.Errorf("%w: unknown frame type %d", errProtocol, body[0])
	}
	if d.err == nil && len(d.b) != 0 {
		d.fail("trailing bytes")
	}
	if d.err != nil {
		return nil, fmt.Errorf("%w: frame type %d: %v", errProtocol, body[0], d.err)
	}
	return m, nil
}

type enc struct{ b []byte }

func (e *enc) u16(v uint16)   { e.b = binary.LittleEndian.AppendUint16(e.b, v) }
func (e *enc) u32(v uint32)   { e.b = binary.LittleEndian.AppendUint32(e.b, v) }
func (e *enc) uv(v uint64)    { e.b = binary.AppendUvarint(e.b, v) }
func (e *enc) bytes(p []byte) { e.uv(uint64(len(p))); e.b = append(e.b, p...) }
func (e *enc) str(s string)   { e.uv(uint64(len(s))); e.b = append(e.b, s...) }
func (e *enc) strs(ss []string) {
	e.uv(uint64(len(ss)))
	for _, s := range ss {
		e.str(s)
	}
}
func (e *enc) boolean(v bool) {
	if v {
		e.b = append(e.b, 1)
	} else {
		e.b = append(e.b, 0)
	}
}

// dec decodes defensively: the first error sticks and every later read
// returns a zero value.
type dec struct {
	b   []byte
	err error
}

func (d *dec) fail(msg string) {
	if d.err == nil {
		d.err = errors.New(msg)
	}
	d.b = nil
}

func (d *dec) take(n int) []byte {
	if d.err != nil {
		return nil
	}
	if n < 0 || n > len(d.b) {
		d.fail("truncated")
		return nil
	}
	p := d.b[:n]
	d.b = d.b[n:]
	return p
}

func (d *dec) u8() uint8 {
	if p := d.take(1); p != nil {
		return p[0]
	}
	return 0
}
func (d *dec) u16() uint16 {
	if p := d.take(2); p != nil {
		return binary.LittleEndian.Uint16(p)
	}
	return 0
}
func (d *dec) u32() uint32 {
	if p := d.take(4); p != nil {
		return binary.LittleEndian.Uint32(p)
	}
	return 0
}
func (d *dec) uv() uint64 {
	if d.err != nil {
		return 0
	}
	v, n := binary.Uvarint(d.b)
	if n <= 0 {
		d.fail("bad varint")
		return 0
	}
	d.b = d.b[n:]
	return v
}

// count reads an element count and rejects counts that cannot fit in the
// rest of the frame (each element takes at least min bytes).
func (d *dec) count(min int) int {
	n := d.uv()
	if d.err == nil && n > uint64(len(d.b)/min) {
		d.fail("count exceeds frame")
		return 0
	}
	return int(n)
}

func (d *dec) bytes() []byte {
	n := d.count(1)
	return d.take(n)
}
func (d *dec) str() string { return string(d.bytes()) }
func (d *dec) strs() []string {
	n := d.count(1)
	var out []string
	for i := 0; i < n && d.err == nil; i++ {
		out = append(out, d.str())
	}
	return out
}
func (d *dec) boolean() bool {
	switch d.u8() {
	case 0:
		return false
	case 1:
		return true
	}
	d.fail("bad bool")
	return false
}
