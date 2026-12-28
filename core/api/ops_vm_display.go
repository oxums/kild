package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/terminal"
	"github.com/lu2000luk/kild/core/vmdisplay"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	"github.com/lu2000luk/kild/sdk/go/portfwd"
)

// The screen of a virtual machine (D396): core/vmdisplay behind the rights of
// the terminal, which are the editor role and terminal.enabled.

// Settings of the page (web/src/vm/display). The server never reads them.
var (
	_ = config.NewBool("ui.vm_display.fit", true, vmUI(
		config.Desc("Fit the screen to the window", "Show a virtual machine's screen as large as the window lets it. Off: at its real size, and it scrolls."))...)
	_ = config.NewBool("ui.vm_display.resize", true, vmUI(
		config.Desc("Machine follows the window", "Ask a virtual machine to change its screen to the size of the window. That needs spice-vdagent in the machine. Without it, the screen keeps its size."))...)
	_ = config.NewInt("ui.vm_display.min_width", 1024, vmUI(
		config.Desc("Smallest screen width", "A machine that follows the window is never asked for a screen narrower than this, so that a phone does not leave it with a tiny one."),
		config.Range(320, 7680), config.UnitOf("px"))...)
	_ = config.NewInt("ui.vm_display.min_height", 640, vmUI(
		config.Desc("Smallest screen height", "A machine that follows the window is never asked for a lower screen than this."),
		config.Range(200, 4320), config.UnitOf("px"))...)
	_ = config.NewDuration("ui.vm_display.resize_delay", 400*time.Millisecond, vmUI(
		config.Desc("Resize after", "How long the window has to keep its size before the machine is asked to follow."),
		config.Range(0, 10_000), config.StepOf(50), config.UnitOf("ms"))...)
	_ = config.NewDuration("ui.vm_display.bar_delay", 2500*time.Millisecond, vmUI(
		config.Desc("Hide the bar after", "How long the bar above a machine's screen stays when nothing points at it. 0 keeps it."),
		config.Range(0, 60_000), config.StepOf(100), config.UnitOf("ms"))...)
	_ = config.NewDuration("ui.vm_display.hidden_after", time.Minute, vmUI(
		config.Desc("Disconnect in the background after", "How long a machine's screen stays connected in a tab that nobody sees. It connects again when you come back. 0 never disconnects."),
		config.Range(0, 24*3_600_000), config.StepOf(1000), config.UnitOf("ms"))...)
	_ = config.NewBool("ui.vm_display.trackpad", true, vmUI(
		config.Desc("Touch works as a trackpad", "On a phone or tablet a finger moves the pointer from where it stands, and a tap clicks there. Off: the pointer goes where the finger is."))...)
	_ = config.NewDuration("ui.vm_display.type_delay", 12*time.Millisecond, vmUI(
		config.Desc("Pause between typed keys", "Pasted text is typed key by key. Raise this when a machine loses letters."),
		config.Range(0, 1000), config.UnitOf("ms"))...)
	_ = config.NewInt("ui.vm_display.max_pixels", 64<<20, vmUI(
		config.Desc("Largest picture", "All the pictures a machine may keep in this browser at once, in pixels: one 4K screen is 8 million. A machine that asks for more is disconnected, before it takes the browser's memory."),
		config.Range(1<<20, 1<<30), config.UnitOf("pixels"))...)
	_ = config.NewDuration("ui.vm_display.retry", time.Second, vmUI(
		config.Desc("Reconnect after", "How long the page waits before it connects to a machine's screen again. Doubles with each try in a row, up to 15 seconds."),
		config.Range(100, 60_000), config.StepOf(100), config.UnitOf("ms"))...)
)

func (s *Server) initVMDisplay() {
	s.displays = vmdisplay.New(vmdisplay.Options{Config: s.cfg, Logger: s.log, Allowed: s.displayAllowed,
		Happened: func(d *vmdisplay.Display, what, why string) {
			meta := map[string]any{"environmentId": d.EnvironmentID, "session": d.ID}
			if what == "closed" {
				meta["reason"], meta["seconds"] = why, int(time.Since(d.Started).Seconds())
			}
			s.auditAccess(d.Ctx, "vm.display_"+what, d.ResourceID, d.Name, d.ProjectID, meta)
		}})
}

