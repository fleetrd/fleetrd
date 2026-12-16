package providersdk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fleetrd/fleetrd/internal/wire"
	pb "github.com/fleetrd/fleetrd/proto/fleetrd/provider/v1"
)

// Serve runs p as a provider plugin until fleetrd stops it, then exits the
// process. Call it from main.
func Serve[C any](p *Provider[C]) {
	if err := ServeContext(context.Background(), p); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", filepath.Base(os.Args[0]), err)
		os.Exit(1)
	}
	os.Exit(0)
}

// ServeContext runs p as a provider plugin until ctx ends, fleetrd sends
// SIGTERM, or fleetrd exits.
//
// fleetrd starts the plugin with FLEETRD_PROVIDER_SOCKET naming a unix
// socket to listen on and FLEETRD_PROVIDER_PROTOCOL naming the protocol
// version. It also connects a pipe to the plugin's standard input and never
// writes to it: when fleetrd exits for any reason the pipe closes, and the
// plugin stops instead of lingering.
func ServeContext[C any](ctx context.Context, p *Provider[C]) error {
	sock := os.Getenv(wire.EnvSocket)
	if sock == "" {
		return errNotProvider
	}
	if v := os.Getenv(wire.EnvProtocol); v != wire.ProtocolVersion {
		return fmt.Errorf("fleetrd asked for provider protocol %q, but this provider speaks %s", v, wire.ProtocolVersion)
	}
	srv, err := NewServer(p)
	if err != nil {
		return err
	}
	lis, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	g := grpc.NewServer(grpc.ChainUnaryInterceptor(recoverPanics))
	pb.RegisterProviderServiceServer(g, srv)

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		stop()
	}()
	go func() {
		<-ctx.Done()
		stopGracefully(g, 5*time.Second)
	}()
	if err := g.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		return err
	}
	return nil
}

func stopGracefully(g *grpc.Server, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		g.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		g.Stop()
	}
}

// recoverPanics turns a panic in resource code into a failed call, so one
// bad resource doesn't take down every other call in flight.
func recoverPanics(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "panic in %s: %v\n%s", info.FullMethod, r, debug.Stack())
			err = status.Errorf(codes.Internal, "provider panicked in %s: %v", info.FullMethod, r)
		}
	}()
	return handler(ctx, req)
}
