package pgha

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/store/sqlite"
	"github.com/lu2000luk/kild/core/vars"
)

// Machines in memory. Volumes hold a log of rows with a timeline, members are
// configured by nothing but the files Kild deployed, and they behave as
// Patroni does: a lead needs a majority of the voters of its own cluster, a
// replica copies, follows, or rewinds. Kild talks to them over the real
// requests with the real certificates. A client writes through the proxy that
// is deployed, and every row it was told is written is counted.

const oldImage = "postgres:18"

type row struct{ TL, N int }

// pgdata is a data directory.
type pgdata struct {
	Log     []row
	TL      int
	Line    int // which timeline that is: two that lead on their own make the same number
	Ends    int // clean ends in the log
	State   string
	Role    string // the verifier of kild_ha
	Patroni bool   // it has Patroni's files
	Cut     bool   // the log it needs next is gone from the primary
}

func (d *pgdata) lsn() uint64    { return uint64(len(d.Log))*1000 + uint64(d.Ends)*100 }
func (d *pgdata) clone() *pgdata { c := *d; c.Log = slices.Clone(d.Log); return &c }

type fakeVol struct {
	node string
	data *pgdata
}

// proc is a running container.
type proc struct {
	dep, res, node, vol, part string
	files                     map[string]string
	env                       map[string]string
	started                   time.Time
	// members
	scope, name string
	conf        map[string]any
	noFailover  bool
	primary     bool
	state       string
}

// cluster is what the voters of one shape know.
type cluster struct {
	init   bool
	leader string // resource
	sync   string // the member a commit waits for
	conf   map[string]any
	optime uint64
	seen   map[string]bool // members it had
	fail   bool            // failsafe is on now
}

type world struct {
	needs  string // what keepsSQL answers
	t      *testing.T
	mu     sync.Mutex
	st     store.Store
	env    *domain.Environment
	db     string
	nodes  []placement.Node
	off    map[string]bool // without power
	cut    map[string]bool // runs on, and reaches nobody else
	blind  map[string]bool // only Kild does not reach it
	late   map[string]bool // Kild does not reach it, and does not know yet
	vols   map[string]*fakeVol
	procs  map[string]*proc
	dcs    map[string]*cluster
	slow   map[string]bool // members that don't follow
	deaf   map[string]bool // members that never get anything
	lines  int
	copies map[string]int    // how often a member copied everything
	login  error             // why members can't log in to the primary
	mark   string            // what scriptMark says
	says   map[string]string // the state of a member whose copy never ends
	early  int               // so many answers to /primary come from one that holds the lead and does not take writes yet
	looked func()            // after Kild looked at a volume
	bad    map[string]int    // volumes that can't be looked at, so many times
	hangs  map[string]bool   // volumes on a machine that hangs: a look at them never ends
	hold   bool              // nobody is elected
	broken map[string]bool   // parts whose container never starts: by part, or image
	images map[string]*ImageFacts
	empty  map[string]string        // why a deployment of a part would be refused
	stuck  map[string]bool          // parts that don't stop
	asked  func(member, sql string) // before a statement runs
	held   map[string]chan struct{} // parts whose start takes until this is closed
	facts  func(f *Facts)
	acked  []int
	next   int
	slots  []slotFact

	backups   int
	backupErr error
	dropped   []string
	deploys   []string // parts, in the order they started
	refuse    string   // answer of /switchover
	instead   string   // it switches over to this member, whatever was asked
	commitErr error

	live machines // real containers take the place of those in memory
}

// machines are hooks for live_test.go.
type machines interface {
	run(p *proc, r *domain.Resource) error
	end(p *proc)
	refile(p *proc)
}

func (w *world) reach(a, b string) bool {
	return !w.off[a] && !w.off[b] && (a == b || !w.cut[a] && !w.cut[b])
}

// kild says whether the server reaches a machine; it runs on "server".
func (w *world) kild(node string) bool { return w.reach(placement.Server, node) && !w.blind[node] }

func (w *world) Nodes() []placement.Node {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := slices.Clone(w.nodes)
	for i := range out {
		if !w.kild(out[i].ID) && !w.late[out[i].ID] {
			out[i].Gone, out[i].Out = true, "unreachable"
		}
	}
	return out
}

func (w *world) votes(p *proc) (up, all int) {
	for _, v := range w.procs {
		if v.part == domain.HAVoter && v.env["ETCD_INITIAL_CLUSTER_TOKEN"] == p.scope && w.reach(p.node, v.node) {
			up++
		}
	}
	for _, v := range w.procs {
		if v.env["ETCD_INITIAL_CLUSTER_TOKEN"] == p.scope {
			all = strings.Count(v.env["ETCD_INITIAL_CLUSTER"], ",") + 1
		}
	}
	return up, all
}

func ancestor(a, b []row) bool { return len(a) <= len(b) && slices.Equal(a, b[:len(a)]) }

