package pgupgrade

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/store"
)

// The four steps a rehearsal and an upgrade have in common. The only
// difference is where the copy comes from: the running server (a base backup),
// or the volume of a stopped one.

// asks is a server that answers SQL: the live one, or a private one.
type asks func(ctx context.Context, what, db, sql string) ([]line, error)

// askLive runs SQL in the running database's own container, as it sees itself.
func (j *job) askLive(w *backup.Workload) asks {
	return func(ctx context.Context, what, db, sql string) ([]line, error) {
		out, err := j.sh(ctx, w, what, scriptLive, map[string]string{"KILD_DB": db}, sql)
		if err != nil {
			return nil, err
		}
		return readLines(out)
	}
}

// read asks a server everything a check wants to know.
func read(ctx context.Context, ask asks) (*liveInfo, error) {
	ls, err := ask(ctx, "Reading the server", "template1", liveCluster)
	if err != nil {
		return nil, err
	}
	l := readLive(ls)
	for _, d := range l.open() {
		if ls, err = ask(ctx, "Reading the database "+d.Name, d.Name, liveDatabase); err != nil {
			return nil, err
		}
		l.addDatabase(d.Name, ls)
	}
	return l, nil
}

// libc reads "libc musl 1.2.5" out of a script's words.
func libc(out string) (kind, version string) {
	for l := range strings.Lines(out) {
		if f := strings.Fields(l); len(f) > 1 && f[0] == "libc" {
			kind = f[1]
			if len(f) > 2 {
				version = f[2]
			}
		}
	}
	return kind, version
}

// readLiveServer is read for the running database, with what SQL can't see.
func (j *job) readLiveServer(ctx context.Context) (*liveInfo, *backup.Workload, error) {
	w, err := j.live.Workload(ctx)
	if err != nil {
		return nil, nil, err
	}
	l, err := read(ctx, j.askLive(w))
	if err != nil {
		return nil, nil, err
	}
	out, err := j.sh(ctx, w, "Looking at the data directory", scriptLiveFiles, map[string]string{"KILD_DIR": l.dataDir()}, "")
	if err != nil {
		return nil, nil, err
	}
	l.LibcKind, l.Libc = libc(string(out))
	l.WALLink = strings.Contains(string(out), "wal-link")
	return l, w, nil
}

// bootSettings are those a server refuses to start or to recover without.
var bootSettings = []string{"shared_preload_libraries", "max_locks_per_transaction", "max_prepared_transactions", "cron.database_name"}

func boot(l *liveInfo) map[string]string {
	out := map[string]string{}
	for _, n := range bootSettings {
		if v := l.Conf[n].Value; v != "" {
			out[n] = v
		}
	}
	return out
}

func databaseSize(l *liveInfo) (n int64) {
	for _, d := range l.DBs {
		n += d.Size
	}
	return n
}

// room says what the volume and its disk have.
func (j *job) room(ctx context.Context, l *liveInfo) room {
	r := room{Used: databaseSize(l)}
	if used, _, free, err := j.live.Usage(ctx); err == nil { // a driver that can't tell: the databases' own size, and no promise about the disk
		r.Used, r.Free = max(used, r.Used), free
	}
	r.Limit, r.Enforced, r.Resizable = j.live.VolumeLimit(ctx)
	return r
}

// refuse says why these versions are no upgrade; nil when they are.
func refuse(from, to int, image string) *backup.Problem {
	switch {
	case to < from:
		return backup.NewProblem("pg_downgrade", fmt.Sprintf("Postgres %d can't go back to %d", from, to), "An older version does not read the data of a newer one, and what the newer one can do may not exist in it.",
			"If you upgraded here a short while ago, use Go back. Otherwise create an empty Postgres "+strconv.Itoa(to)+" database next to it and copy the data with the tools of Postgres "+strconv.Itoa(from)+": pg_dump from this one into psql on the new one. A Kild backup does not load into an older version.", nil)
	case to == from:
		return backup.NewProblem("same_version", fmt.Sprintf("%s is Postgres %d too", image, to), "Within a major version the data stays as it is, so there is nothing to upgrade.", "Change the image and deploy: Settings, Image.", nil)
	}
	return nil
}

