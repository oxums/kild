package resp

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/compat"
)

// command is one supported Redis command.
type command struct {
	arity   int // with the name; negative: at least
	write   bool
	open    bool // before AUTH
	free    bool // does not touch the store: not counted against the rate
	subbed  bool // allowed to a RESP2 subscriber
	group   string
	summary string
	run     func(c *conn, a [][]byte)
}

var commands map[string]*command

// Commands lists what the front supports, by group and name.
func Commands() []compat.Supported {
	out := make([]compat.Supported, 0, len(commands))
	for n, c := range commands {
		if c.summary != "" {
			out = append(out, compat.Supported{Name: n, Group: c.group, Summary: c.summary, Write: c.write})
		}
	}
	order := []string{"Strings", "Counters", "Keys", "Events", "Connection"}
	slices.SortFunc(out, func(a, b compat.Supported) int {
		return cmp.Or(cmp.Compare(slices.Index(order, a.Group), slices.Index(order, b.Group)), cmp.Compare(a.Name, b.Name))
	})
	return out
}

func init() {
	const (
		conns, strs, count, keys, events = "Connection", "Strings", "Counters", "Keys", "Events"
	)
	noTx := func(c *conn, _ [][]byte) {
		c.unknown = true
		c.refuse("ERR transactions (MULTI, EXEC, WATCH, DISCARD) are not supported by Kild's key-value stores. Most need one atomic command: SET key value NX for a lock, SET with GET to swap, INCR for a counter, MSET for several keys at once")
	}
	noBus := func(c *conn, _ [][]byte) {
		c.unknown = true
		c.refuse("ERR PUBLISH is not supported: a key-value store is not a message bus. Send messages through a Kild queue; SUBSCRIBE here reports key changes only")
	}
	commands = map[string]*command{
		"PING":    {-1, false, true, true, true, conns, "Answers PONG", cmdPing},
		"ECHO":    {2, false, false, true, false, conns, "Answers its argument", func(c *conn, a [][]byte) { c.w.bulk(a[1]) }},
		"QUIT":    {-1, false, true, true, true, conns, "Closes the connection", func(c *conn, _ [][]byte) { c.w.simple("OK"); c.quit = true }},
		"RESET":   {1, false, true, true, true, conns, "Signs out and starts over", func(c *conn, _ [][]byte) { c.signOut(); c.w.simple("RESET") }},
		"AUTH":    {-2, false, true, true, false, conns, "Signs in with a key", cmdAuth},
		"HELLO":   {-1, false, true, true, false, conns, "Picks RESP2 or RESP3, and signs in", cmdHello},
		"SELECT":  {2, false, false, true, false, conns, "Database 0 only", cmdSelect},
		"CLIENT":  {-2, false, false, true, false, conns, "SETNAME, GETNAME, ID, INFO, SETINFO", cmdClient},
		"COMMAND": {-1, false, false, true, false, conns, "The supported commands: COUNT, DOCS, INFO, LIST", cmdCommand},
		"CONFIG":  {-2, false, false, true, false, conns, "GET, and SET notify-keyspace-events", cmdConfig},
		"INFO":    {-1, false, false, false, false, conns, "Server, clients and keyspace sections", cmdInfo},

		"GET":    {2, false, false, false, false, strs, "Reads a value", cmdGet},
		"SET":    {-3, true, false, false, false, strs, "Writes a value: EX, PX, EXAT, PXAT, NX, XX, KEEPTTL, GET", cmdSet},
		"SETNX":  {3, true, false, false, false, strs, "Writes a value if the key is absent", cmdSetNX},
		"SETEX":  {4, true, false, false, false, strs, "Writes a value that expires in seconds", cmdSetEX},
		"PSETEX": {4, true, false, false, false, strs, "Writes a value that expires in milliseconds", cmdSetEX},
		"GETSET": {3, true, false, false, false, strs, "Writes a value and answers the old one", cmdGetSet},
		"GETDEL": {2, true, false, false, false, strs, "Reads a value and deletes the key", cmdGetDel},
		"GETEX":  {-2, true, false, false, false, strs, "Reads a value and changes its expiry", cmdGetEX},
		"MGET":   {-2, false, false, false, false, strs, "Reads several values", cmdMGet},
		"MSET":   {-3, true, false, false, false, strs, "Writes several values, all or none", cmdMSet},
		"MSETNX": {-3, true, false, false, false, strs, "Writes several values if every key is absent", cmdMSet},
		"STRLEN": {2, false, false, false, false, strs, "A value's length in bytes", cmdStrlen},
		"APPEND": {3, true, false, false, false, strs, "Adds to the end of a value", cmdAppend},

		"INCR":        {2, true, false, false, false, count, "Adds 1", cmdIncr},
		"DECR":        {2, true, false, false, false, count, "Subtracts 1", cmdIncr},
		"INCRBY":      {3, true, false, false, false, count, "Adds a whole number", cmdIncr},
		"DECRBY":      {3, true, false, false, false, count, "Subtracts a whole number", cmdIncr},
		"INCRBYFLOAT": {3, true, false, false, false, count, "Adds a decimal number", cmdIncrFloat},

		"DEL":         {-2, true, false, false, false, keys, "Deletes keys", cmdDel},
		"UNLINK":      {-2, true, false, false, false, keys, "Deletes keys (the same as DEL here)", cmdDel},
		"EXISTS":      {-2, false, false, false, false, keys, "Counts keys that exist", cmdExists},
		"EXPIRE":      {-3, true, false, false, false, keys, "Expires a key in seconds: NX, XX, GT, LT", cmdExpire},
		"PEXPIRE":     {-3, true, false, false, false, keys, "Expires a key in milliseconds", cmdExpire},
		"EXPIREAT":    {-3, true, false, false, false, keys, "Expires a key at a Unix time in seconds", cmdExpire},
		"PEXPIREAT":   {-3, true, false, false, false, keys, "Expires a key at a Unix time in milliseconds", cmdExpire},
		"TTL":         {2, false, false, false, false, keys, "Seconds until a key expires (-1 never, -2 no key)", cmdTTL},
		"PTTL":        {2, false, false, false, false, keys, "Milliseconds until a key expires", cmdTTL},
		"EXPIRETIME":  {2, false, false, false, false, keys, "When a key expires, in Unix seconds", cmdTTL},
		"PEXPIRETIME": {2, false, false, false, false, keys, "When a key expires, in Unix milliseconds", cmdTTL},
		"PERSIST":     {2, true, false, false, false, keys, "Removes a key's expiry", cmdPersist},
		"TYPE":        {2, false, false, false, false, keys, "string, or none", cmdType},
		"SCAN":        {-2, false, false, false, false, keys, "Lists keys a page at a time: MATCH, COUNT, TYPE", cmdScan},
		"KEYS":        {2, false, false, false, false, keys, "Lists keys by pattern, up to kv.compat.keys_max", cmdKeys},
		"DBSIZE":      {1, false, false, false, false, keys, "How many keys there are", cmdDBSize},
		"RANDOMKEY":   {1, false, false, false, false, keys, "Any key, on small stores", cmdRandomKey},
		"RENAME":      {3, true, false, false, false, keys, "Renames a key", cmdRename},
		"RENAMENX":    {3, true, false, false, false, keys, "Renames a key if the new name is free", cmdRename},
		"FLUSHDB":     {-1, true, false, false, false, keys, "Deletes every key, where kv.compat.allow_flush is on", cmdFlush},
		"FLUSHALL":    {-1, true, false, false, false, keys, "The same as FLUSHDB", cmdFlush},

		"SUBSCRIBE":    {-2, false, false, false, true, events, "Key changes: __keyspace@0__:<key>, __keyevent@0__:<event>", cmdSubscribe},
		"PSUBSCRIBE":   {-2, false, false, false, true, events, "Key changes by pattern", cmdSubscribe},
		"UNSUBSCRIBE":  {-1, false, false, true, true, events, "Stops them", cmdUnsubscribe},
		"PUNSUBSCRIBE": {-1, false, false, true, true, events, "Stops them", cmdUnsubscribe},

		// Known, refused with a way out. No summary: not listed.
		"MULTI": {-1, false, false, true, false, "", "", noTx}, "EXEC": {-1, false, false, true, false, "", "", noTx},
		"WATCH": {-1, false, false, true, false, "", "", noTx}, "UNWATCH": {-1, false, false, true, false, "", "", noTx},
		"DISCARD": {-1, false, false, true, false, "", "", noTx}, "PUBLISH": {-1, false, false, true, false, "", "", noBus},
	}
}

