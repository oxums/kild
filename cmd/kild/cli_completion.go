package main

// kild completion <shell> --install: writes the script cobra generates and hooks
// it into the shell, so completion works in every new terminal.
// Where each shell looks (sources):
//   - fish autoloads ~/.config/fish/completions/<cmd>.fish:
//     https://fishshell.com/docs/current/completions.html#where-to-put-completions
//   - zsh needs compinit before compdef (cobra's script calls compdef):
//     https://cobra.dev/docs/how-to-guides/shell-completion/ and zshcompsys(1)
//   - bash: cobra's v2 script runs without the bash-completion package; sourced from ~/.bashrc.
//   - PowerShell: dot-sourced from $PROFILE (about_Profiles):
//     https://learn.microsoft.com/powershell/module/microsoft.powershell.core/about/about_profiles

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"
)

// setupCompletion adds --install to cobra's completion command and its shells.
func setupCompletion() {
	root.InitDefaultCompletionCmd()
	var comp *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() == "completion" {
			comp = c
		}
	}
	if comp == nil {
		return
	}
	var install bool
	comp.PersistentFlags().BoolVar(&install, "install", false, "install the script for your shell (or the one named) so it loads in every new terminal")
	comp.Example = `  kild completion --install        # detects your shell from $SHELL
  kild completion zsh --install
  kild completion bash > /etc/bash_completion.d/kild`
	comp.RunE = func(cmd *cobra.Command, _ []string) error {
		if !install {
			return cmd.Help()
		}
		sh := detectShell()
		if sh == "" {
			return report(&cliError{What: "Can't tell which shell you use", Why: "$SHELL is not set, so there is no shell to install completion for.",
				Fix: "Name the shell:", Cmd: "kild completion zsh --install   (or bash, fish, powershell)", Code: "usage"})
		}
		for _, sub := range cmd.Commands() {
			if sub.Name() == sh {
				return sub.RunE(sub, nil)
			}
		}
		return report(&cliError{What: "No completion for " + sh, Why: "Kild has completion scripts for bash, zsh, fish and PowerShell.", Fix: "Name one of those:", Cmd: "kild completion bash --install", Code: "usage"})
	}
	for _, sub := range comp.Commands() {
		gen := sub.RunE
		sub.RunE = func(cmd *cobra.Command, args []string) error {
			if !install {
				return gen(cmd, args)
			}
			// cobra's own generators write to the stdout it captured when it built them, so generate here.
			var buf bytes.Buffer
			var err error
			switch cmd.Name() {
			case "bash":
				err = root.GenBashCompletionV2(&buf, true)
			case "zsh":
				err = root.GenZshCompletion(&buf)
			case "fish":
				err = root.GenFishCompletion(&buf, true)
			case "powershell":
				err = root.GenPowerShellCompletionWithDesc(&buf)
			}
			if err != nil {
				return report(err)
			}
			return report(installCompletion(cmd.Name(), buf.Bytes()))
		}
	}
}

func detectShell() string {
	if s := os.Getenv("SHELL"); s != "" {
		return strings.TrimSuffix(filepath.Base(s), ".exe")
	}
	if runtime.GOOS == "windows" {
		return "powershell"
	}
	return ""
}

