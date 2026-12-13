package dbx

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// parseCommandLine splits a Redis command line like redis-cli does: double
// quotes understand \n \r \t \b \a \\ \" and \xHH, single quotes only \'.
func parseCommandLine(s string) ([]string, error) {
	var args []string
	i, n := 0, len(s)
	for {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
			i++
		}
		if i >= n {
			return args, nil
		}
		var b strings.Builder
		inDouble, inSingle, done := false, false, false
		for !done {
			if i >= n {
				if inDouble || inSingle {
					return nil, errors.New("a quote is not closed")
				}
				break
			}
			c := s[i]
			switch {
			case inDouble:
				switch {
				case c == '\\' && i+3 < n && s[i+1] == 'x' && isHex(s[i+2]) && isHex(s[i+3]):
					v, _ := strconv.ParseUint(s[i+2:i+4], 16, 8)
					b.WriteByte(byte(v))
					i += 3
				case c == '\\' && i+1 < n:
					i++
					switch s[i] {
					case 'n':
						b.WriteByte('\n')
					case 'r':
						b.WriteByte('\r')
					case 't':
						b.WriteByte('\t')
					case 'b':
						b.WriteByte('\b')
					case 'a':
						b.WriteByte('\a')
					default:
						b.WriteByte(s[i])
					}
				case c == '"':
					if i+1 < n && !isSpace(s[i+1]) {
						return nil, errors.New("a closing quote must be followed by a space")
					}
					done = true
				default:
					b.WriteByte(c)
				}
			case inSingle:
				switch {
				case c == '\\' && i+1 < n && s[i+1] == '\'':
					b.WriteByte('\'')
					i++
				case c == '\'':
					if i+1 < n && !isSpace(s[i+1]) {
						return nil, errors.New("a closing quote must be followed by a space")
					}
					done = true
				default:
					b.WriteByte(c)
				}
			default:
				switch {
				case isSpace(c):
					done = true
				case c == '"':
					inDouble = true
				case c == '\'':
					inSingle = true
				default:
					b.WriteByte(c)
				}
			}
			i++
		}
		args = append(args, b.String())
	}
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// redisReadCommands are commands that only read. Query asks the server
// (COMMAND INFO); Classify uses this static list.
var redisReadCommands = setOf(
	"GET", "MGET", "GETRANGE", "SUBSTR", "STRLEN", "EXISTS", "TYPE", "TTL", "PTTL", "EXPIRETIME", "PEXPIRETIME",
	"KEYS", "SCAN", "RANDOMKEY", "DBSIZE", "DUMP", "LCS", "TOUCH", "OBJECT", "MEMORY",
	"HGET", "HMGET", "HGETALL", "HKEYS", "HVALS", "HLEN", "HEXISTS", "HSTRLEN", "HSCAN", "HRANDFIELD", "HTTL", "HPTTL",
	"LRANGE", "LINDEX", "LLEN", "LPOS",
	"SMEMBERS", "SISMEMBER", "SMISMEMBER", "SCARD", "SRANDMEMBER", "SSCAN", "SINTER", "SUNION", "SDIFF", "SINTERCARD",
	"ZRANGE", "ZRANGEBYSCORE", "ZREVRANGEBYSCORE", "ZRANGEBYLEX", "ZREVRANGEBYLEX", "ZREVRANGE", "ZRANK", "ZREVRANK",
	"ZSCORE", "ZMSCORE", "ZCARD", "ZCOUNT", "ZLEXCOUNT", "ZSCAN", "ZRANDMEMBER", "ZINTER", "ZUNION", "ZDIFF", "ZINTERCARD",
	"XRANGE", "XREVRANGE", "XLEN", "XREAD", "XPENDING", "XINFO",
	"GEOPOS", "GEODIST", "GEOHASH", "GEOSEARCH", "GEORADIUS_RO", "GEORADIUSBYMEMBER_RO",
	"BITCOUNT", "BITPOS", "GETBIT", "BITFIELD_RO", "PFCOUNT",
	"PING", "ECHO", "INFO", "TIME", "LASTSAVE", "ROLE", "LOLWUT", "COMMAND", "SLOWLOG", "LATENCY",
)

// redisAlwaysAllowed run in read-only mode even if COMMAND INFO lacks the
// readonly flag (they are admin or fast but don't change data).
var redisAlwaysAllowed = setOf("PING", "INFO", "DBSIZE", "TYPE", "TTL", "PTTL", "SCAN", "ECHO", "TIME", "LASTSAVE", "ROLE", "COMMAND")