// tick lets the clusters do their rounds.
func (w *world) tick() {
	for scope, c := range w.dcs {
		var ms []*proc
		for _, id := range slices.Sorted(maps.Keys(w.procs)) {
			if p := w.procs[id]; p.scope == scope && !w.off[p.node] {
				ms = append(ms, p)
			}
		}
		quorum := func(p *proc) bool { up, all := w.votes(p); return all > 0 && up > all/2 }
		data := func(p *proc) *pgdata { return w.vols[p.vol].data }
		c.fail = false
		lead := func(p *proc) {
			if c.leader != p.res {
				w.promoted(data(p))
			}
			c.init, c.leader, p.primary, p.state = true, p.res, true, "running"
			data(p).State = "in production"
		}
		for _, p := range ms {
			if p.primary && p.res == c.leader && !quorum(p) {
				all := c.conf["failsafe_mode"] == true
				for m := range c.seen {
					q := w.procs[m]
					all = all && q != nil && w.reach(p.node, q.node)
				}
				if all && !slices.ContainsFunc(ms, quorum) {
					c.fail = true
				} else {
					p.primary, p.state = false, "running" // read-only
				}
			} else if p.primary && p.res != c.leader {
				p.primary, p.state = false, "running"
			}
		}
		if q := w.procs[c.leader]; !c.fail && (q == nil || w.off[q.node] || !q.primary) && c.init && !w.hold {
			if q == nil || w.off[q.node] || !quorum(q) {
				c.leader = ""
			}
		}
		for _, p := range ms {
			d := data(p)
			switch {
			case !quorum(p) || c.fail:
			case !c.init && (p.conf["bootstrap"] != nil || d != nil): // told to, or not: Patroni takes any data it finds for a new cluster's
				if boot, _ := p.conf["bootstrap"].(map[string]any); boot != nil {
					if d == nil || boot["method"] != "none" {
						w.t.Errorf("%s would make an empty database", p.name)
						continue
					}
					c.conf = boot["dcs"].(map[string]any)
				}
				lead(p)
			case c.leader == p.res:
				lead(p)
			case c.leader == "" && c.init && !w.hold && d != nil && !p.noFailover && (c.sync == "" && c.optime-min(c.optime, d.lsn()) <= uint64(num(c.conf["maximum_lag_on_failover"])) || c.sync == p.res):
				best := true
				for _, o := range ms {
					best = best && (o == p || !quorum(o) || data(o) == nil || o.noFailover || data(o).lsn() <= d.lsn())
				}
				if best {
					lead(p)
				}
			}
		}
		q := w.procs[c.leader]
		if q == nil || !q.primary || w.off[q.node] {
			for _, p := range ms {
				if !p.primary && data(p) != nil {
					p.state = "running"
				}
			}
			continue
		}
		src := data(q)
		c.sync = ""
		for _, p := range ms {
			if p == q || !w.reach(p.node, q.node) || !quorum(p) && !c.fail {
				continue
			}
			pw := p.conf["postgresql"].(map[string]any)["authentication"].(map[string]any)["replication"].(map[string]any)["password"].(string)
			if !scramOK(src.Role, pw) {
				p.state = "starting"
				continue
			}
			if data(p) == nil {
				p.state = "creating replica"
				p.state = cmp.Or(w.says[p.name], p.state)
				if w.slow[p.name] || w.says[p.name] != "" {
					continue
				}
				w.vols[p.vol].data = src.clone()
				w.copies[p.name]++
			}
			d := data(p)
			if d.TL == src.TL && d.Line != src.Line || d.Cut || w.deaf[p.name] { // the same number is never rewound, and what it reads makes no sense
				if p.state = "running"; w.mark != "" {
					p.state = "starting"
				}
				continue
			}
			if !ancestor(d.Log, src.Log) { // rewind
				*d = *src.clone()
			}
			d.State, d.Patroni, p.state = "in archive recovery", true, "streaming"
			c.seen[p.res] = true
			if !w.slow[p.name] {
				role := *src.clone()
				d.Log, d.TL, d.Line, d.Ends, d.Role = role.Log, role.TL, role.Line, role.Ends, role.Role
				if c.conf["synchronous_mode"] == true && c.sync == "" {
					c.sync = p.res
				}
			}
		}
		c.seen[q.res], c.optime = true, src.lsn()
	}
}

// promoted begins the next timeline.
func (w *world) promoted(d *pgdata) {
	w.lines++
	d.TL, d.Line = d.TL+1, w.lines
}

// alone has a primary that nobody reaches start again. It leads once more, by its own voters.
func (w *world) alone(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, p := range w.procs {
		if p.name == name {
			w.dcs[p.scope].leader, p.primary = "", false
			w.tick()
			if !p.primary {
				w.t.Errorf("%s does not lead on its own", name)
			}
		}
	}
}

func num(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	}
	return 0
}

func scramOK(verifier, password string) bool {
	var iter int
	f := strings.FieldsFunc(verifier, func(r rune) bool { return r == '$' || r == ':' })
	if len(f) != 5 {
		return false
	}
	_, _ = fmt.Sscan(f[1], &iter)
	salt, _ := base64.StdEncoding.DecodeString(f[2])
	k, _ := pbkdf2.Key(sha256.New, password, salt, iter, 32)
	h := hmac.New(sha256.New, k)
	h.Write([]byte("Server Key"))
	return base64.StdEncoding.EncodeToString(h.Sum(nil)) == f[4]
}

// write is a client on the server's machine. It says whether the row was acknowledged.
func (w *world) write() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tick()
	head, err := w.st.GetRevision(context.Background(), w.env.ID, 0)
	if err != nil {
		w.t.Error(err)
		return false
	}
	w.next++
	db := w.procs[w.db]
	if head.Document.Resources[w.db] != nil && !head.Document.Resources[w.db].InHA() {
		if db == nil || db.part != "" || !w.kild(db.node) {
			return false
		}
		d := w.vols[db.vol].data
		d.Log = append(d.Log, row{d.TL, w.next})
		w.acked = append(w.acked, w.next)
		return true
	}
	var to []*proc
	for _, id := range domain.HAParts(head.Document, w.db) {
		front := w.procs[id]
		if front == nil || front.part != domain.HAProxy {
			continue
		}
		for _, p := range w.procs {
			if p.scope != "" && p.primary && w.kild(p.node) && signedBy(p.files[confDir+"/tls.crt"], front.files[proxyDir+"/ca.crt"]) && strings.Contains(front.files[proxyDir+"/haproxy.cfg"], "server "+p.name+" ") {
				to = append(to, p)
			}
		}
	}
	if len(to) > 1 {
		w.t.Errorf("the address goes to two primaries: %s and %s", to[0].name, to[1].name)
	}
	if len(to) == 0 {
		return false
	}
	d, c := w.vols[to[0].vol].data, w.dcs[to[0].scope]
	d.Log = append(d.Log, row{d.TL, w.next})
	if c.sync != "" {
		w.tick()
	}
	w.acked = append(w.acked, w.next)
	return true
}

