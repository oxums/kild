package pgha

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// What the containers of a group read. Patroni's file is JSON, which is YAML.

const (
	confDir   = "/etc/kild-ha"
	proxyDir  = "/usr/local/etc/haproxy"
	voterDir  = "/var/lib/etcd"
	restPort  = 8008
	voterPort = 2379
	peerPort  = 2380
	beatPort  = 2381 // etcd's health, without a certificate
	proxyBeat = 8404 // the proxy's
)

type obj = map[string]any

func secs(d time.Duration) int { return int(max(1, d.Round(time.Second)/time.Second)) }

// dynamic is the configuration all members share. It lives with the voters;
// the seed's file has it for the first start, and every change is sent to one
// member (Manager.configure).
func dynamic(s *Shape, t Tuning) obj {
	slots := obj{}
	for _, n := range s.Slots {
		slots[n] = obj{"type": "physical"}
	}
	params := obj{}
	for k, v := range s.Params {
		params[k] = v
	}
	if t.Retained > 0 {
		params["max_slot_wal_keep_size"] = strconv.Itoa(max(t.Retained>>20, 64)) + "MB"
	}
	return obj{
		"ttl": secs(t.TTL), "loop_wait": secs(t.Loop), "retry_timeout": secs(t.Retry), "maximum_lag_on_failover": t.MaxLag, "check_timeline": true,
		"failsafe_mode": t.Failsafe, "synchronous_mode": s.Sync, "synchronous_mode_strict": s.Sync && t.Strict,
		"slots":        slots,
		"ignore_slots": []obj{{"type": "logical"}}, // people's own: Patroni drops slots it does not know
		"postgresql":   obj{"use_pg_rewind": true, "use_slots": true, "parameters": params},
	}
}

// patroni is member p's own file.
func patroni(g *Group, s *Shape, p Part, k *keys, t Tuning, dataDir string) ([]byte, error) {
	tls := func(ca, cert, key string) obj {
		return obj{ca: confDir + "/ca.crt", cert: confDir + "/tls.crt", key: confDir + "/tls.key"}
	}
	with := func(a, b obj) obj { maps.Copy(a, b); return a }
	hosts := make([]string, len(s.Voters))
	for i, v := range s.Voters {
		hosts[i] = host(v.Name) + ":" + strconv.Itoa(voterPort)
	}
	login := obj{"username": roleName, "password": k.Password}
	c := obj{
		"scope": g.ResourceID + "-" + strconv.Itoa(s.Gen), "namespace": "/kild/", "name": p.Name,
		"restapi": with(obj{"listen": "0.0.0.0:" + strconv.Itoa(restPort), "connect_address": host(p.Name) + ":" + strconv.Itoa(restPort), "verify_client": "optional"}, tls("cafile", "certfile", "keyfile")),
		"ctl":     tls("cacert", "certfile", "keyfile"),
		"etcd3":   with(obj{"hosts": hosts, "protocol": "https"}, tls("cacert", "cert", "key")),
		"postgresql": obj{
			"listen": "*:5432", "connect_address": host(p.Name) + ":5432", "data_dir": dataDir, "pgpass": "/tmp/kild-ha.pgpass",
			"use_unix_socket": true, "use_unix_socket_repl": true,
			"authentication":         obj{"superuser": obj{"username": s.User}, "replication": login, "rewind": login},
			"parameters":             obj{"unix_socket_directories": "/var/run/postgresql"},
			"create_replica_methods": []string{"basebackup"}, "basebackup": obj{"checkpoint": "fast"},
			"remove_data_directory_on_rewind_failure": t.Fresh, "remove_data_directory_on_diverged_timelines": t.Fresh,
		},
		"watchdog": obj{"mode": map[string]string{"auto": "automatic", "required": "required", "off": "off"}[cmp.Or(t.Watchdog, "auto")]},
	}
	tags := obj{"clonefrom": p.ID != s.Seed}
	if s.Level == Manual && p.ID != s.Seed {
		tags["nofailover"] = true // with one other machine nobody can tell a dead primary from a broken line
	}
	c["tags"] = tags
	if p.Site != "" {
		c["site"] = p.Site
	}
	if p.ID == s.Seed {
		// With an empty folder Patroni would make a new, empty database here. It must never do that.
		d := dynamic(s, t)
		// Up to Postgres 18 Patroni asks for the timeline with the replication role, which is made when
		// the seed leads (settled), and a member without one never leads. Nobody else can lead before
		// that anyway, and the shared configuration turns the check on right after (configure).
		d["check_timeline"] = false
		c["bootstrap"] = obj{"dcs": d, "method": "none", "none": obj{"no_params": true,
			"command": `sh -c 'echo "The volume has no database, and a group never starts with an empty one. Restore a backup, or go back to a single Postgres." >&2; exit 1'`}}
	}
	return json.Marshal(c)
}

