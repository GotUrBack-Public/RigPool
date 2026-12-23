// Package proc runs llama.cpp programs as children that never outlive RigPool.
package proc

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	keepLines   = 40
	maxLineSize = 64 << 10
)

// Process is a running child.
type Process struct {
	done chan struct{}
	err  error
	kill func()
	pid  int
	out  *lineWriter
}

// Start launches a program. onLine, if set, receives every output line and
// must not block.
func Start(path string, args, env []string, onLine func(string)) (*Process, error) {
	p := &Process{done: make(chan struct{}), out: &lineWriter{onLine: onLine}}
	cmd := exec.Command(path, args...)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = p.out, p.out
	cmd.WaitDelay = 2 * time.Second

	started := make(chan error)
	go func() {
		// Linux ties "kill the child when the parent dies" to the thread that
		// started it, so that thread has to stay alive as long as the child.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		release, err := startTied(cmd)
		if err != nil {
			started <- err
			return
		}
		p.pid = cmd.Process.Pid
		p.kill = func() { killTree(cmd) }
		started <- nil
		p.err = cmd.Wait()
		p.out.flush()
		release()
		close(p.done)
	}()
	if err := <-started; err != nil {
		return nil, err
	}
	return p, nil
}

// Done is closed when the process has ended.
func (p *Process) Done() <-chan struct{} { return p.done }

// Err returns how the process ended. Call it only after Done.
func (p *Process) Err() error { return p.err }

// Alive reports whether the process is still running.
func (p *Process) Alive() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// Stop kills the process including its children and waits until it is gone.
func (p *Process) Stop() {
	if p.Alive() {
		p.kill()
	}
	<-p.done
}

// LastLines returns the most recent output.
func (p *Process) LastLines() []string { return p.out.last() }

// Run executes a short-lived program and returns its two output streams.
func Run(ctx context.Context, path string, args, env []string) (stdout, stderr string, err error) {
	var out, errOut bytes.Buffer
	cmd := exec.Command(path, args...)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.WaitDelay = 2 * time.Second
	result := make(chan error, 1)
	started := make(chan error)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		release, err := startTied(cmd)
		started <- err
		if err == nil {
			err = cmd.Wait()
			release()
			result <- err
		}
	}()
	if err := <-started; err != nil {
		return "", "", err
	}
	select {
	case err = <-result:
	case <-ctx.Done():
		killTree(cmd)
		<-result
		err = ctx.Err()
	}
	return out.String(), errOut.String(), err
}

// CleanEnv returns this process's environment without the named prefixes, plus
// the given additions.
func CleanEnv(dropPrefixes []string, add ...string) []string {
	var env []string
next:
	for _, kv := range os.Environ() {
		for _, p := range dropPrefixes {
			if strings.HasPrefix(strings.ToUpper(kv), p) {
				continue next
			}
		}
		env = append(env, kv)
	}
	return append(env, add...)
}

// ExitText describes how a process ended in a way a user can report.
func ExitText(err error) string {
	var ee *exec.ExitError
	switch {
	case err == nil:
		return "beendet"
	case errors.As(err, &ee):
		return "abgebrochen (" + ee.String() + ")"
	default:
		return err.Error()
	}
}

type lineWriter struct {
	onLine func(string)
	mu     sync.Mutex
	buf    []byte
	lines  []string
}

func (w *lineWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, b...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.emit(w.buf[:i])
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > maxLineSize {
		w.emit(w.buf)
		w.buf = nil
	}
	return len(b), nil
}

func (w *lineWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.emit(w.buf)
		w.buf = nil
	}
}

func (w *lineWriter) emit(b []byte) {
	line := strings.TrimRight(string(b), "\r")
	w.lines = append(w.lines, line)
	if len(w.lines) > keepLines {
		w.lines = append(w.lines[:0], w.lines[len(w.lines)-keepLines:]...)
	}
	if w.onLine != nil {
		w.onLine(line)
	}
}

func (w *lineWriter) last() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.lines...)
}
