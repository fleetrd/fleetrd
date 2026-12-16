module github.com/fleetrd/fleetrd/providers/mock

go 1.27.0

require (
	github.com/fleetrd/fleetrd v0.0.0
	google.golang.org/grpc v1.86.0
)

require (
	github.com/vmihailenco/msgpack/v5 v5.4.1 // indirect
	github.com/vmihailenco/tagparser/v2 v2.0.0 // indirect
	golang.org/x/net v0.60.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/text v0.42.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260921155816-b14227669459 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

// Until the core module is published, build against the copy in this
// repository. The workspace (go.work) does the same for local builds.
replace github.com/fleetrd/fleetrd => ../..