// lost are the acknowledged rows that the database which serves does not have.
func (w *world) lost() (out []int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tick()
	have := map[int]bool{}
	for _, p := range w.procs {
		if (p.primary || p.res == w.db && p.part == "") && w.kild(p.node) {
			for _, r := range w.vols[p.vol].data.Log {
				have[r.N] = true
			}
		}
	}
	for _, n := range w.acked {
		if !have[n] {
			out = append(out, n)
		}
	}
	return out
}

func signedBy(cert, ca string) bool {
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(ca))
	b, _ := pem.Decode([]byte(cert))
	if b == nil {
		return false
	}
	leaf, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return false
	}
	_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return err == nil
}

// ---- World ----

var errAway = errors.New("the machine does not answer")

func (w *world) at(res string) (*proc, error) {
	w.tick()
	p := w.procs[res]
	if p == nil {
		return nil, errors.New("it does not run")
	}
	if !w.kild(p.node) {
		return nil, errAway
	}
	return p, nil
}

func (w *world) Facts(context.Context, string, string) (*Facts, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	p, err := w.at(w.db)
	if err != nil {
		return nil, err
	}
	f := &Facts{Version: 180001, User: "app", Super: true, DataDir: "/var/lib/postgresql/data/pgdata", HBA: "/var/lib/postgresql/data/pgdata/pg_hba.conf", Conf: "/var/lib/postgresql/data/pgdata/postgresql.conf", PostgresDB: true,
		Settings: map[string]string{"max_connections": "250", "wal_level": "replica", "max_wal_senders": "10", "max_replication_slots": "10"}, Collations: []string{"en_US.utf8"}, Libc: "glibc 2.41", Slots: w.slots,
		Extensions: map[string][]string{"plpgsql": {"app"}}, Name: "db", Image: oldImage, DeploymentID: p.dep, VolumeID: p.vol, MountPath: "/var/lib/postgresql/data", Node: p.node, Used: 3 << 30, Size: 100 << 30, Free: 90 << 30}
	if w.facts != nil {
		w.facts(f)
	}
	return f, nil
}

func (w *world) Image(_ context.Context, _, _, image string, _ *Facts) (*ImageFacts, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if f := w.images[image]; f != nil {
		return f, nil
	}
	return nil, refuse("image_missing", "The group's image can't be started: "+image, "not found", "Build it.", nil)
}

func (w *world) Backup(_ context.Context, _, _, id string) (string, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if id == "" {
		w.backups++
		return "bkp_1", false, nil
	}
	return id, w.backupErr == nil, w.backupErr
}

var verifier = regexp.MustCompile(`PASSWORD '([^']+)'`)

