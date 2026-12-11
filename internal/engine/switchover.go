//go:build windows

package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"nextserver/internal/docker"
	"nextserver/internal/dockerimport"
)

// Switch over and Switch back (SPEC section 14, "Switch over"). The only
// changes NextServer makes in Docker are stopping and starting containers
// and setting their restart policy, each recorded before it is made so
// Switch back can undo it.

func (e *Engine) runSwitchOver(ctx context.Context, id int64) {
	j, ok := e.loadJob(ctx, id)
	if !ok {
		return
	}
	x := j.x
	name := x.row.Site
	fail := func(code string, err error) { j.fail(ImportSwitchFailed, code, stepErr(err), err) }
	d, err := e.importDocker()
	if err != nil {
		j.begin(firstPending(x, switchOverSteps))
		fail(ImportErrDocker, err)
		return
	}
	if _, err := e.getSite(ctx, name); err != nil {
		j.begin(firstPending(x, switchOverSteps))
		fail(ImportErrStep, errf(CodeNotFound, "The site "+name+" no longer exists. Switch back to start the Docker site again."))
		return
	}

	// check: the containers are still the planned ones; the database
	// password for the copy.
	var vals dockerimport.Values
	needValues := !x.stepDone("database") && x.plan.Database != nil && !x.choices.WithoutDatabase
	if !x.stepDone("check") || needValues {
		j.begin("check")
		sc, err := e.scanner(d)
		if err == nil {
			vals, err = sc.Values(ctx, x.plan)
		}
		if err != nil {
			code := ImportErrDocker
			var ce *dockerimport.ChangedError
			if errors.As(err, &ce) {
				code = ImportErrChanged
			}
			fail(code, err)
			return
		}
		j.done("check", "")
	}

	// stop_app: web first, then background processes, as planned.
	if !x.stepDone("stop_app") {
		j.begin("stop_app")
		for _, c := range x.plan.Stop {
			if c.Role != dockerimport.RoleWeb && c.Role != dockerimport.RoleBackground {
				continue
			}
			if err := e.stopContainer(ctx, j, d, c); err != nil {
				fail(ImportErrDocker, err)
				return
			}
		}
		j.done("stop_app", "")
	}

	// database and volumes: copied again into the existing site, which
	// stops meanwhile.
	copyDB := x.plan.Database != nil && !x.choices.WithoutDatabase
	copyFiles := len(x.plan.Volumes) > 0
	if !x.stepDone("database") || !x.stepDone("volumes") {
		if (copyDB && !x.stepDone("database")) || (copyFiles && !x.stepDone("volumes")) {
			step := "database"
			if x.stepDone("database") {
				step = "volumes"
			}
			j.begin(step)
			endHold, err := e.BeginRestore(ctx, name)
			if err != nil {
				fail(ImportErrStep, err)
				return
			}
			was, err := e.stopForCopy(ctx, name)
			if was {
				// Recorded, so a resumed Switch over starts it again too.
				x.progress.SiteStopped = true
				j.save()
			}
			if err != nil {
				endHold()
				fail(ImportErrStep, err)
				return
			}
			ok := e.switchCopies(ctx, j, d, vals.DatabasePassword, copyDB, copyFiles)
			endHold()
			if x.progress.SiteStopped && !e.imp.stopping() {
				if _, err := e.StartSite(context.WithoutCancel(ctx), name); err != nil {
					e.log.Warn("start the site after the switch-over copy", "site", name, "err", err)
				}
				x.progress.SiteStopped = false
				j.save()
			}
			if !ok {
				return
			}
		} else {
			if !x.stepDone("database") {
				j.begin("database")
				j.skip("database", "There's no database to copy.")
			}
			if !x.stepDone("volumes") {
				j.begin("volumes")
				j.skip("volumes", "There are no files to copy.")
			}
		}
	}

	// stop_data: the database and Redis containers in the stop list (a
	// shared one is not in it).
	if !x.stepDone("stop_data") {
		j.begin("stop_data")
		n := 0
		for _, c := range x.plan.Stop {
			if c.Role != dockerimport.RoleDatabase && c.Role != dockerimport.RoleRedis {
				continue
			}
			if err := e.stopContainer(ctx, j, d, c); err != nil {
				fail(ImportErrDocker, err)
				return
			}
			n++
		}
		msg := ""
		if n == 0 && (x.plan.Database != nil || x.plan.Redis != nil) {
			msg = "The database and Redis containers keep running: other containers use them."
		}
		j.done("stop_data", msg)
	}

	// restart_policy: recorded already; now "no" so Docker Desktop can't
	// start them again after a reboot.
	if !x.stepDone("restart_policy") {
		j.begin("restart_policy")
		for i := range x.sw.Containers {
			c := &x.sw.Containers[i]
			if !c.Stopped || c.PolicySet {
				continue
			}
			if c.Policy != "no" {
				if err := d.UpdateRestartPolicy(ctx, c.ID, docker.RestartPolicy{Name: "no"}); err != nil {
					fail(ImportErrDocker, err)
					return
				}
			}
			c.PolicySet = true
			j.save()
		}
		j.done("restart_policy", "")
	}

	// port: wait for the sites port when a stopped container published it.
	if !x.stepDone("port") {
		j.begin("port")
		port := e.ProxyPort()
		held := false
		for _, c := range x.sw.Containers {
			for _, p := range c.Ports {
				if p == port {
					held = true
				}
			}
		}
		if !held {
			j.skip("port", "")
		} else if !e.waitProxyPort(ctx, port) {
			if ctx.Err() != nil {
				return
			}
			j.fail(ImportPortBusy, ImportErrPortBusy,
				fmt.Sprintf("Docker Desktop is still holding port %d 30 seconds after its containers stopped. Try again in a moment, or Switch back.", port), nil)
			return
		} else {
			j.done("port", "")
		}
	}

	// domains
	if !x.stepDone("domains") {
		j.begin("domains")
		if err := e.switchDomains(ctx, j); err != nil {
			fail(ImportErrStep, err)
			return
		}
		j.done("domains", "")
	}

	// reach: each name under a connected Cloudflare domain must answer as
	// this NextServer (SPEC section 19). A name that doesn't leaves the
	// import switched, with a warning.
	if !x.stepDone("reach") {
		j.begin("reach")
		names := e.checkNames(x)
		if len(names) == 0 {
			j.skip("reach", "No domain is under a domain connected to Cloudflare.")
		} else {
			checks := e.runNameChecks(ctx, names, true)
			if ctx.Err() != nil {
				return
			}
			x.sw.Checks = checks
			j.done("reach", checksMessage(checks))
		}
	}
	j.finish(ImportSwitched)
	e.log.Info("switched over from Docker", "site", name, "import", id)
}

