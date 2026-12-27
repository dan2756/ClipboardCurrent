package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// Backend reads the current clipboard contents.
type Backend interface {
	// Name identifies the backend in messages.
	Name() string
	// Read returns the clipboard as it is right now. An empty clipboard is
	// returned as no data, not as an error.
	Read(ctx context.Context) ([]byte, error)
}

// pasteCommand is how one built-in backend reads the clipboard.
type pasteCommand struct {
	argv []string
	// emptyHints are lower-case fragments of the message the tool prints
	// when it fails only because there is nothing (textual) to paste. Such
	// failures are an empty clipboard, not a broken backend.
	emptyHints []string
}

// pasteCommands maps each built-in backend to the command that prints the
// clipboard to stdout.
var pasteCommands = map[string]pasteCommand{
	"pbpaste": {argv: []string{"pbpaste"}},
	"wl-paste": {
		// --type text keeps images and other binary targets out of the stream.
		argv: []string{"wl-paste", "--no-newline", "--type", "text"},
		// "Nothing is copied" and, on older releases, "No selection".
		// An image-only clipboard used to be "No suitable type of content
		// copied"; wl-clipboard 2.2+ says the content "is not available as"
		// the requested text type. Either way there is nothing to print.
		emptyHints: []string{
			"nothing is copied",
			"no selection",
			"no suitable type",
			"content is not available as",
		},
	},
	"xclip": {
		// Default -o asks for UTF8_STRING, then STRING. That misses a
		// clipboard that only offers text/plain. xclipBackend retries
		// those targets; see readXclip.
		argv: []string{"xclip", "-selection", "clipboard", "-o"},
		// "Error: target <type> not available" for every type xclip was
		// asked for (STRING, UTF8_STRING, text/plain, ...). Matched in
		// meansEmpty; the type name is not fixed.
	},
	"xsel": {argv: []string{"xsel", "--clipboard", "--output"}},
}

// backendNames lists the accepted --backend values, for messages.
const backendNames = "auto, pbpaste, wl-paste, xclip or xsel"

// cmdBackend reads the clipboard by running an external paste command.
type cmdBackend struct {
	name       string
	argv       []string
	emptyHints []string
}

func newCmdBackend(name string) Backend {
	if name == "xclip" {
		return xclipBackend{}
	}
	pc := pasteCommands[name]
	return &cmdBackend{name: name, argv: pc.argv, emptyHints: pc.emptyHints}
}

// xclipBackend reads the X11 clipboard. A plain "xclip -o" asks for
// UTF8_STRING and then STRING; owners that only advertise text/plain
// (or text/plain;charset=utf-8) answer "target STRING not available"
// even though the text is there. After that miss, TARGETS is listed
// and a remaining text target is requested explicitly.
type xclipBackend struct{}

func (xclipBackend) Name() string { return "xclip" }

func (xclipBackend) Read(ctx context.Context) ([]byte, error) {
	data, err := readXclip(ctx, "")
	if err == nil || !errors.Is(err, errEmptyClipboard) {
		return data, err
	}
	targets, err := readXclip(ctx, "TARGETS")
	if err != nil {
		if errors.Is(err, errEmptyClipboard) {
			return nil, nil
		}
		return nil, err
	}
	target := pickXclipTextTarget(targets)
	if target == "" {
		return nil, nil
	}
	data, err = readXclip(ctx, target)
	if errors.Is(err, errEmptyClipboard) {
		return nil, nil
	}
	return data, err
}

func readXclip(ctx context.Context, target string) ([]byte, error) {
	argv := []string{"xclip", "-selection", "clipboard", "-o"}
	if target != "" {
		argv = append(argv, "-t", target)
	}
	b := &cmdBackend{name: "xclip", argv: argv}
	return b.run(ctx)
}

// xclipTextTargets are tried in order when the default xclip request
// finds no text. UTF8_STRING and STRING are included in case the
// default request failed for another empty-looking reason and TARGETS
// still lists them.
var xclipTextTargets = []string{
	"UTF8_STRING",
	"text/plain;charset=utf-8",
	"text/plain",
	"STRING",
	"TEXT",
}

// pickXclipTextTarget returns the best text target named in xclip's
// TARGETS listing, or "" if the clipboard has no text type.
func pickXclipTextTarget(list []byte) string {
	available := make(map[string]string)
	for _, line := range strings.Split(string(list), "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		available[strings.ToLower(name)] = name
	}
	for _, want := range xclipTextTargets {
		if got, ok := available[strings.ToLower(want)]; ok {
			return got
		}
	}
	return ""
}