func (w *world) SQL(_ context.Context, _, member, sql string) (string, error) {
	if w.asked != nil {
		w.asked(member, sql)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	p, err := w.at(member)
	if err != nil {
		return "", err
	}
	d := w.vols[p.vol].data
	if d == nil {
		return "", errors.New("it is starting up")
	}
	writes := p.primary || p.part == ""
	switch {
	case strings.Contains(sql, "ALTER ROLE "+roleName):
		if !writes {
			return "", errors.New("cannot execute it in a read-only transaction")
		}
		d.Role = verifier.FindStringSubmatch(sql)[1]
		w.tick()
	case sql == dropRoleSQL:
		if !writes {
			return "", errors.New("cannot execute it in a read-only transaction")
		}
		d.Role = ""
	case strings.Contains(sql, "pg_last_wal_receive_lsn"):
		return fmt.Sprintf("%X/%X", d.lsn()>>32, d.lsn()&0xffffffff), nil
	case sql == keepsSQL:
		return w.needs, nil
	case sql == "SELECT 1;", strings.Contains(sql, "CHECKPOINT"), strings.Contains(sql, "progress_basebackup"):
	default:
		w.t.Errorf("unknown SQL: %s", sql)
	}
	return "", nil
}

// end stops a container.
func (w *world) end(res string, clean bool) {
	p := w.procs[res]
	if p == nil {
		return
	}
	delete(w.procs, res)
	if w.live != nil {
		w.live.end(p)
		return
	}
	v := w.vols[p.vol]
	if v == nil || v.data == nil || p.part == domain.HAVoter {
		return
	}
	writer := p.primary || p.part == ""
	if clean && writer { // the end of the log reaches the replicas that listen
		d := v.data
		before := d.clone()
		d.Ends++
		for _, q := range w.procs {
			if q.scope != "" && q.scope == p.scope && q.state == "streaming" && w.reach(p.node, q.node) && !w.slow[q.name] {
				o := w.vols[q.vol].data
				if ancestor(o.Log, before.Log) {
					o.Log, o.TL, o.Line, o.Ends = slices.Clone(d.Log), d.TL, d.Line, d.Ends
				}
			}
		}
		d.State = "shut down"
	} else if clean {
		v.data.State = "shut down in recovery"
	}
	if c := w.dcs[p.scope]; c != nil && c.leader == res {
		c.leader = ""
	}
}

func (w *world) Hurry(_ context.Context, _, _, dir string) (func(context.Context), error) {
	if !strings.HasPrefix(dir, "/var/lib/postgresql/data") {
		w.t.Errorf("hurried in %q", dir)
	}
	return func(context.Context) {}, nil
}

func (w *world) StartsEmpty(_ context.Context, _, res string) (string, error) {
	return w.empty[res], nil
}

func (w *world) Gone(_ context.Context, _, res string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stuck[res] {
		return errors.New("its container does not stop")
	}
	if p := w.procs[res]; p != nil {
		if !w.kild(p.node) {
			delete(w.late, p.node) // its heartbeats run out while Kild tries
			return errAway
		}
		w.end(res, true)
	}
	return nil
}

func (w *world) Volume(ctx context.Context, _ string, member Part, image, script string, env map[string]string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	vol := member.Volume
	if w.hangs[vol] {
		w.mu.Unlock()
		<-ctx.Done()
		w.mu.Lock()
		return "", ctx.Err()
	}
	if w.bad[vol] > 0 {
		if w.bad[vol]--; w.looked != nil {
			defer func() { w.mu.Unlock(); w.looked(); w.mu.Lock() }()
		}
		return "", errors.New("the disk does not answer")
	}
	v := w.vols[vol]
	if script == scriptMeet && (v == nil || v.data == nil) {
		return "", nil
	}
	if v == nil || v.data == nil {
		return "", errors.New("there is nothing on it")
	}
	if !w.kild(v.node) {
		return "", errAway
	}
	for _, p := range w.procs {
		if p.vol == vol {
			w.t.Errorf("a helper would mount the volume %s uses", p.name)
		}
	}
	if !strings.HasPrefix(env["KILD_DATA"], "/var/lib/postgresql/data") {
		w.t.Errorf("data directory %q", env["KILD_DATA"])
	}
	switch script {
	case scriptState:
		at := v.data.lsn()
		if v.data.State == "shut down" {
			at -= 100
		}
		return fmt.Sprintf("state %s\ncheckpoint %X/%X\ntimeline %d", v.data.State, at>>32, at&0xffffffff, v.data.TL), nil
	case scriptClean:
		v.data.Patroni = false
		return "", nil
	case scriptMeet:
		switch since, err := strconv.Atoi(env["KILD_SINCE"]); {
		case err != nil || since < 1:
			w.t.Errorf("since timeline %q", env["KILD_SINCE"])
		case v.data.TL < since:
		case env["KILD_FRESH"] != "on":
			if w.looked != nil {
				defer func() { w.mu.Unlock(); w.looked(); w.mu.Lock() }()
			}
			return "apart", nil
		default:
			v.data = nil
			return "gone", nil
		}
		return "", nil
	}
	w.t.Errorf("unknown script")
	return "", nil
}

func (w *world) Inside(_ context.Context, _, member, script string, _ map[string]string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := w.at(member); err != nil {
		return "", err
	}
	switch script {
	case scriptReach:
		return "", w.login
	case scriptMark:
		return strings.TrimSuffix(w.mark, "no control file"), nil // it says nothing then
	}
	w.t.Errorf("unknown script")
	return "", nil
}

func (w *world) DropVolumes(_ context.Context, _, _ string, volumes []string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	var errs []error
	for _, id := range volumes {
		v := w.vols[id]
		if v == nil {
			continue
		}
		if !w.kild(v.node) {
			errs = append(errs, errAway)
			continue
		}
		for _, p := range w.procs {
			if p.vol == id {
				w.t.Errorf("the volume of %s is deleted while it runs", p.res)
			}
		}
		delete(w.vols, id)
		w.dropped = append(w.dropped, id)
	}
	return errors.Join(errs...)
}

// oneConn is a listener for a single connection.
type oneConn struct{ c chan net.Conn }

func (l oneConn) Accept() (net.Conn, error) {
	c, ok := <-l.c
	if !ok {
		return nil, io.EOF
	}
	return c, nil
}
func (oneConn) Close() error   { return nil }
func (oneConn) Addr() net.Addr { return &net.TCPAddr{} }

func (w *world) Lines(context.Context, string, []string) (Dial, error) { return w.dial, nil }

func (w *world) dial(_ context.Context, part string, port uint32) (net.Conn, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	p, err := w.at(part)
	if err != nil {
		return nil, err
	}
	here, there := net.Pipe()
	l := oneConn{make(chan net.Conn, 1)}
	l.c <- there
	close(l.c)
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, ErrorLog: slog.NewLogLogger(slog.NewTextHandler(io.Discard, nil), slog.LevelError)}
	if p.part == domain.HAVoter {
		srv.Handler = http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if up, all := w.votes(&proc{scope: p.env["ETCD_INITIAL_CLUSTER_TOKEN"], node: p.node}); up <= all/2 {
				rw.WriteHeader(http.StatusServiceUnavailable)
			}
		})
		go func() { _ = srv.Serve(l) }()
		return here, nil
	}
	pair, err := tls.X509KeyPair([]byte(p.files[confDir+"/tls.crt"]), []byte(p.files[confDir+"/tls.key"]))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(p.files[confDir+"/ca.crt"]))
	srv.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { w.rest(rw, r, p) })
	go func() {
		_ = srv.Serve(tls.NewListener(l, &tls.Config{Certificates: []tls.Certificate{pair}, ClientCAs: roots, ClientAuth: tls.VerifyClientCertIfGiven, MinVersion: tls.VersionTLS12}))
	}()
	return here, nil
}

