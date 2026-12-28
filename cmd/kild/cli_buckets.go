package main

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// envResource is a bucket or volume picked by name or id in the linked environment.
type envResource struct {
	c         *apiClient
	env, id   string
	name      string
	project   string
	envPrefix string // /v1/environments/{env}
}

func resolveEnvResource(cmd *cobra.Command, kind, arg string) (*envResource, error) {
	c, err := newClient(cmd, true)
	if err != nil {
		return nil, err
	}
	l, err := findLink(".")
	if err != nil {
		return nil, err
	}
	if l == nil {
		return nil, &cliError{What: "No environment is linked here", Why: kind + "s are looked up in the linked environment, and this directory is not linked.",
			Fix: "Attach it first:", Cmd: "kild attach", Code: "not_linked"}
	}
	v, err := envView(cmd.Context(), c, l.EnvironmentID)
	if err != nil {
		return nil, err
	}
	var items []apiResource
	for _, r := range v.Resources {
		if r.Kind == kind {
			items = append(items, r)
		}
	}
	if arg == "" {
		if len(items) != 1 {
			return nil, &cliError{What: "Which " + kind + "?", Why: fmt.Sprintf("%s / %s has %d %ss.", l.ProjectName, l.EnvironmentName, len(items), kind),
				Fix: "Name it:", Cmd: fmt.Sprintf("kild %ss %s", kind, "<name>"), Code: "ambiguous"}
		}
		arg = items[0].ID
	}
	r, err := match(kind, arg, items, func(r apiResource) string { return r.ID }, resName)
	if err != nil {
		return nil, err
	}
	return &envResource{c: c, project: l.ProjectID, env: l.EnvironmentID, id: r.ID, name: resName(r), envPrefix: "/v1/environments/" + url.PathEscape(l.EnvironmentID)}, nil
}

func (r *envResource) path(kind, rest string) string {
	return r.envPrefix + "/" + kind + "/" + url.PathEscape(r.id) + rest
}

// mustConfirm asks before something that can't be undone; scripts pass --yes.
func mustConfirm(label, title, cmdLine string) (bool, error) {
	if flagYes {
		return true, nil
	}
	if !interactive() {
		return false, &cliError{What: "This needs confirmation", Why: title + " There is no terminal to ask in.", Fix: "Confirm with --yes:", Cmd: cmdLine + " --yes", Code: "confirmation_required"}
	}
	ok, err := confirm(label, title, false)
	if err == nil && !ok {
		stderr.step("", gCancel, "Nothing changed")
	}
	return ok, err
}

type cliBucket struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	S3Name    string `json:"s3Name"`
	Endpoint  string `json:"endpoint"`
	Region    string `json:"region"`
	MaxBytes  int64  `json:"maxBytes"`
	Public    bool   `json:"public"`
	KeysCount int    `json:"keysCount"`
	Usage     *struct {
		Objects int64 `json:"objects"`
		Bytes   int64 `json:"bytes"`
	} `json:"usage"`
	DeletedAt    *time.Time `json:"deletedAt"`
	RestoreUntil *time.Time `json:"restoreUntil"`
}

type cliBucketKey struct {
	AccessKeyID     string     `json:"accessKeyId"`
	Name            string     `json:"name"`
	Permission      string     `json:"permission"`
	Current         bool       `json:"current"`
	LastUsedAt      *time.Time `json:"lastUsedAt"`
	ExpiresAt       *time.Time `json:"expiresAt"`
	SecretAccessKey string     `json:"secretAccessKey,omitempty"`
}

