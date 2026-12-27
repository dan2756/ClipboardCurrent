package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"time"
)

// clip is one clipboard change that is about to be emitted.
type clip struct {
	time time.Time
	text []byte
}

// sink receives the clips that should be emitted. An error from emit
// stops the watch.
type sink interface {
	emit(ctx context.Context, c clip) error
}

// framing decides how clips are delimited on stdout.
type framing int

const (
	frameLines framing = iota // clip, then a newline unless it already ends with one
	frameNull                 // clip, then a NUL byte
	frameJSON                 // one JSON object per line
)

// jsonTimeLayout is RFC 3339 with milliseconds, so clips copied within the
// same second still sort correctly.
const jsonTimeLayout = "2006-01-02T15:04:05.000Z07:00"

type jsonClip struct {
	Time  string `json:"time"`
	Bytes int    `json:"bytes"`
	Text  string `json:"text"`
}

// writerSink frames clips onto an io.Writer.
type writerSink struct {
	w         io.Writer
	framing   framing
	timestamp bool // prefix plain and NUL records with the time and a tab
	buf       bytes.Buffer
}

func (s *writerSink) emit(ctx context.Context, c clip) error {
	s.buf.Reset()
	switch s.framing {
	case frameJSON:
		enc := json.NewEncoder(&s.buf)
		enc.SetEscapeHTML(false) // keep URLs with & readable
		err := enc.Encode(jsonClip{
			Time:  c.time.Format(jsonTimeLayout),
			Bytes: len(c.text),
			Text:  string(c.text),
		})
		if err != nil {
			return err
		}
	default:
		if s.timestamp {
			s.buf.WriteString(c.time.Format(time.RFC3339))
			s.buf.WriteByte('\t')
		}
		s.buf.Write(c.text)
		switch {
		case s.framing == frameNull:
			s.buf.WriteByte(0)
		case !bytes.HasSuffix(c.text, []byte{'\n'}):
			s.buf.WriteByte('\n')
		}
	}
	// One Write per clip, straight to the file: a reader on the other end
	// of a pipe sees each record whole, as soon as it is copied.
	//
	// The write blocks for as long as a stalled reader leaves the pipe
	// full, so it runs on its own and is abandoned if the watch is stopped
	// meanwhile; otherwise Ctrl-C and SIGTERM would wait for the reader.
	done := make(chan error, 1)
	go func() {
		_, err := s.w.Write(s.buf.Bytes())
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// execGrace is how long an --exec command gets to exit after clipwatch is
// asked to stop, before it is killed.
const execGrace = 2 * time.Second

// execSink runs a shell command once per clip, with the clip on stdin and
// its size in CLIPWATCH_BYTES. Commands run one at a time: polling pauses
// until each one exits, so they never overlap or reorder.
type execSink struct {
	command string
	stdout  io.Writer
	stderr  io.Writer
}

func (s *execSink) emit(ctx context.Context, c clip) error {
	cmd := exec.CommandContext(ctx, "sh", "-c", s.command)
	cmd.Stdin = bytes.NewReader(c.text)
	cmd.Stdout = s.stdout
	cmd.Stderr = s.stderr
	cmd.Env = append(cmd.Environ(), "CLIPWATCH_BYTES="+strconv.Itoa(len(c.text)))
	cmd.WaitDelay = execGrace
	// SIGTERM the whole group when the watch stops, not just the shell.
	configureExecCmd(cmd)

	// A failing command is reported but does not stop the watch: the next
	// clip may well succeed. Being stopped is not a failure of the command,
	// and neither is SIGPIPE from the reader of stdout going away
	// ("clipwatch --exec cat | head"). WaitDelay after a successful exit
	// means a child still holds stdout or stderr; the command itself ran.
	if err := cmd.Start(); err != nil {
		if ctx.Err() == nil {
			fmt.Fprintf(s.stderr, "clipwatch: --exec: %v\n", err)
		}
		return nil
	}
	// Setpgid made this process the group leader, so its pid is the group id.
	pid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil && ctx.Err() == nil && !errors.Is(err, exec.ErrWaitDelay) && !stdoutClosedUnder(s.stdout, err) {
		fmt.Fprintf(s.stderr, "clipwatch: --exec: %v\n", err)
	}
	if ctx.Err() != nil {
		// WaitDelay's follow-up SIGKILL reaches only the shell. Give the
		// programs it started the grace period before killing them too.
		awaitExecGroup(pid)
		killExecGroup(pid)
	}
	return nil
}

// stdoutClosedUnder reports whether err is the shell dying of a broken
// pipe and stdout is a pipe whose read end is already gone. That is the
// reader of a pipeline exiting, which stops the watch quietly; it is not
// a failed command. A command that exits 141 for some other reason, or
// that fails while the reader is still there, is still reported.
func stdoutClosedUnder(stdout io.Writer, err error) bool {
	if !diedFromBrokenPipe(err) {
		return false
	}
	f, ok := stdout.(*os.File)
	if !ok {
		return false
	}
	gone := readerGone(f)
	return gone != nil && gone()
}