// rest is Patroni's REST API.
func (w *world) rest(rw http.ResponseWriter, r *http.Request, p *proc) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tick()
	c := w.dcs[p.scope]
	say := func(code int, v any) {
		rw.WriteHeader(code)
		_ = json.NewEncoder(rw).Encode(v)
	}
	role := "replica"
	if p.primary {
		role = "primary"
	}
	if r.Method != http.MethodGet && (r.TLS == nil || len(r.TLS.VerifiedChains) == 0) {
		say(http.StatusForbidden, "no certificate")
		return
	}
	d := w.vols[p.vol].data
	tl := 0
	if d != nil {
		tl = d.TL
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /patroni":
		seen := time.Now().Unix()
		if up, all := w.votes(p); up <= all/2 {
			seen -= 100
		}
		state := p.state
		if state == "streaming" { // it says that of itself only in the list of members, which needs the voters
			state = "running"
		}
		out := map[string]any{"state": state, "role": role, "postmaster_start_time": p.started.Format("2006-01-02 15:04:05.999999-07:00"), "timeline": tl, "failsafe_mode_is_active": c.fail && p.primary, "dcs_last_seen": seen}
		if d != nil {
			out["xlog"] = map[string]any{"received_location": d.lsn(), "replayed_location": d.lsn(), "replayed_timestamp": nil, "paused": false}
			if p.primary {
				out["xlog"] = map[string]any{"location": d.lsn()}
			}
		}
		say(200, out)
	case "GET /primary":
		if !p.primary {
			rw.WriteHeader(http.StatusServiceUnavailable)
		} else if w.early > 0 {
			w.early--
			role, tl = "replica", tl-1
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{"role": role, "timeline": tl})
	case "POST /reinitialize":
		if c.leader == "" || c.leader == p.res {
			say(http.StatusServiceUnavailable, "Cluster has no leader, can not reinitialize")
			return
		}
		w.vols[p.vol].data, p.state = nil, "creating replica"
		say(200, "reinitialize started")
	case "GET /cluster":
		if up, all := w.votes(p); up <= all/2 { // it reads it from the voters
			rw.WriteHeader(http.StatusInternalServerError)
			return
		}
		var ms []map[string]any
		for _, id := range slices.Sorted(maps.Keys(w.procs)) {
			q := w.procs[id]
			if q.scope != p.scope || w.off[q.node] || !w.reach(p.node, q.node) && q != p {
				continue
			}
			m := map[string]any{"name": q.name, "role": "replica", "state": q.state, "timeline": 0, "lag": "unknown"}
			if v := w.vols[q.vol].data; v != nil {
				m["timeline"], m["lag"] = v.TL, c.optime-min(c.optime, v.lsn())
			}
			switch id {
			case c.leader:
				m["role"] = "leader"
				delete(m, "lag")
			case c.sync:
				m["role"] = "sync_standby"
			}
			ms = append(ms, m)
		}
		say(200, map[string]any{"members": ms})
	case "GET /config":
		say(200, c.conf)
	case "PATCH /config":
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if up, all := w.votes(p); up <= all/2 {
			say(http.StatusServiceUnavailable, "no voters")
			return
		}
		c.conf, _ = domain.MergePatch(c.conf, in).(map[string]any)
		say(200, c.conf)
	case "POST /switchover", "POST /failover":
		var in struct{ Leader, Candidate string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if w.refuse != "" {
			rw.WriteHeader(http.StatusPreconditionFailed)
			_, _ = io.WriteString(rw, w.refuse)
			return
		}
		in.Candidate = cmp.Or(w.instead, in.Candidate)
		for _, q := range w.procs {
			if q.scope != p.scope || q.name != in.Candidate || w.off[q.node] {
				continue
			}
			if l := w.procs[c.leader]; l != nil && r.URL.Path == "/switchover" {
				if l.name != in.Leader || w.slow[q.name] {
					break
				}
				l.primary = false
			}
			w.promoted(w.vols[q.vol].data)
			q.primary, q.state = true, "running"
			c.leader = q.res
			w.vols[q.vol].data.State = "in production"
			w.tick()
			say(200, "Successfully switched over")
			return
		}
		say(http.StatusPreconditionFailed, "candidate name does not match")
	default:
		w.t.Errorf("unknown request %s %s", r.Method, r.URL.Path)
	}
}

// ---- Host ----

func (w *world) Commit(ctx context.Context, c Change) error {
	if w.commitErr != nil {
		return w.commitErr
	}
	var gone, start []string
	reload := map[string]*domain.Resource{}
	err := w.st.Tx(ctx, func(tx store.Tx) error {
		head, err := tx.GetRevision(ctx, w.env.ID, 0)
		if err != nil {
			return err
		}
		doc := head.Document.Clone()
		if c.Edit != nil {
			if err := c.Edit(tx, doc); err != nil {
				return err
			}
			if err := doc.Validate(); err != nil {
				return err
			}
			if head, err = tx.AppendRevision(ctx, w.env.ID, head.Number, doc, c.Message); err != nil {
				return err
			}
		}
		for id := range w.running() {
			if doc.Resources[id] == nil {
				gone = append(gone, id)
			}
		}
		done := map[string]string{}
		for _, id := range c.Reload {
			p := w.running()[id]
			w.mu.Lock()
			if p != nil && w.kild(p.node) {
				if d, err := tx.GetDeployment(ctx, p.dep); err == nil && sameButFiles(deploy.ReadSnapshot(d).Resource, doc.Resources[id]) {
					done[id], reload[id] = p.dep, doc.Resources[id]
				}
			}
			w.mu.Unlock()
		}
		for _, id := range c.Deploy {
			r := doc.Resources[id]
			if r == nil {
				continue
			}
			if old := c.Rollback[id]; old != "" {
				d, err := tx.GetDeployment(ctx, old)
				if err != nil {
					return err
				}
				if now := deploy.ReadSnapshot(d).Resource; now.Volumes[0] != r.Volumes[0] {
					w.t.Errorf("rolled back to another volume")
				} else {
					r = now
				}
			}
			raw, _ := json.Marshal(deploy.Snapshot{Resource: r, Volumes: mounts(r), Image: imageOf(r), Bindings: map[string]string{"c": "c1", "v": "v1"}, Hostname: domain.NetworkName(doc, id), Env: envOf(doc, r)})
			d := &domain.Deployment{EnvironmentID: w.env.ID, ResourceID: id, Revision: head.Number, State: domain.DeployQueued, Snapshot: raw}
			if err := tx.CreateDeployment(ctx, d); err != nil {
				return err
			}
			done[id] = d.ID
			old, err := tx.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: w.env.ID, ResourceID: id, States: []domain.DeploymentState{domain.DeployPaused}}, store.Page{Limit: 100})
			if err != nil {
				return err
			}
			for _, x := range old.Items { // a new deployment of what is paused takes its place, and is not started (deploy.holdIfPaused)
				for _, to := range []domain.DeploymentState{domain.DeployDeploying, domain.DeployPaused} {
					if d.State != domain.DeployPaused {
						if _, err := tx.TransitionDeployment(ctx, d.ID, d.State, to, "", ""); err != nil {
							return err
						}
						d.State = to
					}
				}
				if _, err := tx.TransitionDeployment(ctx, x.ID, x.State, domain.DeployRemoved, "", ""); err != nil {
					return err
				}
			}
			if d.State == domain.DeployQueued {
				start = append(start, id)
			}
		}
		if c.After != nil {
			return c.After(tx, done)
		}
		return nil
	})
	if err != nil {
		return err
	}
	w.mu.Lock()
	for _, id := range gone {
		if w.kild(w.procs[id].node) {
			w.end(id, true)
		}
	}
	for id, r := range reload {
		w.procs[id].files = w.files(id, r)
		w.configure(w.procs[id])
		if w.live != nil {
			w.live.refile(w.procs[id])
		}
	}
	w.mu.Unlock()
	for _, id := range start { // the engine starts what it can by itself
		if err := w.Start(ctx, w.env.ID, id, ""); err != nil && !strings.Contains(err.Error(), "failed") && !errors.Is(err, store.ErrNotFound) {
			w.t.Logf("start %s: %v", id, err)
		}
	}
	return nil
}

