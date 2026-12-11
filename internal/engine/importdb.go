//go:build windows

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"nextserver/internal/dockerimport"
)

// Databases reached by address (SPEC section 20): setting up an empty
// database in place of an address no container publishes, and copying the
// database from Docker again for a site imported from Docker whose app
// can't reach its database.

// DockerDatabase is GET /api/sites/{name}/docker-database: the Postgres
// container on this PC that the site's Docker app uses, found by a fresh
// scan of the import's compose project.
type DockerDatabase struct {
	// Database is the container and database the copy would read, with its
	// checks; nil when no container matches.
	Database *dockerimport.Database `json:"database"`
	// Address is the setting that names a server by address no container
	// publishes; nil when Database is set or there is none.
	Address *dockerimport.DatabaseAddress `json:"address"`
}

// noImportRecord refuses a site that has no import record: it was not
// imported from Docker, or "Done with Docker" forgot the record.
func noImportRecord() error {
	return errf(CodeNotFound, "This site has no import from Docker, so there's no Docker database to copy.")
}

// DockerDatabase scans the compose project the site was imported from for
// its database (by container name, or by the port it publishes).
func (e *Engine) DockerDatabase(ctx context.Context, site string) (DockerDatabase, error) {
	if _, err := e.getSite(ctx, site); err != nil {
		return DockerDatabase{}, err
	}
	x, err := e.importOfSite(ctx, site)
	if err != nil {
		return DockerDatabase{}, err
	}
	if x == nil || x.iis != nil {
		return DockerDatabase{}, noImportRecord()
	}
	d, err := e.importDocker()
	if err != nil {
		return DockerDatabase{}, err
	}
	sc, err := e.scanner(d)
	if err != nil {
		return DockerDatabase{}, err
	}
	fresh, err := sc.Database(ctx, x.row.Project)
	if err != nil {
		return DockerDatabase{}, dockerErr(err)
	}
	return DockerDatabase{Database: fresh.Plan.Database, Address: fresh.Plan.DatabaseAddress}, nil
}

// CopyDockerDatabase runs the import's database copy for the site again
// ("Copy the database from Docker"): the project is scanned again, the
// database it finds is copied into the site's database (made if needed),
// the settings that pointed at the old database point at it, and the
// import record keeps the database, so Switch over copies it again. It
// runs while the request waits; deploys of the site wait for it. Nothing
// in Docker changes.
func (e *Engine) CopyDockerDatabase(ctx context.Context, site string) (DockerDatabase, error) {
	if _, err := e.getSite(ctx, site); err != nil {
		return DockerDatabase{}, err
	}
	x, err := e.importOfSite(ctx, site)
	if err != nil {
		return DockerDatabase{}, err
	}
	if x == nil || x.iis != nil {
		return DockerDatabase{}, noImportRecord()
	}
	switch x.row.State {
	case ImportImporting, ImportSwitching, ImportSwitchingBack:
		return DockerDatabase{}, errf(CodeInvalidState, importStateRefusal(x.row.State))
	}
	if !e.imp.claim(x.row.ID) {
		return DockerDatabase{}, errf(CodeInvalidState, "NextServer is stopping, or this import is busy.")
	}
	defer e.release(x.row.ID)
	dbs := e.imp.deps.Database
	if dbs == nil {
		return DockerDatabase{}, errf(CodeInvalidState, "The built-in database server isn't available in this NextServer.")
	}
	if !dbs.Running() {
		return DockerDatabase{}, errf(CodeInvalidState, "The built-in database server isn't running. Turn it on in Settings, Database, then try again.")
	}
	d, err := e.importDocker()
	if err != nil {
		return DockerDatabase{}, err
	}
	sc, err := e.scanner(d)
	if err != nil {
		return DockerDatabase{}, err
	}
	fresh, err := sc.Database(ctx, x.row.Project)
	if err != nil {
		return DockerDatabase{}, dockerErr(err)
	}
	out := DockerDatabase{Database: fresh.Plan.Database, Address: fresh.Plan.DatabaseAddress}
	db := fresh.Plan.Database
	switch {
	case db == nil:
		msg := "No Docker container on this PC holds this site's database."
		if a := fresh.Plan.DatabaseAddress; a != nil {
			msg = a.Message
		}
		return out, errf(CodeInvalidState, msg)
	case db.Verdict != dockerimport.DBOK:
		return out, errf(CodeInvalidState, sentence(db.Reason, "The Docker database can't be copied."))
	case x.plan.Web != nil && (fresh.Plan.Web == nil || fresh.Plan.Web.ContainerID != x.plan.Web.ContainerID):
		return out, errf(CodeDockerChanged, "The Docker site changed since it was imported, so NextServer can't tell which database is the site's.")
	}

	endHold, err := e.BeginRestore(ctx, site)
	if err != nil {
		return out, err
	}
	defer endHold()

	// The record now plans the database as a normal import would have.
	x.plan.Database = db
	x.plan.DatabaseAddress = nil
	x.plan.Settings = fresh.Plan.Settings
	x.plan.Stop = fresh.Plan.Stop
	x.plan.Containers = fresh.Plan.Containers
	x.plan.Fingerprint = fresh.Plan.Fingerprint
	x.choices.WithoutDatabase, x.choices.EmptyDatabase = false, false
	planJSON, err := json.Marshal(x.plan)
	if err != nil {
		return out, err
	}
	x.row.Plan = string(planJSON)
	if err := e.st.SetImportPlan(context.WithoutCancel(ctx), x.row.ID, x.row.Plan); err != nil {
		return out, err
	}
	copyErr := e.copyDockerDatabase(ctx, d, x, fresh.Password)
	if err := e.saveImport(ctx, x); err != nil && copyErr == nil {
		copyErr = err
	}
	if copyErr != nil {
		return out, copyErr
	}
	e.log.Info("copied the database from Docker again", "site", site, "import", x.row.ID, "container", db.Container)
	return out, nil
}