// checkNames are the import's domains under a domain connected to
// Cloudflare: the ones the identity check can reach.
func (e *Engine) checkNames(x *importRec) []string {
	dns := e.imp.deps.DNS
	if dns == nil {
		return nil
	}
	var out []string
	for _, h := range x.choices.Domains {
		if dns.Connected(h) {
			out = append(out, h)
		}
	}
	return out
}

// runNameChecks checks each name (at once, in parallel). With wait, a
// name that does not reach NextServer yet is checked again every
// CheckPoll until CheckWait has passed; the last answer counts.
func (e *Engine) runNameChecks(ctx context.Context, names []string, wait bool) []checkRec {
	dns := e.imp.deps.DNS
	out := make([]checkRec, len(names))
	var wg sync.WaitGroup
	for i, h := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			deadline := time.Now().Add(e.imp.deps.CheckWait)
			for {
				p := dns.Check(ctx, h)
				r := checkRec{Hostname: h, OK: p == nil, CheckedAt: time.Now().UTC()}
				if p != nil {
					r.Code, r.Message, r.Details = p.Code, p.Message, p.Details
				}
				out[i] = r
				if p == nil || !wait || time.Now().After(deadline) || ctx.Err() != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(e.imp.deps.CheckPoll):
				}
			}
		}()
	}
	wg.Wait()
	for _, r := range out {
		if !r.OK {
			e.log.Warn("a domain doesn't reach NextServer after Switch over", "hostname", r.Hostname, "problem", r.Code, "details", r.Details)
		}
	}
	return out
}