// envOf are a resource's variables; a member's come from the database.
func envOf(doc *domain.Document, r *domain.Resource) map[string]string {
	out := map[string]string{}
	for k, v := range r.Variables {
		if strings.HasPrefix(v.Value, "${{") {
			v = doc.Resources[r.HA.Of].Variables[k]
		}
		out[k] = v.Value
	}
	return out
}

func mounts(r *domain.Resource) (out []deploy.Mount) {
	for _, v := range r.Volumes {
		out = append(out, deploy.Mount{VolumeID: v.Volume, MountPath: v.MountPath})
	}
	return out
}

func sameButFiles(a, b *domain.Resource) bool {
	x, y := *a, *b
	x.Files, y.Files = nil, nil
	return same(x, y)
}

func (w *world) running() map[string]*proc {
	w.mu.Lock()
	defer w.mu.Unlock()
	return maps.Clone(w.procs)
}

func (w *world) files(id string, r *domain.Resource) map[string]string {
	out := map[string]string{}
	open := vars.NewOpener(w.st.Sealer(), w.st, w.env.ID)
	for _, f := range r.Files {
		text := f.Content
		if f.Sealed {
			var err error
			if text, err = open(context.Background(), id, "file:"+f.ID, f.Content); err != nil {
				w.t.Errorf("open %s of %s: %v", f.Path, r.Name, err)
			}
		}
		out[f.Path] = text
	}
	return out
}

func (w *world) configure(p *proc) {
	raw := p.files[confDir+"/patroni.yml"]
	if raw == "" {
		return
	}
	var c map[string]any
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		w.t.Fatal(err)
	}
	tags, _ := c["tags"].(map[string]any)
	p.conf, p.scope, p.name, p.noFailover = c, c["scope"].(string), c["name"].(string), tags["nofailover"] == true
	if w.dcs[p.scope] == nil {
		w.dcs[p.scope] = &cluster{seen: map[string]bool{}}
	}
}

func (w *world) unfinished(ctx context.Context, res string) []*domain.Deployment {
	ds, err := w.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: w.env.ID, ResourceID: res, Unfinished: true}, store.Page{Limit: 100})
	if err != nil {
		w.t.Error(err)
		return nil
	}
	return ds.Items
}

func (w *world) move(ctx context.Context, d *domain.Deployment, to domain.DeploymentState, msg string) error {
	return w.st.Tx(ctx, func(tx store.Tx) error {
		_, err := tx.TransitionDeployment(ctx, d.ID, d.State, to, "", msg)
		if err == nil {
			d.State = to
		}
		return err
	})
}