func init() {
	b := &cobra.Command{
		Use:     "buckets",
		Aliases: []string{"bucket"},
		Short:   "S3 buckets: list, browse, copy files in and out, keys and presigned links",
		Long: `Buckets in the linked environment. S3 clients reach them through Kild's S3 gateway
with the bucket's keys; the bucket's ENDPOINT, BUCKET, ACCESS_KEY_ID and
SECRET_ACCESS_KEY variables hold the first one.`,
		Example: `  kild buckets
  kild buckets ls media photos/
  kild buckets put media ./logo.png assets/logo.png
  kild buckets get media assets/logo.png -
  kild buckets presign media assets/logo.png --expires 1h
  kild buckets keys create media --name cdn --read-only`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			l, err := findLink(".")
			if err != nil {
				return err
			}
			if l == nil {
				return errNotLinked
			}
			var out struct {
				Items []cliBucket `json:"items"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/environments/"+url.PathEscape(l.EnvironmentID)+"/buckets", nil, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out.Items)
			}
			if len(out.Items) == 0 {
				stdout.step("buckets", gInfo, "No buckets in "+l.EnvironmentName+". Add one on the canvas (+ → Bucket).")
				return nil
			}
			for _, it := range out.Items {
				size, facts := "…", []string{it.S3Name}
				if it.Usage != nil {
					size = humanBytes(it.Usage.Bytes)
					facts = append(facts, fmt.Sprintf("%d objects", it.Usage.Objects))
				}
				if it.MaxBytes > 0 {
					facts = append(facts, "max "+humanBytes(it.MaxBytes))
				}
				facts = append(facts, fmt.Sprintf("%d keys", it.KeysCount))
				g := gOK
				if it.Public {
					facts = append(facts, "public read")
				}
				if it.DeletedAt != nil && it.RestoreUntil != nil {
					g = gWarn
					facts = append(facts, "deleted, erased "+it.RestoreUntil.Local().Format("Jan 2 15:04"))
				}
				stdout.step(size, g, it.Name+stdout.paint(rDim, stdout.dot()+strings.Join(facts, stdout.dot())))
			}
			if len(out.Items) > 0 {
				stdout.step("", gNone, stdout.paint(rDim, "endpoint "+out.Items[0].Endpoint+stdout.dot()+"region "+out.Items[0].Region))
			}
			return nil
		},
	}

	var recursive bool
	ls := &cobra.Command{Use: "ls <bucket> [prefix]", Short: "List objects and folders", Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "bucket", args[0])
			if err != nil {
				return err
			}
			q := url.Values{"prefix": {secondArg(args)}}
			if recursive {
				q.Set("delimiter", "")
			}
			type page struct {
				Objects []struct {
					Key          string    `json:"key"`
					Size         int64     `json:"size"`
					LastModified time.Time `json:"lastModified"`
				} `json:"objects"`
				Folders []string `json:"folders"`
				Next    string   `json:"next"`
			}
			var all page
			for {
				var p page
				if err := r.c.do(cmd.Context(), http.MethodGet, r.path("buckets", "/objects"), q, nil, &p); err != nil {
					return err
				}
				all.Objects, all.Folders = append(all.Objects, p.Objects...), append(all.Folders, p.Folders...)
				if p.Next == "" {
					break
				}
				q.Set("after", p.Next)
			}
			if flagJSON {
				return printJSON(all)
			}
			for _, f := range all.Folders {
				stdout.step("", gInfo, f)
			}
			for _, o := range all.Objects {
				stdout.step(humanBytes(o.Size), gNone, o.Key+stdout.paint(rDim, stdout.dot()+o.LastModified.Local().Format("Jan 2 15:04")))
			}
			if len(all.Folders)+len(all.Objects) == 0 {
				stdout.step("", gInfo, "Nothing under "+cmpOr(secondArg(args), "the root"))
			}
			return nil
		}}
	ls.Flags().BoolVarP(&recursive, "recursive", "r", false, "list every key, not folders")

	get := &cobra.Command{Use: "get <bucket> <key> [file|-]", Short: "Download an object (to a file named after the key, or - for stdout)", Args: cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "bucket", args[0])
			if err != nil {
				return err
			}
			res, err := r.c.stream(cmd.Context(), r.path("buckets", "/objects/content"), url.Values{"key": {args[1]}}, "*/*")
			if err != nil {
				return err
			}
			defer func() { _ = res.Body.Close() }()
			dest := filepath.Base(args[1])
			if len(args) == 3 {
				dest = args[2]
			}
			if dest == "-" {
				_, err := io.Copy(os.Stdout, res.Body)
				return err
			}
			f, err := os.Create(dest) //nolint:gosec // the user named the file
			if err != nil {
				return &cliError{What: "Can't write " + dest, Why: err.Error(), Fix: "Pick another path, or - for stdout.", Code: "write_failed"}
			}
			n, err := io.Copy(f, res.Body)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			stderr.step("get", gOK, fmt.Sprintf("Saved %s to %s", humanBytes(n), shortPath(dest)))
			return nil
		}}

	put := &cobra.Command{Use: "put <bucket> <file> [key]", Short: "Upload a file (key defaults to the file's name)", Args: cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "bucket", args[0])
			if err != nil {
				return err
			}
			f, err := os.Open(args[1])
			if err != nil {
				return &cliError{What: "Can't read " + args[1], Why: err.Error(), Fix: "Check the path.", Code: "read_failed"}
			}
			defer func() { _ = f.Close() }()
			st, err := f.Stat()
			if err != nil {
				return err
			}
			key := filepath.Base(args[1])
			if len(args) == 3 {
				key = strings.TrimSuffix(args[2], "/")
				if strings.HasSuffix(args[2], "/") {
					key += "/" + filepath.Base(args[1])
				}
			}
			req, err := r.c.newRequest(cmd.Context(), http.MethodPut, r.path("buckets", "/objects/content"), url.Values{"key": {key}}, f)
			if err != nil {
				return err
			}
			req.ContentLength = st.Size()
			req.Header.Set("Content-Type", "application/octet-stream")
			res, err := r.c.hc.Do(req)
			if err != nil {
				return r.c.transportErr(err)
			}
			defer func() { _ = res.Body.Close() }()
			if res.StatusCode >= 400 {
				return r.c.problemErr(res)
			}
			stderr.step("put", gOK, fmt.Sprintf("Uploaded %s to %s/%s", humanBytes(st.Size()), r.name, key))
			return nil
		}}

	var expires time.Duration
	var putURL, download bool
	presign := &cobra.Command{Use: "presign <bucket> <key>", Short: "A link that reads (or with --put, writes) one object without a key", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "bucket", args[0])
			if err != nil {
				return err
			}
			method := http.MethodGet
			if putURL {
				method = http.MethodPut
			}
			var out struct {
				URL       string    `json:"url"`
				ExpiresAt time.Time `json:"expiresAt"`
			}
			body := map[string]any{"key": args[1], "method": method, "expiresSeconds": int64(expires / time.Second), "download": download}
			if err := r.c.do(cmd.Context(), http.MethodPost, r.path("buckets", "/presign"), nil, body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			fmt.Println(out.URL)
			stderr.step("", gInfo, "Valid until "+out.ExpiresAt.Local().Format("Jan 2 15:04"))
			return nil
		}}
	presign.Flags().DurationVar(&expires, "expires", 0, "how long the link works (default: s3.gateway.presign_default_expiry)")
	presign.Flags().BoolVar(&putURL, "put", false, "a link that uploads (HTTP PUT) instead of reading")
	presign.Flags().BoolVar(&download, "download", false, "browsers save the file instead of opening it")

	keys := &cobra.Command{Use: "keys <bucket>", Short: "List a bucket's access keys", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "bucket", args[0])
			if err != nil {
				return err
			}
			var out struct {
				Items []cliBucketKey `json:"items"`
			}
			if err := r.c.do(cmd.Context(), http.MethodGet, r.path("buckets", "/keys"), nil, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out.Items)
			}
			for _, k := range out.Items {
				facts := []string{k.Permission}
				if k.Current {
					facts = append(facts, "in the bucket's variables")
				}
				if k.LastUsedAt != nil {
					facts = append(facts, "used "+k.LastUsedAt.Local().Format("Jan 2 15:04"))
				}
				if k.ExpiresAt != nil {
					facts = append(facts, "expires "+k.ExpiresAt.Local().Format("Jan 2 15:04"))
				}
				stdout.step(k.AccessKeyID, gNone, k.Name+stdout.paint(rDim, stdout.dot()+strings.Join(facts, stdout.dot())))
			}
			return nil
		}}

	var keyName string
	var readOnly bool
	var keyExpires time.Duration
	create := &cobra.Command{Use: "create <bucket>", Short: "Make a key; its secret is shown once", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "bucket", args[0])
			if err != nil {
				return err
			}
			body := map[string]any{"name": keyName, "permission": "readwrite"}
			if readOnly {
				body["permission"] = "read"
			}
			if keyExpires > 0 {
				body["expiresAt"] = time.Now().Add(keyExpires).UTC()
			}
			var k cliBucketKey
			if err := r.c.do(cmd.Context(), http.MethodPost, r.path("buckets", "/keys"), nil, body, &k); err != nil {
				return err
			}
			return printNewKey(k)
		}}
	create.Flags().StringVar(&keyName, "name", "", "what the key is for (shown in the key list)")
	create.Flags().BoolVar(&readOnly, "read-only", false, "the key can list and read, not write or delete")
	create.Flags().DurationVar(&keyExpires, "expires", 0, "the key stops working after this long (default: never)")

	revoke := &cobra.Command{Use: "revoke <bucket> <access-key-id>", Short: "Revoke a key; clients using it fail at once (asks first)", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "bucket", args[0])
			if err != nil {
				return err
			}
			if ok, err := mustConfirm("revoke", fmt.Sprintf("Revoke %s of %s? Clients using it fail at once.", args[1], r.name), "kild buckets keys revoke "+args[0]+" "+args[1]); !ok {
				return err
			}
			q := url.Values{"confirm": {"true"}} // also when it is the key in the bucket's variables
			if err := r.c.do(cmd.Context(), http.MethodDelete, r.path("buckets", "/keys/"+url.PathEscape(args[1])), q, nil, nil); err != nil {
				return err
			}
			stderr.step("revoke", gOK, "Revoked "+args[1])
			return nil
		}}

	rotate := &cobra.Command{Use: "rotate <bucket>", Short: "Make a new key and stage it into the bucket's variables (deploy to roll it out)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "bucket", args[0])
			if err != nil {
				return err
			}
			var k cliBucketKey
			if err := r.c.do(cmd.Context(), http.MethodPost, r.path("buckets", "/keys/rotate"), nil, nil, &k); err != nil {
				return err
			}
			if err := printNewKey(k); err != nil {
				return err
			}
			stderr.step("", gInfo, "Staged in your changes: deploy, then revoke the old key.")
			return nil
		}}
	keys.AddCommand(verb(create), verb(revoke), verb(rotate))
	b.AddCommand(verb(ls), verb(get), verb(put), verb(presign), keys)
	root.AddCommand(cli(clientFlags(b)))

	snapshotsInit()
}

func printNewKey(k cliBucketKey) error {
	if flagJSON {
		return printJSON(k)
	}
	stdout.step("key", gOK, k.AccessKeyID+stdout.paint(rDim, stdout.dot()+k.Permission))
	fmt.Println("AWS_ACCESS_KEY_ID=" + k.AccessKeyID)
	fmt.Println("AWS_SECRET_ACCESS_KEY=" + k.SecretAccessKey)
	stderr.step("", gWarn, "The secret is shown only now: store it.")
	return nil
}

func secondArg(args []string) string {
	if len(args) > 1 {
		return args[1]
	}
	return ""
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

type cliSnapshot struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"createdAt"`
	SizeBytes int64     `json:"sizeBytes"`
	CreatedBy string    `json:"createdBy"`
}

func snapshotsInit() {
	s := &cobra.Command{
		Use:     "snapshots <volume>",
		Aliases: []string{"snapshot", "snap"},
		Short:   "Volume snapshots: list, take, restore, clone, delete",
		Long: `Snapshots are copy-on-write copies of a volume, taken while services keep running.
They need a volume driver that supports them (v/btrfs, v/zfs). Restore and clone make a
new volume and stage it into your changes; nothing changes until you deploy.`,
		Example: `  kild snapshots pgdata
  kild snapshots take pgdata --name "before migration"
  kild snapshots restore pgdata snap-01… --replace
  kild snapshots delete pgdata snap-01…`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "volume", firstArg(args))
			if err != nil {
				return err
			}
			var out struct {
				Items []cliSnapshot `json:"items"`
			}
			if err := r.c.do(cmd.Context(), http.MethodGet, r.path("volumes", "/snapshots"), nil, nil, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out.Items)
			}
			if len(out.Items) == 0 {
				stdout.step("snapshots", gInfo, "No snapshots of "+r.name+" yet. Take one: kild snapshots take "+r.name)
			}
			for _, sn := range out.Items {
				stdout.step(humanBytes(sn.SizeBytes), gNone, sn.Name+stdout.paint(rDim, stdout.dot()+sn.ID+stdout.dot()+sn.CreatedAt.Local().Format("Jan 2 15:04")+stdout.dot()+sn.Reason))
			}
			return nil
		},
	}
	var name, reason string
	take := &cobra.Command{Use: "take <volume>", Short: "Take a snapshot now", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "volume", firstArg(args))
			if err != nil {
				return err
			}
			var sn cliSnapshot
			if err := r.c.do(cmd.Context(), http.MethodPost, r.path("volumes", "/snapshots"), nil, map[string]string{"name": name, "reason": reason}, &sn); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(sn)
			}
			stderr.step("snapshot", gOK, fmt.Sprintf("Took %s of %s (%s)", sn.Name, r.name, sn.ID))
			return nil
		}}
	take.Flags().StringVar(&name, "name", "", "default: the date and time (volumes.snapshots.default_name)")
	take.Flags().StringVar(&reason, "reason", "manual", "why, shown in the list (e.g. before-migration)")

	del := &cobra.Command{Use: "delete <volume> <snapshot>", Short: "Delete a snapshot for good (asks first)", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := resolveEnvResource(cmd, "volume", args[0])
			if err != nil {
				return err
			}
			if ok, err := mustConfirm("delete", fmt.Sprintf("Delete snapshot %s of %s? This can't be undone.", args[1], r.name), "kild snapshots delete "+args[0]+" "+args[1]); !ok {
				return err
			}
			if err := r.c.do(cmd.Context(), http.MethodDelete, r.path("volumes", "/snapshots/"+url.PathEscape(args[1])), url.Values{"confirm": {"true"}}, nil, nil); err != nil {
				return err
			}
			stderr.step("delete", gOK, "Deleted "+args[1])
			return nil
		}}

	var replace bool
	var newName string
	stage := func(verb string) *cobra.Command {
		c := &cobra.Command{Use: verb + " <volume> <snapshot>", Args: cobra.ExactArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				r, err := resolveEnvResource(cmd, "volume", args[0])
				if err != nil {
					return err
				}
				body := map[string]any{"name": newName}
				if verb == "restore" && replace {
					body["mode"] = "replace"
				}
				var out struct {
					VolumeID string `json:"volumeId"`
				}
				if err := r.c.do(cmd.Context(), http.MethodPost, r.path("volumes", "/snapshots/"+url.PathEscape(args[1])+"/"+verb), nil, body, &out); err != nil {
					return err
				}
				if flagJSON {
					return printJSON(out)
				}
				stderr.step(verb, gOK, "Staged new volume "+out.VolumeID+" from "+args[1]+". Review and deploy it from the canvas (Changes).")
				return nil
			}}
		c.Flags().StringVar(&newName, "name", "", "the new volume's name")
		return c
	}
	restore := stage("restore")
	restore.Short = "Make a volume from a snapshot and stage it (--replace: the service uses it at the same path)"
	restore.Flags().BoolVar(&replace, "replace", false, "move the service's attachment to the restored volume")
	clone := stage("clone")
	clone.Short = "Make an independent copy of a snapshot as a new volume (staged)"
	s.AddCommand(verb(take), verb(del), verb(restore), verb(clone))
	root.AddCommand(cli(clientFlags(s)))
}