// checksMessage is the reach step's line: "" when every name passed.
func checksMessage(checks []checkRec) string {
	var bad []string
	for _, c := range checks {
		if !c.OK {
			bad = append(bad, c.Hostname+" doesn't reach NextServer: "+c.Message)
		}
	}
	return strings.Join(bad, " ")
}

// CheckImport runs the domain checks of a switched import again, once per
// name (Check again, SPEC section 19), and returns the import.
func (e *Engine) CheckImport(ctx context.Context, id string) (Import, error) {
	x, err := e.loadImport(ctx, id)
	if err != nil {
		return Import{}, err
	}
	if x.row.State != ImportSwitched {
		return Import{}, errf(CodeInvalidState, "The site hasn't switched over, so there's nothing to check.")
	}
	if e.imp.busy(x.row.ID) || !e.imp.claim(x.row.ID) {
		return Import{}, errf(CodeInvalidState, "NextServer is stopping, or this import is busy.")
	}
	defer e.release(x.row.ID)
	if x, err = e.loadImport(ctx, id); err != nil {
		return Import{}, err
	}
	if x.row.State != ImportSwitched {
		return Import{}, errf(CodeInvalidState, importStateRefusal(x.row.State))
	}
	if x.iis != nil {
		if len(x.choices.Domains) == 0 {
			return Import{}, errf(CodeInvalidState, "The site has no domains to check.")
		}
		x.sw.Checks = e.iisChecks(ctx, x, false)
		if err := e.saveImport(ctx, x); err != nil {
			return Import{}, err
		}
		return x.view(), nil
	}
	names := e.checkNames(x)
	if len(names) == 0 {
		return Import{}, errf(CodeInvalidState, "None of the site's domains is under a domain connected to Cloudflare, so NextServer can't check them.")
	}
	x.sw.Checks = e.runNameChecks(ctx, names, false)
	if err := e.saveImport(ctx, x); err != nil {
		return Import{}, err
	}
	return x.view(), nil
}

// switchCopies runs the database and volume steps of Switch over while
// the site is stopped; false when it failed (recorded).
func (e *Engine) switchCopies(ctx context.Context, j *jobRun, d ImportDocker, password string, copyDB, copyFiles bool) bool {
	x := j.x
	if !x.stepDone("database") {
		j.begin("database")
		if !copyDB {
			j.skip("database", "There's no database to copy.")
		} else {
			if err := e.copyDatabase(ctx, d, x, password); err != nil {
				j.fail(ImportSwitchFailed, ImportErrStep, stepErr(err), err)
				return false
			}
			j.done("database", "")
		}
	}
	if !x.stepDone("volumes") {
		j.begin("volumes")
		n, err := e.copyVolumes(ctx, d, x, true)
		if err != nil {
			j.fail(ImportSwitchFailed, ImportErrStep, stepErr(err), err)
			return false
		}
		if n == 0 {
			j.skip("volumes", "No volumes were chosen for copying.")
		} else {
			msg := skippedMessage(x.progress.Skipped)
			if len(x.progress.Previous) > 0 {
				msg = strings.TrimSpace(msg + " The files the site had before are kept in " + x.progress.Previous[len(x.progress.Previous)-1] + ".")
			}
			j.done("volumes", msg)
		}
	}
	return true
}

// switchCtrOf returns the record of container id, adding it.
func (x *importRec) switchCtrOf(c dockerimport.StopContainer) *switchCtr {
	for i := range x.sw.Containers {
		if x.sw.Containers[i].ID == c.ContainerID {
			return &x.sw.Containers[i]
		}
	}
	x.sw.Containers = append(x.sw.Containers, switchCtr{ID: c.ContainerID, Name: c.Container, Role: c.Role})
	return &x.sw.Containers[len(x.sw.Containers)-1]
}