// voterEnv configures etcd, whose image has no shell.
func voterEnv(g *Group, s *Shape, p Part, t Tuning) map[string]string {
	peers := make([]string, len(s.Voters))
	for i, v := range s.Voters {
		peers[i] = v.Name + "=https://" + host(v.Name) + ":" + strconv.Itoa(peerPort)
	}
	beat := max(10, t.Beat.Milliseconds())
	return map[string]string{
		"PORT": strconv.Itoa(beatPort), "ETCD_NAME": p.Name, "ETCD_DATA_DIR": voterDir + "/data",
		"ETCD_LISTEN_PEER_URLS": "https://0.0.0.0:" + strconv.Itoa(peerPort), "ETCD_INITIAL_ADVERTISE_PEER_URLS": "https://" + host(p.Name) + ":" + strconv.Itoa(peerPort),
		"ETCD_LISTEN_CLIENT_URLS": "https://0.0.0.0:" + strconv.Itoa(voterPort), "ETCD_ADVERTISE_CLIENT_URLS": "https://" + host(p.Name) + ":" + strconv.Itoa(voterPort),
		"ETCD_LISTEN_METRICS_URLS": "http://0.0.0.0:" + strconv.Itoa(beatPort),
		"ETCD_INITIAL_CLUSTER":     strings.Join(peers, ","), "ETCD_INITIAL_CLUSTER_STATE": "new", "ETCD_INITIAL_CLUSTER_TOKEN": g.ResourceID + "-" + strconv.Itoa(s.Gen),
		"ETCD_CLIENT_CERT_AUTH": "true", "ETCD_TRUSTED_CA_FILE": confDir + "/ca.crt", "ETCD_CERT_FILE": confDir + "/tls.crt", "ETCD_KEY_FILE": confDir + "/tls.key",
		"ETCD_PEER_CLIENT_CERT_AUTH": "true", "ETCD_PEER_TRUSTED_CA_FILE": confDir + "/ca.crt", "ETCD_PEER_CERT_FILE": confDir + "/tls.crt", "ETCD_PEER_KEY_FILE": confDir + "/tls.key",
		// The authority is this shape's alone, and the check would look a name up at a time when it may not be known yet.
		"ETCD_PEER_SKIP_CLIENT_SAN_VERIFICATION": "true",
		"ETCD_AUTO_COMPACTION_MODE":              "periodic", "ETCD_AUTO_COMPACTION_RETENTION": "1h",
		"ETCD_HEARTBEAT_INTERVAL": strconv.FormatInt(beat, 10), "ETCD_ELECTION_TIMEOUT": strconv.FormatInt(beat*10, 10),
	}
}

