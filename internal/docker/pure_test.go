package docker

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

func frame(stream byte, payload string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(payload)))
	return append(h, payload...)
}

// The demuxer splits stdout and stderr and counts each.
func TestDemuxSplitsStreams(t *testing.T) {
	var in bytes.Buffer
	in.Write(frame(1, "PGDMP"))
	in.Write(frame(2, "warning: x\n"))
	in.Write(frame(1, "\x00\x01binary"))
	in.Write(frame(0, "stdin-as-stdout"))
	in.Write(frame(1, ""))
	var out, errb bytes.Buffer
	on, en, err := demux(&in, &out, &errb)
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != "PGDMP\x00\x01binarystdin-as-stdout" || errb.String() != "warning: x\n" {
		t.Fatalf("out=%q err=%q", out.String(), errb.String())
	}
	if on != int64(out.Len()) || en != int64(errb.Len()) {
		t.Fatalf("counts %d/%d", on, en)
	}
}

// One-byte reads and frames larger than the copy buffer.
func TestDemuxOneByteReads(t *testing.T) {
	big := strings.Repeat("abcdefgh", 100000)
	in := append(frame(1, big), frame(2, "e")...)
	var out, errb bytes.Buffer
	if _, _, err := demux(iotest.OneByteReader(bytes.NewReader(in)), &out, &errb); err != nil {
		t.Fatal(err)
	}
	if out.String() != big || errb.String() != "e" {
		t.Fatal("payload mismatch with one-byte reads")
	}
}

// A stream cut inside a header or a payload is io.ErrUnexpectedEOF.
func TestDemuxTruncated(t *testing.T) {
	in := frame(1, "hello world")
	for _, cut := range []int{3, 8, 12} {
		_, _, err := demux(bytes.NewReader(in[:cut]), io.Discard, io.Discard)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("cut %d: want unexpected EOF, got %v", cut, err)
		}
	}
}

// systemerr frames, non-multiplexed input and writer failures.
func TestDemuxErrors(t *testing.T) {
	_, _, err := demux(bytes.NewReader(frame(3, "oci runtime exec failed")), io.Discard, io.Discard)
	var se *streamError
	if !errors.As(err, &se) || se.msg != "oci runtime exec failed" {
		t.Fatalf("systemerr: %v", err)
	}
	_, _, err = demux(bytes.NewReader([]byte("PGDMP raw tty stream")), io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "unknown stream type") {
		t.Fatalf("raw: %v", err)
	}
	boom := errors.New("boom")
	_, _, err = demux(bytes.NewReader(frame(1, "x")), errWriter{boom}, io.Discard)
	var we *writeError
	if !errors.As(err, &we) || !errors.Is(err, boom) {
		t.Fatalf("writer error: %v", err)
	}
}

type errWriter struct{ err error }

func (w errWriter) Write([]byte) (int, error) { return 0, w.err }

func TestTailBuffer(t *testing.T) {
	tb := &tailBuffer{max: 5}
	tb.Write([]byte("abc"))
	tb.Write([]byte("defgh"))
	if tb.String() != "defgh" {
		t.Fatal(tb.String())
	}
	tb.Write([]byte("0123456789"))
	if tb.String() != "56789" {
		t.Fatal(tb.String())
	}
	tb.Write([]byte("x"))
	if tb.String() != "6789x" {
		t.Fatal(tb.String())
	}
}