// stopContainer records the container's restart policy, whether it ran
// and the host ports it published (once, before any change), then stops
// it.
func (e *Engine) stopContainer(ctx context.Context, j *jobRun, d ImportDocker, c dockerimport.StopContainer) error {
	rec := j.x.switchCtrOf(c)
	if !rec.Recorded {
		det, err := d.InspectContainer(ctx, c.ContainerID)
		if err != nil {
			return err
		}
		rec.Policy = det.HostConfig.RestartPolicy.Name
		if rec.Policy == "" {
			rec.Policy = "no"
		}
		rec.PolicyRetries = det.HostConfig.RestartPolicy.MaximumRetryCount
		rec.WasRunning = det.State.Running
		rec.Ports = publishedPorts(det)
		rec.Recorded = true
		j.save()
	}
	if err := d.Stop(ctx, c.ContainerID, e.imp.deps.StopGrace); err != nil {
		return err
	}
	rec.Stopped = true
	j.save()
	e.log.Info("stopped a Docker container", "container", c.Container, "role", c.Role)
	return nil
}

// publishedPorts are the host ports a container publishes.
func publishedPorts(d docker.ContainerDetails) []int {
	seen := map[int]bool{}
	var out []int
	add := func(m map[string][]docker.PortBinding) {
		for _, bs := range m {
			for _, b := range bs {
				if p, err := strconv.Atoi(b.HostPort); err == nil && p > 0 && !seen[p] {
					seen[p] = true
					out = append(out, p)
				}
			}
		}
	}
	add(d.HostConfig.PortBindings)
	add(d.NetworkSettings.Ports)
	return out
}

// waitProxyPort tries to make the proxy listen on port for up to PortWait.
func (e *Engine) waitProxyPort(ctx context.Context, port int) bool {
	deadline := time.Now().Add(e.imp.deps.PortWait)
	for {
		if p := e.Proxy(); p.Listening && p.Port == port {
			return true
		}
		if err := e.SetProxyPort(ctx, port); err == nil {
			e.log.Info("the sites port is free after the Docker containers stopped", "port", port)
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(e.imp.deps.PortPoll):
		}
	}
}

