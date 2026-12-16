// Command fleetrd-provider-mock serves the mock provider. fleetrd starts it;
// it isn't meant to be run by hand.
package main

import (
	"fmt"
	"os"

	"github.com/fleetrd/fleetrd/pkg/providersdk"
	"github.com/fleetrd/fleetrd/providers/mock"
)

func main() {
	p, err := mock.New(mock.Options{})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	providersdk.Serve(p)
}