// check looks at the running database and at the new image. Nothing is changed.
func (j *job) check(ctx context.Context) error {
	if err := j.begin(ctx, stepCheck); err != nil {
		return err
	}
	l, _, err := j.readLiveServer(ctx)
	if err != nil {
		return err
	}
	if j.Group != nil {
		g, err := j.Group(ctx, j.r.TargetEnvironmentID, j.r.TargetResourceID)
		if err != nil {
			return err
		}
		if g != nil {
			return groupProblem(g)
		}
	}
	if err := j.say(ctx, "Trying out %s", j.w.ToImage); err != nil {
		return err
	}
	w, err := j.helper(ctx, "probe", j.w.ToImage)
	if err != nil {
		return fmt.Errorf("start the new version: %w", err)
	}
	p, err := j.probe(ctx, w, l)
	if err != nil {
		return err
	}
	if err := j.live.DropHelper(ctx, j.r.ID, helperID(j.r.ID, "probe")); err != nil {
		return err
	}
	j.w.From, j.w.To = l.major(), p.major()
	if p := refuse(l.major(), p.major(), j.w.ToImage); p != nil {
		return p
	}
	r := j.room(ctx, l)
	method, words, no := pickMethod(j.w.Want, l, p, r.Used, int64(setDumpMax.Get(j.Config, j.set)))
	j.w.Method, j.w.Why, j.w.Size = method, words, r.Used
	j.w.Need = need(method, r.Used, l.TextIndexes)
	j.w.Findings = judge(l, p, r, l.major(), p.major(), j.w.Need, func(ext string) []string { return j.Host.ImagesFor(ext, p.major()) })
	if no != nil {
		j.w.Findings = append([]Finding{*no}, j.w.Findings...)
	}
	if j.w.OldRel, j.w.NewRel, j.w.SetPGData, err = j.paths(l, p); err != nil {
		return err
	}
	j.w.Super, j.w.Boot, j.w.Probe = l.Super, boot(l), p
	for _, f := range j.w.Findings {
		j.log("%s: %s. %s %s %s", f.Level, f.What, f.Why, f.Fix, strings.Join(f.Items, ", "))
	}
	if f := blocked(j.w.Findings); f != nil {
		return backup.NewProblem(f.Code, f.What, f.Why+cond(len(f.Items) > 0, " ("+strings.Join(f.Items, ", ")+")", ""), f.Fix, nil)
	}
	return j.end(ctx, fmt.Sprintf("Postgres %s to %s with %s. %s", l.VersionText, p.VersionText, map[string]string{MethodDump: "a dump and a restore", MethodLink: "pg_upgrade"}[method], words))
}

func cond(b bool, yes, no string) string {
	if b {
		return yes
	}
	return no
}

func groupProblem(g *Group) *backup.Problem {
	return backup.NewProblem("high_availability", "This database has several servers", "They have to run the same major version, and upgrading one of them would stop the others from following it ("+strings.Join(g.Members, ", ")+").", g.Order, nil)
}

// paths finds the data directory in the volume and where the new version wants
// it. set is the value PGDATA needs, "" for none.
func (j *job) paths(l *liveInfo, p *probeInfo) (oldRel, newRel, set string, err error) {
	vars, err := j.live.Vars(context.Background())
	if err != nil {
		return "", "", "", err
	}
	oldRel, newRel, need, err := where(l.dataDir(), j.live.MountPath, p.PGData, vars["PGDATA"])
	if err == nil && need {
		set = l.dataDir()
	}
	return oldRel, newRel, set, err
}

