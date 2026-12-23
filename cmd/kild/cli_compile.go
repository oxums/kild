package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// compileEvent, compileResult and compileMessage are what the CLI reads of
// functions.CompileEvent, whose package is the server's (see cli_views.go).
type compileEvent struct {
	Type       string         `json:"type"`
	Text       string         `json:"text"`
	DoneBytes  int64          `json:"doneBytes"`
	TotalBytes int64          `json:"totalBytes"`
	Result     *compileResult `json:"result"`
}

type compileResult struct {
	rawJSON
	Outcome     string           `json:"outcome"`
	Message     string           `json:"message"`
	Diagnostics []compileMessage `json:"diagnostics"`
	More        int              `json:"more"`
	Artifact    *struct {
		Size int64 `json:"size"`
	} `json:"artifact"`
	DurationMs int64 `json:"durationMs"`
	Cached     bool  `json:"cached"`
}

func (v *compileResult) UnmarshalJSON(b []byte) error {
	type plain compileResult
	return v.keep(b, (*plain)(v))
}

type compileMessage struct {
	File     string `json:"file"`
	Line     int    `json:"line"`
	Column   int    `json:"column"`
	Severity string `json:"severity"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Hint     string `json:"hint"`
}

// String is the message as compilers print one: main.go:3:5: error: message.
func (d compileMessage) String() string {
	var b strings.Builder
	if d.File != "" {
		b.WriteString(d.File + ":")
		if d.Line > 0 {
			_, _ = fmt.Fprintf(&b, "%d:%d:", d.Line, max(d.Column, 1))
		}
		b.WriteByte(' ')
	}
	b.WriteString(d.Severity + ": " + d.Message)
	if d.Code != "" {
		b.WriteString(" [" + d.Code + "]")
	}
	if d.Hint != "" {
		b.WriteString(". " + upperFirst(d.Hint))
	}
	return b.String()
}

func functionCompileCmd() *cobra.Command {
	var output bool
	c := &cobra.Command{
		Use: "compile [function]", Short: "Compile a function to WebAssembly on the server, without deploying it",
		Long: "Compiles your working copy of a function on f/wasm (or its saved code) and prints the compiler's messages as file:line:column, which terminals and editors make links of. " +
			"It exits with 1 when the code does not compile. Ctrl+C stops the compile. --output also prints what the compiler and the package tools said.",
		Example: "  kild function resize compile\n  kild function resize compile --output", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, _, r, err := s.service(firstOr(args, ""))
			if err != nil {
				return err
			}
			req, err := s.c.newRequest(cmd.Context(), http.MethodPost, "/v1/functions/"+url.PathEscape(r.ID)+"/compile", nil, nil)
			if err != nil {
				return err
			}
			req.Header.Set("Accept", "application/x-ndjson")
			sp := stdout.spin("compile", r.Name)
			res, err := s.c.hc.Do(req)
			if err != nil {
				sp.end(gNone, "")
				return s.c.transportErr(err)
			}
			defer func() { _ = res.Body.Close() }()
			if res.StatusCode >= 400 {
				sp.end(gNone, "")
				return s.c.problemErr(res)
			}
			var printed strings.Builder
			out, err := compileEvents(res.Body, sp.set, func(text string) { printed.WriteString(strings.TrimSuffix(text, "\n") + "\n") })
			sp.end(gNone, "")
			if output {
				_, _ = io.WriteString(os.Stderr, printed.String()) // the messages stay alone on stdout
			}
			if err != nil {
				return &cliError{What: "The compile of " + r.Name + " broke off", Why: err.Error(), Fix: "Run it again. If it breaks off every time, look at the server's log (on the server: journalctl -u kild -n 50), and if a proxy stands before Kild, set functions.wasm.build.keepalive below its idle timeout.", Code: "stream_ended", err: err}
			}
			if flagJSON {
				_ = json.NewEncoder(os.Stdout).Encode(out)
			}
			return compileReport(r.Name, out)
		},
	}
	c.Flags().BoolVar(&output, "output", false, "also print everything the compiler said, to stderr")
	return c
}

// compileEvents follows a compile to its result; show gets what it does now, log what the compiler prints.
func compileEvents(body io.Reader, show, log func(string)) (*compileResult, error) {
	for dec := json.NewDecoder(body); ; {
		var ev compileEvent
		if err := dec.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return nil, fmt.Errorf("the server's answer ended without a result: %w", err)
		}
		switch ev.Type {
		case "result":
			if ev.Result != nil {
				return ev.Result, nil
			}
		case "state":
			show(ev.Text)
		case "log":
			log(ev.Text)
		case "progress":
			if ev.TotalBytes > 0 {
				show(fmt.Sprintf("Getting the toolchain: %s of %s", humanBytes(ev.DoneBytes), humanBytes(ev.TotalBytes)))
			}
		}
	}
}

func compileReport(name string, out *compileResult) error {
	if !flagJSON {
		for _, d := range out.Diagnostics {
			stdout.printf("%s\n", d.String())
		}
		if out.More > 0 {
			stdout.printf("and %d more (functions.wasm.build.diagnostics)\n", out.More)
		}
	}
	if out.Outcome != "ok" {
		if flagJSON || out.Outcome == "errors" {
			return exitCode(1) // the messages above say it all
		}
		why := out.Message
		if why == "" {
			why = "It was " + out.Outcome + ": a newer compile of the function took its place, or it was stopped."
		}
		return &cliError{What: name + " was not compiled", Why: why, Fix: "When that is sorted out, run it again.", Cmd: "kild function " + name + " compile", Code: "compile_" + out.Outcome}
	}
	if flagJSON || out.Artifact == nil {
		return nil
	}
	text := humanBytes(out.Artifact.Size) + " in " + (time.Duration(out.DurationMs) * time.Millisecond).Round(100*time.Millisecond).String()
	if out.Cached {
		text = humanBytes(out.Artifact.Size) + ", unchanged since the last compile"
	}
	stdout.step("compile", gOK, strings.Join([]string{name, text}, stdout.dot()))
	return nil
}