func (w *world) Stop(ctx context.Context, _, res string) error {
	for _, d := range w.unfinished(ctx, res) {
		to := domain.DeployCancelled
		if d.State == domain.DeployActive {
			to = domain.DeployPaused
		}
		if d.State != domain.DeployPaused && d.State != domain.DeployDraining {
			if err := w.move(ctx, d, to, ""); err != nil {
				return err
			}
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if p := w.procs[res]; p != nil && w.kild(p.node) {
		w.end(res, true)
	}
	return nil
}

func (w *world) Start(ctx context.Context, _, res, dep string) error {
	ds := w.unfinished(ctx, res)
	var d *domain.Deployment
	for _, x := range ds { // newest first
		if dep == "" && d == nil && x.State != domain.DeployDraining || x.ID == dep {
			d = x
		}
	}
	if d == nil {
		if dep != "" {
			if x, err := w.st.GetDeployment(ctx, dep); err == nil {
				return fmt.Errorf("deployment %s is %s: failed", dep, x.State)
			}
		}
		return store.ErrNotFound
	}
	if d.State == domain.DeployActive {
		return nil
	}
	if c := w.held[res]; c != nil {
		<-c
	}
	r := deploy.ReadSnapshot(d).Resource
	w.mu.Lock()
	node, vol := w.placed(r)
	away := !w.kild(node)
	broken := w.broken[r.Name] || r.HA != nil && w.broken[r.HA.Part] || r.HA != nil && w.broken[imageOf(r)]
	if !away && !broken {
		if old := w.procs[res]; old != nil {
			w.end(res, true)
		}
	}
	w.mu.Unlock()
	switch {
	case away && d.State == domain.DeployPaused:
		return errAway
	case away:
		if d.State == domain.DeployQueued {
			return w.move(ctx, d, domain.DeployWaiting, "waits for its machine")
		}
		return nil
	case broken:
		_ = w.move(ctx, d, domain.DeployFailed, "it does not get healthy")
		return errors.New("deployment failed")
	}
	for _, x := range ds {
		if x.ID != d.ID && (x.State == domain.DeployActive || x.State == domain.DeployPaused) {
			_ = w.move(ctx, x, domain.DeployDraining, "")
			_ = w.move(ctx, x, domain.DeployRemoved, "")
		}
	}
	if err := w.move(ctx, d, domain.DeployActive, ""); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.run(d.ID, res, r, node, vol)
	return nil
}

func imageOf(r *domain.Resource) string {
	var s struct{ Source struct{ Image string } }
	_ = json.Unmarshal(r.Spec, &s)
	return s.Source.Image
}

// placed is where a resource runs: where its settings say, and never away from its volume.
func (w *world) placed(r *domain.Resource) (node, vol string) {
	var s struct {
		Config struct{ Placement struct{ Nodes []string } }
	}
	_ = json.Unmarshal(r.Spec, &s)
	node = placement.Server
	if n := s.Config.Placement.Nodes; len(n) > 0 {
		node = n[0]
	}
	if len(r.Volumes) > 0 {
		vol = r.Volumes[0].Volume
		if v := w.vols[vol]; v == nil {
			w.vols[vol] = &fakeVol{node: node}
		} else if v.node != node {
			if len(s.Config.Placement.Nodes) > 0 {
				w.t.Errorf("%s would start on %s, and its volume is on %s", r.Name, node, v.node)
			}
			node = v.node
		}
	}
	return node, vol
}

func (w *world) run(dep, res string, r *domain.Resource, node, vol string) {
	p := &proc{dep: dep, res: res, node: node, vol: vol, env: map[string]string{}, started: time.Now(), state: "running"}
	for k, v := range r.Variables {
		p.env[k] = v.Value
	}
	if r.HA != nil {
		p.part, p.files = r.HA.Part, w.files(res, r)
		w.configure(p)
		w.deploys = append(w.deploys, cmp.Or(p.name, r.Hostname, r.Name))
		if p.scope == "" && r.InHA(domain.HADatabase, domain.HAMember) {
			w.t.Errorf("%s runs without a configuration", r.Name)
		}
	}
	for _, q := range w.procs {
		if vol != "" && q.vol == vol && q.res != res {
			w.t.Errorf("%s and %s use one volume", q.res, res)
		}
	}
	if w.live != nil {
		if err := w.live.run(p, r); err != nil {
			w.t.Errorf("start %s: %v", r.Name, err)
		}
		w.procs[res] = p
		return
	}
	d := w.vols[vol]
	if vol != "" && d.data != nil && p.part != domain.HAVoter {
		if p.scope == "" {
			if d.data.Patroni {
				w.t.Error("a plain Postgres starts with Patroni's files")
			}
			if strings.Contains(d.data.State, "recovery") {
				w.t.Error("a plain Postgres starts as a replica")
			}
			d.data.State = "in production"
		} else {
			d.data.Patroni = true
		}
	}
	w.procs[res] = p
	w.tick()
}

// power switches machines off and on.
func (w *world) power(on bool, nodes ...string) {
	w.mu.Lock()
	for _, n := range nodes {
		w.off[n] = !on
	}
	var again []*proc
	for id, p := range maps.Clone(w.procs) {
		if slices.Contains(nodes, p.node) {
			if on {
				again = append(again, p)
			} else if p.primary {
				p.primary = false
			}
			_ = id
		}
	}
	w.mu.Unlock()
	if !on {
		return
	}
	w.back(again)
}

// back is a machine that answers again: what was paused meanwhile stops, what waits starts.
func (w *world) back(again []*proc) {
	ctx := context.Background()
	for _, p := range again {
		d, err := w.st.GetDeployment(ctx, p.dep)
		if err != nil {
			w.t.Error(err)
			continue
		}
		w.mu.Lock()
		if d.State != domain.DeployActive {
			w.end(p.res, false)
		} else {
			p.started = time.Now()
		}
		w.mu.Unlock()
	}
	ds, err := w.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: w.env.ID, States: []domain.DeploymentState{domain.DeployWaiting}}, store.Page{Limit: 100})
	if err != nil {
		w.t.Error(err)
		return
	}
	for _, d := range ds.Items {
		if err := w.Start(ctx, w.env.ID, d.ResourceID, d.ID); err != nil {
			w.t.Error(err)
		}
	}
}

// split cuts a machine off, or joins it again.
func (w *world) split(node string, on bool) {
	w.mu.Lock()
	w.cut[node] = on
	var there []*proc
	for _, p := range w.procs {
		if p.node == node {
			there = append(there, p)
		}
	}
	w.mu.Unlock()
	if !on {
		w.back(there)
	}
}

// ---- the server ----

type rig struct {
	*world
	side   World // with real containers (live_test.go); nil: the world in memory
	bk     *backup.Service
	ctx    context.Context
	cfg    *config.Resolver
	m      *Manager
	log    *bytes.Buffer
	logMu  sync.Mutex
	said   []Notice
	states []*State
}

func (r *rig) Write(b []byte) (int, error) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	return r.log.Write(b)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

const haImage = "cr.hf.co/lu2000luk/kild-postgres-ha:18"

// newRig is a project with one database, "Main DB" at main-db.internal, on the server's machine.
func newRig(t *testing.T, nodes ...string) *rig {
	t.Helper()
	r := openRig(t, oldImage, "/var/lib/postgresql/data", "/var/lib/postgresql/data/pgdata", nodes...)
	for _, v := range r.doc().Resources[r.db].Volumes {
		r.vols[v.Volume] = &fakeVol{node: placement.Server, data: &pgdata{TL: 1, State: "shut down"}}
	}
	r.restart()
	must(t, r.Commit(r.ctx, Change{EnvironmentID: r.env.ID, Deploy: []string{r.db}}))
	r.writes(3)
	return r
}