// newShellBackend reads the clipboard with a user-supplied shell command
// (--paste-cmd). Such a command is often one of the built-in tools with
// other options (xclip -selection primary, wl-paste --primary) or tmux
// show-buffer, so their "nothing to paste" messages also mean an empty
// clipboard here; any other failure counts as an error.
func newShellBackend(command string) *cmdBackend {
	hints := []string{"no buffers"} // tmux show-buffer
	for _, pc := range pasteCommands {
		hints = append(hints, pc.emptyHints...)
	}
	return &cmdBackend{name: "paste-cmd", argv: []string{"sh", "-c", command}, emptyHints: hints}
}

func (b *cmdBackend) Name() string { return b.name }

func (b *cmdBackend) Read(ctx context.Context) ([]byte, error) {
	data, err := b.run(ctx)
	if errors.Is(err, errEmptyClipboard) {
		return nil, nil
	}
	return data, err
}

// errEmptyClipboard is a failed paste whose message means there is
// nothing to read. cmdBackend.Read turns that into empty data; xclip
// looks at TARGETS first, because the default request can miss text
// that is only offered under another target.
var errEmptyClipboard = errors.New("empty clipboard")

func (b *cmdBackend) run(ctx context.Context) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, b.argv[0], b.argv[1:]...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	// When a read is cancelled, kill everything the command started too
	// (a --paste-cmd runs its tool as a child of sh), not just the command.
	killGroupOnCancel(cmd)
	// Something that left the process group may still hold the output
	// pipes open; stop waiting for it shortly after. The command has
	// already exited by then, so the bytes copied so far are its output.
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, exec.ErrWaitDelay) {
			return stdout.Bytes(), nil
		}
		msg := firstLine(stderr.String())
		if b.meansEmpty(msg) {
			if msg != "" {
				return nil, fmt.Errorf("%w: %s", errEmptyClipboard, msg)
			}
			return nil, errEmptyClipboard
		}
		if msg != "" {
			return nil, fmt.Errorf("%s: %s", b.name, msg)
		}
		return nil, fmt.Errorf("%s: %w", b.name, err)
	}
	return stdout.Bytes(), nil
}

// meansEmpty reports whether an error message from the paste command just
// says that the clipboard is empty.
func (b *cmdBackend) meansEmpty(msg string) bool {
	msg = strings.ToLower(msg)
	// xclip: "Error: target STRING not available", and the same sentence
	// for UTF8_STRING, text/plain, TEXT, or any other target. The
	// selection has nothing of that type.
	if strings.Contains(msg, "target ") && strings.Contains(msg, " not available") {
		return true
	}
	for _, hint := range b.emptyHints {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	return false
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

// sysEnv is the part of the environment backend detection looks at,
// split out so detection can be tested without a desktop session.
type sysEnv struct {
	goos     string
	getenv   func(string) string
	lookPath func(string) (string, error)
}

func systemEnv() sysEnv {
	return sysEnv{goos: runtime.GOOS, getenv: os.Getenv, lookPath: exec.LookPath}
}

func (e sysEnv) has(cmd string) bool {
	_, err := e.lookPath(cmd)
	return err == nil
}

// selectBackend returns the backend called name, or detects one for "auto".
func selectBackend(name string, env sysEnv) (Backend, error) {
	if name == "" || name == "auto" {
		return detectBackend(env)
	}
	pc, ok := pasteCommands[name]
	if !ok {
		return nil, fmt.Errorf("unknown backend %q (want %s)", name, backendNames)
	}
	if !env.has(pc.argv[0]) {
		return nil, fmt.Errorf("backend %s: %s not found in PATH", name, pc.argv[0])
	}
	return newCmdBackend(name), nil
}

// detectBackend picks a backend for the current session: pbpaste on macOS,
// wl-paste under Wayland, then xclip or xsel under X11.
func detectBackend(env sysEnv) (Backend, error) {
	if env.goos == "darwin" {
		if env.has("pbpaste") {
			return newCmdBackend("pbpaste"), nil
		}
		return nil, errors.New("no clipboard backend available: pbpaste not found in PATH")
	}

	var why []string
	if env.getenv("WAYLAND_DISPLAY") != "" {
		if env.has("wl-paste") {
			return newCmdBackend("wl-paste"), nil
		}
		why = append(why, "WAYLAND_DISPLAY is set but wl-paste is not installed (package wl-clipboard)")
	}
	if env.getenv("DISPLAY") != "" {
		for _, name := range []string{"xclip", "xsel"} {
			if env.has(name) {
				return newCmdBackend(name), nil
			}
		}
		why = append(why, "DISPLAY is set but neither xclip nor xsel is installed")
	}
	if len(why) == 0 {
		why = append(why, "neither WAYLAND_DISPLAY nor DISPLAY is set")
	}
	return nil, fmt.Errorf("no clipboard backend available: %s; install one or pick one with --backend",
		strings.Join(why, "; "))
}
