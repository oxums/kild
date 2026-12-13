package dbx

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

type redisClient struct {
	t    *target
	opts *redis.Options
	rdb  *redis.Client
}

func openRedis(ctx context.Context, t *target, rawURL string, o Options) (Client, error) {
	u := rawURL
	if strings.HasPrefix(u, "valkey") { // go-redis only knows the redis schemes
		u = "redis" + strings.TrimPrefix(u, "valkey")
	}
	opts, err := redis.ParseURL(u)
	if err != nil {
		return nil, t.unsupported("The Redis connection URL is invalid", t.redact(err.Error()),
			"Fix the database's URL variable so it reads redis://user:password@host:6379/0.")
	}
	opts.DialTimeout = o.ConnectTimeout
	opts.DialerRetries = 1 // ConnectTimeout bounds the whole dial, not each of five attempts
	opts.ReadTimeout = o.StatementTimeout
	opts.WriteTimeout = o.StatementTimeout
	opts.PoolSize = 1
	opts.MaxRetries = -1 // never resend a command: it may be a write
	opts.ContextTimeoutEnabled = true
	opts.DisableIdentity = true
	c := &redisClient{t: t, opts: opts, rdb: redis.NewClient(opts)}
	if err := c.rdb.Ping(ctx).Err(); err != nil {
		_ = c.rdb.Close()
		return nil, redisError(t, err, true)
	}
	return c, nil
}

func redisError(t *target, err error, connecting bool) *Error {
	m := msg(err)
	switch {
	case strings.HasPrefix(m, "WRONGPASS"), strings.HasPrefix(m, "NOAUTH"), strings.Contains(m, "invalid password"), strings.Contains(m, "invalid username-password"):
		return t.authFailed(err)
	case strings.HasPrefix(m, "NOPERM"):
		return t.wrap(CodeQueryFailed, fmt.Sprintf("User %q isn't allowed to run this command", t.user), m,
			"Connect with a user whose ACL allows it, or extend this user's ACL (ACL SETUSER <user> +<command>).", err)
	case strings.HasPrefix(m, "ERR unknown command"), strings.HasPrefix(m, "ERR wrong number of arguments"), strings.HasPrefix(m, "ERR syntax error"):
		return t.syntax(err)
	case strings.HasPrefix(m, "WRONGTYPE"):
		return t.failed(err, "The key holds a different type than the command expects. Check it with TYPE <key> and use a command for that type.")
	case strings.HasPrefix(m, "READONLY"):
		return t.failed(err, "This server is a read-only replica. Point the database's URL at the primary to write.")
	case strings.HasPrefix(m, "BUSY"):
		return t.timeout(err)
	}
	if e, ok := t.generic(err, connecting); ok {
		return e
	}
	if connecting {
		return t.unreachable(err)
	}
	return t.failed(err, "")
}

func (c *redisClient) Close() error { return c.rdb.Close() }

// forDB returns a client for logical database n, and a func that closes it if
// it is not the main one.
func (c *redisClient) forDB(name string) (*redis.Client, func(), error) {
	if name == "" {
		return c.rdb, func() {}, nil
	}
	n, err := redisDBIndex(name)
	if err != nil {
		return nil, nil, c.t.notFound(fmt.Sprintf("%q isn't a Redis database", name), "Redis databases are named db0, db1, …",
			"Pick a database from the object list.", err)
	}
	if n == c.opts.DB {
		return c.rdb, func() {}, nil
	}
	o := *c.opts
	o.DB = n
	r := redis.NewClient(&o)
	return r, func() { _ = r.Close() }, nil
}

var dbName = regexp.MustCompile(`^db(\d{1,5})$`)

func redisDBIndex(name string) (int, error) {
	m := dbName.FindStringSubmatch(name)
	if m == nil {
		return 0, fmt.Errorf("%q doesn't look like db<number>", name)
	}
	return strconv.Atoi(m[1])
}

func (c *redisClient) Objects(ctx context.Context) ([]Object, error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	info, err := c.rdb.Info(ctx, "keyspace").Result()
	if err != nil {
		return nil, redisError(c.t, err, false)
	}
	out := parseKeyspace(info)
	for _, o := range out {
		if o.Name == fmt.Sprintf("db%d", c.opts.DB) {
			return out, nil
		}
	}
	// Always list the URL's database, so an empty one can be opened too.
	return append([]Object{{Name: fmt.Sprintf("db%d", c.opts.DB), Kind: "keyspace"}}, out...), nil
}