// The constructors build exactly these argvs and environments.
func TestCommands(t *testing.T) {
	v := PostgresVersion()
	if !reflect.DeepEqual(v.argv, []string{"postgres", "--version"}) || len(v.env) != 0 || v.Name() != "postgres --version" {
		t.Fatalf("%+v", v)
	}
	q, err := PsqlQuery(QueryDatabases, "shop", "my|db")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"psql", "--no-psqlrc", "--quiet", "--no-align", "--tuples-only", "--field-separator=\x1f", "--set=ON_ERROR_STOP=1", "--no-password",
		"--username=shop", "--dbname=my|db", "--command=" + querySQL[QueryDatabases]}
	if !reflect.DeepEqual(q.argv, want) {
		t.Fatalf("psql argv %q", q.argv)
	}
	if !reflect.DeepEqual(q.env, []string{"PGOPTIONS=-c default_transaction_read_only=on", "PGCONNECT_TIMEOUT=10"}) {
		t.Fatalf("psql env %q", q.env)
	}
	d, err := PgDump("postgres", "app")
	if err != nil || !reflect.DeepEqual(d.argv, []string{"pg_dump", "--format=custom", "--no-password", "--username=postgres", "--dbname=app"}) {
		t.Fatalf("pg_dump %q %v", d.argv, err)
	}
	if _, err := PsqlQuery(Query(99), "a", "b"); err == nil {
		t.Fatal("unknown query accepted")
	}
	for _, sql := range querySQL {
		low := strings.ToLower(sql)
		if !strings.HasPrefix(low, "select ") || strings.Contains(low, ";") {
			t.Fatalf("query is not a single select: %s", sql)
		}
	}

	// WithPassword adds PGPASSWORD to a copy's env only.
	pw := d.WithPassword("hunter2")
	if !reflect.DeepEqual(pw.env[len(pw.env)-1:], []string{"PGPASSWORD=hunter2"}) || len(d.env) != 2 {
		t.Fatalf("env %q / original %q", pw.env, d.env)
	}
	for _, a := range pw.argv {
		if strings.Contains(a, "hunter2") {
			t.Fatal("password in argv")
		}
	}
	if d.WithPassword("").env == nil || len(d.WithPassword("").env) != 2 {
		t.Fatal("empty password changed the env")
	}

	// Names that would be read as a connection string, or are not names.
	for _, bad := range []string{"", "host=evil.example port=5432", "postgresql://u@evil/db", "postgres://x", strings.Repeat("a", 64), "a\nb", "a\x00b"} {
		if _, err := PgDump("postgres", bad); err == nil {
			t.Errorf("database %q accepted", bad)
		}
		if _, err := PsqlQuery(QueryExtensions, bad, "db"); err == nil {
			t.Errorf("user %q accepted", bad)
		}
	}
	if _, err := PgDump("postgres", "-flag-looking"); err != nil {
		t.Fatalf("a dash-led name is safe in --dbname=: %v", err)
	}
}

func TestParseRows(t *testing.T) {
	out := []byte("app\x1f8123\r\nmy|db\x1f42\n\n")
	if got := ParseRows(out); !reflect.DeepEqual(got, [][]string{{"app", "8123"}, {"my|db", "42"}}) {
		t.Fatalf("%q", got)
	}
	if ParseRows(nil) != nil {
		t.Fatal("rows from nothing")
	}
}

// Error text names the operation and status, never more than Docker said.
func TestErrorText(t *testing.T) {
	e := &Error{Kind: KindEngine, Op: "list containers", Status: 500, Message: "boom"}
	if e.Error() != "docker: list containers: engine_error (HTTP 500): boom" {
		t.Fatal(e.Error())
	}
	inner := errors.New("pipe closed")
	e = &Error{Kind: KindNotAnswering, Op: "ping", Err: inner}
	if !errors.Is(e, inner) || e.Error() != "docker: ping: not_answering: pipe closed" {
		t.Fatal(e.Error())
	}
	for status, kind := range map[int]Kind{404: KindNotFound, 409: KindEngine, 500: KindEngine} {
		if got := fromStatus("x", &statusError{Status: status, Message: "conflict"}).Kind; got != kind {
			t.Errorf("%d: %s", status, got)
		}
	}
	if fromStatus("x", &statusError{Status: 409, Message: "container abc is not running"}).Kind != KindContainerStopped {
		t.Fatal("409 not running")
	}
}