// proxy is HAProxy's configuration. Each member is asked over TLS what it is;
// one of another shape has the wrong certificate and is never used.
func proxy(s *Shape, t Tuning, reads bool) string {
	var b strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	ms := func(d time.Duration) string { return strconv.FormatInt(max(1, d.Milliseconds()), 10) + "ms" }
	p("# Written by Kild (high availability). Changes here are lost.")
	p("global\n  log stdout format raw local0 notice\n  maxconn %d\n  hard-stop-after 10s", t.Conns+100)
	p("defaults\n  log global\n  mode tcp\n  option clitcpka\n  option srvtcpka\n  timeout connect 5s\n  timeout queue 30s\n  timeout check 3s\n  timeout client %s\n  timeout server %s", ms(t.Idle), ms(t.Idle))
	p("resolvers kild\n  parse-resolv-conf\n  resolve_retries 2\n  timeout resolve 1s\n  timeout retry 1s\n  hold valid 2s\n  hold obsolete 10s")
	p("frontend health\n  mode http\n  timeout client 5s\n  bind :%d\n  monitor-uri /health", proxyBeat)
	p("frontend postgres\n  bind :5432\n  maxconn %d", t.Conns)
	if reads { // a read that finds no replica is better answered by the primary than not at all
		p("  use_backend primary if { nbsrv(replicas) eq 0 }\n  default_backend replicas")
		backend(p, "replicas", "/replica?lag="+strconv.Itoa(max(t.MaxLag, 16<<20)), "  balance leastconn", s, t)
	} else {
		p("  default_backend primary")
	}
	backend(p, "primary", "/primary", "  balance first", s, t)
	return b.String()
}

func backend(p func(string, ...any), name, uri, balance string, s *Shape, t Tuning) {
	p("backend %s\n%s\n  option httpchk\n  http-check send meth GET uri %s ver HTTP/1.1 hdr Host kild\n  http-check expect status 200", name, balance, uri)
	// Two misses in a row, so that one lost packet is not a failover for every client.
	p("  default-server check port %d check-ssl verify required ca-file %s/ca.crt inter %dms fall 2 rise 1 on-marked-down shutdown-sessions resolvers kild resolve-prefer ipv4 init-addr none", restPort, proxyDir, max(200, t.Check.Milliseconds()))
	for _, m := range s.Members {
		p("  server %s %s:5432 check-sni %s verifyhost %s", m.Name, host(m.Name), host(m.Name), host(m.Name))
	}
}

// paramsFor are the parameters Patroni writes itself. What is not in here
// falls to Patroni's defaults, whatever postgresql.conf says; a replica with
// less than its primary had does not even start.
func paramsFor(running map[string]string, keepMB int64) map[string]string {
	out := map[string]string{}
	for _, k := range []string{"max_connections", "max_worker_processes", "max_prepared_transactions", "max_locks_per_transaction", "track_commit_timestamp", "wal_keep_size", "wal_keep_segments"} {
		if v := running[k]; v != "" {
			out[k] = v
		}
	}
	if v := out["wal_keep_size"]; v != "" { // pg_settings says it in MB
		out["wal_keep_size"] = v + "MB"
	}
	for _, k := range []string{"max_wal_senders", "max_replication_slots"} { // the members, the archive and people's own
		n, _ := strconv.Atoi(running[k])
		out[k] = strconv.Itoa(max(n, 10))
	}
	out["wal_level"] = "replica"
	if running["wal_level"] == "logical" {
		out["wal_level"] = "logical"
	}
	out["hot_standby"], out["wal_log_hints"] = "on", "on" // rewinding needs the second, or data checksums
	if keepMB > 0 {
		out["max_slot_wal_keep_size"] = strconv.FormatInt(keepMB, 10) + "MB"
	}
	return out
}

// dataDirOf is where member id keeps its files. That is the same in all of
// them, except where the database uses the volume itself: a copy starts by
// removing the folder, and a volume may have a lost+found in it.
func dataDirOf(s *Shape, db, id, mount string) string {
	if id != db && path.Clean(s.DataDir) == path.Clean(mount) {
		return path.Join(mount, "pgdata")
	}
	return s.DataDir
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
