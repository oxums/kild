package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// "Fix volume permissions" (D71): give every file of a volume to the user its
// service runs as. New volumes are initialised for that user before their
// first start (copy-up); this is for volumes made before that, or filled by
// another image. Kubernetes' fsGroup does the same walk on every mount; here
// it runs once, when asked, and is audited.

var (
	setFixPermsTimeout = config.NewDuration("volumes.fix_permissions.timeout", 10*time.Minute, config.UnitOf("ms"), config.Range(1000, 6*3_600_000),
		config.Desc("Fix volume permissions timeout", "Longest \"Fix volume permissions\" may walk a volume. Cut short, running it again skips the files already done."))
	setFixPermsLookup = config.NewDuration("volumes.fix_permissions.lookup_timeout", 3*time.Second, config.UnitOf("ms"), config.Range(100, 60_000), config.IsAdvanced(),
		config.Desc("Volume owner lookup timeout", "How long the suggestion waits for the container backend to say which user the service runs as."))
)

var reOwner = regexp.MustCompile(`^[0-9]{1,10}(:[0-9]{1,10})?$`)

// VolumeOwnerView is who a volume's files should belong to, and why.
type VolumeOwnerView struct {
	Owner     string `json:"owner,omitempty" doc:"uid:gid, as the service sees them. Empty: Kild doesn't know; ask the user."`
	Source    string `json:"source,omitempty" enum:"volumeOwner,runAsUser,workload," doc:"Where it comes from: the service's volumeOwner or runAsUser setting, or the user its running workload has."`
	Service   string `json:"service,omitempty" doc:"The service the volume is attached to."`
	ServiceID string `json:"serviceId,omitempty"`
	Supported bool   `json:"supported" doc:"The volume driver can change owners (capability set_owner)."`
	Reason    string `json:"reason,omitempty" doc:"Why it can't, with the fix."`
}

// FixPermissionsResult is what a run changed.
type FixPermissionsResult struct {
	Owner      string `json:"owner"`
	Files      int64  `json:"files" doc:"Entries visited."`
	Changed    int64  `json:"changed" doc:"Entries whose owner changed."`
	Skipped    int64  `json:"skipped" doc:"Entries that vanished or couldn't be read mid-walk."`
	DurationMs int64  `json:"durationMs"`
	ServiceID  string `json:"serviceId,omitempty" doc:"Restart this service so it picks the change up (with user namespaces its files move into its ID range on start)."`
}

// volumeOwnerOf suggests an owner for t's files: the attached service's
// volumeOwner, else a numeric runAsUser, else the user its workload runs as.
func (s *Server) volumeOwnerOf(ctx context.Context, t *volumeTarget) VolumeOwnerView {
	var v VolumeOwnerView
	for id, r := range t.doc.Resources {
		for _, va := range r.Volumes {
			if va.Volume == t.resID {
				v.ServiceID, v.Service = id, r.Name
			}
		}
	}
	if v.ServiceID == "" {
		return v
	}
	var spec struct {
		Config struct {
			RunAsUser   string `json:"runAsUser"`
			VolumeOwner string `json:"volumeOwner"`
		} `json:"config"`
	}
	_ = json.Unmarshal(t.doc.Resources[v.ServiceID].Spec, &spec) // malformed reads as unset
	switch o, u := strings.TrimSpace(spec.Config.VolumeOwner), strings.TrimSpace(spec.Config.RunAsUser); {
	case reOwner.MatchString(o):
		v.Owner, v.Source = withGid(o), "volumeOwner"
		return v
	case reOwner.MatchString(u):
		v.Owner, v.Source = withGid(u), "runAsUser"
		return v
	}
	b, err := s.deploy.ResourceBindings(ctx, t.env, t.doc, v.ServiceID)
	if err != nil || b[deploy.KindContainer] == "" {
		return v
	}
	c, err := s.deploy.Components().Container(b[deploy.KindContainer])
	if err != nil {
		return v
	}
	ctx, cancel := context.WithTimeout(ctx, setFixPermsLookup.Get(s.cfg, config.Instance))
	defer cancel()
	res, err := c.List(ctx, connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{deploy.LabelEnvironment: t.env.ID, deploy.LabelResource: v.ServiceID}}))
	if err != nil {
		return v
	}
	var newest *containerv1.Workload
	for _, w := range res.Msg.Workloads {
		if w.User != "" && (newest == nil || w.CreatedAtMs > newest.CreatedAtMs) {
			newest = w
		}
	}
	if newest != nil {
		v.Owner, v.Source = newest.User, "workload"
	}
	return v
}