// stopForCopy stops the site's processes and waits until they are down;
// it reports whether the site was running.
func (e *Engine) stopForCopy(ctx context.Context, name string) (bool, error) {
	s, err := e.GetSite(ctx, name)
	if err != nil {
		return false, err
	}
	was := false
	switch s.State {
	case StateStopped:
		return false, nil
	case StateRunning, StateStarting, StateCrashed:
		was = s.State != StateCrashed
		if _, err := e.StopSite(ctx, name); err != nil {
			return false, err
		}
	}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		s, err := e.GetSite(ctx, name)
		if err != nil {
			return was, err
		}
		if s.State == StateStopped || s.State == StateCrashed {
			return was, nil
		}
		if time.Now().After(deadline) {
			return was, errf(CodeInvalidState, "The site didn't stop within 3 minutes, so its data wasn't copied.")
		}
		select {
		case <-ctx.Done():
			return was, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// switchDomains attaches the import's domains to the site and moves each
// one's DNS record when it points at another Cloudflare tunnel of a
// domain NextServer is connected to; for the others it records the one
// change the user makes.
func (e *Engine) switchDomains(ctx context.Context, j *jobRun) error {
	x := j.x
	name := x.row.Site
	site, err := e.GetSite(ctx, name)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, d := range site.Domains {
		have[d] = true
	}
	var add []string
	for _, d := range x.choices.Domains {
		if !have[d] {
			add = append(add, d)
		}
	}
	if len(add) > 0 {
		all := append(append([]string{}, site.Domains...), add...)
		if _, err := e.UpdateSite(ctx, name, UpdateSiteRequest{Domains: &all}); err != nil {
			return err
		}
		for _, d := range add {
			if !containsString(x.sw.Domains, d) {
				x.sw.Domains = append(x.sw.Domains, d)
			}
		}
		j.save()
	}
	x.sw.Hints = nil
	dns := e.imp.deps.DNS
	for _, host := range x.choices.Domains {
		rec := x.dnsOf(host)
		if rec != nil && rec.Repointed {
			continue
		}
		if dns != nil {
			if rec == nil {
				target, ok, err := dns.ForeignTunnelRecord(ctx, host)
				if err != nil {
					e.log.Info("look at a domain's DNS record", "hostname", host, "err", err)
				}
				if ok {
					x.sw.DNS = append(x.sw.DNS, dnsRec{Hostname: host, Target: target})
					rec = &x.sw.DNS[len(x.sw.DNS)-1]
					j.save() // the original target is recorded before the change
				} else if dns.Connected(host) {
					// No record of its own, but a wildcard catches it (SPEC
					// section 19): give it NextServer's own record. The
					// wildcard is never changed.
					wild, content, wok, werr := dns.WildcardOnly(ctx, host)
					if werr != nil {
						e.log.Info("look for a wildcard covering a domain", "hostname", host, "err", werr)
					}
					if wok {
						x.sw.DNS = append(x.sw.DNS, dnsRec{Hostname: host, Target: content, Wildcard: wild})
						rec = &x.sw.DNS[len(x.sw.DNS)-1]
						j.save() // recorded before the change, so Switch back removes it
					}
				}
			}
			if rec != nil && rec.Wildcard != "" {
				if err := dns.Route(ctx, name, host); err != nil {
					return &Error{Code: CodeInvalidState, Message: "Cloudflare refused NextServer's record for " + host + " (only the wildcard " + rec.Wildcard + " covers it now). Try again, or route it on the site's Internet tab.", Err: err}
				}
				rec.Repointed = true
				j.save()
				continue
			}
			if rec != nil {
				if err := dns.Repoint(ctx, name, host, rec.Target); err != nil {
					return &Error{Code: CodeInvalidState, Message: "Cloudflare refused to move " + host + " to NextServer's tunnel. Try again, or change the record in Cloudflare.", Err: err}
				}
				rec.Repointed = true
				j.save()
				continue
			}
		}
		x.sw.Hints = append(x.sw.Hints, fmt.Sprintf("Point %s at this PC: change its DNS record or reverse proxy so it reaches NextServer's sites port (%d), or make it public on the site's Internet tab.", host, e.ProxyPort()))
	}
	j.save()
	return nil
}

func (x *importRec) dnsOf(host string) *dnsRec {
	for i := range x.sw.DNS {
		if x.sw.DNS[i].Hostname == host {
			return &x.sw.DNS[i]
		}
	}
	return nil
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// runSwitchBack undoes Switch over: the domains (and DNS records), the
// restart policies, then the containers are started (database and Redis
// first). The site and its data stay.
func (e *Engine) runSwitchBack(ctx context.Context, id int64) {
	j, ok := e.loadJob(ctx, id)
	if !ok {
		return
	}
	x := j.x
	name := x.row.Site
	fail := func(code string, err error) { j.fail(ImportSwitchBackFailed, code, stepErr(err), err) }
	d, err := e.importDocker()
	if err != nil {
		j.begin(firstPending(x, switchBackSteps))
		fail(ImportErrDocker, err)
		return
	}

	if !x.stepDone("domains") {
		j.begin("domains")
		if err := e.switchBackDomains(ctx, j); err != nil {
			fail(ImportErrStep, err)
			return
		}
		j.done("domains", "")
	}

	if !x.stepDone("restart_policy") {
		j.begin("restart_policy")
		for i := range x.sw.Containers {
			c := &x.sw.Containers[i]
			if !c.PolicySet {
				continue
			}
			p := docker.RestartPolicy{Name: c.Policy}
			if p.Name == "on-failure" {
				p.MaximumRetryCount = c.PolicyRetries
			}
			if c.Policy != "no" {
				if err := d.UpdateRestartPolicy(ctx, c.ID, p); err != nil {
					fail(ImportErrDocker, err)
					return
				}
			}
			c.PolicySet = false
			j.save()
		}
		j.done("restart_policy", "")
	}

	if !x.stepDone("start") {
		j.begin("start")
		port, listening := e.ProxyPort(), e.Proxy().Listening
		for _, c := range x.sw.Containers {
			if !c.Stopped || !c.WasRunning || !listening {
				continue
			}
			for _, p := range c.Ports {
				if p == port {
					fail(ImportErrStep, errf(CodeInvalidState, fmt.Sprintf(
						"The Docker container %s needs port %d, which NextServer's sites now use. Change NextServer's sites port in Settings, then try again.", c.Name, port)))
					return
				}
			}
		}
		// Database and Redis first, then the app in reverse stop order.
		order := make([]int, 0, len(x.sw.Containers))
		for i, c := range x.sw.Containers {
			if c.Role == dockerimport.RoleDatabase || c.Role == dockerimport.RoleRedis {
				order = append(order, i)
			}
		}
		for i := len(x.sw.Containers) - 1; i >= 0; i-- {
			if c := x.sw.Containers[i]; c.Role != dockerimport.RoleDatabase && c.Role != dockerimport.RoleRedis {
				order = append(order, i)
			}
		}
		for _, i := range order {
			c := &x.sw.Containers[i]
			if !c.Stopped {
				continue
			}
			if c.WasRunning {
				if err := d.Start(ctx, c.ID); err != nil {
					fail(ImportErrDocker, err)
					return
				}
				e.log.Info("started a Docker container again", "container", c.Name, "role", c.Role)
			}
			c.Stopped = false
			j.save()
		}
		j.done("start", "")
	}
	// Everything is undone: forget what Switch over changed.
	x.sw = switchRec{}
	j.finish(ImportImported)
	e.log.Info("switched back to Docker", "site", name, "import", id)
}

// switchBackDomains restores repointed DNS records and detaches the
// domains Switch over attached.
func (e *Engine) switchBackDomains(ctx context.Context, j *jobRun) error {
	x := j.x
	name := x.row.Site
	dns := e.imp.deps.DNS
	site, siteErr := e.GetSite(ctx, name)
	for i := range x.sw.DNS {
		r := &x.sw.DNS[i]
		if !r.Repointed || r.Restored {
			continue
		}
		if dns == nil {
			return errf(CodeInvalidState, "Cloudflare isn't available, so the DNS record of "+r.Hostname+" can't be put back.")
		}
		if r.Wildcard != "" {
			// NextServer's own record goes; the wildcard answers again.
			if err := dns.Unroute(ctx, name, r.Hostname); err != nil {
				return &Error{Code: CodeInvalidState, Message: "Cloudflare refused to remove NextServer's record for " + r.Hostname + ". Try again, or remove it in Cloudflare.", Err: err}
			}
			r.Restored = true
			j.save()
			continue
		}
		if err := dns.Restore(ctx, name, r.Hostname, r.Target); err != nil {
			return &Error{Code: CodeInvalidState, Message: "Cloudflare refused to point " + r.Hostname + " back at " + r.Target + ". Try again, or change the record in Cloudflare.", Err: err}
		}
		r.Restored = true
		j.save()
	}
	if siteErr == nil && len(x.sw.Domains) > 0 {
		keep := []string{}
		for _, d := range site.Domains {
			if !containsString(x.sw.Domains, d) {
				keep = append(keep, d)
			}
		}
		if len(keep) != len(site.Domains) {
			if _, err := e.UpdateSite(ctx, name, UpdateSiteRequest{Domains: &keep}); err != nil {
				return err
			}
			if dns != nil {
				dns.SiteChanged(name, keep)
			}
		}
	}
	x.sw.Domains = nil
	x.sw.Hints = nil
	j.save()
	return nil
}
