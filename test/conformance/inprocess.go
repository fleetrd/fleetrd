package conformance

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/fleetrd/fleetrd/pkg/providerhost"
	pb "github.com/fleetrd/fleetrd/proto/fleetrd/provider/v1"
)

// ServeInProcess serves a provider inside the test process, over a real
// gRPC connection held in memory, and returns a host client for it. Every
// call still goes through protobuf and the value encoding, so tests see
// what a separate provider process would send. The server stops when the
// test ends.
//
// To test a provider binary instead, use providerhost.Start.
func ServeInProcess(t testing.TB, srv pb.ProviderServiceServer) *providerhost.Client {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	pb.RegisterProviderServiceServer(g, srv)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)
	conn, err := grpc.NewClient("passthrough:///provider",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	c := providerhost.NewClient(conn)
	t.Cleanup(func() { _ = c.Close() })
	return c
}