// copyDockerDatabase makes the site's database (or points the setting at
// the one it has), sets the replaced settings and copies the data.
func (e *Engine) copyDockerDatabase(ctx context.Context, d ImportDocker, x *importRec, password string) error {
	dbs := e.imp.deps.Database
	name := x.row.Site
	key := databaseKey(x.plan)
	has, err := dbs.HasDatabase(ctx, name)
	if err != nil {
		return err
	}
	if !has {
		if err := dbs.Create(ctx, name, key); err != nil {
			return err
		}
		x.progress.DatabaseCreated = true
	} else {
		u, err := dbs.URL(ctx, name)
		if err != nil {
			return err
		}
		if _, _, err := e.PatchEnv(ctx, name, EnvPatch{Set: map[string]string{key: u}}); err != nil {
			return err
		}
	}
	if err := e.setReplaced(ctx, x, dockerimport.ReplaceDatabase); err != nil {
		return err
	}
	return e.copyDatabase(ctx, d, x, password)
}

// emptyDatabase sets up an empty database for an import whose postgres
// setting names a server by address no container publishes (the review's
// "Set up an empty database"): the setting, and for a host setting its
// user, password, name and port settings, point at it.
func (e *Engine) emptyDatabase(ctx context.Context, x *importRec) error {
	dbs := e.imp.deps.Database
	if dbs == nil {
		return errf(CodeInvalidState, "The built-in database server isn't available in this NextServer.")
	}
	if !dbs.Running() {
		return errf(CodeInvalidState, "The built-in database server isn't running. Turn it on in Settings, Database, then try again.")
	}
	a := x.plan.DatabaseAddress
	name := x.row.Site
	key := a.Setting
	if a.Form != dockerimport.FormURL {
		key = "DATABASE_URL"
		for _, st := range x.plan.Settings {
			if strings.EqualFold(st.Name, "DATABASE_URL") {
				key = "NEXTSERVER_DATABASE_URL"
			}
		}
	}
	has, err := dbs.HasDatabase(ctx, name)
	if err != nil {
		return err
	}
	if !has {
		if err := dbs.Create(ctx, name, key); err != nil {
			return err
		}
		x.progress.DatabaseCreated = true
	}
	u, err := dbs.URL(ctx, name)
	if err != nil {
		return err
	}
	set := map[string]string{key: u}
	switch a.Form {
	case dockerimport.FormHostPort:
		set[a.Setting] = fmt.Sprintf("127.0.0.1:%d", dbs.Port())
	case dockerimport.FormHost:
		set[a.Setting] = "127.0.0.1"
	}
	if len(a.Parts) > 0 {
		parts, err := databaseParts(u)
		if err != nil {
			return err
		}
		for n, kind := range a.Parts {
			set[n] = parts[kind]
		}
	}
	_, _, err = e.PatchEnv(ctx, name, EnvPatch{Set: set})
	return err
}