// probe starts a server of the new image and asks it what it has.
func (j *job) probe(ctx context.Context, w *backup.Workload, l *liveInfo) (*probeInfo, error) {
	out, err := j.sh(ctx, w, "Trying out the new version", scriptProbe, nil, "")
	if err != nil {
		return nil, err
	}
	env := map[string]string{"KILD_DIR": probeDir + "/data", "KILD_USER": "postgres", "KILD_SET": "shared_buffers=16MB\nfsync=off", "KILD_WAIT": j.wait(), "KILD_HBA": ""}
	if _, err := j.sh(ctx, w, "Starting the new version", scriptStart, env, ""); err != nil {
		return nil, err
	}
	s := &server{j: j, w: w, dir: probeDir + "/data", super: "postgres"}
	ls, err := s.sql(ctx, "Reading the new version", "template1", probeSQL)
	if err != nil {
		return nil, err
	}
	p := readProbe(ls)
	p.LibcKind, p.Libc = libc(string(out))
	for x := range strings.Lines(string(out)) {
		if d, ok := strings.CutPrefix(strings.TrimSpace(x), "pgdata "); ok {
			p.PGData = d
		}
	}
	tried := map[string]bool{}
	for _, d := range l.DBs {
		q := localeSQL(d)
		if tried[q] {
			continue
		}
		tried[q] = true
		if _, err := s.sql(ctx, "Trying the locale of "+d.Name, "template1", q); err != nil {
			var pr *backup.Problem
			if !errors.As(err, &pr) || pr.Code != "command_failed" {
				return nil, err
			}
			p.NoLocales = append(p.NoLocales, d.Name+" ("+cmp.Or(d.Locale, d.Collate)+"): "+pr.Why)
		}
	}
	var libs []string
	for _, x := range strings.Split(l.Conf["shared_preload_libraries"].Value, ",") {
		if x = strings.Trim(strings.TrimSpace(x), `"`); x != "" && !strings.Contains(x, "/") {
			libs = append(libs, x)
		}
	}
	if len(libs) > 0 {
		out, err := j.sh(ctx, w, "Looking for the libraries", scriptHas, map[string]string{"KILD_LIBS": strings.Join(libs, " "), "KILD_LIB": p.Path["PKGLIBDIR"]}, "")
		if err != nil {
			return nil, err
		}
		p.NoLibs = strings.Fields(string(out))
	}
	return p, nil
}

const publicSQL = `SELECT json_build_array('public', 'ALTER SCHEMA public OWNER TO ' || quote_ident(pg_get_userbyid(nspowner)) || '; REVOKE ALL ON SCHEMA public FROM PUBLIC;' ||
 coalesce((SELECT string_agg(' GRANT ' || a.privilege_type || ' ON SCHEMA public TO ' || CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(a.grantee)) END || CASE WHEN a.is_grantable THEN ' WITH GRANT OPTION' ELSE '' END || ';', '') FROM aclexplode(coalesce(nspacl, acldefault('n', nspowner))) a), ''))
 FROM pg_namespace WHERE nspname = 'public';`

// copy makes the copy and takes out of it what the new version needs. Only the
// copy is started, never the original.
func (j *job) copy(ctx context.Context) error {
	if err := j.begin(ctx, stepCopy); err != nil {
		return err
	}
	if err := j.clean(ctx, true); err != nil { // whatever an earlier try left
		return err
	}
	if j.w.NewVolume == "" {
		j.w.NewVolume = newResourceID()
	}
	j.r.StagedVolumeID = j.w.NewVolume
	if err := j.save(ctx); err != nil { // before it exists: nothing is left behind that no record knows
		return err
	}
	limit, enforced, resizable := j.live.VolumeLimit(ctx)
	size := limit
	if enforced && resizable && limit > 0 {
		size = max(limit, j.w.Need)
	}
	if err := j.live.MakeVolume(ctx, j.r.ID, j.w.NewVolume, size); err != nil {
		return err
	}
	mounts := []backup.HelperMount{{Volume: j.key(j.w.NewVolume), Path: newMount}}
	if j.w.Mode == ModeRun {
		mounts = append(mounts, backup.HelperMount{Volume: j.key(j.w.OldVolume), Path: oldMount, ReadOnly: true})
	}
	w, err := j.helper(ctx, "old", j.w.FromImage, mounts...)
	if err != nil {
		return err
	}
	if j.w.Mode == ModeRun {
		// Whoever attaches the volume from now on changes this number. It is
		// compared right before the switch.
		if j.w.Holder, j.w.Generation, err = j.live.Holder(ctx, j.key(j.w.OldVolume)); err != nil {
			return err
		}
		if j.w.Holder != helperID(j.r.ID, "old") {
			return backup.NewProblem("volume_taken", "Something else holds the database's volume", "It is attached to "+cmp.Or(j.w.Holder, "nothing")+", not to the upgrade.", "Look at what mounts that volume, stop it, and start again.", nil)
		}
		if err := j.save(ctx); err != nil {
			return err
		}
		if _, err := j.sh(ctx, w, "Copying the data", scriptCopy, map[string]string{"KILD_REL": j.w.OldRel}, ""); err != nil {
			return err
		}
	} else if err := j.copyLive(ctx, w); err != nil {
		return err
	}
	out, err := j.sh(ctx, w, "Looking at the copy", scriptKeep, nil, "")
	if err != nil {
		return err
	}
	if v, _ := strconv.Atoi(strings.TrimSpace(string(out))); v != j.w.From {
		return backup.NewProblem("copy_wrong", "The copy is not what was checked", fmt.Sprintf("Its data is of version %s, and the check saw %d.", strings.TrimSpace(string(out)), j.w.From), "Start it again.", nil)
	}
	return j.takeOut(ctx, w)
}

