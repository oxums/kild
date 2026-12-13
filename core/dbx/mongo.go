package dbx

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type mongoClient struct {
	t      *target
	client *mongo.Client
	db     string // default database: the URL's path, else "test" like mongosh
}

func openMongo(ctx context.Context, t *target, rawURL string, o Options) (Client, error) {
	opts := options.Client().ApplyURI(rawURL).
		SetConnectTimeout(o.ConnectTimeout).
		SetServerSelectionTimeout(o.ConnectTimeout).
		SetMaxPoolSize(1).
		SetAppName("kild-explorer")
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, t.unsupported("The MongoDB connection URL is invalid", t.redact(err.Error()),
			"Fix the database's URL variable so it reads mongodb://user:password@host:27017/name?authSource=admin.")
	}
	if err := client.Ping(ctx, nil); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, mongoError(t, err, true)
	}
	db := t.database
	if db == "" {
		db = "test"
	}
	return &mongoClient{t: t, client: client, db: db}, nil
}

func mongoError(t *target, err error, connecting bool) *Error {
	m := msg(err)
	var ce mongo.CommandError
	if errors.As(err, &ce) {
		switch ce.Code {
		case 18:
			return t.authFailed(err)
		case 13:
			return t.permission(err)
		case 50:
			return t.timeout(err)
		case 59:
			return t.syntax(fmt.Errorf("%s. The first field of the document must be the command name, e.g. {\"find\": \"users\"}", ce.Message))
		case 26:
			return t.notFound("The collection or database doesn't exist", ce.Message, "Check the spelling, or refresh the object list.", err)
		case 2, 9, 14, 40324, 40323, 16410, 15998:
			return t.syntax(err)
		}
		if ce.Code != 0 { // code 0 wraps a network or deadline error, mapped below
			return t.failed(err, "")
		}
	}
	switch {
	case strings.Contains(m, "AuthenticationFailed"), strings.Contains(m, "auth error"):
		return t.authFailed(err)
	case connecting && strings.Contains(m, "server selection"):
		return t.unreachable(err)
	// The driver flattens some deadline errors into text, so the message counts too.
	case mongo.IsTimeout(err), strings.Contains(m, "context deadline exceeded"), strings.Contains(m, "i/o timeout"):
		if connecting {
			return t.connectTimeout(err)
		}
		return t.timeout(err)
	case mongo.IsNetworkError(err):
		return t.unreachable(err)
	}
	if e, ok := t.generic(err, connecting); ok {
		return e
	}
	if connecting {
		return t.unreachable(err)
	}
	return t.failed(err, "")
}

func (c *mongoClient) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), c.t.o.ConnectTimeout)
	defer cancel()
	return c.client.Disconnect(ctx)
}

var mongoSystemDBs = setOf("admin", "local", "config")

