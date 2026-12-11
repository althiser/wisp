package redis

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// Conn is a minimal RESP2 client connection: enough for AUTH, PING,
// SHUTDOWN, INFO, DBSIZE, BGSAVE and the live tests' GET and SET. It is not
// safe for concurrent use. Errors never contain command arguments, so a
// password sent with AUTH cannot leak through them.
type Conn struct {
	c       net.Conn
	r       *bufio.Reader
	timeout time.Duration
}

// ServerError is an error reply ("-ERR ...", "-WRONGPASS ...").
type ServerError string

func (e ServerError) Error() string { return string(e) }

// Prefix is the error's first word ("ERR", "WRONGPASS", "NOAUTH",
// "LOADING").
func (e ServerError) Prefix() string {
	p, _, _ := strings.Cut(string(e), " ")
	return p
}

// IsServerError reports whether err is an error reply whose first word is
// prefix.
func IsServerError(err error, prefix string) bool {
	var se ServerError
	return errors.As(err, &se) && se.Prefix() == prefix
}

// Reply is one RESP2 value. Nil marks a null bulk string or null array.
type Reply struct {
	Kind  byte // '+', ':', '$' or '*'
	Str   string
	Int   int64
	Array []Reply
	Nil   bool
}

// DefaultTimeout bounds each command when Dial is given 0.
const DefaultTimeout = 5 * time.Second

// Dial connects to addr ("127.0.0.1:6380"). timeout bounds the connect and
// every later command (0: DefaultTimeout).
func Dial(ctx context.Context, addr string, timeout time.Duration) (*Conn, error) {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	d := net.Dialer{Timeout: timeout}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	conn := &Conn{c: c, r: bufio.NewReader(c), timeout: timeout}
	if dl, ok := ctx.Deadline(); ok {
		conn.c.SetDeadline(dl)
	}
	return conn, nil
}

// DialAuth connects to 127.0.0.1:port and signs in as the default user.
func DialAuth(ctx context.Context, port int, password string, timeout time.Duration) (*Conn, error) {
	c, err := Dial(ctx, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), timeout)
	if err != nil {
		return nil, err
	}
	if err := c.Auth(URLUser, password); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Close closes the connection.
func (c *Conn) Close() error { return c.c.Close() }

// Auth sends AUTH user password.
func (c *Conn) Auth(user, password string) error {
	r, err := c.Do("AUTH", user, password)
	if err != nil {
		return err
	}
	if r.Kind != '+' || r.Str != "OK" {
		return fmt.Errorf("redis AUTH: unexpected reply %q", r.Str)
	}
	return nil
}

// Do sends one command and reads its reply. An error reply is returned as
// a ServerError (wrapped with the command name only).
func (c *Conn) Do(args ...string) (Reply, error) {
	if len(args) == 0 {
		return Reply{}, errors.New("redis: empty command")
	}
	name := strings.ToUpper(args[0])
	c.c.SetDeadline(time.Now().Add(c.timeout))
	// Net errors hold addresses, never payloads, so they are wrapped as is.
	if _, err := c.c.Write(encodeCommand(args)); err != nil {
		return Reply{}, fmt.Errorf("redis %s: %w", name, err)
	}
	r, err := readReply(c.r, 0)
	if err != nil {
		return Reply{}, fmt.Errorf("redis %s: %w", name, err)
	}
	return r, nil
}

// Shutdown sends SHUTDOWN (save and exit). The server closes the
// connection without a reply when it exits, which is success; an error
// reply means it refused.
func (c *Conn) Shutdown(nosave bool) error {
	args := []string{"SHUTDOWN"}
	if nosave {
		args = append(args, "NOSAVE")
	}
	_, err := c.Do(args...)
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || isConnReset(err) {
		return nil
	}
	return err
}

func isConnReset(err error) bool {
	var ne *net.OpError
	if errors.As(err, &ne) {
		return !ne.Timeout()
	}
	return false
}