func (s *Server) startVMDisplay(ctx context.Context) { s.wg.Go(func() { s.displays.Run(ctx) }) }

// displayAllowed is asked again and again while somebody looks at a screen.
func (s *Server) displayAllowed(ctx context.Context, d *vmdisplay.Display) string {
	tokenID := ""
	var err error
	if d.Who.Token != nil {
		tokenID = d.Who.Token.ID
	} else {
		err = s.Auth.Revalidate(ctx, d.Who)
	}
	if err == nil {
		var p *auth.Principal
		if p, err = s.asNow(ctx, d.Who.User.ID, tokenID); err == nil {
			_, _, _, _, err = s.resource(ctx, p, authz.Edit, d.ResourceID)
		}
	}
	if ctx.Err() != nil {
		return "" // the server stops, which says so itself
	}
	if err != nil {
		var pr *Problem
		// Only a clear no: a database that does not answer throws nobody out.
		if errors.As(s.fail(err), &pr) && pr.Status >= 400 && pr.Status < 500 {
			return vmdisplay.NoAccess
		}
		s.log.Warn("check who looks at a screen", "vm", d.ResourceID, "err", err)
		return ""
	}
	if !terminal.SetEnabled.Get(s.cfg, d.Chain) {
		return vmdisplay.Off
	}
	if most := terminal.MaxDuration(s.cfg, d.Chain); most > 0 && time.Since(d.Started) > most {
		return vmdisplay.TimeUp
	}
	return ""
}

// vmScreen finds the machine whose screen the caller wants, and says why not.
func (s *Server) vmScreen(ctx context.Context, id string) (*vmdisplay.Display, string, containerv1connect.ContainerServiceClient, error) {
	e, pr, r, _, err := s.vmResource(ctx, authz.Edit, id)
	if err != nil {
		return nil, "", nil, err
	}
	chain := accessChain(e, pr)
	if !terminal.SetEnabled.Get(s.cfg, chain) {
		return nil, "", nil, problem(http.StatusForbidden, vmdisplay.Off, "The screen is switched off here",
			"The terminal and the screen of machines are off in this environment (setting terminal.enabled). An admin can switch them on in Settings → Terminal.")
	}
	d, err := s.deploy.VMDeployment(ctx, e.ID, id)
	if err != nil {
		return nil, "", nil, err
	}
	off := func(why string) error {
		return problem(http.StatusConflict, "vm_off", "The machine is off", why)
	}
	if d == nil {
		return nil, "", nil, off("It was never deployed. Deploy it (Review → Deploy, or kild up), which makes and starts it.")
	}
	w, c, err := s.deploy.VM(ctx, d)
	if err != nil {
		return nil, "", nil, vmProblem(err, "Could not reach the machine")
	}
	if w == nil || w.State != containerv1.WorkloadState_WORKLOAD_STATE_RUNNING {
		return nil, "", nil, off(cmp.Or(w.GetMessage(), "It has no picture until it runs. Start it first."))
	}
	return &vmdisplay.Display{ResourceID: id, Name: r.Name, EnvironmentID: e.ID, ProjectID: pr.ID, Chain: chain, Ctx: context.WithoutCancel(ctx)}, w.Handle, c, nil
}

// VMDisplayView is a screen that was opened.
type VMDisplayView struct {
	Session   string    `json:"session" doc:"For GET /v1/vms/{id}/display/{session}."`
	StartedAt time.Time `json:"startedAt"`
}