// redisReadSubcommands are read-only subcommands of admin container commands.
var redisReadSubcommands = setOf("CONFIG GET", "CLIENT LIST", "CLIENT INFO", "CLIENT GETNAME", "CLIENT ID",
	"SCRIPT EXISTS", "FUNCTION LIST", "FUNCTION STATS", "CLUSTER INFO", "CLUSTER NODES", "CLUSTER SLOTS", "CLUSTER SHARDS",
	"PUBSUB CHANNELS", "PUBSUB NUMSUB", "PUBSUB NUMPAT", "ACL WHOAMI", "ACL LIST", "ACL USERS", "MODULE LIST", "MEMORY STATS", "MEMORY USAGE", "MEMORY DOCTOR")

// redisBlocked never run in the explorer: they hold the connection open,
// change its state, or need a session the explorer doesn't keep.
var redisBlocked = map[string]string{
	"SUBSCRIBE": "it waits for messages forever", "PSUBSCRIBE": "it waits for messages forever", "SSUBSCRIBE": "it waits for messages forever",
	"MONITOR": "it streams every command forever", "SYNC": "it starts a replication stream", "PSYNC": "it starts a replication stream",
	"MULTI": "each command runs on its own, so a transaction can't span commands", "EXEC": "each command runs on its own, so a transaction can't span commands",
	"DISCARD": "each command runs on its own", "WATCH": "each command runs on its own", "UNWATCH": "each command runs on its own",
	"SELECT": "the database is chosen in the explorer's list", "HELLO": "the explorer manages the protocol", "AUTH": "the explorer authenticates with the database's URL",
	"QUIT": "the explorer closes the connection itself", "RESET": "the explorer manages the connection", "CLIENT REPLY": "the explorer needs every reply",
}

var redisDangerous = map[string]string{
	"FLUSHALL":  "FLUSHALL deletes every key in every database.",
	"FLUSHDB":   "FLUSHDB deletes every key in this database.",
	"SHUTDOWN":  "SHUTDOWN stops the Redis server.",
	"SWAPDB":    "SWAPDB swaps the contents of two databases for every client.",
	"DEBUG":     "DEBUG can crash or freeze the server.",
	"REPLICAOF": "REPLICAOF makes this server a replica and replaces its data with the primary's.",
	"SLAVEOF":   "SLAVEOF makes this server a replica and replaces its data with the primary's.",
	"MIGRATE":   "MIGRATE moves keys to another server and deletes them here.",
	"RESTORE":   "RESTORE can overwrite a key with a serialized value.",
}

func setOf(s ...string) map[string]bool {
	m := make(map[string]bool, len(s))
	for _, v := range s {
		m[v] = true
	}
	return m
}

func redisSub(args []string) string {
	if len(args) < 2 {
		return ""
	}
	return strings.ToUpper(args[0]) + " " + strings.ToUpper(args[1])
}

func classifyRedis(text string) Classification {
	args, err := parseCommandLine(text)
	if err != nil || len(args) == 0 {
		return Classification{Write: true, Reason: "Kild can't read this command line, so it treats it as a write."}
	}
	name, sub := strings.ToUpper(args[0]), redisSub(args)
	if r, ok := redisDangerous[name]; ok {
		return Classification{Write: true, Dangerous: true, Reason: r}
	}
	switch sub {
	case "SCRIPT FLUSH", "FUNCTION FLUSH":
		return Classification{Write: true, Dangerous: true, Reason: sub + " deletes every stored script or function."}
	case "CLIENT KILL":
		return Classification{Write: true, Dangerous: true, Reason: "CLIENT KILL disconnects other clients, such as your app."}
	case "CONFIG SET", "CONFIG RESETSTAT", "CONFIG REWRITE":
		return Classification{Write: true, Reason: sub + " changes the server's configuration."}
	case "ACL DELUSER", "CLUSTER RESET":
		return Classification{Write: true, Dangerous: true, Reason: sub + " removes server state other clients rely on."}
	}
	if name == "DEL" || name == "UNLINK" {
		for _, k := range args[1:] {
			if strings.ContainsAny(k, "*?[") {
				return Classification{Write: true, Dangerous: true, Reason: fmt.Sprintf("%s doesn't expand patterns: it deletes only a key literally named %q. To delete matching keys, find them with SCAN MATCH first.", name, k)}
			}
		}
		return Classification{Write: true, Reason: name + " deletes keys."}
	}
	if redisReadCommands[name] || redisReadSubcommands[sub] {
		return Classification{}
	}
	return Classification{Write: true, Reason: name + " changes data or server state."}
}

// mongoReadCommands are the command names (lower case) read-only mode allows.
var mongoReadCommands = setOf("find", "aggregate", "count", "countdocuments", "distinct", "listcollections", "listindexes",
	"dbstats", "collstats", "explain", "ping", "buildinfo")