// openRig is the project; nothing runs yet.
func openRig(t *testing.T, image, mount, dataDir string, nodes ...string) *rig {
	t.Helper()
	dir := t.TempDir()
	ctx := store.WithActor(context.Background(), "usr_test")
	master, _, _, err := secrets.LoadMasterKey(dir, func(string) string { return "" })
	must(t, err)
	ks, err := secrets.New(master)
	must(t, err)
	st, err := sqlite.Open(ctx, sqlite.Options{Path: filepath.Join(dir, "k.db"), Secrets: ks})
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	w := &world{t: t, st: st, off: map[string]bool{}, cut: map[string]bool{}, blind: map[string]bool{}, late: map[string]bool{}, vols: map[string]*fakeVol{}, procs: map[string]*proc{}, dcs: map[string]*cluster{}, slow: map[string]bool{}, deaf: map[string]bool{}, bad: map[string]int{}, hangs: map[string]bool{}, says: map[string]string{}, copies: map[string]int{}, broken: map[string]bool{},
		images: map[string]*ImageFacts{haImage: {Patroni: "5.0.0", Major: 18, Libc: "glibc 2.41", Controls: []string{"plpgsql"}}}}
	for _, n := range append([]string{placement.Server}, nodes...) {
		w.nodes = append(w.nodes, placement.Node{ID: n, Name: n, Arch: "amd64", MemoryFree: 8 << 30, MemoryTotal: 16 << 30})
	}
	r := &rig{world: w, ctx: ctx, cfg: config.NewResolver(st.ConfigStore(), nil), log: &bytes.Buffer{}}
	r.set("pgha.poll_interval", 500)
	ws := &domain.Workspace{Name: "Team"}
	must(t, st.CreateWorkspace(ctx, ws, ""))
	proj := &domain.Project{WorkspaceID: ws.ID, Name: "shop", Icon: domain.Icon{Kind: domain.IconEmoji, Value: "🛒"}}
	must(t, st.CreateProject(ctx, proj))
	doc := domain.NewDocument()
	vol := domain.NewID(domain.PrefixResource)
	w.db = domain.NewID(domain.PrefixResource)
	doc.Resources[vol] = &domain.Resource{Kind: domain.KindVolume, Name: "pgdata", Icon: domain.Icon{Kind: domain.IconLucide, Value: "hard-drive"}}
	doc.Resources[w.db] = &domain.Resource{Kind: domain.KindDatabase, Name: "Main DB", Icon: domain.Icon{Kind: domain.IconLucide, Value: "database"}, Volumes: []domain.VolumeAttachment{{Volume: vol, MountPath: mount}},
		Variables: map[string]domain.Variable{"POSTGRES_USER": {Value: "app"}, "POSTGRES_PASSWORD": {Value: "pw"}, "PGDATA": {Value: dataDir}},
		Spec:      json.RawMessage(`{"config":{"domains":[{"domain":"db.example.com","port":5432}],"memoryLimit":536870912},"source":{"image":"` + image + `"}}`)}
	w.env = &domain.Environment{ProjectID: proj.ID, Name: "production"}
	must(t, st.CreateEnvironment(ctx, w.env, doc))
	return r
}

func (r *rig) set(key string, v any) {
	r.t.Helper()
	must(r.t, r.cfg.Set(config.Ref{Scope: config.ScopeInstance}, key, v, ""))
}

// restart is Kild starting again: everything it had in memory is gone.
func (r *rig) restart() {
	side := r.side
	if side == nil {
		side = r.world
	}
	r.m = New(Options{Store: r.st, Config: r.cfg, Backups: r.bk, Host: r.world, World: side, Logger: slog.New(slog.NewTextHandler(r, nil)),
		Notify:  func(_ context.Context, n Notice) { r.mu.Lock(); r.said = append(r.said, n); r.mu.Unlock() },
		Publish: func(_, _ string, s *State) { r.mu.Lock(); r.states = append(r.states, s); r.mu.Unlock() }})
}

func (r *rig) writes(n int) {
	r.t.Helper()
	for range n {
		if !r.write() {
			r.t.Fatal("a write was refused")
		}
	}
}

func (r *rig) doc() *domain.Document {
	r.t.Helper()
	rev, err := r.st.GetRevision(r.ctx, r.env.ID, 0)
	must(r.t, err)
	return rev.Document
}

func (r *rig) group() *Group {
	r.t.Helper()
	g, err := r.m.get(r.ctx, r.st, r.db)
	must(r.t, err)
	return g
}

func (r *rig) req(edit ...func(*Request)) Request {
	q := Request{EnvironmentID: r.env.ID, ResourceID: r.db, By: "usr_test", Confirm: "Main DB"}
	for _, f := range edit {
		f(&q)
	}
	return q
}

// done drives the running operation to its end while a client writes, and returns it.
func (r *rig) done() *Op {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.ctx, 40*time.Second)
	defer cancel()
	r.m.drive(ctx, r.db)
	g := r.group()
	if g == nil {
		return nil
	}
	if g.Op != nil {
		r.t.Fatalf("%s hangs at %s: %s %s", g.Op.Kind, g.Op.Step, g.Op.Message, g.Op.Trouble)
	}
	return g.Last
}

func (r *rig) works(op *Op) {
	r.t.Helper()
	if op == nil || op.Failed != "" || op.Error != nil {
		r.t.Fatalf("it did not work: %+v %+v", op, op.Error)
	}
}

func (r *rig) converted(edit ...func(*Request)) *Group {
	r.t.Helper()
	must(r.t, r.m.Convert(r.ctx, r.req(edit...)))
	r.works(r.done())
	r.look()
	return r.group()
}

// look is a round of the watch loop.
func (r *rig) look() *State {
	r.t.Helper()
	r.m.pass(r.ctx)
	r.m.wg.Wait()
	s, err := r.m.Get(r.ctx, r.env.ID, r.db)
	must(r.t, err)
	return s
}

// whole checks that nothing people were told is written is missing.
func (r *rig) whole() {
	r.t.Helper()
	if l := r.lost(); len(l) > 0 {
		r.t.Fatalf("%d acknowledged rows are lost: %v", len(l), l)
	}
}

func (r *rig) member(name string) *proc {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tick()
	for _, p := range r.procs {
		if p.name == name {
			return p
		}
	}
	r.t.Fatalf("%s does not run", name)
	return nil
}

func (r *rig) refused(err error, code string) backup.Problem {
	r.t.Helper()
	var no refusal
	if !errors.As(err, &no) || no.Code != code {
		r.t.Fatalf("got %v, want %s", err, code)
	}
	if no.What == "" || no.Why == "" || no.Fix == "" {
		r.t.Fatalf("an error without what, why or how: %+v", no.Problem)
	}
	return *no.Problem
}
