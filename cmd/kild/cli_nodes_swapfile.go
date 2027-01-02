package main

// kild nodes swap <node> add and remove: the swap file that Kild makes on a machine
// (core/api/ops_swap_file.go, D475).

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

type swapFileView struct {
	State          string `json:"state"`
	Path           string `json:"path"`
	SizeBytes      int64  `json:"sizeBytes"`
	UsedBytes      int64  `json:"usedBytes"`
	FreeBytes      int64  `json:"freeBytes"`
	SuggestedBytes int64  `json:"suggestedBytes"`
	Detail         string `json:"detail"`
	Fix            string `json:"fix"`
	Command        string `json:"command"`
}

func (v *swapFileView) problem(what, again string) error {
	return &cliError{What: what, Why: firstNonEmpty(v.Detail, "The machine did not say why."), Fix: firstNonEmpty(v.Fix, "Try again:"), Cmd: firstNonEmpty(v.Command, again), Code: "swap_file_" + v.State}
}

func readSwapFile(ctx context.Context, c *apiClient, node string) (*swapFileView, error) {
	var m nodeMemory
	if err := c.do(ctx, http.MethodGet, "/v1/instance/memory", url.Values{"node": {node}}, nil, &m); err != nil {
		return nil, err
	}
	if m.SwapFile == nil {
		return nil, &cliError{What: "The machine does not answer", Why: firstNonEmpty(upperFirst(m.Error), node+" did not say anything about its swap."), Fix: "See how it is, then try again:", Cmd: "kild nodes show " + quoteArg(node), Code: "node_unreachable"}
	}
	return m.SwapFile, nil
}

// swapFileCommand is add, with a size or "", or remove. It asks first and stays until that is done.
func swapFileCommand(ctx context.Context, c *apiClient, node string, add bool, size string) error {
	verb, path := "remove", "swap-file/remove"
	if add {
		verb, path = "add", "swap-file"
	}
	again := "kild nodes swap " + quoteArg(node) + " " + verb
	var bytes int64
	if size != "" {
		n, err := parseSize(size)
		if err != nil {
			return &cliError{What: upperFirst(err.Error()), Why: "It is a number with a unit.", Fix: "For example:", Cmd: again + " 4GiB", Code: "invalid"}
		}
		bytes, again = n, again+" "+quoteArg(size)
	}
	v, err := readSwapFile(ctx, c, node)
	if err != nil {
		return err
	}
	var title, text string
	switch {
	case add && v.State == "blocked":
		return v.problem("Kild cannot make a swap file there", again)
	case add && v.State == "none":
		if bytes == 0 {
			bytes = v.SuggestedBytes
		}
		title = "Add a swap file of " + humanBytes(bytes) + " on " + node + "?"
		text = fmt.Sprintf("It goes to %s, where %s are free. Services can move memory there that they rarely use. It is not encrypted unless that disk is", v.Path, humanBytes(v.FreeBytes))
	case !add && (v.State == "on" || v.State == "off" || v.State == "keeping"):
		title = "Take away the swap file on " + node + "?"
		text = fmt.Sprintf("%s in it goes back into memory first, and %s is deleted. Nothing restarts", humanBytes(v.UsedBytes), v.Path)
	}
	if title != "" {
		if !flagYes && !interactive() && !add {
			return &cliError{What: "This needs confirmation", Why: text + ".", Fix: "Run it again with --yes once you are sure:", Cmd: again + " --yes", Code: "confirmation_required"}
		}
		stderr.step("swap", gInfo, text)
		ok, err := confirm("swap", title, add && !interactive())
		if err != nil {
			return err
		}
		if !ok {
			return &cliError{What: "Nothing changed", Code: "cancelled"}
		}
	}
	var body any
	if add && bytes > 0 {
		body = map[string]any{"sizeBytes": bytes}
	}
	if err := c.do(ctx, http.MethodPost, nodePath(node, path), nil, body, nil); err != nil {
		return err
	}
	sp := stderr.spin("swap", map[bool]string{true: "Making the swap file…", false: "Taking the swap file away…"}[add])
	for first := true; ; first = false {
		if !first {
			select {
			case <-ctx.Done(): // the machine goes on
				sp.end(gInfo, "It goes on there. See how far it is: kild nodes swap "+quoteArg(node))
				return nil
			case <-time.After(time.Second):
			}
		}
		if v, err = readSwapFile(ctx, c, node); err != nil {
			if ctx.Err() != nil {
				continue
			}
			sp.end(gFail, "")
			return err
		}
		switch done := map[bool]string{true: "on", false: "none"}[add]; v.State {
		case "adding":
		case "keeping":
			sp.set("It stays, once what is being read back is done")
		case "removing":
			sp.set("Taking the swap file away: " + humanBytes(v.UsedBytes) + " to go back into memory")
		case done:
			if add || v.Detail == "" {
				sp.end(gOK, map[bool]string{true: node + " has " + humanBytes(v.SizeBytes) + " of swap from Kild", false: "The swap file is gone"}[add])
				return nil
			}
			fallthrough
		default:
			if !add && v.State == "blocked" { // and with the file went what was in the way of nothing
				sp.end(gOK, "The swap file is gone")
				return nil
			}
			sp.end(gFail, "")
			return v.problem(map[bool]string{true: "There is no swap file", false: "The swap file is still there"}[add], again)
		}
	}
}