// parseMongo reads a relaxed Extended JSON command document.
func parseMongo(text string) (bson.D, error) {
	var d bson.D
	if err := bson.UnmarshalExtJSON([]byte(text), false, &d); err != nil {
		return nil, err
	}
	if len(d) == 0 {
		return nil, errors.New("the command document is empty")
	}
	return d, nil
}

func lookup(d bson.D, key string) (any, bool) {
	for _, e := range d {
		if e.Key == key {
			return e.Value, true
		}
	}
	return nil, false
}

// hasStage reports whether v holds a $out or $merge key at any depth.
func hasStage(v any) bool {
	switch x := v.(type) {
	case bson.D:
		for _, e := range x {
			if e.Key == "$out" || e.Key == "$merge" || hasStage(e.Value) {
				return true
			}
		}
	case bson.A:
		for _, e := range x {
			if hasStage(e) {
				return true
			}
		}
	case bson.M:
		for k, e := range x {
			if k == "$out" || k == "$merge" || hasStage(e) {
				return true
			}
		}
	}
	return false
}

func emptyDoc(v any, present bool) bool {
	if !present || v == nil {
		return true
	}
	switch x := v.(type) {
	case bson.D:
		return len(x) == 0
	case bson.M:
		return len(x) == 0
	}
	return false
}

// classifyMongoDoc classifies a parsed command (the "$db" field already removed).
func classifyMongoDoc(d bson.D) Classification {
	name := d[0].Key
	coll, _ := d[0].Value.(string)
	lname := strings.ToLower(name)
	if mongoReadCommands[lname] {
		if lname == "aggregate" && hasStage(d) {
			return Classification{Write: true, Reason: "aggregate with $out or $merge writes its results into a collection."}
		}
		return Classification{}
	}
	switch lname {
	case "drop":
		return Classification{Write: true, Dangerous: true, Reason: fmt.Sprintf("drop removes the collection %q and all its documents.", coll)}
	case "dropdatabase":
		return Classification{Write: true, Dangerous: true, Reason: "dropDatabase removes the database and every collection in it."}
	case "dropallusersfromdatabase", "dropuser", "droprole", "dropallrolesfromdatabase":
		return Classification{Write: true, Dangerous: true, Reason: name + " removes access other clients rely on."}
	case "shutdown":
		return Classification{Write: true, Dangerous: true, Reason: "shutdown stops the MongoDB server."}
	case "delete":
		dels, _ := lookup(d, "deletes")
		arr, _ := dels.(bson.A)
		for _, e := range arr {
			ed, _ := e.(bson.D)
			q, ok := lookup(ed, "q")
			limit, _ := lookup(ed, "limit")
			if emptyDoc(q, ok) && fmt.Sprint(limit) != "1" {
				return Classification{Write: true, Dangerous: true, Reason: fmt.Sprintf("delete with an empty filter removes every document in %q.", coll)}
			}
		}
		return Classification{Write: true, Reason: "delete removes documents."}
	case "deletemany":
		if f, ok := lookup(d, "filter"); emptyDoc(f, ok) {
			return Classification{Write: true, Dangerous: true, Reason: fmt.Sprintf("deleteMany with an empty filter removes every document in %q.", coll)}
		}
	case "update":
		ups, _ := lookup(d, "updates")
		arr, _ := ups.(bson.A)
		for _, e := range arr {
			ed, _ := e.(bson.D)
			q, ok := lookup(ed, "q")
			multi, _ := lookup(ed, "multi")
			if emptyDoc(q, ok) && multi == true {
				return Classification{Write: true, Dangerous: true, Reason: fmt.Sprintf("update with an empty filter and multi changes every document in %q.", coll)}
			}
		}
		return Classification{Write: true, Reason: "update changes documents."}
	case "renamecollection":
		if v, _ := lookup(d, "dropTarget"); v == true {
			return Classification{Write: true, Dangerous: true, Reason: "renameCollection with dropTarget removes the target collection first."}
		}
	}
	return Classification{Write: true, Reason: name + " changes data or server state."}
}

func classifyMongo(text string) Classification {
	d, err := parseMongo(text)
	if err != nil {
		return Classification{Write: true, Reason: "Kild can't read this command document, so it treats it as a write."}
	}
	d = removeKey(d, "$db")
	if len(d) == 0 {
		return Classification{Write: true, Reason: "The command document names no command."}
	}
	return classifyMongoDoc(d)
}

func removeKey(d bson.D, key string) bson.D {
	out := d[:0:0]
	for _, e := range d {
		if e.Key != key {
			out = append(out, e)
		}
	}
	return out
}