func cmdPing(c *conn, a [][]byte) {
	switch {
	case len(a) > 2:
		c.fail("ERR wrong number of arguments for 'ping' command")
	case c.sub != nil && !c.w.v3:
		c.w.array(2)
		c.w.str("pong")
		if len(a) == 2 {
			c.w.bulk(a[1])
		} else {
			c.w.str("")
		}
	case len(a) == 2:
		c.w.bulk(a[1])
	default:
		c.w.simple("PONG")
	}
}

func cmdAuth(c *conn, a [][]byte) {
	if len(a) > 3 {
		c.fail("ERR syntax error")
		return
	}
	user, pass := "default", string(a[len(a)-1])
	if len(a) == 3 {
		user = string(a[1])
	}
	if c.signIn(user, pass) {
		c.w.simple("OK")
	}
}

func cmdHello(c *conn, a [][]byte) {
	v3 := c.w.v3
	rest := a[1:]
	if len(rest) > 0 {
		switch string(rest[0]) {
		case "2":
			v3 = false
		case "3":
			v3 = true
		default:
			if _, ok := integer(rest[0]); ok {
				c.fail("NOPROTO unsupported protocol version")
			} else {
				c.fail("ERR Protocol version is not an integer or out of range")
			}
			return
		}
		rest = rest[1:]
	}
	name, setName, auth := "", false, false
	var user, pass string
	for len(rest) > 0 {
		switch opt := strings.ToUpper(string(rest[0])); {
		case opt == "AUTH" && len(rest) >= 3:
			auth, user, pass, rest = true, string(rest[1]), string(rest[2]), rest[3:]
		case opt == "SETNAME" && len(rest) >= 2:
			setName, name, rest = true, string(rest[1]), rest[2:]
		default:
			c.fail("ERR Syntax error in HELLO option '" + opName(string(rest[0])) + "'")
			return
		}
	}
	if c.res == nil && !auth {
		c.refuse("NOAUTH HELLO must be called with the client already authenticated, otherwise the HELLO <proto> AUTH <user> <pass> option can be used to authenticate the client and select the RESP protocol version at the same time")
		return
	}
	if auth && !c.signIn(user, pass) {
		return
	}
	if setName && !c.setName(name) {
		return
	}
	c.w.v3 = v3
	c.w.dict(7)
	c.w.str("server")
	c.w.str("redis")
	c.w.str("version")
	c.w.str(redisVersion)
	c.w.str("proto")
	if v3 {
		c.w.integer(3)
	} else {
		c.w.integer(2)
	}
	c.w.str("id")
	c.w.integer(c.id)
	c.w.str("mode")
	c.w.str("standalone")
	c.w.str("role")
	c.w.str("master")
	c.w.str("modules")
	c.w.array(0)
}

