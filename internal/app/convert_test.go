//go:build windows

package app

import (
	"errors"
	"testing"
	"time"

	"nextserver/internal/api"
	"nextserver/internal/engine"
	"nextserver/internal/logs"
)

func TestErrOut(t *testing.T) {
	for code, status := range map[string]int{
		engine.CodeInvalidInput: 400, engine.CodeNotFound: 404, engine.CodeNameTaken: 409, engine.CodeDomainTaken: 409,
		engine.CodeInvalidState: 409, engine.CodeDeployInProgress: 409, engine.CodeNoRelease: 409, engine.CodePortInUse: 409,
		engine.CodeSourceProblem: 422,
	} {
		err := errOut(&engine.Error{Code: code, Message: "M.", Fields: map[string]string{"f": "x"}})
		var ae *api.Error
		if !errors.As(err, &ae) || ae.Status != status || ae.Code != code || ae.Message != "M." || ae.Fields["f"] != "x" {
			t.Errorf("%s: %#v", code, err)
		}
	}
	// Internal errors stay plain, so the API logs them and answers 500.
	plain := errors.New("disk on fire")
	if err := errOut(plain); err != plain {
		t.Errorf("plain error changed: %v", err)
	}
	if err := errOut(&engine.Error{Code: engine.CodeInternal, Message: "x"}); errors.As(err, new(*api.Error)) {
		t.Errorf("internal became an API error: %v", err)
	}
	if errOut(nil) != nil {
		t.Error("nil")
	}
}

func TestLineOut(t *testing.T) {
	now := time.Now()
	for in, want := range map[string]string{"out": "out", "err": "err", "sys": "system", "?": "out", "build": "out"} {
		if got := lineOut(logs.Line{Time: now, Stream: in, Text: "x"}); got.Stream != want || got.Text != "x" || !got.Time.Equal(now) {
			t.Errorf("%s: %+v", in, got)
		}
	}
}

func TestConfigIn(t *testing.T) {
	v := "pnpm build"
	c := configIn(api.ConfigPatch{BuildCommand: api.ConfigValue{Set: true, Value: &v}, ReleaseCommand: api.ConfigValue{Set: true}})
	if c.BuildCommand == nil || *c.BuildCommand != v {
		t.Errorf("set: %v", c.BuildCommand)
	}
	if c.ReleaseCommand == nil || *c.ReleaseCommand != "" {
		t.Errorf("clear: %v", c.ReleaseCommand)
	}
	if c.InstallCommand != nil {
		t.Errorf("not given: %v", c.InstallCommand)
	}
}

func TestCheckAdminAddr(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:7080", "[::1]:7080", "localhost:1"} {
		if err := CheckAdminAddr(ok, false); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:7080", ":7080", "192.168.1.2:80", "nonsense", "127.0.0.1:99999"} {
		if err := CheckAdminAddr(bad, false); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	if err := CheckAdminAddr("0.0.0.0:7080", true); err != nil {
		t.Error(err)
	}
}