func installCompletion(shell string, script []byte) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return &cliError{What: "Can't find your home directory", Why: err.Error(), Fix: "Set HOME and run it again.", Code: "no_home"}
	}
	dir := filepath.Dir(cliConfigPath())
	var file, rc string
	var hook []string
	switch shell {
	case "fish": // autoloaded: no rc edit
		cfgDir := os.Getenv("XDG_CONFIG_HOME")
		if cfgDir == "" {
			cfgDir = filepath.Join(home, ".config")
		}
		file = filepath.Join(cfgDir, "fish", "completions", "kild.fish")
	case "bash":
		file, rc = filepath.Join(dir, "completion.bash"), filepath.Join(home, ".bashrc")
		hook = []string{`[ -f '` + filepath.ToSlash(file) + `' ] && . '` + filepath.ToSlash(file) + `'`}
	case "zsh":
		zdot := os.Getenv("ZDOTDIR")
		if zdot == "" {
			zdot = home
		}
		file, rc = filepath.Join(dir, "completion.zsh"), filepath.Join(zdot, ".zshrc")
		hook = []string{
			"(( $+functions[compdef] )) || { autoload -Uz compinit && compinit; }",
			`[ -f '` + filepath.ToSlash(file) + `' ] && source '` + filepath.ToSlash(file) + `'`,
		}
	case "powershell":
		file = filepath.Join(dir, "completion.ps1")
		if rc, err = powershellProfile(); err != nil {
			return err
		}
		hook = []string{`if (Test-Path '` + file + `') { . '` + file + `' }`}
	default:
		return &cliError{What: "No completion for " + shell, Why: "Kild has completion scripts for bash, zsh, fish and PowerShell.", Fix: "Name one of those:", Cmd: "kild completion bash --install", Code: "usage"}
	}
	// shortcut: a path with a single quote breaks the quoted hook line; rare in a config dir, escape it if anyone hits it.
	if strings.Contains(file, "'") {
		return &cliError{What: "Can't hook in " + file, Why: "The path has a single quote, which the line added to your shell's startup file can't quote.", Fix: "Point KILD_CLI_CONFIG at a path without one, or source the script yourself:", Cmd: "kild completion " + shell + " > <file>", Code: "bad_path"}
	}
	if err := writeFileDirs(file, script); err != nil {
		return err
	}
	stderr.step("completion", gOK, "Wrote "+file)
	if rc == "" {
		stderr.note("", "Open a new terminal to use it.")
		return nil
	}
	cur, err := os.ReadFile(rc)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return &cliError{What: "Can't read " + rc, Why: err.Error(), Fix: "Check the file's permissions, then run it again.", Code: "rc_unreadable"}
	}
	if bytes.Contains(cur, []byte(filepath.ToSlash(file))) || bytes.Contains(cur, []byte(file)) {
		stderr.step("completion", gInfo, rc+" already loads it")
	} else {
		add := "\n# kild shell completion (kild completion --install)\n" + strings.Join(hook, "\n") + "\n"
		if len(cur) > 0 && cur[len(cur)-1] != '\n' {
			add = "\n" + add
		}
		if err := appendFile(rc, add); err != nil { // append, never rewrite, the user's startup file
			return err
		}
		stderr.step("completion", gOK, "Added it to "+rc)
	}
	stderr.note("", "Open a new terminal to use it.")
	return nil
}

func writeFileDirs(p string, b []byte) error {
	err := os.MkdirAll(filepath.Dir(p), 0o755)
	if err == nil {
		if err = os.WriteFile(p, b, 0o644); err == nil {
			return nil
		}
	}
	return &cliError{What: "Can't write " + p, Why: err.Error(), Fix: "Check its permissions, or print the script and save it yourself:", Cmd: "kild completion <shell> > <file>", Code: "unwritable"}
}

func appendFile(p, s string) error {
	err := os.MkdirAll(filepath.Dir(p), 0o755)
	if err == nil {
		var f *os.File
		if f, err = os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			_, err = f.WriteString(s)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
	}
	if err != nil {
		return &cliError{What: "Can't add completion to " + p, Why: err.Error(), Fix: "Check the file's permissions, or add the line yourself:", Cmd: strings.TrimSpace(s), Code: "unwritable"}
	}
	return nil
}

// powershellProfile asks PowerShell for $PROFILE: Documents may be redirected (OneDrive), and 7 and 5.1 differ.
func powershellProfile() (string, error) {
	for _, exe := range []string{"pwsh", "powershell"} {
		out, err := exec.Command(exe, "-NoProfile", "-NoLogo", "-Command", "$PROFILE.CurrentUserCurrentHost").Output()
		if p := strings.TrimSpace(string(out)); err == nil && p != "" {
			return p, nil
		}
	}
	return "", &cliError{What: "Can't find your PowerShell profile", Why: "Neither pwsh nor powershell ran, so $PROFILE is unknown.", Fix: "Run this inside PowerShell instead:", Cmd: "kild completion powershell | Out-String | Invoke-Expression", Code: "no_powershell"}
}