// redisVersion is the Redis whose semantics the commands follow; clients turn features on by it.
const redisVersion = "7.2.0"

func cmdSelect(c *conn, a [][]byte) {
	n, err := strconv.Atoi(string(a[1]))
	switch {
	case err != nil:
		c.fail("ERR value is not an integer or out of range")
	case n != 0:
		c.fail("ERR DB index is out of range. A Kild key-value store has one database, 0: end the URL with /0, or use another store for separate keys")
	default:
		c.w.simple("OK")
	}
}

func (c *conn) setName(name string) bool {
	if len(name) > 256 || strings.ContainsFunc(name, func(r rune) bool { return r <= ' ' || r > '~' }) {
		c.fail("ERR Client names cannot contain spaces, newlines or special characters.")
		return false
	}
	c.name = name
	return true
}

func cmdClient(c *conn, a [][]byte) {
	switch sub := strings.ToUpper(string(a[1])); {
	case sub == "SETNAME" && len(a) == 3:
		if c.setName(string(a[2])) {
			c.w.simple("OK")
		}
	case sub == "GETNAME" && len(a) == 2:
		if c.name == "" {
			c.w.null()
		} else {
			c.w.str(c.name)
		}
	case sub == "ID" && len(a) == 2:
		c.w.integer(c.id)
	case sub == "INFO" && len(a) == 2:
		c.w.str(fmt.Sprintf("id=%d addr=%s name=%s age=%d db=0 resp=%d lib-name=%s user=default\n", c.id, c.via.Client, c.name, int(time.Since(c.since).Seconds()), map[bool]int{false: 2, true: 3}[c.w.v3], c.lib))
	case sub == "SETINFO" && len(a) == 4:
		if strings.EqualFold(string(a[2]), "LIB-NAME") {
			c.lib = strings.ReplaceAll(opName(string(a[3])), " ", "_")
		}
		c.w.simple("OK")
	default:
		c.unknown = true
		c.refuse("ERR unknown subcommand '" + opName(string(a[1])) + "'. Kild supports CLIENT SETNAME, GETNAME, ID, INFO and SETINFO")
	}
}

