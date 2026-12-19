package backup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"wisp/internal/secrets"
	"wisp/internal/store"
)

var errNotExist = os.ErrNotExist

// withDestination runs fn with dest usable: for a network folder it signs
// in with the stored sign-in first and disconnects afterwards. Only one
// network connection is made at a time.
func (m *Manager) withDestination(ctx context.Context, dest Destination, fn func() error) error {
	if !dest.Network {
		return fn()
	}
	m.netMu.Lock()
	defer m.netMu.Unlock()
	user, pw, ok, err := m.credentials(ctx, dest.Server)
	if err != nil {
		return err
	}
	if !ok {
		return problem(CodeSignInMissing, "Save the network sign-in for "+dest.Server+" first.")
	}
	disconnect, err := m.o.Network.Connect(dest.Share, user, pw)
	if err != nil {
		m.log.Info("network sign-in failed", "server", dest.Server, "err", err)
		return connectProblem(err, dest.Server)
	}
	defer func() {
		if err := disconnect(); err != nil {
			m.log.Warn("disconnect the network folder", "share", dest.Share, "err", err)
		}
	}()
	return fn()
}

// serverProblem says why the server database db lives on cannot be used,
// or nil.
func (m *Manager) serverProblem(db string) *Problem {
	state := m.o.Postgres.ServerState()
	if ds, ok := m.o.Postgres.(DatabaseServers); ok && db != "" {
		state = ds.DatabaseServerState(db)
	}
	switch state {
	case "running":
		return nil
	case "off":
		return problem(CodeServerOff, "The built-in database server is turned off.")
	case "crashed":
		return problem(CodeServerOff, "The built-in database server has crashed.")
	case "failed", "runtime_missing":
		return problem(CodeServerOff, "The built-in database server couldn't start.")
	}
	return problem(CodeServerOff, "The built-in database server isn't running.")
}