// withGid turns "1000" into "1000:1000", as the volume's owner.
func withGid(s string) string {
	if strings.Contains(s, ":") {
		return s
	}
	return s + ":" + s
}

func parseUIDGID(s string) (uint32, uint32, error) {
	if !reOwner.MatchString(s) {
		return 0, 0, fmt.Errorf("%q is not uid or uid:gid", s)
	}
	u, g, _ := strings.Cut(withGid(s), ":")
	uid, err1 := strconv.ParseUint(u, 10, 32)
	gid, err2 := strconv.ParseUint(g, 10, 32)
	if err := errors.Join(err1, err2); err != nil || uid == 1<<32-1 || gid == 1<<32-1 {
		return 0, 0, fmt.Errorf("%q is out of range", s)
	}
	return uint32(uid), uint32(gid), nil
}

func (s *Server) ownerSupport(ctx context.Context, t *volumeTarget) (bool, string) {
	res, err := t.driver.GetCapabilities(ctx, connect.NewRequest(&volumev1.GetCapabilitiesRequest{}))
	switch {
	case err != nil:
		return false, "The volume driver did not answer (" + connectMsg(err) + "). Check its health in Settings → Components."
	case !res.Msg.GetCapabilities().GetSetOwner():
		comp := s.driverComponent(ctx, t.instance)
		if comp == "v/image" {
			return false, "This volume is a disk that only its microVM opens, so file owners can't be changed from here. Start the service and run chown in its Terminal, e.g. chown -R 1000:1000 /data"
		}
		if comp == claimDriver {
			return false, "This volume belongs to the cluster, which lets every service write it through its group (Volume group in Settings → Components → Kubernetes), so there is no owner to change. If a file still refuses to be written, change it in the service's Terminal: chmod -R g+rwX /data"
		}
		return false, comp + " can't change file owners here: it needs a Linux node, with the driver running under the kild agent (as root). " +
			"Update the agent if it is older than this server: kild agent update"
	}
	return true, ""
}