func (s *Server) registerVMDisplay() {
	tags := []string{"Virtual machines"}
	rights := " Needs what the terminal needs: the editor role on the environment, and terminal.enabled."

	type vmDisplayIn struct {
		ID   string `path:"id" doc:"Resource id."`
		Body struct {
			TakeOver bool   `json:"takeOver,omitempty" doc:"Disconnect whoever looks at it now."`
			Resume   string `json:"resume,omitempty" maxLength:"64" doc:"The session you had before your connection broke: your own is replaced without asking."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "open-vm-display", Method: http.MethodPost, Path: "/v1/vms/{id}/display", Tags: tags, DefaultStatus: http.StatusCreated,
		Summary: "Open the screen of a virtual machine",
		Description: "Connects to the machine's screen, keyboard and mouse for one viewer. Then connect the WebSockets of GET /v1/vms/{id}/display/{session} within vm.display.join_timeout. " +
			"One person looks at a time: 409 display_in_use says who does, and takeOver disconnects them. 409 vm_off: the machine does not run." + rights + " Audited as vm.display_opened and vm.display_closed."},
		func(ctx context.Context, in *vmDisplayIn) (*struct{ Body VMDisplayView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			d, handle, c, err := s.vmScreen(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			d.Who = p
			d.Dial = func(ctx context.Context) (*vmdisplay.Stream, func(), error) {
				return portfwd.OpenDisplay(ctx, c, handle)
			}
			if err := s.displays.Open(ctx, d, in.Body.TakeOver, in.Body.Resume); err != nil {
				if ce := (*connect.Error)(nil); errors.As(err, &ce) {
					err = vmProblem(err, "Could not open the screen")
				}
				return nil, s.fail(err)
			}
			return &struct{ Body VMDisplayView }{VMDisplayView{Session: d.ID, StartedAt: d.Started.UTC()}}, nil
		})

	s.mux.HandleFunc("GET /v1/vms/{id}/display/{session}", func(w http.ResponseWriter, r *http.Request) {
		s.displays.Serve(w, r, originHosts(s.origins), r.PathValue("id"), r.PathValue("session"), principalFrom(r.Context()))
	})
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "vm-display-socket", Method: http.MethodGet, Path: "/v1/vms/{id}/display/{session}", Tags: tags,
		Summary: "A channel of a machine's screen (WebSocket)",
		Description: "Upgrades to a WebSocket whose binary frames are the bytes of one SPICE connection, both ways, as spice-html5 speaks it: no ticket (an empty password). " +
			"Open one for the main channel first, and one each for display, inputs and cursor. Every other channel (sound, microphone, USB devices, shared folders) is refused. The session ends with its main channel. " +
			"When Kild ends it, the close code is 4000 and the reason one of: taken_over (or taken_over:<name>), no_access, terminal_off, time_up (terminal.max_duration), restarting, unknown (no such session), too_slow (vm.display.write_timeout), bad_channel, no_answer (the machine hung up before it said anything), failed, closed. " +
			"Browsers authenticate with the session cookie; other clients send `Authorization: Bearer`." + rights,
		Parameters: []*huma.Param{
			{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}},
			{Name: "session", In: "path", Required: true, Description: "From open-vm-display.", Schema: &huma.Schema{Type: "string"}},
		},
		Responses: map[string]*huma.Response{"101": {Description: "Switching protocols"}}})

	type vmPictureOut struct {
		ContentType  string `header:"Content-Type"`
		Disposition  string `header:"Content-Disposition"`
		CacheControl string `header:"Cache-Control"`
		Body         []byte
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-vm-screenshot", Method: http.MethodGet, Path: "/v1/vms/{id}/screenshot", Tags: tags,
		Summary: "A picture of a virtual machine's screen", Description: "What is on it now, as PNG, whether or not somebody looks at it. 409 vm_off: the machine does not run." + rights + " Audited as vm.screenshot.",
		Responses: map[string]*huma.Response{"200": {Description: "The picture", Content: map[string]*huma.MediaType{"image/png": {Schema: &huma.Schema{Type: "string", Format: "binary"}}}}}},
		func(ctx context.Context, in *resourceIn) (*vmPictureOut, error) {
			d, handle, c, err := s.vmScreen(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			res, err := c.VmScreenshot(ctx, connect.NewRequest(&containerv1.VmScreenshotRequest{Handle: handle}))
			if err != nil {
				return nil, s.fail(vmProblem(err, "Could not take a picture"))
			}
			s.auditAccess(ctx, "vm.screenshot", d.ResourceID, d.Name, d.ProjectID, map[string]any{"environmentId": d.EnvironmentID})
			return &vmPictureOut{ContentType: "image/png", Disposition: fmt.Sprintf("inline; filename=%q", "screen-"+d.ResourceID+".png"), CacheControl: "no-store", Body: res.Msg.Png}, nil
		})
}