// prepareDir makes sure the destination folder exists. For a local folder
// the drive itself must be there.
func prepareDir(dest Destination) error {
	if !dest.Network {
		root := filepath.VolumeName(dest.Path) + `\`
		if _, err := os.Stat(root); err != nil {
			return problem(CodeNotFound, "Drive "+strings.TrimSuffix(root, `\`)+" isn't there. Plug it in, or choose another folder.")
		}
	}
	if err := os.MkdirAll(dest.Path, 0o755); err != nil {
		return writeProblem(err, dest.Path)
	}
	return nil
}

// stagingProblem explains a failure to write in the local staging folder.
func stagingProblem(err error) *Problem {
	switch errnoOf(err) {
	case errDiskFull, errHandleDiskFull:
		return problem(CodeDiskFull, "There isn't enough free space on this PC to make the backup.")
	}
	return problem(CodePackFailed, "The backup couldn't be written on this PC.")
}

// workDir makes a fresh folder in staging for one job.
func (m *Manager) workDir(prefix string) (string, error) {
	staging := m.o.Layout.BackupStaging()
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return "", err
	}
	var rnd [6]byte
	rand.Read(rnd[:])
	dir := filepath.Join(staging, prefix+"-"+hex.EncodeToString(rnd[:]))
	return dir, os.Mkdir(dir, 0o700)
}

// settingsPayload is the plaintext of settings.nxsx. Never log it.
type settingsPayload struct {
	Format  string            `json:"format"`
	Version int               `json:"version"`
	Site    string            `json:"site"`
	Env     map[string]string `json:"env"`
}

const settingsFormat = "wisp-site-settings"

// ---- backup -------------------------------------------------------------------

// backup runs one backup of j's site and records it as a run of kind.
// only limits the parts (nil: everything the site has; the site part is
// always in). It returns the run.
func (m *Manager) backup(ctx context.Context, j *job, kind string, only []string) store.BackupRun {
	run, err := m.o.Store.AddBackupRun(context.WithoutCancel(ctx), store.BackupRun{Site: j.site, Kind: kind, Status: store.BackupRunning, StartedAt: m.now()})
	if err != nil {
		m.log.Error("record backup start", "site", j.site, "err", err)
		return store.BackupRun{Site: j.site, Kind: kind, Status: store.BackupFailed, ErrorCode: CodePackFailed, Error: "The backup couldn't be recorded."}
	}
	t0 := time.Now()
	var mt meta
	p := m.doBackup(ctx, j, &run, only, &mt)
	run.FinishedAt = m.now()
	if p != nil {
		run.Status, run.ErrorCode, run.Error = store.BackupFailed, p.Code, p.Message
		mt.Parts = nil
		m.log.Warn("backup failed", "site", j.site, "kind", kind, "code", p.Code, "reason", p.Message)
	} else {
		run.Status = store.BackupSucceeded
		m.log.Info("backup done", "site", j.site, "kind", kind, "file", run.File, "bytes", run.SizeBytes, "parts", mt.Parts, "ms", time.Since(t0).Milliseconds())
	}
	b, _ := json.Marshal(mt)
	run.Meta = string(b)
	if err := m.o.Store.UpdateBackupRun(context.WithoutCancel(ctx), run); err != nil {
		m.log.Error("record backup result", "site", j.site, "err", err)
	}
	return run
}

func (m *Manager) doBackup(ctx context.Context, j *job, run *store.BackupRun, only []string, mt *meta) *Problem {
	s, err := m.o.Store.GetSiteByName(ctx, j.site)
	if err != nil {
		return problem(CodeNotFound, "This site no longer exists.")
	}
	own, err := m.siteOverride(ctx, s.ID)
	if err != nil {
		return problem(CodePackFailed, "The backup settings couldn't be read.")
	}
	eff, err := m.settingsOf(ctx, s.ID)
	if err != nil {
		return problem(CodePackFailed, "The backup settings couldn't be read.")
	}
	dest, msg := m.parseDestination(eff.Destination)
	run.Destination = dest.Path
	if msg != "" {
		run.Destination = eff.Destination
		return problem(CodeNotFound, msg)
	}
	want := func(part string) bool { return only == nil || slices.Contains(only, part) }
	dbRec, err := m.o.Store.GetSiteDatabase(ctx, s.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return problem(CodePackFailed, "The backup settings couldn't be read.")
	}
	db := dbRec.Name
	if !want(PartDatabase) {
		db = ""
	}
	run.Database = db
	redisOn := false
	if r, err := m.o.Store.GetSiteRedis(ctx, s.ID); err == nil {
		redisOn = r.Enabled && want(PartRedis)
	}
	if db != "" {
		if p := m.serverProblem(db); p != nil {
			return p
		}
	}
	// A safety backup runs inside a restore, which shows its own step.
	step := func(st string) {
		if run.Kind != KindSafety {
			m.setStep(j, st)
		}
	}
	work, err := m.workDir("backup")
	if err != nil {
		return stagingProblem(err)
	}
	defer os.RemoveAll(work)
	stamp := run.StartedAt
	if stamp.IsZero() {
		stamp = m.now()
	}
	mf := &Manifest{Format: archiveFormat, Version: archiveVersion, WISP: m.o.Version, Site: s.Name, Kind: run.Kind, CreatedAt: stamp.UTC()}

	// 1. Redis, then the database right after it, so the two are close.
	rdb := filepath.Join(work, "redis.rdb")
	hasRedis := false
	if redisOn {
		step(StepRedis)
		ok, err := m.o.Sites.SnapshotRedis(ctx, s.Name, rdb)
		if err != nil {
			m.log.Warn("redis snapshot", "site", s.Name, "err", err)
			if ctx.Err() != nil {
				return problem(CodeInterrupted, "The backup was stopped before it finished.")
			}
			return problem(CodeRedisFailed, "Redis couldn't be saved. Details are in the service log.")
		}
		hasRedis = ok
		if ok {
			mf.Redis = m.o.RedisVersion
		}
	}
	dump := filepath.Join(work, "database.dump")
	if db != "" {
		step(StepDump)
		if err := m.o.Postgres.Dump(ctx, db, dump); err != nil {
			m.log.Warn("pg_dump", "database", db, "err", err)
			if p := m.serverProblem(db); p != nil {
				return p
			}
			if strings.Contains(strings.ToLower(err.Error()), "no space") {
				return stagingProblem(&NetError{Code: errDiskFull})
			}
			if ctx.Err() != nil {
				return problem(CodeInterrupted, "The backup was stopped before it finished.")
			}
			return problem(CodeDumpFailed, "The database couldn't be saved. Details are in the service log.")
		}
		step(StepCheck)
		if _, err := m.o.Postgres.CheckArchive(ctx, dump); err != nil {
			m.log.Warn("pg_restore --list", "database", db, "err", err)
			return problem(CodeCheckFailed, "The saved copy of the database couldn't be read back, so it wasn't kept.")
		}
		mf.Database, mf.Postgres, mf.DatabaseEnvKey = db, m.o.PostgresVersion, dbRec.EnvKey
		if dd, ok := m.o.Postgres.(DatabaseDetailer); ok {
			if v, packs, err := dd.DatabaseDetails(ctx, db); err == nil {
				if v != "" {
					mf.Postgres = v
				}
				mf.Packs = packs
			}
		}
	}

	// 2. Settings, sealed with the backup password.
	var sealed []byte
	if want(PartSettings) {
		step(StepSettings)
		vars, err := m.o.Sites.Settings(ctx, s.Name)
		if err != nil {
			m.log.Warn("read the settings for a backup", "site", s.Name, "err", err)
			return problem(CodePackFailed, "The site's settings couldn't be read.")
		}
		if len(vars) > 0 {
			pw, sp, ok, err := m.password(ctx)
			if err != nil {
				m.log.Warn("read the backup password", "err", err)
				return problem(CodePackFailed, "The backup password couldn't be read.")
			}
			if !ok {
				mf.Warnings = append(mf.Warnings, "Settings aren't in this backup because no backup password is set.")
			} else {
				plain, _ := json.Marshal(settingsPayload{Format: settingsFormat, Version: 1, Site: s.Name, Env: vars})
				sealed, err = secrets.SealExport(plain, pw, m.o.Export)
				clear(plain)
				if err != nil {
					return problem(CodePackFailed, "The settings couldn't be encrypted.")
				}
				mf.KeySalt, mf.KeyID = sp.Salt, sp.KeyID
			}
		}
	}

	// 3. The configuration.
	cfg, err := m.siteConfigOf(ctx, s)
	if err != nil {
		return problem(CodePackFailed, "The site's configuration couldn't be read.")
	}
	cfgJSON, _ := json.MarshalIndent(cfg, "", "  ")

	// 4. One file in staging: parts, storage, manifest.
	name := SiteFileName(s.Name, stamp)
	staged := filepath.Join(work, name)
	pk, err := newPacker(staged, mf)
	if err != nil {
		return stagingProblem(err)
	}
	err = nil
	if db != "" {
		err = pk.addFile(PartDatabase, dump)
	}
	if err == nil && hasRedis {
		err = pk.addFile(PartRedis, rdb)
	}
	if err == nil && sealed != nil {
		err = pk.addBytes(PartSettings, sealed)
	}
	if err == nil {
		err = pk.addBytes(PartSite, cfgJSON)
	}
	if _, serr := os.Stat(m.o.Layout.SiteStorage(s.Name)); err == nil && serr == nil && !own.ExcludeStorage && want(PartStorage) {
		step(StepStorage)
		err = pk.addStorage(m.o.Layout.SiteStorage(s.Name))
		if err != nil {
			pk.abort()
			m.log.Warn("read the storage folder", "site", s.Name, "err", err)
			if errnoOf(err) == errDiskFull || errnoOf(err) == errHandleDiskFull {
				return stagingProblem(err)
			}
			return problem(CodePackFailed, "A file in the storage folder couldn't be read to the end. Details are in the service log.")
		}
	}
	if err != nil {
		pk.abort()
		return stagingProblem(err)
	}
	step(StepPack)
	if err := pk.Close(); err != nil {
		return stagingProblem(err)
	}
	// Check the finished file against its own manifest before it leaves.
	step(StepCheck)
	a, err := openArchive(staged)
	if err == nil {
		err = a.verify(a.mf.PartNames())
		a.Close()
	}
	if err != nil {
		m.log.Warn("check the backup file", "site", s.Name, "err", err)
		return problem(CodeCheckFailed, "The backup file couldn't be read back, so it wasn't kept.")
	}
	size, sum, err := hashFile(staged)
	if err != nil {
		return stagingProblem(err)
	}
	run.SizeBytes, run.SHA256 = size, sum
	mt.Parts, mt.Warnings = mf.PartNames(), warningsOf(mf)

	// 5. Connect (network), copy, check, retention, disconnect.
	if dest.Network {
		step(StepConnect)
	}
	err = m.withDestination(ctx, dest, func() error {
		step(StepCopy)
		if err := prepareDir(dest); err != nil {
			return err
		}
		// Two backups in one second get distinct names.
		final := name
		for i := 0; i < 60; i++ {
			if _, err := os.Lstat(filepath.Join(dest.Path, final)); errors.Is(err, os.ErrNotExist) {
				break
			}
			stamp = stamp.Add(time.Second)
			final = SiteFileName(s.Name, stamp)
		}
		if err := copyIn(staged, dest.Path, final, nil, sum); err != nil {
			m.log.Warn("copy the backup", "site", s.Name, "dest", dest.Path, "err", err)
			return writeProblem(err, dest.Path)
		}
		run.File = final
		step(StepRetention)
		olddb, _ := m.siteDB(ctx, s.ID)
		deleted, err := applyRetention(dest.Path, s.Name, olddb, run.Kind, eff.Keep)
		if len(deleted) > 0 {
			m.log.Info("old backups removed", "site", s.Name, "files", deleted)
		}
		if err != nil {
			m.log.Warn("remove old backups", "site", s.Name, "err", err)
		}
		return nil
	})
	if err != nil {
		var p *Problem
		if errors.As(err, &p) {
			return p
		}
		m.log.Warn("backup destination", "site", s.Name, "err", err)
		return problem(CodeCopyFailed, "The backup couldn't be copied to "+dest.Path+".")
	}
	return nil
}

// ---- reading a file -------------------------------------------------------------

// parsePath checks a full path to a backup file chosen by the user.
func (m *Manager) parsePath(raw string) (Destination, string, string) {
	p := strings.TrimSpace(raw)
	const msg = `Enter the full path of a .wispbak file, like D:\Backups\wisp-shop-20261115T030000Z.wispbak.`
	p = strings.ReplaceAll(p, "/", `\`)
	i := strings.LastIndex(p, `\`)
	if i <= 0 {
		return Destination{}, "", msg
	}
	name := p[i+1:]
	if _, _, ok := parseAnySiteFileName(name); !ok {
		return Destination{}, "", msg
	}
	dest, dmsg := m.parseDestination(p[:i])
	if dmsg != "" {
		return Destination{}, "", dmsg
	}
	return dest, name, ""
}

// source says where a restore's file is: the site's destination and one of
// its files, or a path the user chose.
func (m *Manager) source(ctx context.Context, s store.Site, file, path string) (Destination, string, *Error) {
	if path != "" {
		dest, name, msg := m.parsePath(path)
		if msg != "" {
			return Destination{}, "", invalidInput(map[string]string{"path": msg})
		}
		return dest, name, nil
	}
	db, _ := m.siteDB(ctx, s.ID)
	_, okSite := parseSiteFileName(s.Name, file)
	if !okSite && (db == "" || !ValidFileName(db, file)) {
		return Destination{}, "", invalidInput(map[string]string{"file": "Choose one of this site's backups."})
	}
	eff, err := m.settingsOf(ctx, s.ID)
	if err != nil {
		return Destination{}, "", invalidState("The backup settings couldn't be read.")
	}
	dest, msg := m.parseDestination(eff.Destination)
	if msg != "" {
		return Destination{}, "", invalidState(msg)
	}
	return dest, file, nil
}

// openSettings opens a sealed settings part: with the stored password when
// the file's key identifier matches it, else with typed. The returned
// state is SettingsReady, SettingsPasswordNeeded or SettingsWrongPassword
// (earlier: a password is set here, but not the one the file was made
// with). vars is nil unless ready.
func (m *Manager) openSettings(ctx context.Context, mf *Manifest, sealed []byte, typed string) (vars map[string]string, state string, earlier bool, err error) {
	match, err := m.storedMatches(ctx, mf.KeySalt, mf.KeyID)
	if err != nil {
		return nil, "", false, err
	}
	pw := typed
	if match {
		pw, _, _, err = m.password(ctx)
		if err != nil {
			return nil, "", false, err
		}
	} else {
		ps, err := m.Password(ctx)
		if err != nil {
			return nil, "", false, err
		}
		earlier = ps.Set
		if typed == "" {
			return nil, SettingsPasswordNeeded, earlier, nil
		}
	}
	plain, err := secrets.OpenExport(sealed, pw)
	switch {
	case errors.Is(err, secrets.ErrWrongPassphrase):
		return nil, SettingsWrongPassword, earlier, nil
	case err != nil:
		return nil, "", earlier, errDamaged
	}
	defer clear(plain)
	var p settingsPayload
	if err := json.Unmarshal(plain, &p); err != nil || p.Format != settingsFormat {
		return nil, "", earlier, errDamaged
	}
	if p.Env == nil {
		p.Env = map[string]string{}
	}
	return p.Env, SettingsReady, earlier, nil
}

// damagedProblem is the refusal of a file that is not a usable backup.
func damagedProblem(err error) *Problem {
	if errors.Is(err, errNewerFormat) {
		return problem(CodeBadFile, "That backup was made by a newer WISP. Update WISP first.")
	}
	return problem(CodeBadFile, "That backup file is damaged or was changed, so nothing was changed.")
}

// readPlan opens the file in place at its destination and builds the plan.
// cur is the site restored into (nil for a new site).
func (m *Manager) readPlan(ctx context.Context, dest Destination, name string, cur *store.Site, password string) (Plan, error) {
	var plan Plan
	err := m.withDestination(ctx, dest, func() error {
		full := filepath.Join(dest.Path, name)
		plan = Plan{File: name, Path: full, Warnings: []string{}, Parts: []PlanPart{}}
		if strings.HasSuffix(name, fileExt) {
			// An older database backup: only its database.
			db, _ := m.siteDB(ctx, cur.ID)
			files, err := ownBackups(dest.Path, db)
			if err != nil {
				return writeProblem(err, dest.Path)
			}
			for _, f := range files {
				if f.Name == name {
					plan.Format, plan.CreatedAt, plan.SizeBytes, plan.Site = FormatDatabase, f.CreatedAt, f.SizeBytes, cur.Name
					plan.Parts = append(plan.Parts, PlanPart{Part: PartDatabase, SizeBytes: f.SizeBytes})
					return nil
				}
			}
			return problem(CodeBadFile, "That backup isn't in "+dest.Path+" any more.")
		}
		fi, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			return problem(CodeNotFound, "There's no backup file "+full+".")
		}
		if err != nil {
			return writeProblem(err, dest.Path)
		}
		if !fi.Mode().IsRegular() {
			return problem(CodeBadFile, "That isn't a backup file.")
		}
		a, err := openArchive(full)
		if err != nil {
			var pe *fs.PathError
			if errors.As(err, &pe) {
				return writeProblem(err, dest.Path)
			}
			return damagedProblem(err)
		}
		defer a.Close()
		mf := &a.mf
		plan.Format, plan.CreatedAt, plan.SizeBytes, plan.Site, plan.WISP = FormatSite, mf.CreatedAt, fi.Size(), mf.Site, mf.WISP
		for _, p := range mf.Parts {
			pp := PlanPart{Part: p.Name, SizeBytes: p.Size}
			if p.Name == PartStorage {
				n := p.Files
				pp.Files = &n
			}
			plan.Parts = append(plan.Parts, pp)
		}
		slices.SortStableFunc(plan.Parts, func(x, y PlanPart) int { return partOrder(x.Part) - partOrder(y.Part) })
		plan.Warnings = warningsOf(mf)
		cfg, err := a.siteConfig()
		if err != nil {
			return damagedProblem(err)
		}
		kind := "github"
		if cfg.Source.Kind == string(store.SourceLocal) {
			kind = "folder"
		}
		plan.Source = &SourceInfo{Kind: kind, Location: cfg.Source.Location, Available: sourceAvailable(cfg)}
		curVars := map[string]string{}
		if cur != nil {
			c, err := m.siteConfigOf(ctx, *cur)
			if err != nil {
				return err
			}
			plan.SiteChanges = configChanges(c, cfg)
			if curVars, err = m.o.Sites.Settings(ctx, cur.Name); err != nil {
				return err
			}
		}
		if mf.Has(PartSettings) {
			sealed, err := a.partBytes(PartSettings, settingsLimit)
			if err != nil {
				return damagedProblem(err)
			}
			vars, state, earlier, err := m.openSettings(ctx, mf, sealed, password)
			if err != nil {
				if errors.Is(err, errDamaged) {
					return damagedProblem(err)
				}
				return err
			}
			sp := &SettingsPlan{State: state, EarlierPassword: earlier, Add: []string{}, Replace: []string{}}
			if state == SettingsReady {
				for _, k := range sortedKeys(vars) {
					v, ok := curVars[k]
					switch {
					case !ok:
						sp.Add = append(sp.Add, k)
					case v != vars[k]:
						sp.Replace = append(sp.Replace, k)
					default:
						sp.Unchanged++
					}
				}
				clear(vars)
			}
			plan.Settings = sp
		}
		return nil
	})
	return plan, err
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// asError turns a problem into a refusal of a request about a file.
func asError(err error, field string) error {
	var p *Problem
	if errors.As(err, &p) {
		if p.Code == CodeNotFound || p.Code == CodeBadFile {
			return invalidInput(map[string]string{field: p.Message})
		}
		return invalidState(p.Message)
	}
	return err
}

// Plan says what restoring a file into site would do. file is one of the
// site's backups, or path a full path to a backup file.
func (m *Manager) Plan(ctx context.Context, site, file, path, password string) (Plan, error) {
	s, err := m.site(ctx, site)
	if err != nil {
		return Plan{}, err
	}
	dest, name, be := m.source(ctx, s, file, path)
	if be != nil {
		return Plan{}, be
	}
	field := "file"
	if path != "" {
		field = "path"
	}
	plan, err := m.readPlan(ctx, dest, name, &s, password)
	if err != nil {
		return Plan{}, asError(err, field)
	}
	return plan, nil
}

// Inspect reads a backup file at path for a restore as a new site.
func (m *Manager) Inspect(ctx context.Context, path, password string) (Plan, error) {
	dest, name, msg := m.parsePath(path)
	if msg != "" {
		return Plan{}, invalidInput(map[string]string{"path": msg})
	}
	plan, err := m.readPlan(ctx, dest, name, nil, password)
	if err != nil {
		return Plan{}, asError(err, "path")
	}
	_, err = m.o.Store.GetSiteByName(ctx, plan.Site)
	taken := err == nil
	plan.NameTaken = &taken
	return plan, nil
}

// checkParts validates the parts chosen for a restore against a plan.
func checkParts(parts []string, plan Plan, password string) ([]string, *Error) {
	if len(parts) == 0 {
		return nil, invalidInput(map[string]string{"parts": "Choose what to restore."})
	}
	var out []string
	for _, p := range AllParts {
		if !slices.Contains(parts, p) {
			continue
		}
		if !slices.ContainsFunc(plan.Parts, func(x PlanPart) bool { return x.Part == p }) {
			return nil, invalidInput(map[string]string{"parts": "This backup has no " + partWord(p) + "."})
		}
		out = append(out, p)
	}
	for _, p := range parts {
		if !slices.Contains(AllParts, p) {
			return nil, invalidInput(map[string]string{"parts": "Choose from database, redis, settings, storage and site."})
		}
	}
	if slices.Contains(out, PartSettings) && plan.Settings != nil {
		switch plan.Settings.State {
		case SettingsPasswordNeeded:
			msg := "Enter the password this backup was made with."
			if password != "" {
				msg = "That password doesn't open this backup's settings."
			}
			return nil, invalidInput(map[string]string{"password": msg})
		case SettingsWrongPassword:
			return nil, invalidInput(map[string]string{"password": "That password doesn't open this backup's settings."})
		}
	}
	return out, nil
}

func partWord(p string) string {
	switch p {
	case PartDatabase:
		return "database"
	case PartRedis:
		return "Redis data"
	case PartSettings:
		return "settings"
	case PartStorage:
		return "storage folder"
	}
	return "site configuration"
}

// Restore queues a restore of parts of a file into the site; confirm must
// be the site name. password is the backup password the file was made
// with, when it is not the one set now.
func (m *Manager) Restore(ctx context.Context, site, file, path string, parts []string, password, confirm string) (State, error) {
	s, err := m.site(ctx, site)
	if err != nil {
		return State{}, err
	}
	if confirm != s.Name {
		return State{}, invalidInput(map[string]string{"confirm": "Type the site's name to confirm."})
	}
	plan, err := m.Plan(ctx, site, file, path, password)
	if err != nil {
		return State{}, err
	}
	chosen, be := checkParts(parts, plan, password)
	if be != nil {
		return State{}, be
	}
	j := &job{site: s.Name, kind: KindRestore, parts: chosen, password: password}
	if path != "" {
		j.path = plan.Path
	} else {
		j.file = file
	}
	if err := m.enqueue(j); err != nil {
		return State{}, err
	}
	return m.State(ctx, site)
}

// RestoreSite makes a new site called name from the backup file at path
// and queues a restore of parts into it.
func (m *Manager) RestoreSite(ctx context.Context, path, name string, parts []string, password string) (State, error) {
	name = strings.TrimSpace(name)
	if !siteNameRE.MatchString(name) {
		return State{}, invalidInput(map[string]string{"name": "Use 1 to 40 lower-case letters, digits and single hyphens, starting with a letter."})
	}
	if _, err := m.o.Store.GetSiteByName(ctx, name); err == nil {
		return State{}, &Error{Kind: KindNameTaken, Message: "A site with this name already exists.", Fields: map[string]string{"name": "A site with this name already exists."}}
	}
	dest, fname, msg := m.parsePath(path)
	if msg != "" {
		return State{}, invalidInput(map[string]string{"path": msg})
	}
	plan, err := m.readPlan(ctx, dest, fname, nil, password)
	if err != nil {
		return State{}, asError(err, "path")
	}
	if !slices.Contains(parts, PartSite) {
		parts = append(parts, PartSite)
	}
	chosen, be := checkParts(parts, plan, password)
	if be != nil {
		return State{}, be
	}
	var cfg SiteConfig
	err = m.withDestination(ctx, dest, func() error {
		a, err := openArchive(plan.Path)
		if err != nil {
			return damagedProblem(err)
		}
		defer a.Close()
		cfg, err = a.siteConfig()
		if err != nil {
			return damagedProblem(err)
		}
		return nil
	})
	if err != nil {
		return State{}, asError(err, "path")
	}
	warnings, err := m.o.Sites.CreateFromBackup(ctx, name, cfg)
	if err != nil {
		return State{}, err
	}
	m.log.Info("site made from a backup", "site", name, "file", fname, "parts", chosen)
	j := &job{site: name, kind: KindRestore, path: plan.Path, parts: chosen, password: password, newSite: true}
	if len(warnings) > 0 {
		m.o.Store.AddEvent(ctx, store.Event{Level: "warn", Kind: "site.restored", Message: name + ": " + strings.Join(warnings, " ")})
	}
	if err := m.enqueue(j); err != nil {
		return State{}, err
	}
	return m.State(ctx, name)
}

// ---- restore ------------------------------------------------------------------

// restore runs a restore job and records it.
func (m *Manager) restore(ctx context.Context, j *job) {
	file := j.file
	if j.path != "" {
		file = filepath.Base(j.path)
	}
	run, err := m.o.Store.AddBackupRun(context.WithoutCancel(ctx), store.BackupRun{Site: j.site, Kind: KindRestore, Status: store.BackupRunning, File: file, StartedAt: m.now()})
	if err != nil {
		m.log.Error("record restore start", "site", j.site, "err", err)
		return
	}
	mt := meta{Parts: j.parts}
	p := m.doRestore(ctx, j, &run, &mt)
	run.FinishedAt = m.now()
	if p != nil {
		run.Status, run.ErrorCode, run.Error = store.BackupFailed, p.Code, p.Message
		if mt.DatabaseState == "" && slices.Contains(j.parts, PartDatabase) {
			mt.DatabaseState = DatabaseUnchanged
		}
		m.log.Warn("restore failed", "site", j.site, "file", file, "code", p.Code, "reason", p.Message, "parts", mt.PartResults)
	} else {
		run.Status = store.BackupSucceeded
		m.log.Info("restore done", "site", j.site, "file", file, "parts", j.parts)
	}
	b, _ := json.Marshal(mt)
	run.Meta = string(b)
	if err := m.o.Store.UpdateBackupRun(context.WithoutCancel(ctx), run); err != nil {
		m.log.Error("record restore result", "site", j.site, "err", err)
	}
	m.forgetSize(j.site)
}

// skipAll records every chosen part as skipped (nothing was done).
func skipAll(j *job, mt *meta) {
	mt.PartResults = nil
	for _, p := range j.parts {
		mt.PartResults = append(mt.PartResults, PartResult{Part: p, Status: PartSkipped})
	}
}

func (m *Manager) doRestore(ctx context.Context, j *job, run *store.BackupRun, mt *meta) *Problem {
	skipAll(j, mt)
	s, err := m.o.Store.GetSiteByName(ctx, j.site)
	if err != nil {
		return problem(CodeNotFound, "This site no longer exists.")
	}
	var dest Destination
	var name string
	if j.path != "" {
		var msg string
		if dest, name, msg = m.parsePath(j.path); msg != "" {
			return problem(CodeBadFile, msg)
		}
	} else {
		d, n, be := m.source(ctx, s, j.file, "")
		if be != nil {
			return problem(CodeNotFound, be.Message)
		}
		dest, name = d, n
	}
	run.Destination = dest.Path
	db, err := m.siteDB(ctx, s.ID)
	if err != nil {
		return problem(CodeRestoreFailed, "The site's database couldn't be read.")
	}
	run.Database = db
	chosen := func(p string) bool { return slices.Contains(j.parts, p) }
	if chosen(PartDatabase) {
		if p := m.serverProblem(db); p != nil {
			return p
		}
	}

	// Fetch the file into staging and check it, before touching the site.
	m.setStep(j, StepFetch)
	work, err := m.workDir("restore")
	if err != nil {
		return stagingProblem(err)
	}
	defer os.RemoveAll(work)
	legacy := strings.HasSuffix(name, fileExt)
	staged := filepath.Join(work, "backup"+filepath.Ext(name))
	err = m.withDestination(ctx, dest, func() error {
		if legacy {
			files, err := ownBackups(dest.Path, db)
			if err != nil {
				return writeProblem(err, dest.Path)
			}
			for _, f := range files {
				if f.Name == name {
					run.SizeBytes = f.SizeBytes
					if err := fetch(dest.Path, f, staged); err != nil {
						m.log.Warn("fetch the backup", "file", f.Name, "err", err)
						if errors.Is(err, errMismatch) {
							return problem(CodeBadFile, "That backup file is damaged (it doesn't match its record), so nothing was changed.")
						}
						return writeProblem(err, dest.Path)
					}
					return nil
				}
			}
			return problem(CodeBadFile, "That backup isn't in "+dest.Path+" any more.")
		}
		if j.path == "" {
			if _, ok := siteFileOf(dest.Path, name, s.Name); !ok {
				return problem(CodeBadFile, "That backup isn't in "+dest.Path+" any more.")
			}
		}
		fi, err := os.Lstat(filepath.Join(dest.Path, name))
		if err != nil || !fi.Mode().IsRegular() {
			return problem(CodeBadFile, "That backup isn't in "+dest.Path+" any more.")
		}
		n, err := fetchCopy(filepath.Join(dest.Path, name), staged)
		if err != nil {
			m.log.Warn("fetch the backup", "file", name, "err", err)
			return writeProblem(err, dest.Path)
		}
		run.SizeBytes = n
		return nil
	})
	if err != nil {
		var p *Problem
		if errors.As(err, &p) {
			return p
		}
		return problem(CodeRestoreFailed, "The backup couldn't be read from "+dest.Path+".")
	}

	m.setStep(j, StepCheck)
	dump := filepath.Join(work, "database.dump")
	rdb := filepath.Join(work, "redis.rdb")
	var vars map[string]string
	var cfg SiteConfig
	var a *archive
	freshStorage := ""
	defer func() {
		if a != nil {
			a.Close()
		}
		if freshStorage != "" {
			os.RemoveAll(freshStorage)
		}
	}()
	if legacy {
		if len(j.parts) != 1 || !chosen(PartDatabase) {
			return problem(CodeBadFile, "An older database backup holds only the database.")
		}
		dump = staged
	} else {
		if a, err = openArchive(staged); err != nil {
			return damagedProblem(err)
		}
		for _, p := range j.parts {
			if !a.mf.Has(p) {
				return problem(CodeBadFile, "This backup has no "+partWord(p)+".")
			}
		}
		if err := a.verify(j.parts); err != nil {
			m.log.Warn("check the backup file", "file", name, "err", err)
			return damagedProblem(err)
		}
		if chosen(PartDatabase) {
			if err := a.extractPart(PartDatabase, dump); err != nil {
				return damagedProblem(err)
			}
		}
		if chosen(PartRedis) {
			if err := a.extractPart(PartRedis, rdb); err != nil {
				return damagedProblem(err)
			}
		}
		if cfg, err = a.siteConfig(); err != nil {
			return damagedProblem(err)
		}
		if chosen(PartSettings) {
			sealed, err := a.partBytes(PartSettings, settingsLimit)
			if err != nil {
				return damagedProblem(err)
			}
			v, state, _, err := m.openSettings(ctx, &a.mf, sealed, j.password)
			switch {
			case errors.Is(err, errDamaged):
				return damagedProblem(err)
			case err != nil:
				return problem(CodeRestoreFailed, "The backup password couldn't be read.")
			case state == SettingsPasswordNeeded:
				return problem(CodePasswordNeeded, "This backup's settings need the password it was made with.")
			case state == SettingsWrongPassword:
				return problem(CodeWrongPassword, "That password doesn't open this backup's settings.")
			}
			vars = v
			defer clear(vars)
		}
		if chosen(PartStorage) {
			// Unpacked beside the storage folder (so it gets the site
			// folder's permissions); swapped in once the site is stopped.
			freshStorage = filepath.Join(filepath.Dir(m.o.Layout.SiteStorage(s.Name)), "storage.restore-"+m.now().UTC().Format(stampLayout))
			if err := m.o.Layout.EnsureSite(s.Name); err != nil {
				return stagingProblem(err)
			}
			if err := a.extractStorage(freshStorage); err != nil {
				freshStorage = ""
				m.log.Warn("unpack the storage folder", "site", s.Name, "err", err)
				if errors.Is(err, errDamaged) {
					return damagedProblem(err)
				}
				return problem(CodeRestoreFailed, "The storage folder couldn't be unpacked on this PC. Details are in the service log.")
			}
		}
	}
	if chosen(PartDatabase) {
		if _, err := m.o.Postgres.CheckArchive(ctx, dump); err != nil {
			m.log.Warn("pg_restore --list", "file", name, "err", err)
			return problem(CodeBadFile, "That backup's database can't be read, so nothing was changed.")
		}
		// The extension packs the database had go in first (SPEC section
		// 22), or the restore stops here, naming the missing one.
		if a != nil && len(a.mf.Packs) > 0 {
			pe, ok := m.o.Postgres.(PackEnsurer)
			if !ok {
				return problem(CodePackMissing, "This backup's database needs extension packs ("+strings.Join(a.mf.Packs, ", ")+"), so nothing was changed.")
			}
			if err := pe.EnsurePacks(ctx, db, a.mf.Packs); err != nil {
				m.log.Warn("install the backup's extension packs", "site", s.Name, "packs", a.mf.Packs, "err", err)
				msg := "The extension packs this backup's database needs couldn't be installed, so nothing was changed."
				var um interface{ UserMessage() string }
				if errors.As(err, &um) {
					msg = um.UserMessage()
				}
				return problem(CodePackMissing, msg)
			}
		}
	}

	// No deploy while the restore runs.
	end, err := m.o.Sites.BeginRestore(ctx, s.Name)
	if err != nil {
		var be *Error
		if errors.As(err, &be) {
			return problem(CodeSiteBusy, be.Message)
		}
		m.log.Warn("block deploys for a restore", "site", s.Name, "err", err)
		return problem(CodeSiteBusy, "The site is busy. Try again in a moment.")
	}
	defer end()

	// Stop the site only for the parts that need it.
	wasRunning := false
	if !j.newSite && (chosen(PartDatabase) || chosen(PartRedis) || chosen(PartStorage)) {
		m.setStep(j, StepStop)
		wasRunning, err = m.o.Sites.StopForRestore(ctx, s.Name)
		if err != nil {
			m.log.Warn("stop the site for a restore", "site", s.Name, "err", err)
			var be *Error
			if errors.As(err, &be) {
				return problem(CodeStopFailed, be.Message)
			}
			return problem(CodeStopFailed, "The site couldn't be stopped, so nothing was changed.")
		}
	}
	var warning string
	startAgain := func() {
		if !wasRunning {
			return
		}
		m.setStep(j, StepStart)
		if err := m.o.Sites.StartAfterRestore(context.WithoutCancel(ctx), s.Name); err != nil {
			m.log.Warn("start the site after a restore", "site", s.Name, "err", err)
			warning = "The site couldn't be started again. Start it on its Overview."
		}
	}

	// Safety backup of what is there now (not for a site just made).
	if !j.newSite {
		m.setStep(j, StepSafety)
		safety := m.backup(ctx, j, KindSafety, j.parts)
		if safety.Status != store.BackupSucceeded {
			startAgain()
			return problem(CodeSafetyFailed, "The safety backup failed ("+strings.TrimSuffix(safety.Error, ".")+"), so nothing was restored.")
		}
		mt.SafetyFile = safety.File
	}

	// Each part in turn; a failed part leaves that part as it was.
	mt.PartResults = nil
	var failed []string
	result := func(part string, err error, okMsg, failMsg string) {
		if err != nil {
			m.log.Warn("restore a part", "site", s.Name, "part", part, "err", err)
			failed = append(failed, partWord(part))
			mt.PartResults = append(mt.PartResults, PartResult{Part: part, Status: PartFailed, Message: failMsg})
			return
		}
		mt.PartResults = append(mt.PartResults, PartResult{Part: part, Status: PartRestored, Message: okMsg})
	}
	for _, part := range AllParts {
		if !chosen(part) {
			continue
		}
		m.setStep(j, part)
		switch part {
		case PartDatabase:
			target := db
			var err error
			if target == "" {
				var envKey string
				if j.newSite && a != nil {
					envKey = a.mf.DatabaseEnvKey
				}
				target, err = m.o.Sites.CreateDatabase(ctx, s.Name, envKey)
				run.Database = target
			}
			if err == nil {
				if p := m.serverProblem(target); p != nil {
					err = p
				} else {
					// Recorded on the target (it may have just been made),
					// so the restore runs the packs' own steps.
					if pe, ok := m.o.Postgres.(PackEnsurer); ok && a != nil && len(a.mf.Packs) > 0 {
						err = pe.EnsurePacks(ctx, target, a.mf.Packs)
					}
					if err == nil {
						err = m.o.Postgres.RestoreDatabase(ctx, target, dump)
					}
				}
			}
			msg := ""
			if err != nil {
				mt.DatabaseState = DatabaseUnchanged
				var rs interface{ RestoreState() string }
				if errors.As(err, &rs) && rs.RestoreState() == DatabaseMissing {
					mt.DatabaseState = DatabaseMissing
				}
				msg = "The database couldn't be restored; it is unchanged."
				if mt.DatabaseState == DatabaseMissing {
					msg = "The database couldn't be restored and is now missing."
					if mt.SafetyFile != "" {
						msg += " Restore the safety backup " + mt.SafetyFile + " to get it back."
					}
				}
			}
			result(part, err, "", msg)
		case PartRedis:
			maxMem := cfg.RedisMaxMemory
			err := m.o.Sites.RestoreRedis(ctx, s.Name, rdb, maxMem)
			result(part, err, "", "Redis couldn't be restored. Details are in the service log.")
		case PartSettings:
			cur, err := m.o.Sites.Settings(ctx, s.Name)
			set := map[string]string{}
			if err == nil {
				for k, v := range vars {
					if old, ok := cur[k]; !ok || old != v {
						set[k] = v
					}
				}
				clear(cur)
				if len(set) > 0 {
					err = m.o.Sites.ApplySettings(ctx, s.Name, set)
				}
			}
			clear(set)
			result(part, err, "", "The settings couldn't be restored; they are unchanged.")
		case PartStorage:
			before, err := m.swapStorage(s.Name, freshStorage)
			if err == nil {
				freshStorage = ""
			}
			okMsg := "The previous files are kept in " + before + "."
			if before == "" {
				okMsg = ""
			}
			result(part, err, okMsg, "The storage folder couldn't be replaced; it is unchanged.")
		case PartSite:
			if j.newSite {
				result(part, nil, "The site was made from it.", "")
				continue
			}
			err := m.o.Sites.ApplyConfig(ctx, s.Name, cfg)
			msg := "The site configuration couldn't be restored."
			var be *Error
			if errors.As(err, &be) {
				msg = be.Message
			}
			result(part, err, "", msg)
		}
	}
	startAgain()
	if warning != "" {
		mt.Warnings = append(mt.Warnings, warning)
	}
	if len(failed) > 0 {
		return problem(CodeRestoreFailed, fmt.Sprintf("Restoring the %s failed. The other parts were restored.", strings.Join(failed, " and the ")))
	}
	return nil
}

// swapStorage puts the unpacked folder fresh in place of the site's storage
// folder; the previous one is kept as storage.before-restore-<UTC>, whose
// name is returned ("" when there was none). On failure the storage folder
// is as it was.
func (m *Manager) swapStorage(site, fresh string) (string, error) {
	dir := m.o.Layout.SiteStorage(site)
	before := "storage.before-restore-" + m.now().UTC().Format(stampLayout)
	beforePath := filepath.Join(filepath.Dir(dir), before)
	had := false
	if _, err := os.Lstat(dir); err == nil {
		if err := renameRetry(dir, beforePath); err != nil {
			return "", err
		}
		had = true
	}
	if err := renameRetry(fresh, dir); err != nil {
		if had {
			if rerr := renameRetry(beforePath, dir); rerr != nil {
				m.log.Error("put the storage folder back", "site", site, "err", rerr)
			}
		}
		return "", err
	}
	if !had {
		return "", nil
	}
	return before, nil
}

// renameRetry renames, retrying for a few seconds (a virus scanner or the
// search indexer may hold a file briefly).
func renameRetry(from, to string) error {
	var err error
	for i := 0; i < 20; i++ {
		if err = os.Rename(from, to); err == nil {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return err
}

// TestDestination checks a destination from inside the service: it signs
// in (network), creates the folder if needed, writes, reads back and
// deletes a small file, and disconnects.
func (m *Manager) TestDestination(ctx context.Context, raw string) TestResult {
	dest, msg := m.parseDestination(raw)
	if msg != "" {
		return TestResult{Problem: problem(CodeNotFound, msg)}
	}
	err := m.withDestination(ctx, dest, func() error {
		if err := prepareDir(dest); err != nil {
			return err
		}
		var rnd [6]byte
		rand.Read(rnd[:])
		p := filepath.Join(dest.Path, ".wisp-test-"+hex.EncodeToString(rnd[:])+".tmp")
		data := make([]byte, 64<<10)
		rand.Read(data)
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return writeProblem(err, dest.Path)
		}
		_, err = f.Write(data)
		if err == nil {
			err = f.Sync()
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		defer os.Remove(p)
		if err != nil {
			return writeProblem(err, dest.Path)
		}
		back, err := os.ReadFile(p)
		if err != nil || string(back) != string(data) {
			return problem(CodeCopyFailed, "A test file written to "+dest.Path+" didn't read back the same.")
		}
		if err := os.Remove(p); err != nil {
			return problem(CodeNoPermission, "WISP can write to "+dest.Path+" but not delete files there, so old backups couldn't be removed.")
		}
		return nil
	})
	if err != nil {
		var p *Problem
		if errors.As(err, &p) {
			return TestResult{Problem: p}
		}
		m.log.Warn("test destination", "dest", dest.Path, "err", err)
		return TestResult{Problem: problem(CodeCopyFailed, fmt.Sprintf("Testing %s failed.", dest.Path))}
	}
	return TestResult{OK: true}
}