func cmdCommand(c *conn, a [][]byte) {
	names := func() []string {
		var out []string
		for _, x := range Commands() {
			out = append(out, x.Name)
		}
		return out
	}
	info := func(name string) {
		x := commands[strings.ToUpper(name)]
		if x == nil || x.summary == "" {
			c.w.null()
			return
		}
		c.w.array(6) // name, arity, flags, first key, last key, step
		c.w.str(strings.ToLower(name))
		c.w.integer(int64(x.arity))
		c.w.array(1)
		if x.write {
			c.w.simple("write")
		} else {
			c.w.simple("readonly")
		}
		first, last, step := keySpec(strings.ToUpper(name), x)
		c.w.integer(first)
		c.w.integer(last)
		c.w.integer(step)
	}
	sub := ""
	if len(a) > 1 {
		sub = strings.ToUpper(string(a[1]))
	}
	switch sub {
	case "", "INFO":
		list := names()
		if len(a) > 2 {
			list = nil
			for _, n := range a[2:] {
				list = append(list, string(n))
			}
		}
		c.w.array(len(list))
		for _, n := range list {
			info(n)
		}
	case "COUNT":
		c.w.integer(int64(len(names())))
	case "LIST":
		list := names()
		c.w.array(len(list))
		for _, n := range list {
			c.w.str(strings.ToLower(n))
		}
	case "DOCS":
		var list []string
		for _, n := range names() {
			if len(a) == 2 || slices.ContainsFunc(a[2:], func(x []byte) bool { return strings.EqualFold(string(x), n) }) {
				list = append(list, n)
			}
		}
		c.w.dict(len(list))
		for _, n := range list {
			c.w.str(strings.ToLower(n))
			c.w.dict(2)
			c.w.str("summary")
			c.w.str(commands[n].summary)
			c.w.str("group")
			c.w.str(strings.ToLower(commands[n].group))
		}
	default:
		c.unknown = true
		c.refuse("ERR unknown subcommand '" + opName(string(a[1])) + "'. Kild supports COMMAND COUNT, DOCS, INFO and LIST")
	}
}

// keySpec is where a command's keys are.
func keySpec(name string, x *command) (first, last, step int64) {
	switch name {
	case "MGET", "DEL", "UNLINK", "EXISTS":
		return 1, -1, 1
	case "MSET", "MSETNX":
		return 1, -1, 2
	case "RENAME", "RENAMENX":
		return 1, 2, 1
	case "SCAN", "KEYS", "DBSIZE", "RANDOMKEY", "FLUSHDB", "FLUSHALL":
		return 0, 0, 0
	}
	if x.group == "Strings" || x.group == "Counters" || x.group == "Keys" {
		return 1, 1, 1
	}
	return 0, 0, 0
}

// cmdConfig accepts what clients set on their own: notify-keyspace-events
// (events are always on here; kept per connection so GET answers it).
func cmdConfig(c *conn, a [][]byte) {
	const notify = "notify-keyspace-events"
	switch sub := strings.ToUpper(string(a[1])); {
	case sub == "GET" && len(a) >= 3:
		hit := slices.ContainsFunc(a[2:], func(p []byte) bool { return globMatch([]byte(strings.ToLower(string(p))), []byte(notify)) })
		if !hit {
			c.w.dict(0)
			return
		}
		c.w.dict(1)
		c.w.str(notify)
		c.w.str(c.notify)
	case sub == "SET" && len(a) == 4 && strings.EqualFold(string(a[2]), notify):
		c.notify = opName(string(a[3]))
		c.w.simple("OK")
	default:
		c.unknown = true
		c.refuse("ERR CONFIG only knows notify-keyspace-events here. Change a store's limits in its Settings in Kild")
	}
}