// copyLive copies the running server: its own base backup, streamed from its container into ours.
func (j *job) copyLive(ctx context.Context, w *backup.Workload) error {
	from, err := j.live.Workload(ctx)
	if err != nil {
		return err
	}
	err = backup.ExecTo(ctx, from, w, scriptBase, scriptUnpack, nil, nil, func(l string) { j.log("  %s", scrub(l)) })
	var x *backup.ExitError
	if !errors.As(err, &x) {
		return err
	}
	p := failed("Copying the running database", x.Code, x.Stderr)
	switch low := strings.ToLower(x.Stderr); {
	case strings.Contains(low, "wal_level") || strings.Contains(low, "max_wal_senders"):
		p.Code, p.What, p.Why = "wal_level", "The running database can't be copied", "Its settings don't allow a base backup: "+p.Why
		p.Fix = "Run ALTER SYSTEM RESET wal_level; and ALTER SYSTEM RESET max_wal_senders; (or remove them from its start command), restart it, and start again."
	case strings.Contains(low, "no pg_hba.conf entry"):
		p.Code, p.What = "hba_replication", "The running database does not let its own machine copy it"
		p.Fix = `Add the line "host replication all 127.0.0.1/32 trust" to pg_hba.conf in its data directory, run SELECT pg_reload_conf(); and start again.`
	case strings.Contains(low, "has already been removed"):
		p.Code, p.What = "wal_removed", "The database wrote faster than it could be copied"
		set := "wal_keep_size = '4GB'"
		if j.w.From < 13 {
			set = "wal_keep_segments = 256"
		}
		p.Fix = "Let it keep a few gigabytes of log: run in it, one at a time, ALTER SYSTEM SET " + set + "; SELECT pg_reload_conf(); Or rehearse at a quieter time."
	}
	return p
}

// facts asks a server for everything the comparison looks at.
func (j *job) facts(ctx context.Context, s *server, dbs []database, hashMax int64) (facts, error) {
	s.opts = factOpts
	defer func() { s.opts = "" }()
	f := facts{}
	ls, err := s.sql(ctx, "Reading roles and databases", "template1", clusterFacts)
	if err != nil {
		return nil, err
	}
	f.add("", ls)
	for i, d := range dbs {
		if err := j.say(ctx, "Counting and adding up %s (%d of %d)", d.Name, i+1, len(dbs)); err != nil {
			return nil, err
		}
		for _, q := range []string{databaseFacts, fmt.Sprintf(rowFacts, hashMax)} {
			if ls, err = s.sql(ctx, "Reading "+d.Name, d.Name, q); err != nil {
				return nil, err
			}
			f.add(d.Name, ls)
		}
	}
	return f, nil
}