func (s *Server) registerVolumePermissions() {
	tags := []string{"Volumes"}
	type volIn struct {
		Env string `path:"env"`
		ID  string `path:"id" doc:"The volume resource's id."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "volume-owner", Method: http.MethodGet, Path: "/v1/environments/{env}/volumes/{id}/permissions", Tags: tags,
		Summary:     "Who a volume's files should belong to",
		Description: "The owner \"Fix volume permissions\" suggests (the service's volumeOwner, a numeric runAsUser, or the user its workload runs as) and whether the volume's driver can change owners."},
		func(ctx context.Context, in *volIn) (*struct{ Body VolumeOwnerView }, error) {
			t, err := s.volumeFor(ctx, authz.Read, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v := s.volumeOwnerOf(ctx, t)
			v.Supported, v.Reason = s.ownerSupport(ctx, t)
			return &struct{ Body VolumeOwnerView }{v}, nil
		})

	type fixIn struct {
		Env  string `path:"env"`
		ID   string `path:"id"`
		Body struct {
			Owner   string `json:"owner,omitempty" pattern:"^[0-9]{1,10}(:[0-9]{1,10})?$" doc:"uid or uid:gid as the service sees them. Empty: the suggestion (GET …/permissions)."`
			Confirm bool   `json:"confirm,omitempty" doc:"Required: every file of the volume changes owner, recursively, and that can't be undone in one step."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "fix-volume-permissions", Method: http.MethodPost, Path: "/v1/environments/{env}/volumes/{id}/fix-permissions", Tags: tags,
		Summary: "Fix volume permissions",
		Description: "Gives every file and directory of the volume to uid:gid, recursively, never following symbolic links. For volumes made before Kild initialised new volumes for their image's user, " +
			"or filled by another image: an image that runs as a non-root user then can write its data again. Progress goes to the service's logs. Restart the service afterwards. Audited."},
		func(ctx context.Context, in *fixIn) (*struct{ Body FixPermissionsResult }, error) {
			if !in.Body.Confirm {
				return nil, problem(http.StatusUnprocessableEntity, "confirmation_required", "Confirm fixing the volume's permissions",
					"Every file of the volume changes owner, recursively. Send {\"confirm\": true}.")
			}
			t, err := s.volumeFor(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if ok, why := s.ownerSupport(ctx, t); !ok {
				return nil, problem(http.StatusConflict, "set_owner_unsupported", "This volume's driver can't change owners", why)
			}
			sug := s.volumeOwnerOf(ctx, t)
			owner := cmpStr(strings.TrimSpace(in.Body.Owner), sug.Owner)
			if owner == "" {
				return nil, problem(http.StatusUnprocessableEntity, "owner_unknown", "Which user should own the files?",
					"Kild doesn't know which user the service runs as yet (it hasn't run, or its backend doesn't say). Send the owner as uid:gid, e.g. {\"owner\": \"1000:1000\", \"confirm\": true}; "+
						"the image's documentation names it, or run `id` in its shell.")
			}
			uid, gid, err := parseUIDGID(owner)
			if err != nil {
				return nil, problem(http.StatusUnprocessableEntity, "bad_owner", "Owner must be numeric", err.Error()+": write uid or uid:gid, like 1000:1000.")
			}
			owner = fmt.Sprintf("%d:%d", uid, gid)
			logTo := cmpStr(sug.ServiceID, t.resID)
			say := func(msg string) { s.logs.append(logTo, "", "system", msg) }
			say(fmt.Sprintf("Fixing the permissions of volume %s: giving its files to %s", t.res.Name, owner))
			start := time.Now()
			ctx2, cancel := context.WithTimeout(ctx, setFixPermsTimeout.Get(s.cfg, config.Instance))
			defer cancel()
			stream, err := t.driver.SetOwner(ctx2, connect.NewRequest(&volumev1.SetOwnerRequest{VolumeId: t.key, Uid: uid, Gid: gid}))
			last := &volumev1.SetOwnerResponse{}
			if err == nil {
				for stream.Receive() {
					last = stream.Msg()
					if !last.Done {
						say(fmt.Sprintf("Fixing volume %s: %d of %d files", t.res.Name, last.FilesDone, last.FilesTotal))
					}
				}
				err = stream.Err()
				_ = stream.Close()
			}
			if err == nil && !last.Done {
				err = errors.New("the volume driver ended without finishing")
			}
			out := FixPermissionsResult{Owner: owner, Files: int64(min(last.FilesDone, 1<<62)), Changed: int64(min(last.Changed, 1<<62)), //nolint:gosec // capped
				Skipped: int64(min(last.Skipped, 1<<62)), DurationMs: time.Since(start).Milliseconds(), ServiceID: sug.ServiceID} //nolint:gosec // capped
			s.auditStorage(ctx, t.env, "volume.permissions_fixed", "volume", t.resID, t.res.Name,
				map[string]any{"owner": owner, "files": out.Files, "changed": out.Changed, "ok": err == nil})
			if err != nil {
				say(fmt.Sprintf("Fixing volume %s stopped after %d files: %s", t.res.Name, last.FilesDone, connectMsg(err)))
				switch connect.CodeOf(err) {
				case connect.CodeNotFound:
					return nil, problem(http.StatusConflict, "volume_not_created", "Volume not created yet", "The volume is made when the service it is attached to first deploys; a new volume gets the right owner then. Nothing to fix.")
				case connect.CodeDeadlineExceeded:
					return nil, problem(http.StatusGatewayTimeout, "timeout", "Fixing the permissions took too long",
						connectMsg(err)+" Raise volumes.fix_permissions.timeout in Settings → Config for very large volumes.")
				}
				return nil, problem(http.StatusBadGateway, "volume_driver", "The volume driver could not change the owners", connectMsg(err))
			}
			say(fmt.Sprintf("Fixed volume %s: %d of %d files changed owner to %s in %s. Restart %s to use it.", t.res.Name, out.Changed, out.Files, owner,
				time.Duration(out.DurationMs)*time.Millisecond, cmpStr(sug.Service, "the service")))
			return &struct{ Body FixPermissionsResult }{out}, nil
		})
}
