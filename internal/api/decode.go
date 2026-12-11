package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
)

// Optional is a request field that distinguishes absent, null and a value.
type Optional[T any] struct {
	Set   bool // the field was present
	Null  bool // it was null
	Value T
}

// UnmarshalJSON implements json.Unmarshaler.
func (o *Optional[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(bytes.TrimSpace(b)) == "null" {
		o.Null = true
		return nil
	}
	return json.Unmarshal(b, &o.Value)
}

// sourceBody is a source as decoded from a request.
type sourceBody struct {
	Kind   string  `json:"kind"`
	Path   string  `json:"path"`
	URL    string  `json:"url"`
	Branch *string `json:"branch"`
	// TagPattern (github): follow tags matching it; null or "" follows
	// the branch.
	TagPattern *string `json:"tagPattern"`
}

// decodeBody reads a JSON object into dst. Unknown fields are ignored (the
// contract says so). An empty body decodes as {}. The body is limited to
// maxBytes.
func decodeBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) *Error {
	body := http.MaxBytesReader(w, r.Body, maxBytes)
	data, err := io.ReadAll(body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return badRequest("The request is too large.")
		}
		return badRequest("The request could not be read.")
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		data = []byte("{}")
	} else if ct := r.Header.Get("Content-Type"); ct != "" {
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil || mt != "application/json" {
			return badRequest("Send the request as JSON.")
		}
	} else {
		return badRequest("Send the request as JSON.")
	}
	if data[0] != '{' {
		return badRequest("The request must be a JSON object.")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(dst); err != nil {
		return jsonError(err)
	}
	if dec.More() {
		return badRequest("The request has extra data after the JSON object.")
	}
	if _, err := dec.Token(); err != io.EOF {
		return badRequest("The request has extra data after the JSON object.")
	}
	return nil
}

func jsonError(err error) *Error {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		field := te.Field
		if field == "" {
			return badRequest("A value in the request has the wrong type.")
		}
		m := fmt.Sprintf("“%s” should be %s.", field, describeKind(te.Type.Kind().String()))
		return badRequest(m).WithField(field, m)
	}
	var se *json.SyntaxError
	if errors.As(err, &se) || errors.Is(err, io.ErrUnexpectedEOF) {
		return badRequest("The request isn't valid JSON.")
	}
	return badRequest("The request isn't valid JSON.")
}

func describeKind(k string) string {
	switch {
	case k == "string":
		return "text"
	case k == "bool":
		return "true or false"
	case strings.HasPrefix(k, "int") || strings.HasPrefix(k, "uint") || strings.HasPrefix(k, "float"):
		return "a number"
	case k == "slice" || k == "array":
		return "a list"
	case k == "map" || k == "struct":
		return "an object"
	}
	return "a different type"
}