func encodeCommand(args []string) []byte {
	var b []byte
	b = append(b, '*')
	b = strconv.AppendInt(b, int64(len(args)), 10)
	b = append(b, '\r', '\n')
	for _, a := range args {
		b = append(b, '$')
		b = strconv.AppendInt(b, int64(len(a)), 10)
		b = append(b, '\r', '\n')
		b = append(b, a...)
		b = append(b, '\r', '\n')
	}
	return b
}

// maxBulk bounds one bulk string (INFO is a few KB; tests use small
// values).
const maxBulk = 64 << 20

func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		if err == io.EOF && line != "" {
			return "", io.ErrUnexpectedEOF
		}
		return "", err
	}
	if !strings.HasSuffix(line, "\r\n") {
		return "", errors.New("redis: protocol error (line without CRLF)")
	}
	return line[:len(line)-2], nil
}

func readReply(r *bufio.Reader, depth int) (Reply, error) {
	if depth > 8 {
		return Reply{}, errors.New("redis: protocol error (nested too deep)")
	}
	line, err := readLine(r)
	if err != nil {
		return Reply{}, err
	}
	if line == "" {
		return Reply{}, errors.New("redis: protocol error (empty line)")
	}
	kind, rest := line[0], line[1:]
	switch kind {
	case '+':
		return Reply{Kind: '+', Str: rest}, nil
	case '-':
		return Reply{}, ServerError(rest)
	case ':':
		n, err := strconv.ParseInt(rest, 10, 64)
		if err != nil {
			return Reply{}, errors.New("redis: protocol error (bad integer)")
		}
		return Reply{Kind: ':', Int: n}, nil
	case '$':
		n, err := strconv.Atoi(rest)
		if err != nil || n < -1 || n > maxBulk {
			return Reply{}, errors.New("redis: protocol error (bad bulk length)")
		}
		if n == -1 {
			return Reply{Kind: '$', Nil: true}, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return Reply{}, err
		}
		if buf[n] != '\r' || buf[n+1] != '\n' {
			return Reply{}, errors.New("redis: protocol error (bulk without CRLF)")
		}
		return Reply{Kind: '$', Str: string(buf[:n])}, nil
	case '*':
		n, err := strconv.Atoi(rest)
		if err != nil || n < -1 || n > 1<<20 {
			return Reply{}, errors.New("redis: protocol error (bad array length)")
		}
		if n == -1 {
			return Reply{Kind: '*', Nil: true}, nil
		}
		out := Reply{Kind: '*', Array: make([]Reply, 0, n)}
		for range n {
			e, err := readReply(r, depth+1)
			if err != nil {
				var se ServerError
				if !errors.As(err, &se) {
					return Reply{}, err
				}
				// An error element (EXEC): keep it and read the rest.
				e = Reply{Kind: '-', Str: string(se)}
			}
			out.Array = append(out.Array, e)
		}
		return out, nil
	}
	return Reply{}, fmt.Errorf("redis: protocol error (unknown reply type %q)", kind)
}

// Ping sends PING and expects PONG.
func (c *Conn) Ping() error {
	r, err := c.Do("PING")
	if err != nil {
		return err
	}
	if r.Str != "PONG" {
		return fmt.Errorf("redis PING: unexpected reply %q", r.Str)
	}
	return nil
}

// Info returns INFO for the given sections (all default sections when
// none), parsed into key/value pairs.
func (c *Conn) Info(sections ...string) (map[string]string, error) {
	r, err := c.Do(append([]string{"INFO"}, sections...)...)
	if err != nil {
		return nil, err
	}
	return ParseInfo(r.Str), nil
}

// DBSize returns DBSIZE of the selected database (0 unless SELECT was
// sent).
func (c *Conn) DBSize() (int64, error) {
	r, err := c.Do("DBSIZE")
	if err != nil {
		return 0, err
	}
	return r.Int, nil
}
