package tunnel

import (
	"bytes"
	"io"
	"regexp"
	"strings"
	"sync"
)

// redactor removes secrets from output before it reaches a log: every
// secret NextServer has handed to cloudflared (registered with add), any
// run-token-shaped string (base64 JSON, "eyJ…"), and the sign-in link.
// cloudflared is not known to print any of them; this is a second line of
// defence.
type redactor struct {
	mu      sync.Mutex
	secrets []string
}

var tokenShape = regexp.MustCompile(`eyJ[A-Za-z0-9_\-+/=]{20,}`)

func (r *redactor) add(s string) {
	s = strings.TrimSpace(s)
	if len(s) < 8 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, x := range r.secrets {
		if x == s {
			return
		}
	}
	r.secrets = append(r.secrets, s)
}

func (r *redactor) clean(line string) string {
	r.mu.Lock()
	secrets := r.secrets
	r.mu.Unlock()
	for _, s := range secrets {
		line = strings.ReplaceAll(line, s, "[redacted]")
	}
	line = tokenShape.ReplaceAllString(line, "[redacted]")
	return signInURL.ReplaceAllString(line, "[sign-in link]")
}

// writer returns an io.Writer that passes whole, cleaned lines to w.
func (r *redactor) writer(w io.Writer) io.Writer {
	return &lineWriter{fn: func(line string) {
		var b bytes.Buffer
		b.WriteString(r.clean(line))
		b.WriteByte('\n')
		w.Write(b.Bytes())
	}}
}
