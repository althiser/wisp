package redis

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeServer answers each command (read as a RESP array) with the reply
// script returns, or closes the connection when it returns "".
func fakeServer(t *testing.T, script func(args []string) string) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					cmd, err := readReply(r, 0)
					if err != nil {
						return
					}
					var args []string
					for _, a := range cmd.Array {
						args = append(args, a.Str)
					}
					out := script(args)
					if out == "" {
						return
					}
					c.Write([]byte(out))
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

func TestRESPClient(t *testing.T) {
	const pw = "pa ss\r\nword"
	var gotAuth []string
	addr := fakeServer(t, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "AUTH":
			gotAuth = args
			if args[2] != pw {
				return "-WRONGPASS invalid username-password pair or user is disabled.\r\n"
			}
			return "+OK\r\n"
		case "PING":
			return "+PONG\r\n"
		case "DBSIZE":
			return ":42\r\n"
		case "INFO":
			body := "# Server\r\nredis_version:8.10.3\r\n"
			return "$" + strconv.Itoa(len(body)) + "\r\n" + body + "\r\n"
		case "GET":
			return "$-1\r\n"
		case "EXEC":
			return "*3\r\n+OK\r\n-ERR boom\r\n*2\r\n:1\r\n$2\r\nhi\r\n"
		case "SHUTDOWN":
			return ""
		}
		return "-ERR unknown command\r\n"
	})
	ctx := context.Background()
	c, err := Dial(ctx, addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	err = c.Auth("default", "wrong-secret")
	if !IsServerError(err, "WRONGPASS") || strings.Contains(err.Error(), "wrong-secret") || !strings.HasPrefix(err.Error(), "redis AUTH: ") {
		t.Fatalf("wrong password: %v", err)
	}
	if err := c.Auth("default", pw); err != nil {
		t.Fatal(err)
	}
	if len(gotAuth) != 3 || gotAuth[1] != "default" || gotAuth[2] != pw {
		t.Fatalf("AUTH args %q (binary-safe password expected)", gotAuth)
	}
	if err := c.Ping(); err != nil {
		t.Fatal(err)
	}
	if n, err := c.DBSize(); err != nil || n != 42 {
		t.Fatalf("DBSIZE %d %v", n, err)
	}
	if m, err := c.Info("server"); err != nil || m["redis_version"] != "8.10.3" {
		t.Fatalf("INFO %v %v", m, err)
	}
	if r, err := c.Do("GET", "k"); err != nil || !r.Nil {
		t.Fatalf("GET %+v %v", r, err)
	}
	r, err := c.Do("EXEC")
	if err != nil || len(r.Array) != 3 || r.Array[1].Kind != '-' || r.Array[2].Array[1].Str != "hi" {
		t.Fatalf("EXEC %+v %v", r, err)
	}
	if _, err := c.Do("NOPE", "secret-arg"); err == nil || strings.Contains(err.Error(), "secret-arg") {
		t.Fatalf("unknown: %v", err)
	}
	if err := c.Shutdown(false); err != nil {
		t.Fatalf("SHUTDOWN with closed connection: %v", err)
	}

	// DialAuth to a port nothing listens on fails cleanly.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	if _, err := DialAuth(ctx, port, pw, 500*time.Millisecond); err == nil || strings.Contains(err.Error(), "word") {
		t.Fatalf("DialAuth closed port: %v", err)
	}
}

func TestRESPProtocolErrors(t *testing.T) {
	for _, bad := range []string{"?x\r\n", "$5\r\nab\r\n", ":notanint\r\n", "+no crlf\n", "*-2\r\n"} {
		_, err := readReply(bufio.NewReader(strings.NewReader(bad)), 0)
		var se ServerError
		if err == nil || errors.As(err, &se) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if got := string(encodeCommand([]string{"SET", "k", "a\r\nb"})); got != "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$4\r\na\r\nb\r\n" {
		t.Fatalf("encode %q", got)
	}
}
