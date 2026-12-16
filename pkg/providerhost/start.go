// Package providerhost runs provider plugins and talks to them over the
// provider protocol. In development and tests a provider runs as a
// subprocess on a unix socket; in a cluster it runs as its own
// Deployment, reached over mutual TLS (not built yet).
package providerhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/fleetrd/fleetrd/internal/wire"
	pb "github.com/fleetrd/fleetrd/proto/fleetrd/provider/v1"
)

// StartOptions configures Start.
type StartOptions struct {
	// Args are passed to the provider binary.
	Args []string

	// Env adds to the environment the provider inherits.
	Env []string

	// Stderr receives the provider's log output. Nil discards it.
	Stderr io.Writer

	// StartTimeout bounds how long the provider may take to listen.
	// Zero means 10 seconds.
	StartTimeout time.Duration
}

// Start runs the provider binary at path and connects to it. Close the
// client to stop the provider.
func Start(ctx context.Context, path string, opts StartOptions) (*Client, error) {
	dir, err := socketDir()
	if err != nil {
		return nil, err
	}
	sock := filepath.Join(dir, "provider.sock")

	// The provider's stdin is a pipe that fleetrd never writes to. If
	// fleetrd dies without calling Close, the pipe closes and the provider
	// exits rather than lingering.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	cmd := exec.Command(path, opts.Args...)
	cmd.Env = append(os.Environ(), opts.Env...)
	cmd.Env = append(cmd.Env, wire.EnvSocket+"="+sock, wire.EnvProtocol+"="+wire.ProtocolVersion)
	cmd.Stdin = stdinR
	cmd.Stdout = opts.Stderr
	cmd.Stderr = opts.Stderr
	if err := cmd.Start(); err != nil {
		stdinR.Close()
		stdinW.Close()
		os.RemoveAll(dir)
		return nil, fmt.Errorf("providerhost: starting %s: %w", path, err)
	}
	stdinR.Close()

	p := &process{cmd: cmd, stdin: stdinW, dir: dir, exited: make(chan struct{})}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.exited)
	}()

	timeout := opts.StartTimeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	if err := p.waitForSocket(ctx, sock, timeout); err != nil {
		_ = p.stop()
		return nil, fmt.Errorf("providerhost: %s: %w", path, err)
	}
	conn, err := grpc.NewClient("unix://"+sock, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		_ = p.stop()
		return nil, err
	}
	return &Client{rpc: pb.NewProviderServiceClient(conn), conn: conn, proc: p}, nil
}

// socketDir makes a private directory for the socket. Unix socket paths
// are limited to about 100 bytes, so a long TMPDIR falls back to /tmp.
func socketDir() (string, error) {
	dir, err := os.MkdirTemp("", "fleetrd-provider-")
	if err != nil {
		return "", err
	}
	if len(dir) > 80 {
		os.RemoveAll(dir)
		if dir, err = os.MkdirTemp("/tmp", "fleetrd-provider-"); err != nil {
			return "", err
		}
	}
	// MkdirTemp already uses 0700; make sure, since the socket inside
	// accepts commands that change infrastructure.
	if err := os.Chmod(dir, 0o700); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

type process struct {
	cmd     *exec.Cmd
	stdin   *os.File
	dir     string
	exited  chan struct{}
	waitErr error
	once    sync.Once
}

func (p *process) waitForSocket(ctx context.Context, sock string, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if c, err := net.Dial("unix", sock); err == nil {
			c.Close()
			return nil
		}
		select {
		case <-p.exited:
			if p.waitErr == nil {
				return errors.New("exited before it was ready")
			}
			return fmt.Errorf("exited before it was ready: %w", p.waitErr)
		case <-deadline.C:
			return fmt.Errorf("not listening after %s", timeout)
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// stop asks the provider to exit, then kills it if it hasn't after a grace
// period.
func (p *process) stop() error {
	var err error
	p.once.Do(func() {
		p.stdin.Close()
		if sigErr := p.cmd.Process.Signal(syscall.SIGTERM); sigErr != nil && !errors.Is(sigErr, os.ErrProcessDone) {
			_ = p.cmd.Process.Kill()
		}
		select {
		case <-p.exited:
		case <-time.After(5 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.exited
		}
		err = os.RemoveAll(p.dir)
	})
	return err
}

// Close disconnects from the provider and stops it.
func (c *Client) Close() error {
	err := c.conn.Close()
	if c.proc != nil {
		err = errors.Join(err, c.proc.stop())
	}
	return err
}

// NewClient wraps a gRPC connection to a provider that something else
// runs, as in tests or, later, in a cluster. Closing the client closes the
// connection.
func NewClient(conn *grpc.ClientConn) *Client {
	return &Client{rpc: pb.NewProviderServiceClient(conn), conn: conn}
}