// takeOut starts the old version on the copy, writes down what is in it, and
// gets it ready for the new one.
func (j *job) takeOut(ctx context.Context, w *backup.Workload) error {
	s, err := j.start(ctx, w, "the old version on the copy", workDir+"/old", j.w.Super, j.w.From, false)
	if err != nil {
		return err
	}
	l, err := read(ctx, s.sql)
	if err != nil {
		return err
	}
	l.LibcKind, l.Libc = j.w.Probe.LibcKind, j.w.Probe.Libc
	if out, err := j.sh(ctx, w, "Looking at the old image", scriptLiveFiles, map[string]string{"KILD_DIR": workDir + "/old"}, ""); err != nil {
		return err
	} else if k, v := libc(string(out)); k != "" {
		l.LibcKind, l.Libc = k, v
	}
	if x := l.of("prepared"); len(x) > 0 { // since the check
		return backup.NewProblem("prepared_transactions", "There are prepared transactions", "They are half way through a two-phase commit, and an upgrade can't carry them ("+strings.Join(x, ", ")+").", "Finish each with COMMIT PREPARED '<id>'; or ROLLBACK PREPARED '<id>'; and start again.", nil)
	}
	j.info, j.dbs, j.sorts = l, l.open(), sortsAnew(l, j.w.Probe)
	if j.old, err = j.facts(ctx, s, j.dbs, int64(setHashMax.Get(j.Config, j.set))); err != nil {
		return err
	}
	if j.conf, err = s.sql(ctx, "Reading the configuration", "template1", confRows); err != nil {
		return err
	}
	j.pub, j.libs = map[string]string{}, map[string]bool{}
	for _, d := range j.dbs {
		ls, err := s.sql(ctx, "Reading the public schema of "+d.Name, d.Name, publicSQL)
		if err != nil {
			return err
		}
		j.pub[d.Name] = "DROP SCHEMA IF EXISTS public;"
		if len(ls) > 0 {
			j.pub[d.Name] = ls[0].at(1)
		}
		_, err = s.sql(ctx, "Loading the libraries of "+d.Name, d.Name, loadLibraries)
		var p *backup.Problem
		if err != nil && !errors.As(err, &p) {
			return err
		}
		j.libs[d.Name] = err == nil
	}
	if j.w.Method == MethodDump {
		if err := j.dump(ctx, s, w); err != nil {
			return err
		}
	}
	paths, err := s.sql(ctx, "Finding the old version's files", "template1", `SELECT json_build_array(name, setting) FROM pg_config;`)
	if err != nil {
		return err
	}
	if err := s.stop(ctx, "the old version on the copy"); err != nil {
		return err
	}
	if j.w.Method == MethodDump {
		if _, err := j.sh(ctx, w, "Removing the copied files", scriptDropOld, nil, ""); err != nil {
			return err
		}
	} else {
		at := map[string]string{}
		for _, x := range paths {
			at[x.at(0)] = x.at(1)
		}
		if _, err := j.sh(ctx, w, "Packing the old version's programs", scriptBundle, map[string]string{"KILD_BIN": at["BINDIR"], "KILD_LIB": at["PKGLIBDIR"], "KILD_SHARE": at["SHAREDIR"]}, ""); err != nil {
			return err
		}
	}
	if err := j.live.DropHelper(ctx, j.r.ID, helperID(j.r.ID, "old")); err != nil {
		return err
	}
	if err := j.live.Release(ctx, j.key(j.w.NewVolume), helperID(j.r.ID, "old")); err != nil {
		return err
	}
	return j.end(ctx, fmt.Sprintf("%s in %d databases", backup.HumanBytes(databaseSize(l)), len(j.dbs)))
}

func (j *job) dump(ctx context.Context, s *server, w *backup.Workload) error {
	env := map[string]string{"KILD_USER": s.super}
	if _, err := j.sh(ctx, w, "Reading the roles", scriptGlobals, env, ""); err != nil {
		return err
	}
	for i, d := range j.dbs {
		if err := j.say(ctx, "Dumping %s (%d of %d, %s)", d.Name, i+1, len(j.dbs), backup.HumanBytes(d.Size)); err != nil {
			return err
		}
		env := map[string]string{"KILD_USER": s.super, "KILD_DB": d.Name, "KILD_N": strconv.Itoa(i), "KILD_JOBS": j.jobs(), "KILD_ROOTS": cond(j.sorts, "1", "")}
		if _, err := j.sh(ctx, w, "Dumping "+d.Name, scriptDump, env, ""); err != nil {
			return err
		}
	}
	return nil
}