func (c *mongoClient) Objects(ctx context.Context) ([]Object, error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	names, err := c.client.ListDatabaseNames(ctx, bson.D{}, options.ListDatabases().SetNameOnly(true).SetAuthorizedDatabases(true))
	if err != nil {
		var ce mongo.CommandError
		if !errors.As(err, &ce) || ce.Code != 13 {
			return nil, mongoError(c.t, err, false)
		}
		names = []string{c.db} // a user without listDatabases still sees its own database
	}
	out := []Object{}
	for _, name := range names {
		if mongoSystemDBs[name] {
			continue
		}
		db := c.client.Database(name)
		specs, err := db.ListCollectionSpecifications(ctx, bson.D{})
		if err != nil {
			return nil, mongoError(c.t, err, false)
		}
		for _, s := range specs {
			if strings.HasPrefix(s.Name, "system.") {
				continue
			}
			o := Object{Schema: name, Name: s.Name, Kind: "collection", Rows: -1}
			if s.Type == "view" {
				o.Kind = "view"
			} else if n, err := db.Collection(s.Name).EstimatedDocumentCount(ctx); err == nil {
				o.Rows = n
			}
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Schema != out[j].Schema {
			return out[i].Schema < out[j].Schema
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func (c *mongoClient) Browse(ctx context.Context, r BrowseRequest) (*Result, error) {
	dbName := r.Schema
	if dbName == "" {
		dbName = c.db
	}
	if r.Name == "" {
		return nil, c.t.unsupported("No collection was chosen", "Browse needs a collection name.", "Pick a collection in the object list.")
	}
	skip, err := offsetCursor(c.t, r.Cursor)
	if err != nil {
		return nil, err
	}
	limit := c.t.o.limit(r.Limit)
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	start := time.Now()
	names, err := c.client.Database(dbName).ListCollectionNames(ctx, bson.D{{Key: "name", Value: r.Name}})
	if err != nil {
		return nil, mongoError(c.t, err, false)
	}
	if len(names) == 0 {
		return nil, c.t.notFound(fmt.Sprintf("There is no collection %s.%s", dbName, r.Name), "It may have been dropped or renamed since the list was loaded.",
			"Refresh the object list and pick it again.", nil)
	}
	cmd := bson.D{
		{Key: "find", Value: r.Name}, {Key: "filter", Value: bson.D{}}, {Key: "sort", Value: bson.D{{Key: "_id", Value: 1}}},
		{Key: "skip", Value: skip}, {Key: "limit", Value: limit + 1}, {Key: "batchSize", Value: limit + 1},
	}
	res, more, err := c.runCursor(ctx, dbName, cmd, limit)
	if err != nil {
		return nil, mongoError(c.t, err, false)
	}
	if more {
		res.Next = fmt.Sprint(skip + int64(limit))
	}
	res.ElapsedMs = elapsed(start)
	return res, nil
}

var mongoCursorCommands = setOf("find", "aggregate", "listcollections", "listindexes")

func (c *mongoClient) Query(ctx context.Context, text string, write bool) (*Result, error) {
	d, err := parseMongo(text)
	if err != nil {
		return nil, c.t.wrap(CodeSyntax, "The command isn't a valid JSON document", err.Error(),
			`Write one command as relaxed Extended JSON, for example {"find": "users", "filter": {"age": {"$gt": 3}}, "limit": 20}. Add "$db": "<name>" to target another database.`, err)
	}
	dbName := c.db
	if v, ok := lookup(d, "$db"); ok {
		s, isStr := v.(string)
		if !isStr || s == "" {
			return nil, c.t.syntax(errors.New(`"$db" must be a database name string`))
		}
		dbName, d = s, removeKey(d, "$db")
	}
	if len(d) == 0 {
		return nil, c.t.syntax(errors.New("the document names no command"))
	}
	if !write {
		if cl := classifyMongoDoc(d); cl.Write {
			return nil, c.t.readOnly(cl.Reason, nil)
		}
	}
	// The driver sends maxTimeMS from the context deadline, so a smaller
	// maxTimeMS in the document becomes the deadline instead of a duplicate field.
	timeout := c.t.o.StatementTimeout
	if v, ok := lookup(d, "maxTimeMS"); ok {
		if ms, isNum := toInt64(v); isNum && ms > 0 && time.Duration(ms)*time.Millisecond < timeout {
			timeout = time.Duration(ms) * time.Millisecond
		}
		d = removeKey(d, "maxTimeMS")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	name := strings.ToLower(d[0].Key)
	if name == "countdocuments" {
		d = countDocumentsPipeline(d)
		name = "aggregate"
	}
	start := time.Now()
	var res *Result
	if mongoCursorCommands[name] {
		var more bool
		res, more, err = c.runCursor(ctx, dbName, d, c.t.o.MaxRows)
		if err == nil {
			res.Truncated = res.Truncated || more
		}
	} else {
		var raw bson.Raw
		raw, err = c.client.Database(dbName).RunCommand(ctx, d).Raw()
		if err == nil {
			res = docsResult([]bson.Raw{raw}, c.t.o.MaxCellBytes, true)
		}
	}
	if err != nil {
		return nil, mongoError(c.t, err, false)
	}
	res.Command = fmt.Sprintf("%s %d", d[0].Key, len(res.Rows))
	res.ElapsedMs = elapsed(start)
	return res, nil
}

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int32:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		return int64(n), true
	}
	return 0, false
}

// countDocumentsPipeline turns the driver helper countDocuments (not a server
// command) into the aggregate the drivers run for it.
func countDocumentsPipeline(d bson.D) bson.D {
	filter, _ := lookup(d, "filter")
	if filter == nil {
		filter = bson.D{}
	}
	pipeline := bson.A{bson.D{{Key: "$match", Value: filter}}}
	if v, ok := lookup(d, "skip"); ok {
		pipeline = append(pipeline, bson.D{{Key: "$skip", Value: v}})
	}
	if v, ok := lookup(d, "limit"); ok {
		pipeline = append(pipeline, bson.D{{Key: "$limit", Value: v}})
	}
	pipeline = append(pipeline, bson.D{{Key: "$group", Value: bson.D{{Key: "_id", Value: nil}, {Key: "count", Value: bson.D{{Key: "$sum", Value: 1}}}}}},
		bson.D{{Key: "$project", Value: bson.D{{Key: "_id", Value: 0}}}})
	return bson.D{{Key: "aggregate", Value: d[0].Value}, {Key: "pipeline", Value: pipeline}, {Key: "cursor", Value: bson.D{}}}
}

func (c *mongoClient) runCursor(ctx context.Context, dbName string, cmd bson.D, max int) (*Result, bool, error) {
	name := strings.ToLower(cmd[0].Key)
	if _, has := lookup(cmd, "cursor"); !has && name == "aggregate" {
		cmd = append(cmd, bson.E{Key: "cursor", Value: bson.D{{Key: "batchSize", Value: max + 1}}})
	}
	if _, has := lookup(cmd, "batchSize"); !has && name == "find" {
		cmd = append(cmd, bson.E{Key: "batchSize", Value: max + 1})
	}
	cur, err := c.client.Database(dbName).RunCommandCursor(ctx, cmd)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = cur.Close(context.WithoutCancel(ctx)) }()
	var docs []bson.Raw
	more := false
	for cur.Next(ctx) {
		if len(docs) >= max {
			more = true
			break
		}
		docs = append(docs, append(bson.Raw(nil), cur.Current...))
	}
	if err := cur.Err(); err != nil {
		return nil, false, err
	}
	return docsResult(docs, c.t.o.MaxCellBytes, false), more, nil
}

// docsResult makes a table whose columns are the union of the documents'
// top-level fields in first-seen order.
func docsResult(docs []bson.Raw, maxCell int, reply bool) *Result {
	cv := conv{max: maxCell}
	res := &Result{Columns: []Column{}, Rows: [][]any{}}
	index := map[string]int{}
	var rows []map[int]any
	for _, d := range docs {
		els, _ := d.Elements()
		row := map[int]any{}
		for _, e := range els {
			k := e.Key()
			if reply && (k == "$clusterTime" || k == "operationTime") {
				continue // replica-set bookkeeping, not part of the answer
			}
			i, ok := index[k]
			if !ok {
				i = len(res.Columns)
				index[k] = i
				res.Columns = append(res.Columns, Column{Name: k})
			}
			row[i] = mongoValue(&cv, e.Value())
		}
		rows = append(rows, row)
	}
	for _, r := range rows {
		out := make([]any, len(res.Columns))
		for i, v := range r {
			out[i] = v
		}
		res.Rows = append(res.Rows, out)
	}
	res.Truncated = cv.truncated
	return res
}

// mongoValue converts a BSON value to JSON. Types JSON lacks use the relaxed
// Extended JSON shapes ({"$oid": …}, {"$date": …}) so values can be pasted
// back into a query.
func mongoValue(cv *conv, v bson.RawValue) any {
	switch v.Type {
	case bson.TypeDouble:
		return cv.float(v.Double())
	case bson.TypeString:
		return cv.str(v.StringValue())
	case bson.TypeEmbeddedDocument:
		els, _ := v.Document().Elements()
		m := make(map[string]any, len(els))
		for _, e := range els {
			m[e.Key()] = mongoValue(cv, e.Value())
		}
		return m
	case bson.TypeArray:
		vals, _ := v.Array().Values()
		out := make([]any, len(vals))
		for i, e := range vals {
			out[i] = mongoValue(cv, e)
		}
		return out
	case bson.TypeBinary:
		sub, data := v.Binary()
		if sub == 4 && len(data) == 16 {
			return map[string]any{"$uuid": cv.value([16]byte(data))}
		}
		return map[string]any{"$binary": map[string]any{"base64": cv.str(base64.StdEncoding.EncodeToString(data)), "subType": fmt.Sprintf("%02x", sub)}}
	case bson.TypeObjectID:
		return map[string]any{"$oid": v.ObjectID().Hex()}
	case bson.TypeBoolean:
		return v.Boolean()
	case bson.TypeDateTime:
		return map[string]any{"$date": time.UnixMilli(v.DateTime()).UTC().Format(time.RFC3339Nano)}
	case bson.TypeNull, bson.TypeUndefined:
		return nil
	case bson.TypeRegex:
		p, o := v.Regex()
		return map[string]any{"$regularExpression": map[string]any{"pattern": cv.str(p), "options": o}}
	case bson.TypeInt32:
		return int64(v.Int32())
	case bson.TypeInt64:
		return v.Int64()
	case bson.TypeTimestamp:
		ts, inc := v.Timestamp()
		return map[string]any{"$timestamp": map[string]any{"t": int64(ts), "i": int64(inc)}}
	case bson.TypeDecimal128:
		return map[string]any{"$numberDecimal": v.Decimal128().String()}
	case bson.TypeMinKey:
		return map[string]any{"$minKey": int64(1)}
	case bson.TypeMaxKey:
		return map[string]any{"$maxKey": int64(1)}
	case bson.TypeJavaScript:
		return map[string]any{"$code": cv.str(v.JavaScript())}
	case bson.TypeSymbol:
		return cv.str(v.Symbol())
	}
	return cv.str(v.String())
}