// parseKeyspace reads INFO keyspace lines like "db0:keys=3,expires=0,avg_ttl=0".
func parseKeyspace(info string) []Object {
	out := []Object{}
	for _, line := range strings.Split(info, "\n") {
		name, rest, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || !dbName.MatchString(name) {
			continue
		}
		o := Object{Name: name, Kind: "keyspace", Rows: -1}
		for _, kv := range strings.Split(rest, ",") {
			if v, ok := strings.CutPrefix(kv, "keys="); ok {
				o.Rows, _ = strconv.ParseInt(v, 10, 64)
			}
		}
		out = append(out, o)
	}
	return out
}

func (c *redisClient) Browse(ctx context.Context, r BrowseRequest) (*Result, error) {
	rdb, done, err := c.forDB(r.Name)
	if err != nil {
		return nil, err
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	start := time.Now()
	var res *Result
	if r.Key != "" {
		res, err = c.browseKey(ctx, rdb, r)
	} else {
		res, err = c.browseKeys(ctx, rdb, r)
	}
	if err != nil {
		return nil, redisError(c.t, err, false)
	}
	res.ElapsedMs = elapsed(start)
	return res, nil
}

func scanCursor(t *target, s string) (uint64, error) {
	if s == "" {
		return 0, nil
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, &Error{Code: CodeSyntax, Title: "The page cursor is invalid", Detail: fmt.Sprintf("%q is not a SCAN cursor.", s),
			Fix: "Reload the keys from the first page.", Err: err}
	}
	return n, nil
}

func (c *redisClient) browseKeys(ctx context.Context, rdb *redis.Client, r BrowseRequest) (*Result, error) {
	pattern := r.Pattern
	if pattern == "" {
		pattern = "*"
	}
	cursor, err := scanCursor(c.t, r.Cursor)
	if err != nil {
		return nil, err
	}
	limit := c.t.o.limit(r.Limit)
	var keys []string
	for {
		batch, next, err := rdb.Scan(ctx, cursor, pattern, int64(limit-len(keys))).Result()
		if err != nil {
			return nil, err
		}
		keys, cursor = append(keys, batch...), next
		if cursor == 0 || len(keys) >= limit {
			break
		}
	}
	res := &Result{Columns: []Column{{Name: "key"}, {Name: "type"}, {Name: "ttl", Type: "seconds"}, {Name: "size"}}, Rows: [][]any{}}
	if len(keys) > c.t.o.MaxRows {
		// shortcut: SCAN's COUNT is a hint and rarely overshoots; the extra keys of that batch are dropped, so paging may skip a few.
		keys, res.Truncated = keys[:c.t.o.MaxRows], true
	}
	if cursor != 0 {
		res.Next = strconv.FormatUint(cursor, 10)
	}
	if len(keys) == 0 {
		return res, nil
	}
	pipe := rdb.Pipeline()
	types := make([]*redis.StatusCmd, len(keys))
	ttls := make([]*redis.DurationCmd, len(keys))
	for i, k := range keys {
		types[i], ttls[i] = pipe.Type(ctx, k), pipe.TTL(ctx, k)
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	sizes := make([]*redis.IntCmd, len(keys))
	pipe = rdb.Pipeline()
	for i, k := range keys {
		switch types[i].Val() {
		case "string":
			sizes[i] = pipe.StrLen(ctx, k)
		case "hash":
			sizes[i] = pipe.HLen(ctx, k)
		case "list":
			sizes[i] = pipe.LLen(ctx, k)
		case "set":
			sizes[i] = pipe.SCard(ctx, k)
		case "zset":
			sizes[i] = pipe.ZCard(ctx, k)
		case "stream":
			sizes[i] = pipe.XLen(ctx, k)
		}
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	cv := conv{max: c.t.o.MaxCellBytes}
	for i, k := range keys {
		var ttl, size any = int64(-1), nil
		switch d := ttls[i].Val(); {
		case d >= 0:
			ttl = int64(d / time.Second)
		case d == -2: // key vanished between SCAN and TTL
			ttl = nil
		}
		if sizes[i] != nil {
			size = sizes[i].Val()
		}
		res.Rows = append(res.Rows, []any{cv.str(k), types[i].Val(), ttl, size})
	}
	res.Truncated = res.Truncated || cv.truncated
	return res, nil
}

func (c *redisClient) browseKey(ctx context.Context, rdb *redis.Client, r BrowseRequest) (*Result, error) {
	typ, err := rdb.Type(ctx, r.Key).Result()
	if err != nil {
		return nil, err
	}
	limit := c.t.o.limit(r.Limit)
	cv := conv{max: c.t.o.MaxCellBytes}
	res := &Result{Rows: [][]any{}}
	switch typ {
	case "none":
		return nil, c.t.notFound(fmt.Sprintf("The key %q doesn't exist", r.Key), "It may have expired or been deleted since the list was loaded.",
			"Refresh the key list.", nil)
	case "string":
		pipe := rdb.Pipeline()
		val := pipe.GetRange(ctx, r.Key, 0, int64(c.t.o.MaxCellBytes))
		n := pipe.StrLen(ctx, r.Key)
		if _, err := pipe.Exec(ctx); err != nil {
			return nil, err
		}
		res.Columns = []Column{{Name: "value"}}
		res.Rows = append(res.Rows, []any{cv.str(val.Val())})
		res.Truncated = n.Val() > int64(c.t.o.MaxCellBytes)
	case "hash", "set":
		cursor, err := scanCursor(c.t, r.Cursor)
		if err != nil {
			return nil, err
		}
		var items []string
		var next uint64
		if typ == "hash" {
			res.Columns = []Column{{Name: "field"}, {Name: "value"}}
			items, next, err = rdb.HScan(ctx, r.Key, cursor, "*", int64(limit)).Result()
		} else {
			res.Columns = []Column{{Name: "member"}}
			items, next, err = rdb.SScan(ctx, r.Key, cursor, "*", int64(limit)).Result()
		}
		if err != nil {
			return nil, err
		}
		step := len(res.Columns)
		for i := 0; i+step <= len(items) && len(res.Rows) < c.t.o.MaxRows; i += step {
			row := make([]any, step)
			for j := range step {
				row[j] = cv.str(items[i+j])
			}
			res.Rows = append(res.Rows, row)
		}
		res.Truncated = len(items)/step > c.t.o.MaxRows
		if next != 0 {
			res.Next = strconv.FormatUint(next, 10)
		}
	case "list", "zset":
		off, err := offsetCursor(c.t, r.Cursor)
		if err != nil {
			return nil, err
		}
		stop := off + int64(limit) // one extra to know if there is more
		if typ == "list" {
			res.Columns = []Column{{Name: "index"}, {Name: "value"}}
			vals, err := rdb.LRange(ctx, r.Key, off, stop).Result()
			if err != nil {
				return nil, err
			}
			for i, v := range vals {
				res.Rows = append(res.Rows, []any{off + int64(i), cv.str(v)})
			}
		} else {
			res.Columns = []Column{{Name: "member"}, {Name: "score"}}
			vals, err := rdb.ZRangeWithScores(ctx, r.Key, off, stop).Result()
			if err != nil {
				return nil, err
			}
			for _, z := range vals {
				res.Rows = append(res.Rows, []any{cv.value(z.Member), cv.float(z.Score)})
			}
		}
		if len(res.Rows) > limit {
			res.Rows, res.Next = res.Rows[:limit], strconv.FormatInt(off+int64(limit), 10)
		}
	case "stream":
		from := r.Cursor
		if from == "" {
			from = "-"
		}
		msgs, err := rdb.XRangeN(ctx, r.Key, from, "+", int64(limit)+1).Result()
		if err != nil {
			return nil, err
		}
		res.Columns = []Column{{Name: "id"}, {Name: "fields"}}
		for i, m := range msgs {
			if i == limit {
				res.Next = m.ID // XRANGE start is inclusive
				break
			}
			res.Rows = append(res.Rows, []any{m.ID, cv.value(m.Values)})
		}
	default:
		return nil, c.t.unsupported(fmt.Sprintf("The explorer can't show %s values yet", typ), fmt.Sprintf("The key %q holds a %q value, which comes from a module.", r.Key, typ),
			"Read it in the console with the module's own command, for example JSON.GET <key> for RedisJSON.")
	}
	res.Truncated = res.Truncated || cv.truncated
	return res, nil
}

func (c *redisClient) Query(ctx context.Context, text string, write bool) (*Result, error) {
	args, err := parseCommandLine(text)
	if err != nil {
		return nil, c.t.syntax(fmt.Errorf("couldn't read the command line: %w", err))
	}
	if len(args) == 0 {
		return nil, c.t.syntax(errors.New("there is no command to run"))
	}
	name := strings.ToUpper(args[0])
	why, blocked := redisBlocked[name]
	if !blocked {
		why, blocked = redisBlocked[redisSub(args)]
	}
	if blocked {
		return nil, c.t.unsupported(fmt.Sprintf("The explorer doesn't run %s", name), "It can't run here because "+why+".",
			"Use redis-cli from the database's Shell tab for this command.")
	}
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	if !write && !c.readOnlyCommand(ctx, args) {
		return nil, c.t.readOnly(fmt.Sprintf("%s isn't a read-only command (Redis doesn't flag it readonly).", name), nil)
	}
	start := time.Now()
	vals := make([]any, len(args))
	for i, a := range args {
		vals[i] = a
	}
	v, err := c.rdb.Do(ctx, vals...).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, redisError(c.t, err, false)
	}
	res := redisResult(v, c.t.o, name)
	res.ElapsedMs = elapsed(start)
	return res, nil
}

// readOnlyCommand asks the server whether a command only reads, falling back
// to the static list when COMMAND INFO isn't allowed.
func (c *redisClient) readOnlyCommand(ctx context.Context, args []string) bool {
	name := strings.ToUpper(args[0])
	if redisAlwaysAllowed[name] {
		return true
	}
	if redisReadSubcommands[redisSub(args)] {
		return true
	}
	lookups := []string{strings.ToLower(args[0])}
	if len(args) > 1 {
		lookups = []string{strings.ToLower(args[0] + "|" + args[1]), strings.ToLower(args[0])}
	}
	for _, l := range lookups {
		reply, err := c.rdb.Do(ctx, "COMMAND", "INFO", l).Slice()
		if err != nil {
			return !classifyRedis(strings.Join(args, " ")).Write
		}
		if flags, ok := commandFlags(reply); ok {
			return flags["readonly"] && !flags["write"]
		}
	}
	return false
}

// commandFlags reads the flags of the first entry of a COMMAND INFO reply.
func commandFlags(reply []any) (map[string]bool, bool) {
	if len(reply) == 0 {
		return nil, false
	}
	entry, ok := reply[0].([]any)
	if !ok || len(entry) < 3 {
		return nil, false // nil entry: unknown command or subcommand
	}
	flags := map[string]bool{}
	switch f := entry[2].(type) {
	case []any:
		for _, x := range f {
			flags[strings.ToLower(fmt.Sprint(x))] = true
		}
	case map[any]any: // RESP3 set
		for x := range f {
			flags[strings.ToLower(fmt.Sprint(x))] = true
		}
	}
	return flags, true
}

// redisResult turns a reply into a table: arrays become one row per element,
// maps field/value rows, anything else one row.
func redisResult(v any, o Options, name string) *Result {
	cv := conv{max: o.MaxCellBytes}
	res := &Result{Rows: [][]any{}}
	switch x := v.(type) {
	case []any:
		res.Columns = []Column{{Name: "value"}}
		for _, e := range x {
			if len(res.Rows) >= o.MaxRows {
				res.Truncated = true
				break
			}
			res.Rows = append(res.Rows, []any{cv.value(e)})
		}
		res.Command = fmt.Sprintf("%s %d", name, len(x))
	case map[any]any:
		m := cv.value(x).(map[string]any)
		res.Columns = []Column{{Name: "field"}, {Name: "value"}}
		for _, k := range sortedKeys(m) {
			if len(res.Rows) >= o.MaxRows {
				res.Truncated = true
				break
			}
			res.Rows = append(res.Rows, []any{k, m[k]})
		}
		res.Command = fmt.Sprintf("%s %d", name, len(m))
	default:
		res.Columns = []Column{{Name: "value"}}
		res.Rows = append(res.Rows, []any{cv.value(x)})
		res.Command = name
	}
	res.Truncated = res.Truncated || cv.truncated
	return res
}