// upgrade makes the new version's data out of the copy.
func (j *job) upgrade(ctx context.Context) error {
	if err := j.begin(ctx, stepUpgrade); err != nil {
		return err
	}
	w, err := j.helper(ctx, "new", j.w.ToImage, backup.HelperMount{Volume: j.key(j.w.NewVolume), Path: newMount})
	if err != nil {
		return err
	}
	j.new = w
	dir := workDir + "/new"
	if _, err := j.sh(ctx, w, "Creating the new data directory", scriptInit, map[string]string{"KILD_DIR": dir, "KILD_USER": j.w.Super, "KILD_ARGS": strings.Join(initArgs(j.info, j.w.To, j.w.Method), "\n")}, ""); err != nil {
		return err
	}
	// Nothing here has to survive a power cut: after one it all starts again.
	// Before the switch every file is flushed (scriptFinish).
	fast := []string{"fsync=off", "full_page_writes=off"}
	var s *server
	if j.w.Method == MethodDump {
		if s, err = j.start(ctx, w, "the new version", dir, j.w.Super, j.w.To, false, append(fast, "wal_level=minimal", "max_wal_senders=0")...); err != nil {
			return err
		}
		if err := j.restore(ctx, s, w); err != nil {
			return err
		}
	} else {
		if err := j.say(ctx, "Running pg_upgrade"); err != nil {
			return err
		}
		if _, err := j.sh(ctx, w, "pg_upgrade", scriptUpgrade, map[string]string{"KILD_DIR": dir, "KILD_USER": j.w.Super, "KILD_JOBS": j.jobs(), "KILD_OLDOPTS": j.upgradeOpts(j.w.From), "KILD_NEWOPTS": j.upgradeOpts(j.w.To)}, ""); err != nil {
			return err
		}
		if s, err = j.start(ctx, w, "the new version", dir, j.w.Super, j.w.To, false, fast...); err != nil {
			return err
		}
	}
	if err := j.settle(ctx, s, w); err != nil {
		return err
	}
	if err := s.stop(ctx, "the new version"); err != nil {
		return err
	}
	for _, auto := range []bool{false, true} {
		text, dropped := carried(j.conf, j.w.Probe, auto)
		if len(dropped) > 0 {
			j.log("Left out, because Postgres %d does not have them: %s", j.w.To, strings.Join(dropped, ", "))
		}
		if text == "" {
			continue
		}
		file := cond(auto, "postgresql.auto.conf", "postgresql.conf")
		if !auto {
			text = fmt.Sprintf("\n# From the configuration of Postgres %d\n", j.w.From) + text
		}
		if _, err := j.sh(ctx, w, "Writing the configuration", scriptConf, map[string]string{"KILD_DIR": dir, "KILD_FILE": file}, text); err != nil {
			return err
		}
	}
	return j.end(ctx, fmt.Sprintf("Postgres %s holds the data", j.w.Probe.VersionText))
}

