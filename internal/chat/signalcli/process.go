package signalcli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"syscall"
	"time"
)

// process is one running `signal-cli … jsonRpc` child.
type process struct {
	cmd    *exec.Cmd
	client *client
	done   chan error // receives the read loop's end, then closes
}

// start launches signal-cli and wires its pipes. The process is stopped
// with SIGTERM when ctx ends (then killed after a grace period).
func start(ctx context.Context, argv []string, notify chan<- json.RawMessage, log *slog.Logger) (*process, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", argv[0], err)
	}
	p := &process{cmd: cmd, client: newClient(stdin, notify), done: make(chan error, 1)}
	go logStderr(stderr, log)
	go func() {
		err := p.client.readLoop(stdout)
		_ = stdin.Close()
		werr := cmd.Wait()
		if werr != nil {
			err = errors.Join(err, werr)
		}
		p.done <- err
		close(p.done)
	}()
	return p, nil
}

// logStderr forwards signal-cli's log lines. signal-cli logs warnings
// about e.g. untrusted identities and rate limits there.
func logStderr(r io.Reader, log *slog.Logger) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 16<<10), 1<<20)
	for sc.Scan() {
		log.Info("signal-cli", "line", sc.Text())
	}
}