// upgradeOpts are for the servers pg_upgrade starts by itself.
func (j *job) upgradeOpts(major int) string {
	var b strings.Builder
	for _, x := range append(strings.Split(j.settings(major), "\n"), "archive_mode=off", "logging_collector=off", "ssl=off", "huge_pages=off", "jit=off") {
		n, v, _ := strings.Cut(x, "=")
		b.WriteString("-c " + n + "=" + shq(v) + " ")
	}
	if strings.Contains(j.w.Boot["shared_preload_libraries"], timescale) {
		b.WriteString("-c timescaledb.restoring=on ")
	}
	return strings.TrimSpace(b.String())
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func (j *job) restore(ctx context.Context, s *server, w *backup.Workload) error {
	if _, err := j.sh(ctx, w, "Creating the roles", scriptRoles, map[string]string{"KILD_USER": s.super, "KILD_QUOTED": j.info.SuperQuoted, "KILD_SED": cond(j.w.From < 16 && j.w.To >= 16, sedGrantor, "")}, ""); err != nil {
		return err
	}
	// The two every new server has are replaced last, each from the other.
	order := []int{}
	for i, d := range j.dbs {
		if d.Name != "template1" && d.Name != "postgres" {
			order = append(order, i)
		}
	}
	for _, n := range []string{"template1", "postgres"} {
		order = append(order, slices.IndexFunc(j.dbs, func(d database) bool { return d.Name == n }))
	}
	for k, i := range order {
		name, n := "postgres", "" // the old server had none: neither has the new one
		if i >= 0 {
			name, n = j.dbs[i].Name, strconv.Itoa(i)
			if err := j.say(ctx, "Restoring %s (%d of %d, %s)", name, k+1, len(order), backup.HumanBytes(j.dbs[i].Size)); err != nil {
				return err
			}
		}
		env := map[string]string{"KILD_USER": s.super, "KILD_DB": name, "KILD_N": n, "KILD_JOBS": j.jobs(), "KILD_CONN": cond(name == "postgres", "template1", "postgres"), "KILD_DROP": cond(name == "postgres" || name == "template1", "1", "")}
		if _, err := j.sh(ctx, w, "Restoring "+name, scriptRestore, env, ""); err != nil {
			return err
		}
	}
	return nil
}

// An index in the old order misses rows and says nothing. Which ones depend on
// how text sorts can't be seen from outside for an expression, a condition or a
// type made of others, so those are built again too. The order of jsonb values
// is that of the text in them.
const reindexSQL = `SELECT format('REINDEX INDEX %s', i.indexrelid::regclass) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
 WHERE c.relkind = 'i' AND i.indrelid >= 16384 AND (i.indexprs IS NOT NULL OR i.indpred IS NOT NULL OR EXISTS (SELECT FROM unnest(i.indcollation::oid[]) o WHERE o NOT IN (0, 950, 951))
 OR EXISTS (SELECT FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid WHERE a.attrelid = i.indrelid AND a.attnum = ANY (i.indkey::int2[]) AND (t.typtype IN ('r', 'd', 'c', 'm') OR t.typelem <> 0 OR t.typname = 'jsonb'))) \gexec
`

const collationSQL = `SELECT format('ALTER COLLATION %s REFRESH VERSION', oid::regcollation) FROM pg_collation WHERE collversion IS NOT NULL AND collversion IS DISTINCT FROM pg_collation_actual_version(oid) \gexec
`

// databaseCollationSQL is for 15 and newer, which remember a version for every database.
const databaseCollationSQL = `SELECT format('ALTER DATABASE %I REFRESH COLLATION VERSION', current_database()) WHERE (SELECT datcollversion IS NOT NULL FROM pg_database WHERE datname = current_database()) \gexec
`

// settle does what neither tool does by itself.
func (j *job) settle(ctx context.Context, s *server, w *backup.Workload) error {
	s.opts = "-c session_replication_role=replica" // before 17 nothing else keeps the user's event triggers quiet
	defer func() { s.opts = "" }()
	for _, d := range j.dbs {
		sql := j.pub[d.Name] + "\n"
		if j.w.Method == MethodLink && j.sorts {
			if err := j.say(ctx, "Building the text indexes of %s again", d.Name); err != nil {
				return err
			}
			// shortcut: one index after the other; split them over sessions when that is too slow for large databases.
			sql += reindexSQL
		}
		sql += collationSQL
		if j.w.To >= 15 {
			sql += databaseCollationSQL
		}
		if _, err := s.sql(ctx, "Finishing "+d.Name, d.Name, sql); err != nil {
			return err
		}
	}
	if j.w.Method == MethodLink {
		if _, err := j.sh(ctx, w, "Updating the extensions", scriptExtensions, map[string]string{"KILD_USER": s.super}, ""); err != nil {
			return err
		}
	}
	if !setAnalyze.Get(j.Config, j.set) {
		return nil
	}
	if err := j.say(ctx, "Collecting statistics"); err != nil {
		return err
	}
	// Since 18 pg_upgrade brings the statistics along; only the rest is missing.
	missing := cond(j.w.Method == MethodLink && j.w.To >= 18, "--missing-stats-only", "")
	_, err := j.sh(ctx, w, "Collecting statistics", scriptAnalyze, map[string]string{"KILD_USER": s.super, "KILD_JOBS": j.jobs(), "KILD_MISSING": missing}, "")
	return err
}

// compare asks the new server what the old one was asked. It runs with the
// configuration it will have, so one that does not start is found here.
func (j *job) compare(ctx context.Context) error {
	if err := j.begin(ctx, stepCompare); err != nil {
		return err
	}
	dir := workDir + "/new"
	s, err := j.start(ctx, j.new, "the new version with the old configuration", dir, j.w.Super, j.w.To, true)
	if err != nil {
		return err
	}
	now, err := j.facts(ctx, s, j.dbs, 4*int64(setHashMax.Get(j.Config, j.set))) // a table may be larger now
	if err != nil {
		return err
	}
	j.w.Baseline = map[string][]string{}
	for _, d := range j.dbs {
		if j.libs[d.Name] {
			if _, err := s.sql(ctx, "Loading the libraries of "+d.Name, d.Name, loadLibraries); err != nil {
				return err
			}
		}
		if _, err := s.sql(ctx, "Using the extensions of "+d.Name, d.Name, extensionChecks); err != nil {
			return err
		}
		ls, err := s.sql(ctx, "Counting changes in "+d.Name, d.Name, changesSQL)
		if err != nil {
			return err
		}
		for _, x := range ls {
			j.w.Baseline[d.Name] = []string{x.at(2), x.at(3)}
		}
	}
	if err := s.stop(ctx, "the new version"); err != nil {
		return err
	}
	c := compare(j.old, now)
	j.w.Compared = c
	for _, d := range c.Differences {
		j.log("  different: %s", d)
	}
	if n := len(c.Differences); n > 0 {
		return backup.NewProblem("compare_failed", "The upgraded copy is not the same", fmt.Sprintf("Differences: %d. First: %s.", n, strings.Join(c.Differences[:min(n, 3)], "; ")),
			"The log lists all of them. If it is an object you don't need, drop it and start again. Otherwise report it with kild doctor --bundle.", nil)
	}
	out, err := j.sh(ctx, j.new, "Moving the data into place", scriptFinish, map[string]string{"KILD_REL": j.w.NewRel}, "")
	if err != nil {
		return err
	}
	if v, _ := strconv.Atoi(strings.TrimSpace(string(out))); v != j.w.To {
		return backup.NewProblem("copy_wrong", "The new data is not of the new version", fmt.Sprintf("It says %q, and %d was expected.", strings.TrimSpace(string(out)), j.w.To), "Start it again.", nil)
	}
	return j.end(ctx, fmt.Sprintf("%d databases, %d tables, %d rows, %d sequences, %d extensions. All match.", c.Databases, c.Tables, c.Rows, c.Sequences, c.Extensions))
}

// rehearse runs all of it on a copy of the running database and throws the
// copy away. There is no way from here to the switch. ctx ends when Kild
// stops, rctx also when someone stops the rehearsal.
func (j *job) rehearse(ctx, rctx context.Context) error {
	rctx, cancel := j.limit(rctx)
	defer cancel()
	err := func() error {
		if j.w.Stop {
			return errStopped
		}
		for _, f := range []func(context.Context) error{j.check, j.copy, j.upgrade, j.compare} {
			if err := f(rctx); err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil && interrupted(ctx, err) {
		return err
	}
	var e *store.BackupError
	if err != nil {
		e = why(rctx, err)
	}
	if err := j.discard(ctx); err != nil {
		return err
	}
	if e != nil {
		return j.fail(ctx, e, false)
	}
	var took time.Duration
	for _, s := range j.r.Steps {
		if s.Name != stepCheck {
			took += s.FinishedAt.Sub(*s.StartedAt)
		}
	}
	took += setOverhead.Get(j.Config, j.set)
	j.w.EstimateMs = took.Milliseconds()
	j.w.EstimateMaxMs = took.Milliseconds() * int64(100+setPad.Get(j.Config, j.set)) / 100
	j.r.State = store.RestoreDone
	j.log("The rehearsal worked. Writes would stop for about %s.", took.Round(time.Second))
	return j.save(ctx)
}

// limit ends a run that takes longer than pgupgrade.timeout, counted from its first try.
func (j *job) limit(ctx context.Context) (context.Context, context.CancelFunc) {
	d := setTimeout.Get(j.Config, j.set)
	return context.WithDeadlineCause(ctx, j.w.Began.Add(d), backup.NewProblem("timed_out", "It took too long", "It was not done after "+d.String()+".", "Raise pgupgrade.timeout, or choose pg_upgrade as the method, then start again.", nil))
}

// again repeats something that has to happen, for a while; then the job comes back to it.
func (j *job) again(ctx context.Context, f func() error) error {
	for end := time.Now().Add(setStart.Get(j.Config, j.set)); ; {
		err := f()
		if err == nil || interrupted(ctx, err) || errors.Is(err, errServed) || errors.Is(err, ErrChanged) || errors.Is(err, component.ErrNotFound) || time.Now().After(end) {
			return err
		}
		j.log("Trying again: %s", scrub(err.Error()))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
